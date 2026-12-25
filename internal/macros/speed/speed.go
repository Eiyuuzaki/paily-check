// Package speed implements a download-only speed test through a Vendor proxy.
package speed

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/openpaily/paily-check/internal/interfaces"
)

// ---------------------------------------------------------------------------
// Public API
// ---------------------------------------------------------------------------

// SpeedConfig carries parameters for a single Test() call.
type SpeedConfig struct {
	URL       string // download URL
	Threads   int    // parallel download goroutines (≥ 1)
	DurationS int    // test duration in seconds (≥ 1)
}

// Test downloads from cfg.URL for cfg.DurationS seconds using cfg.Threads
// parallel connections through the vendor proxy, returning the average
// download speed in kbps.
// Returns 0 on failure.
func Test(ctx context.Context, v interfaces.Vendor, cfg SpeedConfig) int {
	if ctx.Err() != nil || v == nil || v.Status() == interfaces.VStatusNotReady {
		return 0
	}
	url := cfg.URL
	if url == "" {
		return 0
	}
	threads := cfg.Threads
	if threads < 1 {
		threads = 1
	}
	dur := cfg.DurationS
	if dur < 1 {
		dur = 8
	}

	// Per-second byte buckets, one per second of the test.
	buckets := make([]uint64, dur)

	// counters is a slice of WriteCounter pointers,  one per thread.
	counters := make([]*writeCounter, threads)
	for i := range counters {
		counters[i] = &writeCounter{}
	}

	// Start each download goroutine.
	ctx, cancel := context.WithTimeout(ctx, time.Duration(dur+2)*time.Second)
	var initWG sync.WaitGroup
	defer func() {
		cancel()
		initWG.Wait()
	}()
	for i := 0; i < threads; i++ {
		i := i
		initWG.Add(1)
		go func() {
			defer initWG.Done()
			downloadLoop(ctx, v, url, counters[i])
		}()
	}
	// Let goroutines start before sampling (give them 200 ms to connect).
	select {
	case <-ctx.Done():
		return 0
	case <-time.After(200 * time.Millisecond):
	}

	// Sample each second.
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for t := 0; t < dur; t++ {
		select {
		case <-ctx.Done():
			return 0
		case <-ticker.C:
		}
		var b uint64
		for _, c := range counters {
			b += c.take()
		}
		buckets[t] = b
	}

	// Average over the whole test window, not only the seconds that carried
	// data. Dividing by the count of non-zero seconds reports a burst as if it
	// were sustained: a node that stalls for seven of eight seconds and bursts
	// once would be labelled with that burst rate, and the label is what a user
	// reads as a promise.
	var total uint64
	for _, b := range buckets {
		total += b
	}
	if total == 0 {
		return 0
	}
	avgBytesPerSec := total / uint64(len(buckets))
	// Convert bytes/s -> kbps (kilobits per second, 1 kbps = 1000 bits/s).
	kbps := int(avgBytesPerSec * 8 / 1000)
	log.Printf("[speed] node=%s avg_speed=%dkbps", v.ProxyInfo().Name, kbps)
	return kbps
}

// ---------------------------------------------------------------------------
// Internal helpers
// ---------------------------------------------------------------------------

type writeCounter struct {
	mu    sync.Mutex
	total uint64
}

func (wc *writeCounter) Write(p []byte) (int, error) {
	n := len(p)
	wc.mu.Lock()
	wc.total += uint64(n)
	wc.mu.Unlock()
	return n, nil
}

func (wc *writeCounter) take() uint64 {
	wc.mu.Lock()
	t := wc.total
	wc.total = 0
	wc.mu.Unlock()
	return t
}

// downloadLoop opens an HTTP GET to url through the vendor, copies the body
// into wc (which just counts bytes), and repeats until ctx is cancelled.
func downloadLoop(ctx context.Context, v interfaces.Vendor, url string, wc *writeCounter) {
	// One transport for the whole loop. It used to be built inside downloadOnce,
	// so every call started with an empty connection pool and each completed body
	// forced a fresh TLS + WebSocket handshake through the proxy: the dial counter
	// showed 8.5-20.1 dials per node against 4 worker threads. Every one of those
	// is another connection at the Cloudflare Worker, which is the resource the
	// 2026-12-04 abuse report was about. Hoisting it here is what makes reuse
	// possible; the keep-alive flags alone did nothing.
	transport := &http.Transport{
		DialContext: func(dCtx context.Context, _, _ string) (net.Conn, error) {
			return v.DialTCP(dCtx, url, interfaces.ROptionsTCP)
		},
		ResponseHeaderTimeout: 10 * time.Second,
		MaxIdleConns:          4,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       30 * time.Second,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}

	// Floor on a completed round trip so an instantly-EOF endpoint cannot spin
	// the worker in a hot loop; normal download transfers are far longer.
	const minIteration = 25 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return
		}
		iterStart := time.Now()
		if err := downloadOnce(ctx, client, url, wc); err != nil {
			// short pause before retry to avoid tight loop on persistent failure
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}
		if wait := minIteration - time.Since(iterStart); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

// downloadOnce performs one GET using the caller's client, whose transport is
// shared across the whole measurement so connections are reused.
func downloadOnce(ctx context.Context, client *http.Client, dlURL string, wc *writeCounter) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return err
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		// Drain a small prefix only; an error page is never throughput and a
		// multi-gigabyte error body must not be read in full.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("speed download: unexpected HTTP status %d", resp.StatusCode)
	}

	if _, err := io.Copy(wc, resp.Body); err != nil {
		if ctx.Err() != nil {
			return nil // expected cancellation
		}
		return err
	}
	return nil
}
