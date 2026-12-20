package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestUnload_RequiresConfirmation(t *testing.T) {
	for name, body := range map[string]string{
		"busy":        `{"status":"busy"}`,
		"unsupported": `{"status":"unsupported"}`,
		"unknown":     `{"status":"loaded"}`,
		"malformed":   `{"status":"unloaded"`,
		"missing":     `{}`,
		"wrong case":  `{"Status":"unloaded"}`,
		"oversized":   `{"status":"unloaded"}` + strings.Repeat(" ", 64<<10),
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					io.WriteString(w, body)
					return
				}
				io.WriteString(w, `{"status":"not loaded"}`)
			}))
			defer ts.Close()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			var logs bytes.Buffer
			w := newTestWrapper(ts, &logs)
			start := time.Now()
			if err := w.unload(ctx); err != nil {
				t.Fatal(err)
			}
			if got := calls.Load(); got != 2 || time.Since(start) < w.retryInterval {
				t.Errorf("expected a paced retry, got %d calls in %s", got, time.Since(start))
			}
			if name != "busy" && !strings.Contains(logs.String(), "STRATA UNLOAD UNCONFIRMED") {
				t.Errorf("missing unconfirmed unload log: %s", &logs)
			}
		})
	}
}

func TestWrapper_IndependentTimeouts(t *testing.T) {
	for _, health := range []time.Duration{time.Millisecond, time.Minute} {
		w := newWrapper("http://localhost", time.Second, health, 3, 0, nil)
		if w.healthClient == w.unloadClient || w.healthClient.Timeout != health || w.unloadClient.Timeout != 30*time.Second {
			t.Fatalf("health timeout = %s, unload timeout = %s, requested health timeout = %s", w.healthClient.Timeout, w.unloadClient.Timeout, health)
		}
	}
	w := newWrapper("http://localhost", time.Second, time.Second, 3, 2*time.Second, nil)
	if w.unloadClient.Timeout != 32*time.Second {
		t.Fatalf("unload timeout = %s, want 32s", w.unloadClient.Timeout)
	}
}

func TestWatchHealth_RequiresCompleteJSON(t *testing.T) {
	for _, name := range []string{"malformed", "stalled"} {
		t.Run(name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if name == "malformed" {
					io.WriteString(w, `{"status":`)
					return
				}
				io.WriteString(w, `{"status":"ok","loaded":false}`)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer ts.Close()
			w := newTestWrapper(ts, &bytes.Buffer{})
			w.healthClient.Timeout = 100 * time.Millisecond
			w.healthFails = 1
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := w.watchHealth(ctx); err == nil {
				t.Fatal("incomplete or invalid health response passed")
			}
		})
	}
}

func TestControlEndpoints_RejectRedirects(t *testing.T) {
	var followed atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health", "/unload":
			http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
		default:
			followed.Add(1)
			io.WriteString(w, `{"status":"unloaded"}`)
		}
	}))
	defer ts.Close()

	w := newTestWrapper(ts, &bytes.Buffer{})
	if err := w.probeHealth(context.Background()); err == nil {
		t.Error("redirected health probe passed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := w.unload(ctx); err != context.DeadlineExceeded {
		t.Errorf("redirected unload returned %v, want deadline exceeded", err)
	}
	if got := followed.Load(); got != 0 {
		t.Errorf("followed %d redirects", got)
	}
}

type logHook func([]byte) (int, error)

func (f logHook) Write(p []byte) (int, error) { return f(p) }

func TestRun_PendingSignalWinsOverHealthFailure(t *testing.T) {
	var unloads atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/unload" {
			unloads.Add(1)
			io.WriteString(w, `{"status":"unloaded"}`)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()
	w := newTestWrapper(ts, &bytes.Buffer{})
	w.healthFails = 1
	sigs := make(chan os.Signal, 1)
	w.log.SetOutput(logHook(func(p []byte) (int, error) {
		if bytes.Contains(p, []byte("times in a row")) {
			sigs <- syscall.SIGTERM
		}
		return len(p), nil
	}))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if code := w.run(ctx, sigs); code != 0 || unloads.Load() != 1 {
		t.Fatalf("exit = %d, unloads = %d, want exit 0 and one unload", code, unloads.Load())
	}
}

