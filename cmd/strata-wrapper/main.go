// Command strata-wrapper is a llama-swap `cmd` wrapper for Strata servers.
//
// The wrapper monitors Strata and asks it to unload the model on SIGTERM or
// SIGINT. Strata stays running and loads the model on the first request.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const (
	maxResponseBody     = 64 << 10
	unloadTimeoutMargin = 30 * time.Second
	maxUnloadWait       = (math.MaxInt64 - unloadTimeoutMargin) / time.Second * time.Second
)

type wrapper struct {
	baseURL            string
	healthClient       *http.Client
	unloadClient       *http.Client
	log                *log.Logger
	healthInterval     time.Duration
	healthFails        int
	unloadWait         time.Duration
	retryInterval      time.Duration
	stuckRetryInterval time.Duration
}

func newWrapper(baseURL string, healthInterval, healthTimeout time.Duration, healthFails int, unloadWait time.Duration, logger *log.Logger) *wrapper {
	return &wrapper{
		baseURL:            strings.TrimRight(baseURL, "/"),
		healthClient:       controlClient(healthTimeout),
		unloadClient:       controlClient(unloadWait + unloadTimeoutMargin),
		log:                logger,
		healthInterval:     healthInterval,
		healthFails:        healthFails,
		unloadWait:         unloadWait,
		retryInterval:      2 * time.Second,
		stuckRetryInterval: 5 * time.Second,
	}
}

func controlClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func readResponse(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody+1))
	if len(body) > maxResponseBody {
		return nil, fmt.Errorf("response exceeds %d bytes", maxResponseBody)
	}
	return body, err
}

func (w *wrapper) unload(ctx context.Context) error {
	url := fmt.Sprintf("%s/unload?wait=%d", w.baseURL, w.unloadWait/time.Second)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader("{}"))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := w.unloadClient.Do(req)
		if err != nil {
			if isUnreachable(err) {
				w.log.Printf("Strata not reachable, nothing to unload: %v", err)
				return nil
			}
			w.log.Printf("POST /unload failed, retrying in %s: %v", w.retryInterval, err)
			sleepCtx(ctx, w.retryInterval)
			continue
		}
		body, readErr := readResponse(resp)
		switch resp.StatusCode {
		case http.StatusOK:
			var result map[string]any
			if readErr == nil {
				readErr = json.Unmarshal(body, &result)
			}
			status, _ := result["status"].(string)
			switch {
			case readErr != nil:
				w.log.Printf("STRATA UNLOAD UNCONFIRMED: invalid HTTP 200 response: %v", readErr)
			case status == "unloaded" || status == "not loaded":
				w.log.Printf("unloaded (%s)", status)
				return nil
			case status == "busy":
				w.log.Printf("Strata still busy, retrying in %s", w.retryInterval)
			default:
				w.log.Printf("STRATA UNLOAD UNCONFIRMED: unexpected status %q", status)
			}
			sleepCtx(ctx, w.retryInterval)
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

func (w *wrapper) probeHealth(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.baseURL+"/health", nil)
	if err != nil {
		return err
	}
	resp, err := w.healthClient.Do(req)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := readResponse(resp)
	if err != nil {
		return err
	}
	if !json.Valid(body) {
		return errors.New("invalid health JSON")
	}
	return nil
}

func (w *wrapper) watchHealth(ctx context.Context) error {
	fails := 0
	for ctx.Err() == nil {
		if err := w.probeHealth(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			fails++
			w.log.Printf("health check failed (%d/%d): %v", fails, w.healthFails, err)
		} else {
			fails = 0
		}
		if fails >= w.healthFails {
			return fmt.Errorf("Strata health check failed %d times in a row", fails)
		}
		if !sleepCtx(ctx, w.healthInterval) {
			return nil
		}
	}
	return nil
}

func (w *wrapper) run(ctx context.Context, sigs <-chan os.Signal) int {
	healthCtx, cancelHealth := context.WithCancel(ctx)
	defer cancelHealth()
	healthDone := make(chan error, 1)
	go func() { healthDone <- w.watchHealth(healthCtx) }()

	select {
	case err := <-healthDone:
		if err == nil {
			return 0
		}
		w.log.Print(err)
		select {
		case sig := <-sigs:
			return w.stopAndUnload(ctx, sig)
		default:
			return 1
		}
	case sig := <-sigs:
		cancelHealth()
		<-healthDone
		return w.stopAndUnload(ctx, sig)
	}
}

// stopAndUnload unloads the model on a stop signal and returns the exit code.
func (w *wrapper) stopAndUnload(ctx context.Context, sig os.Signal) int {
	w.log.Printf("received %s, unloading the model", sig)
	if err := w.unload(ctx); err != nil {
		w.log.Printf("unload failed: %v", err)
		return 1
	}
	w.log.Printf("strata-wrapper exiting")
	return 0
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
		baseURL        string
		healthInterval time.Duration
		healthTimeout  time.Duration
		healthFails    int
		unloadWait     time.Duration
	)
	fs := flag.NewFlagSet("strata-wrapper", flag.ExitOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&baseURL, "url", "", "Base URL of the Strata server (e.g., http://strata:8080)")
	fs.DurationVar(&healthInterval, "health-interval", 5*time.Second, "How often to GET /health")
	fs.DurationVar(&healthTimeout, "health-timeout", 10*time.Second, "Give up on a single GET /health after this long (counts as a failure)")
	fs.IntVar(&healthFails, "health-fails", 3, "Exit after this many consecutive health check failures")
	fs.DurationVar(&unloadWait, "unload-wait", 300*time.Second, "Seconds passed to POST /unload?wait=")
	fs.Parse(os.Args[1:])
	parsed, err := url.Parse(baseURL)
	switch {
	case fs.NArg() != 0:
		err = errors.New("unexpected positional arguments")
	case err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "":
		err = errors.New("-url must be an HTTP or HTTPS URL with a host")
	case parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "":
		err = errors.New("-url must not include credentials, a query, or a fragment")
	case healthInterval <= 0:
		err = errors.New("-health-interval must be positive")
	case healthTimeout <= 0:
		err = errors.New("-health-timeout must be positive")
	case healthFails < 1:
		err = errors.New("-health-fails must be at least 1")
	case unloadWait != 0 && (unloadWait < 2*time.Second || unloadWait%time.Second != 0 || unloadWait > maxUnloadWait):
		err = fmt.Errorf("-unload-wait must be 0 or a whole number of seconds from 2s through %s", maxUnloadWait)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "strata-wrapper:", err)
		os.Exit(2)
	}

	w := newWrapper(parsed.String(), healthInterval, healthTimeout, healthFails, unloadWait, log.New(os.Stderr, "strata-wrapper: ", 0))

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, os.Interrupt)

	os.Exit(w.run(context.Background(), sigs))
}
