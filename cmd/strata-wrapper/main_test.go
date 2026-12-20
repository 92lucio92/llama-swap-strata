package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newTestWrapper returns a wrapper with tiny intervals so tests never wait on
// real sleeps, logging into a buffer the test can inspect.
func newTestWrapper(ts *httptest.Server, buf *bytes.Buffer) *wrapper {
	return &wrapper{
		baseURL:            ts.URL,
		healthClient:       controlClient(time.Second),
		unloadClient:       controlClient(330 * time.Second),
		log:                log.New(buf, "strata-wrapper: ", 0),
		healthInterval:     5 * time.Millisecond,
		healthFails:        3,
		unloadWait:         300 * time.Second,
		retryInterval:      5 * time.Millisecond,
		stuckRetryInterval: 5 * time.Millisecond,
	}
}

// checkRequest asserts the method, path, JSON content type, and absence of an
// Origin header (Strata refuses control requests carrying Origin).
func checkRequest(t *testing.T, r *http.Request, method, path string) {
	t.Helper()
	if r.Method != method {
		t.Errorf("method = %s, want %s", r.Method, method)
	}
	if r.URL.Path != path {
		t.Errorf("path = %s, want %s", r.URL.Path, path)
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if o := r.Header.Get("Origin"); o != "" {
		t.Errorf("Origin header sent: %q", o)
	}
}

func TestUnload_200(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkRequest(t, r, http.MethodPost, "/unload")
		if wait := r.URL.Query().Get("wait"); wait != "300" {
			t.Errorf("wait query param = %q, want 300", wait)
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != "{}" {
			t.Errorf("body = %q, want {}", body)
		}
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"status":"unloaded"}`)
	}))
	defer ts.Close()

	buf := &bytes.Buffer{}
	w := newTestWrapper(ts, buf)
	if err := w.unload(context.Background()); err != nil {
		t.Fatalf("unload failed: %v", err)
	}
	if !strings.Contains(buf.String(), "unloaded") {
		t.Errorf("expected 'unloaded' in log, got %q", buf.String())
	}
}

func TestUnload_409Then409Then200(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkRequest(t, r, http.MethodPost, "/unload")
		if wait := r.URL.Query().Get("wait"); wait != "300" {
			t.Errorf("wait query param = %q, want 300", wait)
		}
		switch atomic.AddInt32(&calls, 1) {
		case 1, 2:
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"status":"busy"}`)
		default:
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"status":"unloaded"}`)
		}
	}))
	defer ts.Close()

	buf := &bytes.Buffer{}
	w := newTestWrapper(ts, buf)
	if err := w.unload(context.Background()); err != nil {
		t.Fatalf("unload failed: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Errorf("expected 3 /unload calls, got %d", got)
	}
	if n := strings.Count(buf.String(), "still busy"); n != 2 {
		t.Errorf("expected 2 'still busy' log lines, got %d in %q", n, buf.String())
	}
}

func TestUnload_503Then200(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkRequest(t, r, http.MethodPost, "/unload")
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"status":"engine stuck"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"status":"unloaded"}`)
	}))
	defer ts.Close()

	buf := &bytes.Buffer{}
	w := newTestWrapper(ts, buf)
	if err := w.unload(context.Background()); err != nil {
		t.Fatalf("unload failed: %v", err)
	}
	if calls != 2 {
		t.Errorf("expected 2 /unload calls, got %d", calls)
	}
	if !strings.Contains(buf.String(), "STRATA ENGINE STUCK: GPU memory may not be released") {
		t.Errorf("expected stuck-engine message in log, got %q", buf.String())
	}
	if !strings.Contains(buf.String(), "engine stuck") {
		t.Errorf("expected the 503 body in the stuck log line, got %q", buf.String())
	}
}

func TestUnload_ServerClosed(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request to a closed server: %s %s", r.Method, r.URL.Path)
	}))
	url := ts.URL
	ts.Close()

	buf := &bytes.Buffer{}
	// A long retry interval proves unload returns without retrying.
	w := &wrapper{
		baseURL:            url,
		unloadClient:       controlClient(time.Second),
		log:                log.New(buf, "strata-wrapper: ", 0),
		healthInterval:     5 * time.Millisecond,
		healthFails:        3,
		unloadWait:         300 * time.Second,
		retryInterval:      5 * time.Second,
		stuckRetryInterval: 5 * time.Second,
	}

	start := time.Now()
	if err := w.unload(context.Background()); err != nil {
		t.Fatalf("unload should return nil when Strata is not reachable, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("unload should return quickly, took %s", elapsed)
	}
	if !strings.Contains(buf.String(), "not reachable, nothing to unload") {
		t.Errorf("expected 'not reachable' log, got %q", buf.String())
	}
}

