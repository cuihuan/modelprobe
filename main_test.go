package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cuihuan/modelprobe/prober"
)

func TestSplitCSV(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"   ", nil},
		{"a", []string{"a"}},
		{"a,b,c", []string{"a", "b", "c"}},
		{" a , b ,, c ", []string{"a", "b", "c"}}, // trims + drops empties
		{",", nil},
	}
	for _, c := range cases {
		got := splitCSV(c.in)
		if len(got) != len(c.want) {
			t.Errorf("splitCSV(%q) = %v, want %v", c.in, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("splitCSV(%q)[%d] = %q, want %q", c.in, i, got[i], c.want[i])
			}
		}
	}
}

func TestCountFailed(t *testing.T) {
	rs := []prober.Result{
		{Model: "a", OK: true},
		{Model: "b", OK: false},
		{Model: "c", OK: false},
		{Model: "d", OK: true, Skipped: true}, // skipped counts as OK (not failed)
	}
	if n := countFailed(rs); n != 2 {
		t.Errorf("countFailed = %d, want 2", n)
	}
	if n := countFailed(nil); n != 0 {
		t.Errorf("countFailed(nil) = %d, want 0", n)
	}
}

func TestViaTag(t *testing.T) {
	if got := viaTag(""); got != "" {
		t.Errorf("viaTag(\"\") = %q, want empty", got)
	}
	if got := viaTag("responses"); got != " (via responses)" {
		t.Errorf("viaTag = %q", got)
	}
}

func TestEmitJSON(t *testing.T) {
	var buf bytes.Buffer
	rs := []prober.Result{{Model: "gpt-4o", OK: true, LatencyMs: 412, StatusCode: 200}}
	emitJSON(&buf, rs, "https://api.example.com", 0, 1500*time.Millisecond)

	var out struct {
		BaseURL   string `json:"base_url"`
		Total     int    `json:"total"`
		Failed    int    `json:"failed"`
		ElapsedMs int64  `json:"elapsed_ms"`
		Results   []struct {
			Model string `json:"model"`
			OK    bool   `json:"ok"`
		} `json:"results"`
		GeneratedAt string `json:"generated_at"`
	}
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("emitJSON produced invalid JSON: %v\n%s", err, buf.String())
	}
	if out.BaseURL != "https://api.example.com" || out.Total != 1 || out.Failed != 0 || out.ElapsedMs != 1500 {
		t.Errorf("emitJSON header wrong: %+v", out)
	}
	if len(out.Results) != 1 || out.Results[0].Model != "gpt-4o" || !out.Results[0].OK {
		t.Errorf("emitJSON results wrong: %+v", out.Results)
	}
	if out.GeneratedAt == "" {
		t.Error("emitJSON missing generated_at")
	}
}

func TestEmitText(t *testing.T) {
	var buf bytes.Buffer
	rs := []prober.Result{
		{Model: "down-x", OK: false, Err: "HTTP 503: upstream unavailable"},
		{Model: "gpt-4o", OK: true, LatencyMs: 412},
		{Model: "o3-pro", OK: true, LatencyMs: 1240, Via: "responses"},
		{Model: "warm", OK: true, Skipped: true, Reason: "live traffic OK"},
	}
	emitText(&buf, rs, "https://api.example.com", 1, 6200*time.Millisecond)
	s := buf.String()
	for _, want := range []string{
		"🚨 1/4 FAILED",
		"❌ down-x",
		"HTTP 503: upstream unavailable",
		"✅ gpt-4o",
		"(via responses)",
		"⏭",
		"skipped (live traffic OK)",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("emitText output missing %q\n--- got ---\n%s", want, s)
		}
	}

	// all-up header
	var ok bytes.Buffer
	emitText(&ok, []prober.Result{{Model: "a", OK: true, LatencyMs: 10}}, "u", 0, time.Second)
	if !strings.Contains(ok.String(), "✅ all up") {
		t.Errorf("all-up header missing: %s", ok.String())
	}
}

