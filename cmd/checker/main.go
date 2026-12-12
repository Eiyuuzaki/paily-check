// Command checker is the paily-check service entry point.
// It loads a YAML config, schedules a recurring check via cron, and on each
// tick fetches nodes from paily-core, runs the full pipeline, and posts
// results back.
package main

import (
	"context"
	"flag"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/openpaily/paily-check/internal/checker"
	"github.com/openpaily/paily-check/internal/client"
	"github.com/openpaily/paily-check/internal/config"
	geoMacro "github.com/openpaily/paily-check/internal/macros/geo"
	"github.com/openpaily/paily-check/internal/vendor"
	"github.com/sirupsen/logrus"
)

const (
	getNodesRetryCount    = 10
	getNodesRetryDelay    = time.Second
	postResultsRetryCount = 10
	postResultsRetryDelay = time.Second
)

// cycleTimeout bounds one cycle. Healthy cycles finish well inside it; a wedged
// one is cancelled so the scheduler can start the next round instead of hanging
// until someone notices. See the call site for why this exists.
//
// The value comes from schedule.cycle_timeout_minutes. A hardcoded 3h was wrong
// in both directions: healthy cycles are 20-25 minutes at the current pool size,
// so a stall burned half a 6-hour period before anything retried, while the
// bound still had to be raised by hand (and recompiled) whenever the pool grew.
const defaultCycleTimeout = 45 * time.Minute

// cycleGate serializes check cycles. Only one cycle runs at a time, but an
// urgent poll that arrives mid-cycle is remembered instead of dropped: the
// finishing cycle drains it as one follow-up round.
type cycleGate struct {
	running        atomic.Int32
	urgentDeferred atomic.Bool
}

func (g *cycleGate) acquire(urgent bool) bool {
	if g.running.CompareAndSwap(0, 1) {
		return true
	}
	if urgent {
		g.urgentDeferred.Store(true)
	}
	return false
}

func (g *cycleGate) release() { g.running.Store(0) }

func (g *cycleGate) takeDeferredUrgent() bool {
	return g.urgentDeferred.Swap(false)
}

func (g *cycleGate) isRunning() bool { return g.running.Load() != 0 }

// cycleTimeoutOf resolves the configured bound, falling back to the default.
func cycleTimeoutOf(cfg *config.Config) time.Duration {
	minutes := cfg.Schedule.CycleTimeoutMinutes
	if minutes <= 0 {
		return defaultCycleTimeout
	}
	return time.Duration(minutes) * time.Minute
}

