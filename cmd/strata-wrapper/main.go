// Command strata-wrapper is a llama-swap `cmd` wrapper for Strata servers.
//
// The Strata server itself stays always on; strata-wrapper optionally loads the
// model at startup (-preload) and frees the GPU on SIGTERM/SIGINT by asking
// Strata to unload it over HTTP. While running, it watches /health and exits
// non-zero once the server stops answering, so llama-swap notices the backend
// is gone.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const emptyJSONBody = "{}"

// wrapper talks to one Strata server. Intervals are fields so tests can shrink
// them and run without real sleeps.
type wrapper struct {
	baseURL            string
	client             *http.Client
	log                *log.Logger
	preload            bool
	loadTimeout        time.Duration
	healthInterval     time.Duration
	healthFails        int
	unloadWait         time.Duration
	retryInterval      time.Duration
	stuckRetryInterval time.Duration
}

func newWrapper(baseURL string, client *http.Client, logger *log.Logger) *wrapper {
	return &wrapper{
		baseURL:            strings.TrimRight(baseURL, "/"),
		client:             client,
		log:                logger,
		loadTimeout:        600 * time.Second,
		healthInterval:     5 * time.Second,
		healthFails:        3,
		unloadWait:         300 * time.Second,
		retryInterval:      2 * time.Second,
		stuckRetryInterval: 5 * time.Second,
	}
}

// startup performs the pre-load step; with -preload unset it is a no-op because
// Strata loads the model lazily on the first chat request.
func (w *wrapper) startup(ctx context.Context) error {
	if !w.preload {
		return nil
	}
	return w.load(ctx)
}

// load POSTs /load until the model is loaded, retrying while Strata reports it
// busy (503 with Retry-After) or unreachable. It gives up after loadTimeout.
func (w *wrapper) load(ctx context.Context) error {
	deadline := time.Now().Add(w.loadTimeout)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("Strata did not load the model within %s", w.loadTimeout)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.baseURL+"/load", strings.NewReader(emptyJSONBody))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := w.client.Do(req)
		if err != nil {
			w.log.Printf("POST /load failed, retrying in %s: %v", w.retryInterval, err)
			sleepCtx(ctx, waitUntil(w.retryInterval, deadline))
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusOK:
			w.log.Printf("model loaded (%s)", strings.TrimSpace(string(body)))
			return nil
		case http.StatusServiceUnavailable:
			if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs >= 0 {
				w.log.Printf("Strata busy, retrying POST /load in %ds", secs)
				sleepCtx(ctx, waitUntil(time.Duration(secs)*time.Second, deadline))
				continue
			}
			return fmt.Errorf("POST /load: status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		default:
			return fmt.Errorf("POST /load: unexpected status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
	}
}

// unload POSTs /unload?wait=<seconds> until Strata confirms the model is
// unloaded. It only returns nil once the GPU is free (200) or the server is
// unreachable (nothing to unload); anything else is retried.
func (w *wrapper) unload(ctx context.Context) error {
	url := fmt.Sprintf("%s/unload?wait=%d", w.baseURL, int(w.unloadWait.Seconds()))
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(emptyJSONBody))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := w.client.Do(req)
		if err != nil {
			if isUnreachable(err) {
				w.log.Printf("Strata not reachable, nothing to unload: %v", err)
				return nil
			}
			w.log.Printf("POST /unload failed, retrying in %s: %v", w.retryInterval, err)
			sleepCtx(ctx, w.retryInterval)
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusOK:
			w.log.Printf("unloaded (%s)", strings.TrimSpace(string(body)))
			return nil
		case http.StatusConflict:
			w.log.Printf("Strata still busy (409), retrying in %s: %s", w.retryInterval, strings.TrimSpace(string(body)))
			sleepCtx(ctx, w.retryInterval)
		case http.StatusServiceUnavailable:
			w.log.Printf("STRATA ENGINE STUCK: GPU memory may not be released (503): %s", strings.TrimSpace(string(body)))
			sleepCtx(ctx, w.stuckRetryInterval)
		default:
			w.log.Printf("POST /unload: unexpected status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
			sleepCtx(ctx, w.retryInterval)
		}
	}
}

