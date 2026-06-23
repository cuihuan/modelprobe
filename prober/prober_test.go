package prober

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// fakeGateway is a minimal OpenAI-compatible stub:
//   - /v1/models lists ids
//   - /v1/chat/completions: 200 for healthy ids, 500 for "down-*", 400 "not a chat model" for "resp-*"
//   - /v1/responses: 200 for "resp-*"
func fakeGateway() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{
				{"id": "good-a"}, {"id": "good-b"}, {"id": "down-x"}, {"id": "resp-pro"},
			}})
		case "/v1/chat/completions":
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch {
			case body.Model == "down-x":
				w.WriteHeader(500)
				_, _ = w.Write([]byte(`{"error":"upstream exploded"}`))
			case len(body.Model) >= 5 && body.Model[:5] == "resp-":
				w.WriteHeader(400)
				_, _ = w.Write([]byte(`{"error":"This is not a chat model and thus not supported in the v1/chat/completions endpoint"}`))
			default:
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"pong"}}]}`))
			}
		case "/v1/responses":
			_, _ = w.Write([]byte(`{"output":[{"content":[{"text":"pong"}]}]}`))
		default:
			w.WriteHeader(404)
		}
	}))
}

// TestProbe_Discovery_Statuses_FallbackOrdering verifies the core contract: discover models,
// 2xx=pass, 5xx=fail, unsupported-chat falls back to /v1/responses, failures sort first.
func TestProbe_Discovery_Statuses_FallbackOrdering(t *testing.T) {
	srv := fakeGateway()
	defer srv.Close()

	res, err := Probe(context.Background(), Config{
		BaseURL: srv.URL, APIKey: "sk-test",
		Interval: time.Millisecond, // don't slow the test
	})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if len(res) != 4 {
		t.Fatalf("want 4 discovered models, got %d: %+v", len(res), res)
	}
	// failures first
	if res[0].Model != "down-x" || res[0].OK {
		t.Errorf("down-x should be first and failed, got %+v", res[0])
	}
	byModel := map[string]Result{}
	for _, r := range res {
		byModel[r.Model] = r
	}
	if !byModel["good-a"].OK || byModel["good-a"].Via != "" {
		t.Errorf("good-a should pass via chat, got %+v", byModel["good-a"])
	}
	if !byModel["resp-pro"].OK || byModel["resp-pro"].Via != "responses" {
		t.Errorf("resp-pro should pass via responses fallback, got %+v", byModel["resp-pro"])
	}
	if byModel["down-x"].StatusCode != 500 {
		t.Errorf("down-x status = %d, want 500", byModel["down-x"].StatusCode)
	}
}

// TestProbe_SkipModel verifies the live-traffic hook: skipped models are reported healthy
// without making a call (cost saving).
func TestProbe_SkipModel(t *testing.T) {
	var called bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		_, _ = w.Write([]byte(`{"choices":[{}]}`))
	}))
	defer srv.Close()

	res, err := Probe(context.Background(), Config{
		BaseURL: srv.URL, APIKey: "k", Models: []string{"warm-model"}, Interval: time.Millisecond,
		SkipModel: func(m string) (bool, string) { return true, "live traffic healthy (last 1h)" },
	})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if called {
		t.Error("SkipModel=true must NOT make a network call (defeats the cost saving)")
	}
	if len(res) != 1 || !res[0].OK || !res[0].Skipped || res[0].Reason == "" {
		t.Errorf("skipped result wrong: %+v", res)
	}
}

// TestProbe_ContentAndMaxTokensFlowThrough verifies the request carries the configured short
// content + token cap (so the cost-control knobs actually take effect).
func TestProbe_ContentAndMaxTokensFlowThrough(t *testing.T) {
	var gotContent string
	var gotMax float64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if msgs, ok := body["messages"].([]any); ok && len(msgs) > 0 {
			gotContent, _ = msgs[0].(map[string]any)["content"].(string)
		}
		gotMax, _ = body["max_tokens"].(float64)
		_, _ = w.Write([]byte(`{"choices":[{}]}`))
	}))
	defer srv.Close()

	_, err := Probe(context.Background(), Config{
		BaseURL: srv.URL, APIKey: "k", Models: []string{"m"}, Interval: time.Millisecond,
		Content: "ping?", MaxTokens: 8,
	})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if gotContent != "ping?" || gotMax != 8 {
		t.Errorf("content/max_tokens not honored: content=%q max=%v", gotContent, gotMax)
	}
}
