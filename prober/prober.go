// Package prober is a dependency-free availability prober for any OpenAI-compatible
// LLM gateway. For each model it makes one tiny real chat-completion call (short prompt,
// max_tokens capped) and reports per-model success / latency. 2xx = pass (content quality
// is not the prober's job — a working round-trip is).
//
// It is intentionally generic and stdlib-only so it can run anywhere (a $5 VM, a CI job,
// a Lambda) and be shared/forked: point it at a base URL + API key and it tells you which
// models are up. The same core powers Synthorai's internal dial-test, but this package has
// zero internal dependencies.
//
// Design choices carried over from production experience:
//   - Short content + max_tokens cap → cents-per-round, not dollars (keep probes cheap).
//   - Global launch throttle → never trip the gateway's own per-key rate limit (a probe
//     storm that 429s itself is worse than useless: it false-alarms AND costs retries).
//   - Optional /v1/responses fallback for models that only speak the Responses API
//     (OpenAI o*/gpt-*-pro/codex) — off unless enabled, so generic gateways aren't probed twice.
//   - Pluggable SkipModel hook → callers that already know a model is healthy from real
//     traffic can skip the synthetic (paid) probe entirely. Cheapest call is the one you don't make.
package prober

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Config drives one probe run. Zero values are filled by withDefaults.
type Config struct {
	BaseURL string // gateway base, e.g. https://api.example.com (probed path appended)
	APIKey  string // bearer token used as a real external client would

	// Models to probe. Empty → discovered from GET {BaseURL}/v1/models (see DiscoverModels).
	Models []string

	// Content is the user prompt. Keep it short — a probe proves the link is up, not quality.
	// Empty → DefaultContent. Override only for a deliberate long-context/long-storage probe.
	Content   string
	MaxTokens int // output cap; default DefaultMaxTokens (16) — one "pong" is plenty.

	Concurrency int           // in-flight probes; default 4.
	Timeout     time.Duration // per-model timeout; default 45s (allows upstream cold start).
	Interval    time.Duration // min gap between launches; default 1.6s (rate-limit safe).

	// DisableResponsesFallback turns OFF the /v1/responses retry that, by default, kicks in on a
	// "model doesn't support chat" 4xx. Default (false) keeps the fallback ON — harmless for
	// chat-only gateways since it only triggers on the specific unsupported-chat error. Set true
	// to never touch /v1/responses.
	DisableResponsesFallback bool

	// SkipModel, if set, is consulted before each probe. skip=true → the model is reported
	// as skipped (counted healthy, not called). This is how a caller reuses recent real
	// traffic to avoid paying for a synthetic probe (point: "use live traffic when you have it").
	SkipModel func(model string) (skip bool, reason string)

	HTTPClient *http.Client // injectable for tests; nil → default with Timeout.

	// UserAgent sent on every request. Empty → DefaultUserAgent. The CLI sets this to
	// "modelprobe/<version>" so a gateway operator can see which build is probing them.
	UserAgent string
}

// DefaultContent / DefaultMaxTokens keep probes cheap by default.
const (
	DefaultContent   = "Reply with exactly: pong"
	DefaultMaxTokens = 16
	// DefaultUserAgent is used when Config.UserAgent is empty (e.g. library callers
	// who don't set a version). The CLI overrides it with "modelprobe/<version>".
	DefaultUserAgent = "modelprobe"
	// responsesMinTokens: deep-reasoning models (gpt-*-pro) 502 at tiny output budgets on
	// /v1/responses; floor the responses path at 64. Negligible cost for the few models that use it.
	responsesMinTokens   = 64
	defaultConcurrency   = 4
	defaultTimeout       = 45 * time.Second
	defaultLaunchEvery   = 1600 * time.Millisecond
	errExcerptLen        = 200
	maxModelDiscoverBody = 1 << 20
)

func (c Config) withDefaults() Config {
	if c.Content == "" {
		c.Content = DefaultContent
	}
	if c.MaxTokens <= 0 {
		c.MaxTokens = DefaultMaxTokens
	}
	if c.Concurrency <= 0 {
		c.Concurrency = defaultConcurrency
	}
	if c.Timeout <= 0 {
		c.Timeout = defaultTimeout
	}
	if c.Interval <= 0 {
		c.Interval = defaultLaunchEvery
	}
	if c.HTTPClient == nil {
		c.HTTPClient = &http.Client{Timeout: c.Timeout}
	}
	if c.UserAgent == "" {
		c.UserAgent = DefaultUserAgent
	}
	return c
}

// Result is one model's probe outcome.
type Result struct {
	Model      string `json:"model"`
	OK         bool   `json:"ok"`
	Skipped    bool   `json:"skipped,omitempty"` // reused live traffic / SkipModel → not called
	Reason     string `json:"reason,omitempty"`  // why skipped
	StatusCode int    `json:"status_code,omitempty"`
	LatencyMs  int64  `json:"latency_ms,omitempty"`
	Via        string `json:"via,omitempty"` // "" = chat; "responses" = fell back to /v1/responses
	Err        string `json:"error,omitempty"`
}

// responsesFirstRe matches models that ONLY speak /v1/responses (OpenAI o*/gpt-*-pro/codex);
// probing them via chat is a guaranteed 4xx that can pollute shared-channel breakers.
var responsesFirstRe = regexp.MustCompile(`^(o[0-9]+(\.[0-9]+)?-pro|gpt-[0-9.]+(-pro|-codex)([.-].*)?)$`)

