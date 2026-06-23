// Command modelprobe dial-tests every model on an OpenAI-compatible gateway and reports
// which are up. One tiny real call per model (short prompt, capped tokens). 2xx = pass.
//
// Usage:
//
//	modelprobe -base-url https://api.example.com -api-key sk-xxx                 # discover + probe all
//	modelprobe -base-url ... -api-key ... -models gpt-4o,claude-3-5-sonnet       # probe a subset
//	modelprobe -base-url ... -api-key ... -json                                  # machine-readable
//	modelprobe -base-url ... -api-key ... -webhook https://open.feishu.cn/...    # push a Feishu card
//
// API key may also be passed via MODELPROBE_API_KEY. Exit code is non-zero if any model
// fails (CI-friendly: run it post-deploy and let the pipeline go red on an outage).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/cuihuan/modelprobe/prober"
)

func main() {
	var (
		baseURL = flag.String("base-url", "", "gateway base URL, e.g. https://api.example.com (required)")
		apiKey  = flag.String("api-key", os.Getenv("MODELPROBE_API_KEY"), "bearer key (or env MODELPROBE_API_KEY)")
		models  = flag.String("models", "", "comma-separated model ids; empty = discover via GET /v1/models")
		content = flag.String("content", prober.DefaultContent, "probe prompt; keep it short unless deliberately testing long context")
		maxTok  = flag.Int("max-tokens", prober.DefaultMaxTokens, "output token cap (cost control)")
		conc    = flag.Int("concurrency", 4, "in-flight probes")
		every   = flag.Duration("interval", 1600*time.Millisecond, "min gap between launches (rate-limit safety)")
		timeout = flag.Duration("timeout", 45*time.Second, "per-model timeout")
		noResp  = flag.Bool("no-responses-fallback", false, "disable /v1/responses fallback for chat-only gateways")
		asJSON  = flag.Bool("json", false, "emit JSON instead of a text table")
		webhook = flag.String("webhook", "", "optional Feishu/Lark webhook to push a result card")
		quiet   = flag.Bool("quiet", false, "only print on failure")
	)
	flag.Parse()

	if *baseURL == "" || *apiKey == "" {
		fmt.Fprintln(os.Stderr, "error: -base-url and -api-key (or MODELPROBE_API_KEY) are required")
		flag.Usage()
		os.Exit(2)
	}

	cfg := prober.Config{
		BaseURL:                  *baseURL,
		APIKey:                   *apiKey,
		Models:                   splitCSV(*models),
		Content:                  *content,
		MaxTokens:                *maxTok,
		Concurrency:              *conc,
		Interval:                 *every,
		Timeout:                  *timeout,
		DisableResponsesFallback: *noResp,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	started := time.Now()
	results, err := prober.Probe(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "probe failed: %v\n", err)
		os.Exit(2)
	}
	elapsed := time.Since(started)

	failed := countFailed(results)
	if *asJSON {
		emitJSON(results, *baseURL, failed, elapsed)
	} else if !*quiet || failed > 0 {
		emitText(results, *baseURL, failed, elapsed)
	}

	if *webhook != "" {
		if err := pushFeishu(ctx, *webhook, *baseURL, results, failed); err != nil {
			fmt.Fprintf(os.Stderr, "webhook push failed: %v\n", err)
		}
	}

	if failed > 0 {
		os.Exit(1) // CI-friendly: non-zero on any outage
	}
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func countFailed(rs []prober.Result) int {
	n := 0
	for _, r := range rs {
		if !r.OK {
			n++
		}
	}
	return n
}

func emitJSON(rs []prober.Result, base string, failed int, elapsed time.Duration) {
	out := map[string]any{
		"base_url":     base,
		"total":        len(rs),
		"failed":       failed,
		"elapsed_ms":   elapsed.Milliseconds(),
		"results":      rs,
		"generated_at": time.Now().UTC().Format(time.RFC3339),
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}

func emitText(rs []prober.Result, base string, failed int, elapsed time.Duration) {
	status := "✅ all up"
	if failed > 0 {
		status = fmt.Sprintf("🚨 %d/%d FAILED", failed, len(rs))
	}
	fmt.Printf("modelprobe %s — %s (%d models, %s)\n", base, status, len(rs), elapsed.Round(time.Millisecond))
	for _, r := range rs {
		switch {
		case r.Skipped:
			fmt.Printf("  ⏭  %-36s skipped (%s)\n", r.Model, r.Reason)
		case r.OK:
			fmt.Printf("  ✅ %-36s %5dms%s\n", r.Model, r.LatencyMs, viaTag(r.Via))
		default:
			fmt.Printf("  ❌ %-36s %s\n", r.Model, r.Err)
		}
	}
}

func viaTag(via string) string {
	if via == "" {
		return ""
	}
	return " (via " + via + ")"
}
