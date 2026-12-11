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
    starting). Connection errors → retry every 2 s. Gives up after
    `-load-timeout` with exit code 1.
  - Any other status → exit 1, logging the status and body.
- Without `-preload`: nothing happens; Strata loads the model lazily on the
  first chat request.

### While running

`GET /health` every `-health-interval`. After `-health-fails` consecutive
failures (connection error or non-200) the wrapper exits with code 1: llama-swap
then sees the backend is gone. A health response reporting `"loaded": false` is
normal (lazy load, or the model was unloaded by Strata's own idle timer) and the
wrapper keeps running.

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
in the "not reachable" case. The HTTP client timeout for the unload call is
`-unload-wait + 30s`, so it always outlasts the server-side wait.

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