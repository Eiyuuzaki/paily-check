// Package initial implements the fast initial latency pass over all nodes.
// Only nodes within the alive threshold continue to detailed checks.
package initial

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/openpaily/paily-check/internal/checker/probeurl"
	"github.com/openpaily/paily-check/internal/checker/progress"
	"github.com/openpaily/paily-check/internal/client"
	"github.com/openpaily/paily-check/internal/config"
	"github.com/openpaily/paily-check/internal/interfaces"
	pingMacro "github.com/openpaily/paily-check/internal/macros/ping"
)

// RunAll performs an initial ping on every node concurrently (up to
// cfg.Concurrency at a time) using vendorBase.Build(node.DialRaw()) to create
// per-node proxy instances.
//
// Returns one client.CheckResult per node. Deep is always nil (filled in
// detailed checks). The caller uses InitialResult.LatencyMS to decide whether a
// node advances. A cancelled pass returns nil rather than a partial round.
func RunAll(ctx context.Context, nodes []client.Node, vendorBase interfaces.Vendor, cfg *config.InitialConfig, tracker *progress.Tracker) []client.CheckResult {
	concurrency := cfg.Concurrency
	if concurrency <= 0 {
		concurrency = 50
	}

	// Acquire before spawning so cancellation stops dispatch without leaving
	// a goroutine per unstarted node waiting for the semaphore.
	sem := make(chan struct{}, concurrency)
	results := make([]client.CheckResult, len(nodes))
	wg := sync.WaitGroup{}

dispatch:
	for i, node := range nodes {
		if ctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break dispatch
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			defer tracker.Inc()
			defer func() { results[i].CheckedAt = time.Now().UTC() }()

			// An unrecovered panic in any goroutine terminates the whole program,
			// and Build parses a raw map that came from an external source. This
			// node is recorded as dead rather than omitted: unlike a node the round
			// never reached, this one was reached and its configuration broke the
			// parser, so it cannot be dialled either. The distinct reason keeps it
			// diagnosable instead of looking like an ordinary timeout.
			defer func() {
				if p := recover(); p != nil {
					log.Printf("[initial] node %s panicked and is reported dead: %v", node.ID, p)
					results[i] = client.CheckResult{
						NodeID:  node.ID,
						Initial: client.InitialResult{LatencyMS: -1, FailReason: "panic"},
					}
				}
			}()

			v := vendorBase.Build(node.DialRaw())
			pr := pingMacro.Ping(ctx, v, pingMacro.PingConfig{
				URLs:        probeurl.Targets(node, cfg.PingURL),
				Avg:         cfg.PingAvg,
				TimeoutMS:   cfg.PingTimeoutMS,
				SampleGapMS: cfg.PingGapMS,
			})

			results[i] = client.CheckResult{
				NodeID:  node.ID,
				Initial: client.InitialResult{LatencyMS: pr.LatencyMS, FailReason: pr.FailReason},
			}
			recordOrdinarySuccess(node, &results[i], pr.ObservedURL)
		}()
	}

	wg.Wait()
	if ctx.Err() != nil {
		return nil
	}
	runECHComparisons(ctx, nodes, results, cfg.ECHMaxCandidates, cfg.PingTimeoutMS, productionECH(vendorBase))
	if ctx.Err() != nil {
		return nil
	}
	return results
}
