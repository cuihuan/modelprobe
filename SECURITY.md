# Security Policy

## Reporting a vulnerability

Please report security issues **privately** via GitHub's
[private vulnerability reporting](https://github.com/cuihuan/modelprobe/security/advisories/new)
rather than opening a public issue.

## Key handling

modelprobe makes outbound HTTPS requests to a **user-supplied base URL** with a
**user-supplied bearer key** (from `-api-key` or the `MODELPROBE_API_KEY` env var).

- The key is sent only as an `Authorization: Bearer` header to the base URL you
  provide — nowhere else.
- The key is **never logged** and never written to JSON (`-json`) or webhook
  (`-webhook`) output.
- Prefer `MODELPROBE_API_KEY` (env) over `-api-key` so the key does not land in
  shell history or process listings.

If you find a path where the key is logged, echoed, or sent anywhere other than
the configured base URL, please report it privately.

## Scope

modelprobe is a single-binary CLI with no inbound network surface and (by design)
no third-party dependencies. It does not validate TLS-pinning or rotate keys —
treat the key as you would any production credential.
