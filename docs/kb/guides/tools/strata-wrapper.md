---
title: Fast Strata swapping with strata-wrapper
summary: Use strata-wrapper to release GPU memory on swap-out while Strata keeps running and loads the model on the next request.
category: guides
tags: [strata-wrapper, strata, unload, vram, swap, tools]
config_keys: [models.*.cmd, models.*.proxy, models.*.checkEndpoint, models.*.ttl, models.*.unloadTimeout]
updated: 2026-12-21
---

# Fast Strata swapping with strata-wrapper

Use `strata-wrapper` as the model's `cmd` for an always-on Strata server.
Strata loads the model lazily on the first chat request. Run Strata without
an API key and restrict access to loopback or a private container network.

Build from the repository root.

```bash
go build -o strata-wrapper ./cmd/strata-wrapper
```

```yaml
models:
  "qwen4-35b-a3b-gsq-rco-q2_k_xl":
    cmd: /app/strata-wrapper -url http://strata:8080
    proxy: http://strata:8080
    checkEndpoint: /health
    unloadTimeout: 360
    ttl: 1800
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `-url` | required | Base URL with an `http` or `https` scheme and host, without credentials, a query, or a fragment |
| `-health-interval` | `5s` | Positive delay after each health probe |
| `-health-timeout` | `10s` | Positive time limit to read the full health response |
| `-health-fails` | `3` | Consecutive failures before exit, at least 1 |
| `-unload-wait` | `300s` | Server-side wait, either `0s` or a whole number of seconds of at least `2s` |

A healthy probe needs HTTP 200 and a complete, valid JSON body within the
health timeout. A valid response with `"loaded": false` is healthy. Both
control endpoints reject redirects. With defaults, three consecutive failing
probes take up to 40 seconds from the first failed probe's start or up to
45 seconds from the last successful probe's completion. If healthy servers
exit during prefill, raise `-health-timeout` above the worst measured
`/health` latency.

On SIGTERM or SIGINT, the wrapper sends `POST /unload?wait=N`, with `N` in
integer seconds. Strata treats `wait=1` as a 300-second wait. The HTTP
timeout for unload is `-unload-wait + 30s`. Set `unloadTimeout` above that
timeout to give the request time to finish.

- **Exit 0.** Strata confirms release with HTTP 200 and JSON status
  `unloaded` or `not loaded`, the server is unreachable during shutdown,
  or help was requested.
- **Exit 1.** The health failure threshold was reached or shutdown returned
  an error. Check Strata and `-url` if this happens at startup.
- **Exit 2.** A command-line argument is invalid.
- **Shutdown keeps retrying.** The wrapper retries busy statuses and most
  other errors every 2 seconds. HTTP 503 logs an engine-stuck error and
  retries every 5 seconds. An unsupported, unknown, or invalid HTTP 200
  response logs that release could not be confirmed. Control response bodies are
  limited to 64 KiB. If confirmation never arrives, llama-swap sends SIGKILL
  at `unloadTimeout` and GPU memory may still be in use.