func TestWatchHealth_Failures(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()

	w := newTestWrapper(ts, &bytes.Buffer{})
	w.healthFails = 3
	start := time.Now()
	err := w.watchHealth(context.Background())
	if err == nil {
		t.Fatal("expected an error after consecutive health failures")
	}
	if !strings.Contains(err.Error(), "3 times") {
		t.Errorf("unexpected error: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got < 3 {
		t.Errorf("expected at least 3 health calls, got %d", got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("health watch should fail quickly, took %s", elapsed)
	}
}

func TestWatchHealth_LoadedFalseKeepsRunning(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"status":"ok","loaded":false,"model":"qwen"}`)
	}))
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(60 * time.Millisecond)
		cancel()
	}()

	w := newTestWrapper(ts, &bytes.Buffer{})
	if err := w.watchHealth(ctx); err != nil {
		t.Fatalf("loaded:false must not fail the health watch, got %v", err)
	}
	if got := atomic.LoadInt32(&calls); got < 2 {
		t.Errorf("expected the health watch to keep polling, got %d calls", got)
	}
}

func TestWatchHealth_SuccessResetsFailures(t *testing.T) {
	statuses := []int{500, 500, 200, 500, 500, 200}
	var calls atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1))
		if n > len(statuses) {
			cancel()
			return
		}
		w.WriteHeader(statuses[n-1])
		io.WriteString(w, `{"status":"ok","loaded":false}`)
	}))
	defer ts.Close()

	w := newTestWrapper(ts, &bytes.Buffer{})
	// Cancel after the sixth probe is processed, when its next wait begins.
	w.healthClient.Transport = cancelAfterRead{cancel: func() {
		if calls.Load() == int32(len(statuses)) {
			cancel()
		}
	}}
	if err := w.watchHealth(ctx); err != nil {
		t.Fatalf("health watch exited: %v", err)
	}
	if got := calls.Load(); got != 6 {
		t.Errorf("health probes = %d, want 6", got)
	}
}

type cancelAfterRead struct{ cancel func() }

func (c cancelAfterRead) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err == nil {
		resp.Body = closeHook{ReadCloser: resp.Body, hook: c.cancel}
	}
	return resp, err
}

type closeHook struct {
	io.ReadCloser
	hook func()
}

func (c closeHook) Close() error {
	err := c.ReadCloser.Close()
	c.hook()
	return err
}

func TestRequests_ContentTypeAndNoOrigin(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/unload":
			checkRequest(t, r, http.MethodPost, "/unload")
			io.WriteString(w, `{"status":"unloaded"}`)
		case "/health":
			if r.Method != http.MethodGet || r.Header.Get("Origin") != "" {
				t.Errorf("unexpected health request: %s %v", r.Method, r.Header)
			}
			io.WriteString(w, `{"status":"ok","loaded":false}`)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	w := newTestWrapper(ts, &bytes.Buffer{})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := w.unload(ctx); err != nil {
		t.Fatalf("unload failed: %v", err)
	}
	if err := w.probeHealth(ctx); err != nil {
		t.Fatalf("probeHealth failed: %v", err)
	}
}

func TestRun_HealthFailureExitsOne(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		t.Errorf("unexpected path: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	w := newTestWrapper(ts, &bytes.Buffer{})
	sigs := make(chan os.Signal, 1)
	if code := w.run(context.Background(), sigs); code != 1 {
		t.Errorf("run exit code = %d, want 1", code)
	}
}

// A hung /health must be noticed after the health timeout, not after the
// unload-sized client timeout (~16 minutes by default).
func TestWatchHealth_SlowHandlerFailsAfterHealthTimeout(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(5 * time.Second):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer ts.Close()

	buf := &bytes.Buffer{}
	w := newTestWrapper(ts, buf)
	w.healthClient.Timeout = 50 * time.Millisecond
	w.healthFails = 2
	start := time.Now()
	err := w.watchHealth(context.Background())
	if err == nil {
		t.Fatal("expected a health failure when the handler exceeds the health timeout")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("health watch should fail quickly on timeout, took %s", elapsed)
	}
	if n := strings.Count(buf.String(), "health check failed"); n < 2 {
		t.Errorf("expected 2 failure log lines, got %d", n)
	}
}

// A slow-but-successful /health (e.g. during a long prefill) is not a failure
// as long as it answers within the health timeout.
func TestWatchHealth_SlowSuccessWithinTimeoutIsNotAFailure(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(80 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"status":"ok","loaded":true}`)
		case <-r.Context().Done():
		}
	}))
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel()
	}()

	w := newTestWrapper(ts, &bytes.Buffer{})
	w.healthClient.Timeout = 1 * time.Second
	w.healthInterval = 10 * time.Millisecond
	if err := w.watchHealth(ctx); err != nil {
		t.Fatalf("a slow-but-successful /health within the timeout must not count as a failure, got %v", err)
	}
}
