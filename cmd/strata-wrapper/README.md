# strata-wrapper

`strata-wrapper` is a standalone helper program designed to be used as a model's
`cmd` in llama-swap configurations for **Strata** servers. The Strata server
stays always on; the wrapper wakes it / puts it to sleep over its HTTP control
API, so llama-swap's swap-out frees the GPU without killing the server, and the
next swap-in is fast.

## Why use this?

Strata loads models lazily on the first chat request and can free the GPU again
via `POST /unload`. When llama-swap stops a model it sends SIGTERM to the
model's `cmd`; `strata-wrapper` catches that signal, asks Strata to unload the
model (waiting for any in-flight request to finish), and exits only once the
GPU is actually free. The server process itself keeps running.

## Usage

```
strata-wrapper -url http://strata:8080 [flags]
```

| flag | default | meaning |
| --- | --- | --- |
| `-url` | required | base URL of the Strata server |
| `-preload` | `false` | `POST /load` at startup instead of relying on Strata's lazy load |
| `-load-timeout` | `600s` | give up waiting for the model to load after this long (exit 1) |
| `-health-interval` | `5s` | how often to `GET /health` |
| `-health-timeout` | `10s` | give up on a single `GET /health` after this long; it counts as a failure |
| `-health-fails` | `3` | exit (code 1) after this many consecutive health check failures |
| `-unload-wait` | `300s` | seconds passed to `POST /unload?wait=` |

All logging goes to stderr, every line prefixed `strata-wrapper: `.
Standard library only; build it from the repository root:

```bash
go build -o strata-wrapper ./cmd/strata-wrapper
```

## Behaviour

### On start

- With `-preload`: `POST /load`.
  - 200 → continue.
  - 503 with `Retry-After` → sleep that long and retry (Strata is busy or
    starting). Connection errors → retry every 2 s. Every retry pauses at
    least 500 ms, even when `Retry-After: 0` says otherwise, so a fast-failing
    server cannot spin the loop. Gives up after `-load-timeout` with exit
    code 1. Each individual attempt is capped at 60 s.
  - Any other status → exit 1, logging the status and body.
- Without `-preload`: nothing happens; Strata loads the model lazily on the
  first chat request.

Signals (`SIGTERM`/`SIGINT`) are caught before the load starts: a signal
arriving while `-preload` is still retrying cancels the load and then unloads
the model like a normal stop (exit 0), never leaving the process dead with the
model still loaded.

### While running

`GET /health` every `-health-interval`; each request is abandoned after
`-health-timeout` and counts as a failure. After `-health-fails` consecutive
failures (timeout, connection error or non-200) the wrapper exits with code 1:
llama-swap then sees the backend is gone. Detection time is
`-health-fails` × `-health-interval` (plus up to one `-health-timeout`).

A health response reporting `"loaded": false` is normal (lazy load, or the
model was unloaded by Strata's own idle timer) and the wrapper keeps running.
A slow-but-successful response — e.g. while Strata is in a long prefill — is
also not a failure, as long as it answers within `-health-timeout`.

**Set `-health-timeout` larger than the worst `/health` latency under load.**
Strata can answer `/health` slowly during a long prefill; measure the worst
latency live on your workload and pick `-health-timeout` above it, or healthy
servers will be declared gone.

### On SIGTERM / SIGINT

`POST /unload?wait=<-unload-wait>`:

- 200 → log `unloaded`, exit 0.
- 409 → still busy: retry every 2 s (each retry logged).
- 503 → log loudly `STRATA ENGINE STUCK: GPU memory may not be released` with
  the body, retry every 5 s.
- Connection refused / host unreachable → log "not reachable, nothing to
  unload", exit 0.
- Any other error or status → log and retry every 2 s.

The wrapper never exits 0 while Strata still reports the model loaded, except
in the "not reachable" case. Only the unload call uses the long HTTP client
timeout (`-unload-wait + 30s`), so it always outlasts the server-side wait;
`/load` and `/health` use their own short per-request timeouts (60 s and
`-health-timeout` respectively).

## llama-swap configuration

```yaml
models:
  "qwen4-35b-a3b-gsq-rco-q2_k_xl":
    cmd: /app/strata-wrapper -url http://strata:8080
    proxy: http://strata:8080
    checkEndpoint: /health
    unloadTimeout: 360
    ttl: 1800
```

Notes:

- **`unloadTimeout` must exceed `-unload-wait`** (here 360 > 300): llama-swap
  sends SIGTERM and, if the `cmd` has not exited after `unloadTimeout`, sends
  SIGKILL. The wrapper needs enough room to finish its `/unload?wait=300` call.
  Raise `-unload-wait` or `unloadTimeout` together if you change one.
- **No `cmdStop` is used.** The wrapper handles SIGTERM itself (llama-swap stops
  the model by signaling the `cmd`), so there is nothing extra for `cmdStop` to
  do.
- `proxy` points straight at the Strata server: the wrapper does not proxy;
  llama-swap forwards requests to the model's `proxy` URL while the `cmd` runs.
- `checkEndpoint: /health` lets llama-swap use the same liveness signal the
  wrapper watches.

## Tests

```bash
go test ./cmd/strata-wrapper/
```

See also the knowledge base article `docs/kb/guides/tools/strata-wrapper.md`.