package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cuihuan/modelprobe/prober"
)

// captureWebhook spins up a stub Feishu/Lark endpoint that records the posted card.
// status is the HTTP status it replies with (200 unless testing the error path).
func captureWebhook(t *testing.T, status int) (url string, got *map[string]any) {
	t.Helper()
	var card map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &card)
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &card
}

// header pulls {template, title} out of the captured interactive card.
func header(t *testing.T, card map[string]any) (template, title string) {
	t.Helper()
	c, ok := card["card"].(map[string]any)
	if !ok {
		t.Fatalf("card.card missing: %+v", card)
	}
	h, ok := c["header"].(map[string]any)
	if !ok {
		t.Fatalf("card.header missing: %+v", c)
	}
	template, _ = h["template"].(string)
	if titleObj, ok := h["title"].(map[string]any); ok {
		title, _ = titleObj["content"].(string)
	}
	return template, title
}

// bodyText pulls the markdown div content out of the card elements.
func bodyText(t *testing.T, card map[string]any) string {
	t.Helper()
	c := card["card"].(map[string]any)
	els, ok := c["elements"].([]any)
	if !ok || len(els) == 0 {
		t.Fatalf("card.elements missing: %+v", c)
	}
	div := els[0].(map[string]any)
	text := div["text"].(map[string]any)
	s, _ := text["content"].(string)
	return s
}

func TestPushFeishu_GreenWhenAllUp(t *testing.T) {
	url, card := captureWebhook(t, 200)
	results := []prober.Result{
		{Model: "gpt-4o", OK: true, LatencyMs: 412},
		{Model: "o3-pro", OK: true, LatencyMs: 1240, Via: "responses"},
	}
	if err := pushFeishu(context.Background(), url, "https://api.example.com", results, 0); err != nil {
		t.Fatalf("pushFeishu: %v", err)
	}
	tmpl, title := header(t, *card)
	if tmpl != "green" {
		t.Errorf("template = %q, want green", tmpl)
	}
	if !strings.Contains(title, "all 2 models up") {
		t.Errorf("title = %q", title)
	}
	body := bodyText(t, *card)
	for _, want := range []string{"https://api.example.com", "gpt-4o", "o3-pro", "(via responses)"} {
		if !strings.Contains(body, want) {
			t.Errorf("card body missing %q\n%s", want, body)
		}
	}
}

func TestPushFeishu_RedOnFailure(t *testing.T) {
	url, card := captureWebhook(t, 200)
	results := []prober.Result{
		{Model: "down-x", OK: false, Err: "HTTP 503: upstream unavailable"},
		{Model: "warm", OK: true, Skipped: true, Reason: "live traffic OK"},
	}
	if err := pushFeishu(context.Background(), url, "gw", results, 1); err != nil {
		t.Fatalf("pushFeishu: %v", err)
	}
	tmpl, title := header(t, *card)
	if tmpl != "red" {
		t.Errorf("template = %q, want red", tmpl)
	}
	if !strings.Contains(title, "1/2 models DOWN") {
		t.Errorf("title = %q", title)
	}
	body := bodyText(t, *card)
	if !strings.Contains(body, "down-x") || !strings.Contains(body, "HTTP 503") {
		t.Errorf("failure row missing from body: %s", body)
	}
	if !strings.Contains(body, "skipped (live traffic OK)") {
		t.Errorf("skipped row missing from body: %s", body)
	}
}

func TestPushFeishu_ReturnsErrorOnHTTPFailure(t *testing.T) {
	url, _ := captureWebhook(t, 500)
	err := pushFeishu(context.Background(), url, "gw", []prober.Result{{Model: "a", OK: true}}, 0)
	if err == nil {
		t.Fatal("expected an error when the webhook returns HTTP 500")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("error = %v, want it to mention 500", err)
	}
}
