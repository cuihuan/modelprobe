package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cuihuan/modelprobe/prober"
)

// pushFeishu posts a result card to a Feishu/Lark custom-bot webhook. Failures-first; red on
// any outage, green otherwise. Best-effort — a webhook hiccup never changes the exit code.
func pushFeishu(ctx context.Context, webhook, base string, results []prober.Result, failed int) error {
	title := fmt.Sprintf("✅ modelprobe — all %d models up", len(results))
	color := "green"
	if failed > 0 {
		title = fmt.Sprintf("🚨 modelprobe — %d/%d models DOWN", failed, len(results))
		color = "red"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "**Gateway**: %s\n", base)
	for _, r := range results {
		switch {
		case r.Skipped:
			fmt.Fprintf(&b, "⏭ %s — skipped (%s)\n", r.Model, r.Reason)
		case r.OK:
			fmt.Fprintf(&b, "✅ %s — %dms%s\n", r.Model, r.LatencyMs, viaTag(r.Via))
		default:
			fmt.Fprintf(&b, "❌ **%s** — %s\n", r.Model, r.Err)
		}
	}
	fmt.Fprintf(&b, "🕐 %s", time.Now().Format("2006-01-02 15:04:05 MST"))

	card := map[string]any{
		"msg_type": "interactive",
		"card": map[string]any{
			"header": map[string]any{
				"template": color,
				"title":    map[string]any{"tag": "plain_text", "content": title},
			},
			"elements": []any{
				map[string]any{"tag": "div", "text": map[string]any{"tag": "lark_md", "content": b.String()}},
			},
		},
	}
	body, _ := json.Marshal(card)
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, webhook, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("webhook HTTP %d", resp.StatusCode)
	}
	return nil
}