// watchHealth GETs /health every healthInterval. After healthFails consecutive
// failures (connection error or non-200) it returns an error, which main turns
// into exit code 1 so llama-swap sees the backend is gone. A healthy response
// reporting "loaded": false is normal (lazy load, or unloaded by Strata's own
// idle timer) and does not count as a failure.
func (w *wrapper) watchHealth(ctx context.Context) error {
	fails := 0
	for {
		if ctx.Err() != nil {
			return nil
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.baseURL+"/health", nil)
		if err != nil {
			return err
		}
		resp, err := w.client.Do(req)
		if err != nil {
			fails++
			w.log.Printf("health check failed (%d/%d): %v", fails, w.healthFails, err)
		} else {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				fails++
				w.log.Printf("health check failed (%d/%d): status %d", fails, w.healthFails, resp.StatusCode)
			} else {
				fails = 0
			}
		}
		if fails >= w.healthFails {
			return fmt.Errorf("Strata health check failed %d times in a row", fails)
		}
		if !sleepCtx(ctx, w.healthInterval) {
			return nil
		}
	}
}

// waitUntil caps d at the time left until deadline, so a long Retry-After or
// retry interval cannot sleep past loadTimeout.
func waitUntil(d time.Duration, deadline time.Time) time.Duration {
	if rem := time.Until(deadline); rem < d {
		if rem < 0 {
			rem = 0
		}
		return rem
	}
	return d
}

// sleepCtx sleeps for d, returning false if ctx is canceled first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// isUnreachable reports whether err means the Strata host is not accepting
// connections at all (refused or unroutable), as opposed to a transient error.
func isUnreachable(err error) bool {
	var opErr *net.OpError
	if !errors.As(err, &opErr) {
		return false
	}
	return errors.Is(opErr.Err, syscall.ECONNREFUSED) ||
		errors.Is(opErr.Err, syscall.ENETUNREACH) ||
		errors.Is(opErr.Err, syscall.EHOSTUNREACH)
}

func main() {
	var (
		url            string
		preload        bool
		loadTimeout    time.Duration
		healthInterval time.Duration
		healthFails    int
		unloadWait     time.Duration
	)
	fs := flag.NewFlagSet("strata-wrapper", flag.ExitOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&url, "url", "", "Base URL of the Strata server (e.g., http://strata:8080)")
	fs.BoolVar(&preload, "preload", false, "POST /load at startup instead of relying on Strata's lazy load")
	fs.DurationVar(&loadTimeout, "load-timeout", 600*time.Second, "Give up waiting for the model to load after this long")
	fs.DurationVar(&healthInterval, "health-interval", 5*time.Second, "How often to GET /health")
	fs.IntVar(&healthFails, "health-fails", 3, "Exit after this many consecutive health check failures")
	fs.DurationVar(&unloadWait, "unload-wait", 300*time.Second, "Seconds passed to POST /unload?wait=")
	fs.Parse(os.Args[1:])
	if url == "" {
		fmt.Fprintln(os.Stderr, "strata-wrapper: -url is required")
		fs.Usage()
		os.Exit(1)
	}

	// One client for load, health and unload: its timeout bounds a single
	// request, and for unload it must exceed the server-side wait.
	w := newWrapper(url, &http.Client{Timeout: unloadWait + 30*time.Second}, log.New(os.Stderr, "strata-wrapper: ", 0))
	w.preload = preload
	w.loadTimeout = loadTimeout
	w.healthInterval = healthInterval
	w.healthFails = healthFails
	w.unloadWait = unloadWait

	ctx := context.Background()
	if err := w.startup(ctx); err != nil {
		w.log.Printf("startup failed: %v", err)
		os.Exit(1)
	}

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, os.Interrupt)

	healthCtx, cancelHealth := context.WithCancel(ctx)
	healthDone := make(chan error, 1)
	go func() { healthDone <- w.watchHealth(healthCtx) }()

	select {
	case err := <-healthDone:
		if err != nil {
			w.log.Printf("%v: Strata is gone, exiting", err)
			cancelHealth()
			os.Exit(1)
		}
		cancelHealth()
	case sig := <-sigs:
		cancelHealth()
		w.log.Printf("received %s, unloading the model", sig)
		if err := w.unload(ctx); err != nil {
			w.log.Printf("unload failed: %v", err)
			os.Exit(1)
		}
		w.log.Printf("strata-wrapper exiting")
		os.Exit(0)
	}
}
