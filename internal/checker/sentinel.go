package checker

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"
)

// Local connectivity sentinel: gates check cycles on real Internet access.
//
// A router/ISP outage makes every probe fail, which would wrongly kill
// every alive node in the pool (2026-11-10 incident: a router reboot
// produced 1319 bogus timeouts and flipped the whole pool dead).
// The sentinel detects such outages so cycles can be skipped or results
// discarded instead of polluting node state.

// Sentinel probe targets. One domestic (always reachable in CN) plus one
// international; success of EITHER means the local stack can reach out.
var sentinelTargets = []string{
	"http://connect.rom.miui.com/generate_204",
	"https://www.gstatic.com/generate_204",
}

const (
	sentinelTimeout = 5 * time.Second

	// ok=1 after the first passing probe; used to skip redundant probes
	// within the same cycle (probeOnce caches the verdict).
	sentinelStateUnknown int32 = 0
	sentinelStateOK      int32 = 1
	sentinelStateDown    int32 = 2
)

// sentinelVerdict caches the current cycle's verdict; reset before each cycle.
var sentinelVerdict atomic.Int32

// ResetSentinel clears the cached verdict so a new cycle probes fresh.
func ResetSentinel() {
	sentinelVerdict.Store(sentinelStateUnknown)
}

// CheckSentinel reports whether the local network can reach out.
// Results are cached per cycle: pass once = pass for the cycle,
// fail once = fail for the cycle (conservative: no mid-cycle recovery).
func CheckSentinel(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch sentinelVerdict.Load() {
	case sentinelStateOK:
		return nil
	case sentinelStateDown:
		return fmt.Errorf("local network down (cached verdict)")
	}
	err := probeSentinel(ctx)
	if ctx.Err() != nil {
		return ctx.Err() // cancellation is not an outage; do not cache it
	}
	if err == nil {
		sentinelVerdict.Store(sentinelStateOK)
	} else {
		sentinelVerdict.Store(sentinelStateDown)
	}
	return err
}

// probeSentinel always performs the actual HTTP probes. It is separate from
// CheckSentinel because the cycle-end guard must not reuse the cycle-start
// cache: a router can fail while node checks are already running.
func probeSentinel(ctx context.Context) error {
	domesticOK, intlOK := false, false
	var lastErr error
	for i, target := range sentinelTargets {
		client := &http.Client{Timeout: sentinelTimeout}
		if err := ctx.Err(); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			lastErr = err
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		resp.Body.Close()
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			lastErr = fmt.Errorf("sentinel %s returned HTTP %d", target, resp.StatusCode)
			continue
		}
		if i == 0 {
			domesticOK = true
		} else {
			intlOK = true
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if domesticOK || intlOK {
		return nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("all sentinel probes failed")
	}
	return fmt.Errorf("local network down: %w", lastErr)
}

// DiscardSentinel is checked right before posting results: if the local
// network went down mid-cycle, results would be contaminated garbage and
// must not be posted.
func DiscardSentinel(ctx context.Context) error {
	// Always probe again: this guard exists to catch an outage that began
	// while the node checks were running, after the cycle-start verdict was cached.
	return probeSentinel(ctx)
}
