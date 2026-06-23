# modelprobe

A tiny, dependency-free **availability prober for any OpenAI-compatible LLM gateway**.

Point it at a base URL + API key and it tells you, per model, **is it up and how fast** — by
making one *real* (but deliberately tiny) call per model. `2xx = up`. Run it after every deploy,
on a cron, or from a `$5` VM. Single static binary, stdlib only, no config files required.

```
$ modelprobe -base-url https://api.example.com -api-key sk-xxx
modelprobe https://api.example.com — 🚨 1/4 FAILED (4 models, 6.2s)
  ❌ claude-3-7-sonnet                    HTTP 503: upstream unavailable
  ✅ gpt-4o                               412ms
  ✅ gemini-2.5-pro                       880ms
  ✅ o3-pro                              1240ms (via responses)
$ echo $?
1   # non-zero on any outage → drop it in CI and the pipeline goes red
```

## Why it's built this way (the four principles)

1. **Reuse real traffic — the cheapest call is the one you don't make.** If you already *know*
   a model is healthy (it served real requests in the last hour), don't pay for a synthetic probe.
   Wire a `SkipModel` hook (library) and those models are reported healthy without a call:
   ```go
   prober.Config{ SkipModel: func(m string) (bool, string) {
       if liveTrafficHealthy(m) { return true, "live traffic OK (1h)" }
       return false, ""
   }}
   ```
2. **Keep probes short.** Default prompt is `"Reply with exactly: pong"` with `max_tokens=16` —
   cents per full run, not dollars. Only lengthen it (`-content`, `-max-tokens`) when you are
   *deliberately* testing long-context / long-storage behavior.
3. **Probe from the outside, like a real customer.** It talks to your **public** base URL with a
   normal bearer key over `/v1/chat/completions` — no internal IDs, no private bypass. What it
   sees is what your users see. For true generality it also works against OpenAI, OpenRouter,
   or any compatible endpoint.
4. **Standalone & shareable.** Zero third-party deps, one binary, ~250 lines of core. Fork it,
   deploy it to a Lambda/VM/CI, share it.

## Install / run

```bash
go install github.com/kaamel/modelprobe@latest      # or: go build -o modelprobe .
modelprobe -base-url https://api.example.com -api-key sk-xxx
```

API key can come from `MODELPROBE_API_KEY` instead of `-api-key`.

### Flags

| flag | default | meaning |
|---|---|---|
| `-base-url` | — | gateway base URL (required) |
| `-api-key` | `$MODELPROBE_API_KEY` | bearer token |
| `-models` | *(discover)* | comma-separated ids; empty → `GET /v1/models` |
| `-content` | `Reply with exactly: pong` | probe prompt (keep short) |
| `-max-tokens` | `16` | output cap (cost control) |
| `-concurrency` | `4` | in-flight probes |
| `-interval` | `1.6s` | min gap between launches (rate-limit safety) |
| `-timeout` | `45s` | per-model timeout |
| `-no-responses-fallback` | `false` | don't retry chat-only failures via `/v1/responses` |
| `-json` | `false` | machine-readable output |
| `-webhook` | — | push a Feishu/Lark result card |
| `-quiet` | `false` | print only on failure |

### Notes

- **Rate-limit safe by design.** A 1.6s launch interval keeps a 40-model run under a typical
  `60 req/min` per-key limit — a probe storm that 429s itself is worse than no probe at all.
- **`/v1/responses` fallback.** Models that only speak the Responses API (OpenAI `*-pro`/`codex`)
  are probed there automatically; harmless for gateways without that endpoint.

## Docker

```bash
docker build -t modelprobe tools/modelprobe
docker run --rm -e MODELPROBE_API_KEY=sk-xxx modelprobe -base-url https://api.example.com
```

## Library use

```go
import "github.com/kaamel/modelprobe/prober"

res, err := prober.Probe(ctx, prober.Config{BaseURL: "https://api.example.com", APIKey: key})
for _, r := range res { /* r.Model, r.OK, r.LatencyMs, r.Via, r.Err */ }
```

## License

MIT (or your project's license once extracted to its own repo).