// fakeGateway is an OpenAI-compatible stub: 200 for any model except those prefixed
// "down-" (→ 500). Used to drive run() end to end without the network.
func fakeGateway(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if strings.HasPrefix(body.Model, "down-") {
				w.WriteHeader(500)
				_, _ = w.Write([]byte(`{"error":"upstream exploded"}`))
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"pong"}}]}`))
			return
		}
		w.WriteHeader(404)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRun_Version(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"-version"}, &out, &errBuf); code != 0 {
		t.Fatalf("run(-version) exit = %d, want 0", code)
	}
	if !strings.Contains(out.String(), "modelprobe "+version) {
		t.Errorf("run(-version) stdout = %q, want it to contain version %q", out.String(), version)
	}
}

func TestRun_MissingRequiredArgs(t *testing.T) {
	// no base-url / api-key (and env unset) → usage error, exit 2
	t.Setenv("MODELPROBE_BASE_URL", "")
	t.Setenv("MODELPROBE_API_KEY", "")
	var out, errBuf bytes.Buffer
	if code := run(nil, &out, &errBuf); code != 2 {
		t.Fatalf("run(nil) exit = %d, want 2", code)
	}
	if !strings.Contains(errBuf.String(), "required") {
		t.Errorf("expected a 'required' usage error, got: %s", errBuf.String())
	}
}

func TestRun_BadFlag(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"-nope"}, &out, &errBuf); code != 2 {
		t.Errorf("run(unknown flag) exit = %d, want 2", code)
	}
}

func TestRun_AllUp(t *testing.T) {
	srv := fakeGateway(t)
	var out, errBuf bytes.Buffer
	code := run([]string{
		"-base-url", srv.URL, "-api-key", "sk-test",
		"-models", "good-a,good-b", "-interval", "1ms",
	}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("run(all up) exit = %d, want 0\nstderr: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "✅ all up") {
		t.Errorf("expected all-up output, got: %s", out.String())
	}
}

func TestRun_FailureExitsNonZero(t *testing.T) {
	srv := fakeGateway(t)
	var out, errBuf bytes.Buffer
	code := run([]string{
		"-base-url", srv.URL, "-api-key", "sk-test",
		"-models", "good-a,down-x", "-interval", "1ms",
	}, &out, &errBuf)
	if code != 1 {
		t.Fatalf("run(one down) exit = %d, want 1\nstdout: %s", code, out.String())
	}
	if !strings.Contains(out.String(), "FAILED") {
		t.Errorf("expected FAILED in output, got: %s", out.String())
	}
}

func TestRun_QuietSuppressesOutputWhenAllUp(t *testing.T) {
	srv := fakeGateway(t)
	var out, errBuf bytes.Buffer
	code := run([]string{
		"-base-url", srv.URL, "-api-key", "sk-test",
		"-models", "good-a", "-interval", "1ms", "-quiet",
	}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	if out.String() != "" {
		t.Errorf("-quiet should print nothing when all up, got: %q", out.String())
	}
}

func TestRun_JSONOutput(t *testing.T) {
	srv := fakeGateway(t)
	var out, errBuf bytes.Buffer
	code := run([]string{
		"-base-url", srv.URL, "-api-key", "sk-test",
		"-models", "good-a", "-interval", "1ms", "-json",
	}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("-json output not valid JSON: %v\n%s", err, out.String())
	}
	if parsed["total"].(float64) != 1 {
		t.Errorf("json total = %v, want 1", parsed["total"])
	}
}

func TestRun_BaseURLAndKeyFromEnv(t *testing.T) {
	srv := fakeGateway(t)
	t.Setenv("MODELPROBE_BASE_URL", srv.URL)
	t.Setenv("MODELPROBE_API_KEY", "sk-env")
	var out, errBuf bytes.Buffer
	// no -base-url / -api-key flags: must fall back to env
	code := run([]string{"-models", "good-a", "-interval", "1ms"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("run(env-only) exit = %d, want 0\nstderr: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "✅ all up") {
		t.Errorf("expected all-up output, got: %s", out.String())
	}
}
