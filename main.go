// Command modelprobe dial-tests every model on an OpenAI-compatible gateway and reports
// which are up. One tiny real call per model (short prompt, capped tokens). 2xx = pass.
//
// Usage:
//
//	modelprobe -base-url https://api.example.com -api-key sk-xxx                 # discover + probe all
//	modelprobe -base-url ... -api-key ... -models gpt-4o,claude-3-5-sonnet       # probe a subset
//	modelprobe -base-url ... -api-key ... -json                                  # machine-readable
//	modelprobe -base-url ... -api-key ... -webhook https://open.feishu.cn/...    # push a Feishu card
//	modelprobe -version                                                          # print build version
//
// Base URL and key may also come from MODELPROBE_BASE_URL / MODELPROBE_API_KEY.
// Exit codes: 0 = all up · 1 = one or more models down · 2 = usage/config or probe error
// (CI-friendly: run it post-deploy and let the pipeline go red on an outage).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/cuihuan/modelprobe/prober"
)

// version is the build version, overridden at release time via
//
//	go build -ldflags "-X main.version=v1.2.3"
//
// (see .goreleaser / Dockerfile). It feeds both -version and the User-Agent so a
// gateway operator can tell which build is probing them.
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run is the testable entry point: it parses args, runs the probe, writes output to
// the given writers, and returns the process exit code instead of calling os.Exit.
// Exit codes: 0 = all models up · 1 = one or more models down · 2 = usage/config or
// probe-run error.
func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("modelprobe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		baseURL     = fs.String("base-url", os.Getenv("MODELPROBE_BASE_URL"), "gateway base URL, e.g. https://api.example.com (or env MODELPROBE_BASE_URL)")
		apiKey      = fs.String("api-key", os.Getenv("MODELPROBE_API_KEY"), "bearer key (or env MODELPROBE_API_KEY)")
		models      = fs.String("models", "", "comma-separated model ids; empty = discover via GET /v1/models")
		content     = fs.String("content", prober.DefaultContent, "probe prompt; keep it short unless deliberately testing long context")
		maxTok      = fs.Int("max-tokens", prober.DefaultMaxTokens, "output token cap (cost control)")
		conc        = fs.Int("concurrency", 4, "in-flight probes")
		every       = fs.Duration("interval", 1600*time.Millisecond, "min gap between launches (rate-limit safety)")
		timeout     = fs.Duration("timeout", 45*time.Second, "per-model timeout")
		noResp      = fs.Bool("no-responses-fallback", false, "disable /v1/responses fallback for chat-only gateways")
		asJSON      = fs.Bool("json", false, "emit JSON instead of a text table")
		webhook     = fs.String("webhook", "", "optional Feishu/Lark webhook to push a result card")
		quiet       = fs.Bool("quiet", false, "only print on failure")
		showVersion = fs.Bool("version", false, "print version and exit")
	)
	if err := fs.Parse(args); err != nil {
		return 2
	}

	if *showVersion {
		fmt.Fprintln(stdout, "modelprobe "+version)
		return 0
	}

	if *baseURL == "" || *apiKey == "" {
		fmt.Fprintln(stderr, "error: -base-url (or MODELPROBE_BASE_URL) and -api-key (or MODELPROBE_API_KEY) are required")
		fs.Usage()
		return 2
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
		UserAgent:                "modelprobe/" + version,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	started := time.Now()
	results, err := prober.Probe(ctx, cfg)
	if err != nil {
		fmt.Fprintf(stderr, "probe failed: %v\n", err)
		return 2
	}
	elapsed := time.Since(started)

	failed := countFailed(results)
	if *asJSON {
		emitJSON(stdout, results, *baseURL, failed, elapsed)
	} else if !*quiet || failed > 0 {
		emitText(stdout, results, *baseURL, failed, elapsed)
	}

	if *webhook != "" {
		if err := pushFeishu(ctx, *webhook, *baseURL, results, failed); err != nil {
			fmt.Fprintf(stderr, "webhook push failed: %v\n", err)
		}
	}

	if failed > 0 {
		return 1 // CI-friendly: non-zero on any outage
	}
	return 0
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

func emitJSON(w io.Writer, rs []prober.Result, base string, failed int, elapsed time.Duration) {
	out := map[string]any{
		"base_url":     base,
		"total":        len(rs),
		"failed":       failed,
		"elapsed_ms":   elapsed.Milliseconds(),
		"results":      rs,
		"generated_at": time.Now().UTC().Format(time.RFC3339),
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}

func emitText(w io.Writer, rs []prober.Result, base string, failed int, elapsed time.Duration) {
	status := "✅ all up"
	if failed > 0 {
		status = fmt.Sprintf("🚨 %d/%d FAILED", failed, len(rs))
	}
	fmt.Fprintf(w, "modelprobe %s — %s (%d models, %s)\n", base, status, len(rs), elapsed.Round(time.Millisecond))
	for _, r := range rs {
		switch {
		case r.Skipped:
			fmt.Fprintf(w, "  ⏭  %-36s skipped (%s)\n", r.Model, r.Reason)
		case r.OK:
			fmt.Fprintf(w, "  ✅ %-36s %5dms%s\n", r.Model, r.LatencyMs, viaTag(r.Via))
		default:
			fmt.Fprintf(w, "  ❌ %-36s %s\n", r.Model, r.Err)
		}
	}
}

func viaTag(via string) string {
	if via == "" {
		return ""
	}
	return " (via " + via + ")"
}
