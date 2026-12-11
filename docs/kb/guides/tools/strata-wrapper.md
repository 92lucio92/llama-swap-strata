---
title: Fast Strata swapping with strata-wrapper
summary: strata-wrapper is used as a model's cmd so llama-swap frees the GPU of an always-on Strata server on unload instead of killing it, and the model loads lazily on the next request.
category: guides
tags: [strata-wrapper, strata, unload, vram, swap, tools]
config_keys: [models.*.cmd, models.*.proxy, models.*.checkEndpoint, models.*.ttl, models.*.unloadTimeout]
updated: 2026-12-11
---

# Fast Strata swapping with strata-wrapper

The Strata server stays always on; `strata-wrapper` is the model's `cmd`. On
SIGTERM (llama-swap's unload) it asks Strata to `POST /unload?wait=...`, which
waits for any running request to finish and then frees the GPU, and exits only
once the model is unloaded. Strata loads the model lazily on the first chat
request, so the next swap-in does not restart the server. Build it from the
repository root:

```bash
go build -o strata-wrapper ./cmd/strata-wrapper
```

## Config

```yaml
models:
  "qwen4-35b-a3b-gsq-rco-q2_k_xl":
    cmd: /app/strata-wrapper -url http://strata:8080
    proxy: http://strata:8080
    checkEndpoint: /health
    unloadTimeout: 360
    ttl: 1800
```

`unloadTimeout` (360) must exceed `-unload-wait` (default 300): llama-swap
SIGKILLs the `cmd` after `unloadTimeout`, and the wrapper needs room to finish
its unload call. No `cmdStop` is needed; the wrapper handles SIGTERM itself.

## Flags

| flag | default | meaning |
| --- | --- | --- |
| `-url` | required | base URL of the Strata server |
| `-preload` | `false` | `POST /load` at startup instead of lazy load |
| `-load-timeout` | `600s` | give up waiting for the load (exit 1) |
| `-health-interval` | `5s` | how often to `GET /health` |
| `-health-timeout` | `10s` | abandon a single `GET /health` after this long; counts as a failure |
| `-health-fails` | `3` | exit after this many consecutive failures |
| `-unload-wait` | `300s` | seconds passed to `POST /unload?wait=` |

Detection time for a dead server is `-health-fails` × `-health-interval` (plus
up to one `-health-timeout`). `-health-timeout` must be larger than the worst
`/health` latency under load — Strata can answer slowly during a long prefill,
so measure the worst latency live and keep the timeout above it; a slow-but-
successful answer within the timeout is not a failure.

## What goes wrong

- **The model is SIGKILLed with the model still loaded.** `unloadTimeout` was
  shorter than `-unload-wait`. Raise `unloadTimeout` (or lower `-unload-wait`).
- **`STRATA ENGINE STUCK: GPU memory may not be released`.** Strata answered
  503; the wrapper keeps retrying every 5 s. Check Strata's own logs; the GPU
  may need a manual reset.
- **The wrapper exits with code 1 shortly after start.** `/health` failed
  `-health-fails` times in a row, i.e. the Strata server is not running
  (llama-swap then treats the backend as gone). Start the server or fix `-url`.
- **Swap-in times out on a preloaded model.** With `-preload`, the wrapper
  blocks until the load finishes; raise `-load-timeout` and
  `healthCheckTimeout` for slow first loads.
- **Healthy servers exit with code 1 during prefill.** `/health` answered
  slower than `-health-timeout` (e.g. during a long prefill) and counted as a
  failure. Raise `-health-timeout` above the worst measured `/health` latency.
- **SIGTERM during `-preload` is safe.** Signals are registered before the
  load starts, so stopping mid-load cancels it and still unloads the model
  (exit 0).