func TestWrapper_Subprocess(t *testing.T) {
	if len(os.Args) >= 3 && os.Args[2] == "--" {
		os.Args = append(os.Args[:1], os.Args[3:]...)
		main()
	}
}

func wrapperCommand(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestWrapper_Subprocess$", "--"}, args...)...)
}

func TestFlags_RejectInvalidValues(t *testing.T) {
	for _, tc := range []struct{ flag, value string }{
		{"url", ""}, {"url", "http://"}, {"url", "ftp://localhost"}, {"url", "http://[bad"}, {"url", "http://user:pass@localhost"}, {"url", "http://localhost?x=y"}, {"url", "http://localhost#fragment"},
		{"health-interval", "0s"}, {"health-timeout", "-1s"}, {"health-fails", "0"},
		{"unload-wait", "1s"}, {"unload-wait", "1500ms"}, {"unload-wait", "2500ms"},
		{"unload-wait", "-2s"}, {"unload-wait", "9223372036s"},
	} {
		t.Run(tc.flag+"/"+tc.value, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			cmd := wrapperCommand(ctx, "-url=http://127.0.0.1:1", "-health-fails=1", "-"+tc.flag+"="+tc.value)
			out, err := cmd.CombinedOutput()
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 2 || !bytes.Contains(out, []byte("-"+tc.flag)) {
				t.Fatalf("wanted exit 2 with flag diagnostic, got %v: %s", err, out)
			}
		})
	}
}

func TestRun_RealSIGTERMDuringHealthAndUnload(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX signal delivery")
	}
	for _, wait := range []string{"0", "2s"} {
		t.Run(wait, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			health := make(chan struct{}, 1)
			unload := make(chan struct{}, 1)
			release := make(chan struct{})
			var unloads atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/health":
					health <- struct{}{}
					<-r.Context().Done()
				case "/unload":
					want := map[string]string{"0": "0", "2s": "2"}[wait]
					if got := r.URL.Query().Get("wait"); got != want {
						t.Errorf("wait = %q, want %q", got, want)
					}
					if unloads.Add(1) == 1 {
						unload <- struct{}{}
						select {
						case <-release:
						case <-r.Context().Done():
							return
						}
						w.WriteHeader(http.StatusConflict)
						io.WriteString(w, `{"status":"busy"}`)
						return
					}
					io.WriteString(w, `{"status":"unloaded"}`)
				default:
					t.Errorf("unexpected request %s", r.URL)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer ts.Close()

			cmd := wrapperCommand(ctx, "-url="+ts.URL, "-health-timeout=30s", "-unload-wait="+wait)
			var output bytes.Buffer
			cmd.Stderr = &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			var exitErr error
			go func() {
				exitErr = cmd.Wait()
				close(done)
			}()
			defer func() {
				cancel()
				<-done
			}()
			signalOnRequest := func(name string, request <-chan struct{}) {
				t.Helper()
				select {
				case <-request:
				case <-done:
					t.Fatalf("exited before %s: %v: %s", name, exitErr, &output)
				case <-ctx.Done():
					t.Fatalf("timed out waiting for %s", name)
				}
				if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(fmt.Errorf("SIGTERM during %s: %w", name, err))
				}
			}
			signalOnRequest("/health", health)
			signalOnRequest("/unload", unload)
			close(release)
			<-done
			if exitErr != nil || unloads.Load() != 2 {
				t.Errorf("exit = %v, unloads = %d, logs: %s", exitErr, unloads.Load(), &output)
			}
		})
	}
}
