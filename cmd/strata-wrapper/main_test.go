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
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// newTestWrapper returns a wrapper with tiny intervals so tests never wait on
// real sleeps, logging into a buffer the test can inspect.
func newTestWrapper(ts *httptest.Server, buf *bytes.Buffer) *wrapper {
	return &wrapper{
		baseURL:            ts.URL,
		client:             ts.Client(),
		log:                log.New(buf, "strata-wrapper: ", 0),
		loadTimeout:        600 * time.Second,
		loadRequestTimeout: 60 * time.Second,
		healthInterval:     5 * time.Millisecond,
		healthTimeout:      1 * time.Second,
		healthFails:        3,
		unloadWait:         300 * time.Second,
		retryInterval:      5 * time.Millisecond,
		stuckRetryInterval: 5 * time.Millisecond,
		minRetryPause:      5 * time.Millisecond,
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

func TestLoad_OK(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkRequest(t, r, http.MethodPost, "/load")
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"status":"loaded"}`)
	}))
	defer ts.Close()

	buf := &bytes.Buffer{}
	w := newTestWrapper(ts, buf)
	if err := w.load(context.Background()); err != nil {
		t.Fatalf("load failed: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("expected 1 /load call, got %d", got)
	}
	if !strings.Contains(buf.String(), "model loaded") {
		t.Errorf("expected 'model loaded' in log, got %q", buf.String())
	}
}

func TestLoad_RetryAfterThenOK(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkRequest(t, r, http.MethodPost, "/load")
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"status":"busy"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"status":"loaded"}`)
	}))
	defer ts.Close()

	buf := &bytes.Buffer{}
	w := newTestWrapper(ts, buf)
	start := time.Now()
	if err := w.load(context.Background()); err != nil {
		t.Fatalf("load failed: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("expected 2 /load calls, got %d", got)
	}
	if !strings.Contains(buf.String(), "Strata busy") {
		t.Errorf("expected 'Strata busy' in log, got %q", buf.String())
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("load took too long: %s", time.Since(start))
	}
}

func TestLoad_Timeout(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, `{"status":"starting"}`)
	}))
	defer ts.Close()

	w := newTestWrapper(ts, &bytes.Buffer{})
	w.loadTimeout = 50 * time.Millisecond
	start := time.Now()
	err := w.load(context.Background())
	if err == nil {
		t.Fatal("expected a timeout error")
	}
	if !strings.Contains(err.Error(), "did not load the model within") {
		t.Errorf("unexpected error: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("load should give up quickly, took %s", elapsed)
	}
}

func TestLoad_BadStatus(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"status":"engine died"}`)
	}))
	defer ts.Close()

	w := newTestWrapper(ts, &bytes.Buffer{})
	err := w.load(context.Background())
	if err == nil {
		t.Fatal("expected an error for a non-200, non-retryable status")
	}
	if !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), "engine died") {
		t.Errorf("error should carry status and body, got: %v", err)
	}
}

func TestStartup_WithoutPreload_NoLoadCall(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		t.Errorf("unexpected request without -preload: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	w := newTestWrapper(ts, &bytes.Buffer{})
	w.preload = false
	if err := w.startup(context.Background()); err != nil {
		t.Fatalf("startup failed: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Errorf("expected no requests without -preload, got %d", got)
	}
}

func TestStartup_WithPreload_Loads(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/load" {
			atomic.AddInt32(&calls, 1)
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"status":"loaded"}`)
			return
		}
		t.Errorf("unexpected path: %s", r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	w := newTestWrapper(ts, &bytes.Buffer{})
	w.preload = true
	if err := w.startup(context.Background()); err != nil {
		t.Fatalf("startup failed: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("expected 1 /load call, got %d", got)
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
		client:             &http.Client{},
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
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 2 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"status":"ok","loaded":true}`)
	}))
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	w := newTestWrapper(ts, &bytes.Buffer{})
	if err := w.watchHealth(ctx); err != nil {
		t.Fatalf("a single failure among successes must not end the watch, got %v", err)
	}
}

func TestRequests_Content_type_and_no_origin(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/load":
			checkRequest(t, r, http.MethodPost, "/load")
			w.WriteHeader(http.StatusOK)
		case "/unload":
			checkRequest(t, r, http.MethodPost, "/unload")
			w.WriteHeader(http.StatusOK)
		default:
			if o := r.Header.Get("Origin"); o != "" {
				t.Errorf("Origin header sent on %s: %q", r.URL.Path, o)
			}
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer ts.Close()

	w := newTestWrapper(ts, &bytes.Buffer{})
	if err := w.load(context.Background()); err != nil {
		t.Fatalf("load failed: %v", err)
	}
	if err := w.unload(context.Background()); err != nil {
		t.Fatalf("unload failed: %v", err)
	}
	if err := w.watchHealth(testCtx(t)); err != nil {
		t.Fatalf("watchHealth failed: %v", err)
	}
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	return ctx
}

// A signal during -preload must cancel the retrying load and then unload the
// model, exiting 0 — not die on the default signal action with the model left
// loaded.
func TestRun_SignalDuringPreload_UnloadsAndExitsZero(t *testing.T) {
	var loadCalls, unloadCalls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/load":
			atomic.AddInt32(&loadCalls, 1)
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"status":"busy"}`)
		case "/unload":
			checkRequest(t, r, http.MethodPost, "/unload")
			atomic.AddInt32(&unloadCalls, 1)
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"status":"unloaded"}`)
		default:
			t.Errorf("unexpected path: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer ts.Close()

	buf := &bytes.Buffer{}
	w := newTestWrapper(ts, buf)
	w.preload = true
	w.minRetryPause = time.Millisecond

	sigs := make(chan os.Signal, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		sigs <- syscall.SIGTERM
	}()

	if code := w.run(context.Background(), sigs); code != 0 {
		t.Errorf("run exit code = %d, want 0", code)
	}
	if got := atomic.LoadInt32(&loadCalls); got < 1 {
		t.Errorf("expected at least 1 /load attempt before the signal, got %d", got)
	}
	if got := atomic.LoadInt32(&unloadCalls); got != 1 {
		t.Errorf("expected 1 /unload call after the signal, got %d", got)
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
	w.healthTimeout = 50 * time.Millisecond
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
	w.healthTimeout = 1 * time.Second
	w.healthInterval = 10 * time.Millisecond
	if err := w.watchHealth(ctx); err != nil {
		t.Fatalf("a slow-but-successful /health within the timeout must not count as a failure, got %v", err)
	}
}

// Retry-After: 0 (and connection errors near the deadline) must not spin the
// load loop: every pause is at least minRetryPause.
func TestLoad_MinRetryPause(t *testing.T) {
	var mu sync.Mutex
	var arrivals []time.Time
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkRequest(t, r, http.MethodPost, "/load")
		mu.Lock()
		arrivals = append(arrivals, time.Now())
		n := len(arrivals)
		mu.Unlock()
		if n < 4 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"status":"busy"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"status":"loaded"}`)
	}))
	defer ts.Close()

	w := newTestWrapper(ts, &bytes.Buffer{})
	w.minRetryPause = 60 * time.Millisecond
	if err := w.load(context.Background()); err != nil {
		t.Fatalf("load failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(arrivals) != 4 {
		t.Fatalf("expected 4 /load attempts (3 x 503 then 200), got %d", len(arrivals))
	}
	for i := 1; i < len(arrivals); i++ {
		if gap := arrivals[i].Sub(arrivals[i-1]); gap < w.minRetryPause {
			t.Errorf("attempt %d followed attempt %d after %s, want at least %s", i+1, i, gap, w.minRetryPause)
		}
	}
}
