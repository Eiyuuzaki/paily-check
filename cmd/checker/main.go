// Command checker is the paily-check service entry point.
// It loads a YAML config, schedules a recurring check via cron, and on each
// tick fetches nodes from paily-core, runs the full pipeline, and posts
// results back.
package main

import (
	"context"
	"crypto/rand"
	"flag"
	"fmt"
	"io"
	"log"
	"os/signal"
	"strings"
	"sync"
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
	shutdownGrace         = 60 * time.Second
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
	mu             sync.Mutex
	running        bool
	urgentDeferred bool
}

func (g *cycleGate) acquire(urgent bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.running {
		g.urgentDeferred = g.urgentDeferred || urgent
		return false
	}
	g.running = true
	return true
}

// Hand off the deferred poll in the same critical section as releasing the
// cycle. A racing poll must either acquire the gate or be seen by this release.
func (g *cycleGate) release() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	deferred := g.urgentDeferred
	g.running, g.urgentDeferred = false, false
	return deferred
}

func (g *cycleGate) run(ctx context.Context, urgent bool, pending func(context.Context) (int, error), cycle func(bool)) {
	for ctx.Err() == nil {
		if !g.acquire(urgent) {
			if urgent {
				log.Printf("checker: cycle already running, urgent recheck deferred to cycle end")
			} else {
				log.Printf("checker: cycle already running, skipping trigger")
			}
			return
		}
		if ctx.Err() == nil {
			cycle(urgent)
		}
		if !g.release() || ctx.Err() != nil {
			return
		}
		n, err := pending(ctx)
		if err != nil {
			log.Printf("checker: urgent drain poll failed: %v", err)
			return
		}
		if n == 0 {
			return
		}
		log.Printf("checker: running deferred urgent recheck for %d node(s)", n)
		urgent = true
	}
}

// The initial attempt and every retry share the service lifetime, including
// the wait between attempts. A cancelled fetch must not start a new pipeline.
func retry(ctx context.Context, name string, retries int, delay time.Duration, request func() error) bool {
	for attempt := 0; ctx.Err() == nil; attempt++ {
		err := request()
		if err == nil {
			return ctx.Err() == nil
		}
		if ctx.Err() != nil {
			return false
		}
		if !client.Retryable(err) {
			log.Printf("checker: %s rejected: %v", name, err)
			return false
		}
		if attempt == retries {
			log.Printf("checker: %s failed after %d retries: %v", name, retries, err)
			return false
		}
		log.Printf("checker: %s failed (attempt %d/%d): %v", name, attempt+1, retries+1, err)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(delay):
		}
	}
	return false
}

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
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	v := vendor.New()
	var gate cycleGate
	cycle := func(urgent bool) {
		// One deadline for both sentinels, transport retries and all measurements.
		budget := cycleTimeoutOf(cfg)
		ctx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		defer func() {
			if ctx.Err() == context.DeadlineExceeded {
				log.Printf("checker: cycle exceeded %s", budget)
			}
		}()
		checker.ResetSentinel()
		if err := checker.CheckSentinel(ctx); err != nil {
			if ctx.Err() == nil {
				log.Printf("checker: sentinel says local network down, skipping cycle: %v", err)
			}
			return
		}

		// A lost claim response and a lost commit response must use the same key.
		var id [16]byte
		rand.Read(id[:])
		id[6] = id[6]&0x0f | 0x40
		id[8] = id[8]&0x3f | 0x80
		runID := fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
		get := cl.GetNodes
		if urgent {
			get = func(ctx context.Context) ([]client.Node, error) {
				return cl.GetUrgentNodes(ctx, runID, int(budget/time.Minute))
			}
		}
		var nodes []client.Node
		if !retry(ctx, "GetNodes", getNodesRetryCount, getNodesRetryDelay, func() error {
			var err error
			nodes, err = get(ctx)
			return err
		}) {
			return
		}
		if len(nodes) == 0 {
			log.Printf("checker: no nodes returned, skipping cycle")
			return
		}
		log.Printf("checker: starting pipeline for %d nodes", len(nodes))

		results := checker.Run(ctx, nodes, v, cfg)
		if ctx.Err() != nil {
			log.Printf("checker: discarded %d partial results", len(results))
			return
		}
		if len(results) == 0 {
			log.Printf("checker: no observations to report, skipping submission")
			return
		}

		// Sentinel re-check before posting: an outage that started mid-cycle
		// poisons every result collected after it - discard instead of posting.
		if err := checker.DiscardSentinel(ctx); err != nil {
			log.Printf("checker: sentinel failed after pipeline, discarding %d results: %v", len(results), err)
			return
		}

		if retry(ctx, "PostResults", postResultsRetryCount, postResultsRetryDelay, func() error {
			return cl.PostResults(ctx, runID, urgent, results)
		}) {
			log.Printf("checker: cycle complete, posted %d results", len(results))
		}
	}
	runOnce := func(urgent bool) { gate.run(ctx, urgent, cl.UrgentPending, cycle) }
	if err := runSchedule(ctx, cfg, cl, runOnce, shutdownGrace); err != nil {
		log.Fatal(err)
	}
}

// Track the producers of cycles, not just the gate: the gate is momentarily
// free during a deferred poll, and the first cycle runs before cron starts.
func runSchedule(ctx context.Context, cfg *config.Config, cl *client.Client, runOnce func(bool), grace time.Duration) error {
	c := cron.New(cron.WithSeconds())
	if _, err := c.AddFunc(cfg.Schedule.Cron, func() { runOnce(false) }); err != nil {
		return fmt.Errorf("checker: invalid cron expression: %w", err)
	}
	if ctx.Err() != nil {
		return nil
	}
	log.Printf("checker: scheduled with cron %q", cfg.Schedule.Cron)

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
		background.Add(1)
		go func() {
			defer background.Done()
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					pending, err := cl.UrgentPending(ctx)
					if ctx.Err() != nil {
						return
					}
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

	background.Add(1)
	go func() {
		defer background.Done()
		log.Printf("checker: running initial cycle")
		runOnce(false)
		if ctx.Err() != nil {
			return
		}
		c.Start()
		<-ctx.Done()
		<-c.Stop().Done() // also wait for any cron callback already dispatched
	}()

	<-ctx.Done()
	log.Printf("checker: shutting down")
	done := make(chan struct{})
	go func() {
		background.Wait()
		close(done)
	}()
	select {
	case <-done:
		log.Printf("checker: shutdown complete")
		return nil
	case <-time.After(grace):
		return fmt.Errorf("checker: shutdown grace %s elapsed with work still running", grace)
	}
}