func main() {
	configPath := flag.String("config", "config.yaml", "path to YAML config file")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("checker: load config: %v", err)
	}

	logrus.SetOutput(io.Discard)

	cl, err := client.New(cfg.Core.URL, cfg.Core.Secret)
	if err != nil {
		log.Fatalf("checker: create client: %v", err)
	}
	v := vendor.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// shutdownGrace bounds how long SIGTERM waits for the in-flight cycle to unwind.
	// A full cycle takes 17-29 minutes on this deployment, so waiting for it to
	// finish is not an option: docker kills the container 10s after SIGTERM by
	// default. Cancelling stops new nodes from starting (worker.RunNodes returns
	// early from sem.Acquire), so only the nodes already in flight have to finish.
	const shutdownGrace = 60 * time.Second

	var background sync.WaitGroup
	if strings.EqualFold(cfg.Deep.Geo.Mode, "mmdb") && cfg.Deep.Geo.MmdbPath != "" {
		updater := geoMacro.NewMMDBUpdater(cfg.Deep.Geo.MmdbPath, geoMacro.DefaultMMDBUpdateURL, geoMacro.DefaultMMDBUpdateInterval)
		background.Add(1)
		go func() {
			defer background.Done()
			updater.Start(ctx)
		}()
		log.Printf("checker: geo mmdb updater enabled for %s", cfg.Deep.Geo.MmdbPath)
	}

	// gate serializes cycles and remembers an urgent poll that arrives
	// mid-cycle, so it runs as a follow-up instead of waiting for the next
	// cron tick. Concurrent cron triggers are still skipped.
	gate := &cycleGate{}

	// runOnce encapsulates a single check cycle. It is a variable so the
	// follow-up drain below can call it after the current cycle releases the
	// gate; a deferred urgent poll must not recurse while the gate is held.
	var runOnce func(urgent bool) bool
	runOnce = func(urgent bool) bool {
		if !gate.acquire(urgent) {
			if urgent {
				log.Printf("checker: cycle already running, urgent recheck deferred to cycle end")
			} else {
				log.Printf("checker: cycle already running, skipping trigger")
			}
			return false
		}
		defer func() {
			gate.release()
			// Drain at most one deferred urgent round here: if another poll
			// arrives during that follow-up, its own release drains the next
			// one. Checking the queue again at drain time keeps this from
			// launching an empty round when the queue was already consumed.
			if gate.takeDeferredUrgent() {
				if pending, err := cl.UrgentPending(); err != nil {
					log.Printf("checker: urgent drain poll failed: %v", err)
				} else if pending > 0 {
					log.Printf("checker: running deferred urgent recheck for %d node(s)", pending)
					runOnce(true)
				}
			}
		}()

		// Sentinel: skip the whole cycle when local network is down,
		// so a router outage cannot produce bogus timeouts that kill alive nodes.
		checker.ResetSentinel()
		if err := checker.CheckSentinel(); err != nil {
			log.Printf("checker: sentinel says local network down, skipping cycle: %v", err)
			return true
		}

		var nodes []client.Node
		var err error
		for attempt := 0; attempt <= getNodesRetryCount; attempt++ {
			if urgent {
				// A queued round must never fall back to the rotation: an empty queue has
				// to cost nothing, or every poll would launch a full sweep.
				nodes, err = cl.GetUrgentNodes()
			} else {
				nodes, err = cl.GetNodes()
			}
			if err == nil {
				break
			}
			if attempt == getNodesRetryCount {
				log.Printf("checker: GetNodes failed after %d retries: %v", getNodesRetryCount, err)
				return true
			}
			log.Printf("checker: GetNodes failed (attempt %d/%d): %v", attempt+1, getNodesRetryCount+1, err)
			time.Sleep(getNodesRetryDelay)
		}
		if len(nodes) == 0 {
			log.Printf("checker: no nodes returned, skipping cycle")
			return true
		}
		log.Printf("checker: starting pipeline for %d nodes", len(nodes))

		// ctx, not context.Background(): a cancelled run must stop starting new
		// nodes so shutdown is bounded. Background() detached the cycle from the
		// signal handler entirely, which is why SIGTERM could not interrupt it.
		//
		// Bounded by cycleTimeout on top of that. A cycle that wedges used to sit
		// silently forever: on 2026-12-05 one hung after "cycle complete" at 01:11
		// with the process still running at 0.01% CPU, produced no Cloudflare
		// traffic for twelve hours, and nothing detected it — the container was Up
		// and RestartCount was 0, so no restart policy could have helped either.
		// The longest healthy cycle on record is 2529 nodes in ~1.5h.
		cycleTimeout := cycleTimeoutOf(cfg)
		cycleCtx, cycleCancel := context.WithTimeout(ctx, cycleTimeout)
		results := checker.Run(cycleCtx, nodes, v, cfg)
		cycleCancel()
		if cycleCtx.Err() == context.DeadlineExceeded {
			log.Printf("checker: cycle exceeded %s and was cancelled; discarding %d partial results", cycleTimeout, len(results))
			return true
		}

		// A cancelled run covers only the nodes it reached. Posting it would tell
		// core that every unvisited node kept its previous state, and the next
		// cycle would then blend two different rounds. Discard instead.
		if ctx.Err() != nil {
			log.Printf("checker: shutdown during pipeline, discarding %d partial results", len(results))
			return true
		}

		// Sentinel re-check before posting: an outage that started mid-cycle
		// poisons every result collected after it - discard instead of posting.
		if err := checker.DiscardSentinel(); err != nil {
			log.Printf("checker: sentinel failed after pipeline, discarding %d results: %v", len(results), err)
			return true
		}

		for attempt := 0; attempt <= postResultsRetryCount; attempt++ {
			err = cl.PostResults(results)
			if err == nil {
				break
			}
			if attempt == postResultsRetryCount {
				log.Printf("checker: PostResults failed after %d retries: %v", postResultsRetryCount, err)
				return true
			}
			log.Printf("checker: PostResults failed (attempt %d/%d): %v", attempt+1, postResultsRetryCount+1, err)
			time.Sleep(postResultsRetryDelay)
		}
		log.Printf("checker: cycle complete, posted %d results", len(results))
		return true
	}

	// Poll paily-core for an operator-queued recheck.
	//
	// The cron below is the heartbeat; this is the interrupt. Adding a node or a
	// source used to mean waiting up to two hours for the next tick, or restarting
	// this process, which re-probes the whole rotation and throws the round away.
	// A short poll makes an enqueue effectively immediate at one small request per
	// interval.
	//
	// runOnce() guards itself with the gate: a poll that fires mid-cycle is
	// deferred and drained when that cycle releases the gate, rather than
	// stacked or dropped.
	if cfg.Schedule.UrgentPollSeconds > 0 {
		interval := time.Duration(cfg.Schedule.UrgentPollSeconds) * time.Second
		log.Printf("checker: polling for urgent rechecks every %s", interval)
		go func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					pending, err := cl.UrgentPending()
					if err != nil {
						// A failed poll must not end the loop: the cron still runs and
						// the next tick retries.
						log.Printf("checker: urgent poll failed: %v", err)
						continue
					}
					if pending == 0 {
						continue
					}
					log.Printf("checker: %d node(s) queued for an urgent recheck", pending)
					// Queued work runs as its own small round, so it must not carry the
					// rotation with it.
					runOnce(true)
				}
			}
		}()
	}
	// Validate the cron expression before starting anything.
	c := cron.New(cron.WithSeconds())
	_, err = c.AddFunc(cfg.Schedule.Cron, func() { runOnce(false) })
	if err != nil {
		log.Fatalf("checker: invalid cron expression %q: %v", cfg.Schedule.Cron, err)
	}
	log.Printf("checker: scheduled with cron %q", cfg.Schedule.Cron)

	// Run immediately on startup, then hand off to the cron scheduler.
	log.Printf("checker: running initial cycle")
	runOnce(false)

	c.Start()
	defer c.Stop()

	// Block until SIGINT / SIGTERM.
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Printf("checker: shutting down")
	// Stop the scheduler first so no new cycle starts, then cancel to unwind the
	// current one.
	c.Stop()
	cancel()

	// Poll the gate rather than waiting on a WaitGroup: runOnce may still be
	// entering when this runs, and a positive Add that races with Wait is a data
	// race the docs forbid. The gate is held for the whole cycle (acquire at
	// entry, release on exit), so it doubles as the barrier.
	deadline := time.Now().Add(shutdownGrace)
	for gate.isRunning() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if !gate.isRunning() {
		log.Printf("checker: in-flight cycle finished, exiting cleanly")
	} else {
		// Bounded on purpose: a wedged pipeline must not hold the container open
		// until docker SIGKILLs it with no explanation in the log.
		log.Printf("checker: grace %s elapsed with a cycle still running, exiting anyway", shutdownGrace)
	}
	background.Wait()
}