// Probe runs the full set: discovers models if none given, applies SkipModel, then probes the
// rest (concurrency-bounded + globally throttled). Results are sorted failures-first, then by name.
func Probe(ctx context.Context, cfg Config) ([]Result, error) {
	cfg = cfg.withDefaults()
	models := cfg.Models
	if len(models) == 0 {
		discovered, err := DiscoverModels(ctx, cfg)
		if err != nil {
			return nil, fmt.Errorf("no models given and discovery failed: %w", err)
		}
		models = discovered
	}
	results := make([]Result, len(models))

	throttle := time.NewTicker(cfg.Interval)
	defer throttle.Stop()
	sem := make(chan struct{}, cfg.Concurrency)
	var wg sync.WaitGroup
	for i, m := range models {
		if cfg.SkipModel != nil {
			if skip, reason := cfg.SkipModel(m); skip {
				results[i] = Result{Model: m, OK: true, Skipped: true, Reason: reason}
				continue
			}
		}
		select {
		case <-throttle.C:
		case <-ctx.Done():
		}
		wg.Add(1)
		go func(i int, model string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = probeOne(ctx, cfg, model)
		}(i, m)
	}
	wg.Wait()

	sort.SliceStable(results, func(i, j int) bool {
		if results[i].OK != results[j].OK {
			return !results[i].OK // failures first
		}
		return results[i].Model < results[j].Model
	})
	return results, nil
}

// probeOne: pro/codex → responses directly; else chat, falling back to responses on an
// unsupported-chat 4xx; one retry for transient blips (not on 429 — retrying a rate-limit
// only deepens the hole).
func probeOne(ctx context.Context, cfg Config, model string) Result {
	fallback := !cfg.DisableResponsesFallback
	attempt := func() Result {
		if fallback && responsesFirstRe.MatchString(model) {
			return probeResponses(ctx, cfg, model)
		}
		r := probeChat(ctx, cfg, model)
		if r.OK || !fallback || !isChatUnsupported(r) {
			return r
		}
		if rr := probeResponses(ctx, cfg, model); rr.OK {
			return rr
		}
		return r
	}
	r := attempt()
	if r.OK || ctx.Err() != nil || r.StatusCode == 429 {
		return r
	}
	time.Sleep(2 * time.Second)
	return attempt()
}

func isChatUnsupported(r Result) bool {
	if r.StatusCode < 400 || r.StatusCode >= 500 {
		return false
	}
	low := strings.ToLower(r.Err)
	return strings.Contains(low, "unsupported") ||
		strings.Contains(low, "not a chat model") ||
		strings.Contains(low, "not supported in the v1/chat")
}

func probeChat(ctx context.Context, cfg Config, model string) Result {
	body, _ := json.Marshal(map[string]any{
		"model":      model,
		"messages":   []map[string]string{{"role": "user", "content": cfg.Content}},
		"max_tokens": cfg.MaxTokens,
		"stream":     false,
	})
	return doProbe(ctx, cfg, model, "/v1/chat/completions", body, "")
}

func probeResponses(ctx context.Context, cfg Config, model string) Result {
	maxTokens := cfg.MaxTokens
	if maxTokens < responsesMinTokens {
		maxTokens = responsesMinTokens
	}
	body, _ := json.Marshal(map[string]any{
		"model":             model,
		"input":             cfg.Content,
		"max_output_tokens": maxTokens,
	})
	return doProbe(ctx, cfg, model, "/v1/responses", body, "responses")
}

func doProbe(ctx context.Context, cfg Config, model, path string, body []byte, via string) Result {
	url := strings.TrimRight(cfg.BaseURL, "/") + path
	cctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return Result{Model: model, Err: "build request: " + err.Error(), Via: via}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	req.Header.Set("User-Agent", cfg.UserAgent)

	start := time.Now()
	resp, err := cfg.HTTPClient.Do(req)
	lat := time.Since(start).Milliseconds()
	if err != nil {
		msg := err.Error()
		if cctx.Err() == context.DeadlineExceeded {
			msg = fmt.Sprintf("timeout after %s", cfg.Timeout)
		}
		return Result{Model: model, LatencyMs: lat, Err: excerpt(msg), Via: via}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Result{Model: model, StatusCode: resp.StatusCode, LatencyMs: lat,
			Err: excerpt(fmt.Sprintf("HTTP %d: %s", resp.StatusCode, string(raw))), Via: via}
	}
	return Result{Model: model, OK: true, StatusCode: resp.StatusCode, LatencyMs: lat, Via: via}
}

// DiscoverModels lists model ids from GET {BaseURL}/v1/models (OpenAI-compatible). Lets you
// point the tool at a gateway without hand-maintaining a model list.
func DiscoverModels(ctx context.Context, cfg Config) ([]string, error) {
	cfg = cfg.withDefaults()
	url := strings.TrimRight(cfg.BaseURL, "/") + "/v1/models"
	cctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	req.Header.Set("User-Agent", cfg.UserAgent)
	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("GET /v1/models: HTTP %d: %s", resp.StatusCode, excerpt(string(raw)))
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxModelDiscoverBody)).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode /v1/models: %w", err)
	}
	models := make([]string, 0, len(out.Data))
	for _, m := range out.Data {
		if m.ID != "" {
			models = append(models, m.ID)
		}
	}
	sort.Strings(models)
	return models, nil
}

func excerpt(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > errExcerptLen {
		s = s[:errExcerptLen] + "…"
	}
	return s
}
