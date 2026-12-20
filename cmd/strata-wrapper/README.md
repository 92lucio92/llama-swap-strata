# strata-wrapper

Use `strata-wrapper` as a llama-swap model's `cmd` when Strata runs as a
persistent server. Strata loads its model lazily on the first chat request.
On swap-out, the wrapper asks Strata to release GPU memory while the server
keeps running.

Run Strata without an API key and restrict access to loopback or a private
container network. The wrapper sends no authentication credentials.

## Usage

Build from the repository root.

```bash
go build -o strata-wrapper ./cmd/strata-wrapper
```

```
strata-wrapper -url http://strata:8080 [flags]
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `-url` | required | Base URL of Strata, including an `http` or `https` scheme and host, without credentials, a query, or a fragment |
| `-health-interval` | `5s` | Positive delay between the end of one health probe and the next |
| `-health-timeout` | `10s` | Positive time limit for the full health response |
| `-health-fails` | `3` | Consecutive health failures before exit, at least 1 |
| `-unload-wait` | `300s` | Strata's server-side wait for unload, in whole seconds |

Use `0s` or a whole number of seconds of at least `2s` for `-unload-wait`.
Strata interprets the query parameter `wait=1` as its default 300-second
wait. The wrapper sends the duration as integer seconds. Each unload
request has its own HTTP timeout of `-unload-wait + 30s`. The duration
must fit within that timeout’s representable range.

Logs go to stderr with the prefix `strata-wrapper: `.

## Health monitoring

The wrapper probes `GET /health` immediately, then waits
`-health-interval` after each completed probe. A successful response is
HTTP 200 with a complete, valid JSON body received within `-health-timeout`.
A valid response containing `"loaded": false` counts as healthy. The
wrapper rejects redirects for both control endpoints.

With the defaults, detecting three consecutive failures takes up to
40 seconds from the start of the first failed probe (three 10-second
timeouts and two 5-second intervals), or 45 seconds from the last successful
probe's completion when every subsequent probe fails. Set the health timeout
above the worst measured `/health` latency under load, including during
prefill.

## Shutdown

On SIGTERM or SIGINT the wrapper stops probing and sends
`POST /unload?wait=N`. A stop signal already pending when the health failure
threshold is reached takes precedence.

- HTTP 200 with JSON status `unloaded` or `not loaded` confirms release.
- HTTP 200 with status `busy` and HTTP 409 retry every 2 seconds.
- HTTP 503 logs `STRATA ENGINE STUCK: GPU memory may not be released` and
  retries every 5 seconds.
- HTTP 200 with status `unsupported`, any other status value, or an invalid
  body logs that release could not be confirmed and retries every 2 seconds.
  This keeps the wrapper running until it receives confirmation or llama-swap
  sends SIGKILL at `unloadTimeout`.
- Connection refused or an unreachable network or host ends shutdown
  successfully. Other errors and HTTP statuses are logged and retried every
  2 seconds.

Control response bodies are limited to 64 KiB.

| Exit code | Meaning |
| --- | --- |
| 0 | Strata confirmed release, the server was unreachable during shutdown, or help was requested |
| 1 | The health failure threshold was reached or shutdown returned an error |
| 2 | Invalid command-line arguments |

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

Set `unloadTimeout` above the wrapper's per-request HTTP timeout to leave
room for the unload response. The example allows 360 seconds for a request
that can take up to 330 seconds. llama-swap forwards inference traffic
directly to `proxy` and stops the wrapper with SIGTERM.

## Tests

```bash
go test ./cmd/strata-wrapper/
```

See also the knowledge base article `docs/kb/guides/tools/strata-wrapper.md`.
