// Package checker provides the top-level node-check pipeline.
package checker

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openpaily/paily-check/internal/checker/deep"
	"github.com/openpaily/paily-check/internal/checker/initial"
	"github.com/openpaily/paily-check/internal/checker/progress"
	"github.com/openpaily/paily-check/internal/client"
	"github.com/openpaily/paily-check/internal/config"
	"github.com/openpaily/paily-check/internal/interfaces"
	scriptMacro "github.com/openpaily/paily-check/internal/macros/script"
	"github.com/openpaily/paily-check/internal/vendor"
)

// Run executes the full check pipeline and returns one CheckResult per node.
//
// Pipeline order:
//
//	initial latency → filter → detailed latency → geo → scripts → optional speed
//
// Each check result is merged into the final []client.CheckResult slice.
func Run(ctx context.Context, nodes []client.Node, v interfaces.Vendor, cfg *config.Config) []client.CheckResult {
	return run(ctx, nodes, v, cfg, initial.RunAll)
}

// logProbeCost reports how many outbound dials one phase actually spent.
//
// The published cost of a round ("~25 requests per node") is the number that
// decides Cloudflare quota, round duration and how much idle window a queued
// check has left. Until now it was an estimate assembled by reading the code.
// Phase boundaries are the natural place to measure it because the phases run
// sequentially: the difference between two snapshots is that phase's cost,
// with no extra request and no per-call bookkeeping.
func logProbeCost(stage string, before int64, nodeCount int) {
	spent := vendor.Dials() - before
	if nodeCount <= 0 {
		log.Printf("[probe-cost] %s dials=%d nodes=0", stage, spent)
		return
	}
	log.Printf("[probe-cost] %s dials=%d nodes=%d per_node=%.1f",
		stage, spent, nodeCount, float64(spent)/float64(nodeCount))
}

type initialRunner func(context.Context, []client.Node, interfaces.Vendor, *config.InitialConfig, *progress.Tracker) []client.CheckResult

func run(ctx context.Context, nodes []client.Node, v interfaces.Vendor, cfg *config.Config, runInitial initialRunner) []client.CheckResult {
	total := len(nodes)

	// ------------------------------------------------------------------
	// Load third-party scripts from disk once before checks start.
	// ------------------------------------------------------------------
	scripts, err := loadScripts(cfg.Deep.Script.Dir, cfg.Deep.Script.TimeoutMS, cfg.Deep.Script.Scripts)
	if err != nil {
		log.Printf("[pipeline] warning: failed to load scripts from %q: %v", cfg.Deep.Script.Dir, err)
	}

	tracker := progress.New(cfg.ProgressBar.Enabled)

	// ------------------------------------------------------------------
	// Egress guard
	// ------------------------------------------------------------------
	// Decide once per round whether this host can reach the outside world, and
	// hold back the nodes an unreachable family would otherwise fail. Node-level
	// judgement cannot make that call: a dead node and a dead uplink are the same
	// observation from inside the pipeline.
	if egress := probeEgress(); !egress.V4 || !egress.V6 {
		before := total
		nodes, skipped := skipUnreachableFamily(nodes, egress)
		logEgress(egress, before, len(nodes), skipped)
		total = len(nodes)
		if total == 0 {
			return nil
		}
	}

	// ------------------------------------------------------------------
	// Initial latency check
	// ------------------------------------------------------------------
	t0 := time.Now()
	costBefore := vendor.Dials()
	tracker.Start("Initial Ping", total)
	initialResults := runInitial(ctx, nodes, v, &cfg.Initial, tracker)
	tracker.Done()
	initialDuration := time.Since(t0)
	logProbeCost("initial", costBefore, total)

	// Count alive nodes.
	threshold := cfg.Initial.AliveThresholdMS
	var aliveNodes []client.Node
	resultByID := make(map[string]*client.CheckResult, total)

	for i := range initialResults {
		r := &initialResults[i]
		resultByID[r.NodeID] = r
		lms := r.Initial.LatencyMS
		if lms != -1 && (threshold <= 0 || lms <= threshold) {
			// RunAll preserves input order and provides the selected dial snapshot.
			n := nodes[i]
			n.ProbeRaw = r.ProbeRaw
			aliveNodes = append(aliveNodes, n)
		}
	}

	alive := len(aliveNodes)
	logMetrics("Initial latency",
		fmt.Sprintf("total=%d alive=%d", total, alive),
		initialDuration, total)

	if alive == 0 {
		log.Printf("[pipeline] no alive nodes after initial latency check")
		return initialResults
	}

	// ------------------------------------------------------------------
	// Detailed latency check
	// ------------------------------------------------------------------
	t0 = time.Now()
	costBefore = vendor.Dials()
	tracker.Start("Deep Ping", alive)
	pingResults := deep.RunPing(ctx, aliveNodes, v, &cfg.Deep.Ping, tracker)
	tracker.Done()
	logProbeCost("deep_ping", costBefore, alive)
	logMetrics("Detailed latency", fmt.Sprintf("total=%d", alive), time.Since(t0), alive)

	// ------------------------------------------------------------------
	// Optional: drop nodes whose deep ping returned -1 from all
	// subsequent phases AND from aliveNodes itself.
	// ------------------------------------------------------------------
	if cfg.Deep.Ping.FilterDeadDeep {
		filtered := 0
		kept := aliveNodes[:0]
		for _, node := range aliveNodes {
			if pr, ok := pingResults[node.ID]; ok && pr.LatencyMS == -1 {
				// Treat as initial failure: overwrite latency to -1 so the
				// caller sees a uniformly dead node; keep the record in the
				// output and skip all remaining deep phases.
				if r, ok := resultByID[node.ID]; ok {
					r.Initial.LatencyMS = -1
					r.Initial.FailReason = "deep_timeout"
				}
				filtered++
			} else {
				kept = append(kept, node)
			}
		}
		aliveNodes = kept
		if filtered > 0 {
			log.Printf("[pipeline] filter_dead_deep: dropped %d node(s) with deep latency=-1", filtered)
		}
		alive = len(aliveNodes)
	}

	// ------------------------------------------------------------------
	// Geo detection
	// ------------------------------------------------------------------
	t0 = time.Now()
	costBefore = vendor.Dials()
	tracker.Start("Geo Detection", alive)
	geoResults := deep.RunGeo(ctx, aliveNodes, v, &cfg.Deep.Geo, tracker)
	geoRegions := make(map[string]string, len(geoResults))
	for nodeID, result := range geoResults {
		geoRegions[nodeID] = result.Region
	}
	tracker.Done()
	logProbeCost("geo", costBefore, alive)
	logMetrics("Geo detection", fmt.Sprintf("total=%d", alive), time.Since(t0), alive)

	// ------------------------------------------------------------------
	// Third-party scripts
	// ------------------------------------------------------------------
	scriptNodes := filterScriptNodesByRegion(aliveNodes, geoRegions, cfg.Deep.Script.Regions)
	if len(scriptNodes) != len(aliveNodes) {
		log.Printf("[pipeline] script region filter: kept %d/%d node(s) for regions=%v", len(scriptNodes), len(aliveNodes), cfg.Deep.Script.Regions)
	}
	t0 = time.Now()
	costBefore = vendor.Dials()
	tracker.Start("Script Check", len(scriptNodes))
	scriptResults := deep.RunScript(ctx, scriptNodes, v, scripts, &cfg.Deep.Script, tracker)
	tracker.Done()
	logProbeCost("scripts", costBefore, len(scriptNodes))
	logMetrics("Script checks", fmt.Sprintf("total=%d", len(scriptNodes)), time.Since(t0), len(scriptNodes))

	// ------------------------------------------------------------------
	// Optional speed test
	// ------------------------------------------------------------------
	var speedResults map[string]int
	if cfg.Deep.Speed.Enabled {
		// Only nodes core flagged as due. Measuring every survivor every round
		// cost ~39 minutes and 17-56 GB/day for a number that barely moves; core
		// now hands back needs_speed=false for nodes with a recent reading.
		due := nodesNeedingSpeed(aliveNodes)
		speedTargets := dedupeSpeedTargets(due)
		if len(speedTargets) == 0 {
			log.Printf("[speed test] %d survivors, none due for a re-measure", alive)
		} else {
			t0 = time.Now()
			costBefore = vendor.Dials()
			tracker.Start("Speed Test", len(speedTargets))
			speedResults = deep.RunSpeed(ctx, speedTargets, v, &cfg.Deep.Speed, tracker)
			tracker.Done()
			logProbeCost("speed", costBefore, len(speedTargets))
			logMetrics("Speed test", fmt.Sprintf("total=%d due=%d", alive, len(speedTargets)), time.Since(t0), len(speedTargets))
		}
	} else {
		log.Printf("[speed test] disabled")
	}

	// ------------------------------------------------------------------
	// Assemble final results
	// ------------------------------------------------------------------
	for _, node := range aliveNodes {
		r, ok := resultByID[node.ID]
		if !ok {
			continue
		}

		// Use a distinct name to avoid shadowing the deep checker package import.
		dr := &client.DeepResult{}

		if pr, ok := pingResults[node.ID]; ok {
			dr.AvgLatencyMS = pr.LatencyMS
			dr.JitterMS = pr.JitterMS
			// Reliability metadata: separates success-rate from timeout-penalized
			// average so scoring can rank dual-peak nodes fairly.
			pm := map[string]any{
				"ping_success":     pr.Success,
				"ping_total":       pr.Total,
				"ping_avg_success": pr.AvgSuccessMS,
			}
			pm["path_key"] = client.PathKeyV1(node)
			dr.Metadata = pm
		}

		if r.ECH != nil {
			if dr.Metadata == nil {
				dr.Metadata = make(map[string]any)
			}
			dr.Metadata["ech_assessment"] = r.ECH
		}

		if geo, ok := geoResults[node.ID]; ok {
			dr.Region = geo.Region
			dr.RegionSource = geo.Source
			if dr.Metadata == nil {
				dr.Metadata = make(map[string]any)
			}
			dr.Metadata["region"] = geo.Region
			dr.Metadata["region_source"] = geo.Source
			if geo.Source == "native_egress" {
				if geo.EgressIP != "" {
					dr.Metadata["egress_ip"] = geo.EgressIP
				}
				if geo.EgressProvider != "" {
					dr.Metadata["egress_probe_provider"] = geo.EgressProvider
				}
				if geo.EgressASN > 0 {
					dr.Metadata["egress_asn"] = geo.EgressASN
					if geo.EgressASNOrg != "" {
						dr.Metadata["egress_asn_org"] = geo.EgressASNOrg
					}
				}
			}
		}

		if sr, ok := scriptResults[node.ID]; ok {
			dr.Streaming = sr
		}

		// Left nil when the speed test is disabled or the node was not measured.
		// The column contract is 0 = not measured, so an absent pointer lands on
		// that default; the previous -1 meant "disabled" only to this function and
		// read as a measurement everywhere downstream.
		if spd, ok := speedResults[node.ID]; ok {
			kv := spd
			dr.SpeedKbps = &kv
		}

		r.Deep = dr
	}

	return initialResults
}

// filterScriptNodesByRegion keeps script checks focused after geo detection.
// Empty regions means no filtering. Region matching is case-insensitive and
// accepts the special value "unknown" for nodes with an empty geo result.
func filterScriptNodesByRegion(nodes []client.Node, geoResults map[string]string, regions []string) []client.Node {
	if len(regions) == 0 {
		return nodes
	}

	allowed := make(map[string]struct{}, len(regions))
	for _, region := range regions {
		region = normalizeRegion(region)
		if region == "" {
			continue
		}
		allowed[region] = struct{}{}
	}
	if len(allowed) == 0 {
		return nodes
	}

	filtered := make([]client.Node, 0, len(nodes))
	for _, node := range nodes {
		region := normalizeRegion(geoResults[node.ID])
		if region == "" {
			region = "UNKNOWN"
		}
		if _, ok := allowed[region]; ok {
			filtered = append(filtered, node)
		}
	}
	return filtered

}

func normalizeRegion(region string) string {
	return strings.ToUpper(strings.TrimSpace(region))
}

// loadScripts reads all *.js files from dir and returns ScriptEntry slice.
// timeoutMS is applied uniformly across all scripts.
func loadScripts(dir string, timeoutMS int, selected []string) ([]scriptMacro.ScriptEntry, error) {
	if dir == "" {
		return nil, nil
	}
	if timeoutMS <= 0 {
		timeoutMS = 10000
	}

	selectedSet := make(map[string]struct{}, len(selected))
	for _, name := range selected {
		name = normalizeScriptName(name)
		if name == "" {
			continue
		}
		selectedSet[name] = struct{}{}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read dir %q: %w", dir, err)
	}

	var scripts []scriptMacro.ScriptEntry
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if filepath.Ext(e.Name()) != ".js" {
			continue
		}
		path := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			log.Printf("[pipeline] skipping %s: %v", path, err)
			continue
		}
		// Script name is the filename without extension.
		name := e.Name()[:len(e.Name())-len(".js")]
		if len(selectedSet) > 0 {
			if _, ok := selectedSet[normalizeScriptName(name)]; !ok {
				continue
			}
		}
		scripts = append(scripts, scriptMacro.ScriptEntry{
			Name:      name,
			Content:   string(data),
			TimeoutMS: timeoutMS,
		})
	}
	return scripts, nil
}

func normalizeScriptName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// logMetrics prints a single-line metric summary for a pipeline phase.
func logMetrics(phase string, extra string, dur time.Duration, nodeCount int) {
	rate := 0.0
	if dur.Seconds() > 0 {
		rate = float64(nodeCount) / dur.Seconds()
	}
	log.Printf("[%-22s] %s duration=%.1fs rate=%.1f nodes/s",
		phase, extra, dur.Seconds(), rate)
}

// nodesNeedingSpeed keeps only the nodes core flagged as due for a throughput
// re-measure (needs_speed). Core decides, because it holds each node's last
// reading; the checker would otherwise have to re-download a number that has
// not changed, at 39 minutes and 17-56 GB per round.
func nodesNeedingSpeed(nodes []client.Node) []client.Node {
	out := make([]client.Node, 0, len(nodes))
	for _, n := range nodes {
		// nil means core did not send the field (an older core): measure, never
		// silently disable the phase.
		if n.NeedsSpeed == nil || *n.NeedsSpeed {
			out = append(out, n)
		}
	}
	return out
}

// dedupeSpeedTargets keeps ONE node per shared back end before the download
// phase. Hundreds of nodes routinely point at the same Cloudflare Worker and
// differ only in the reverse-proxy hop in front of it, so measuring each one
// downloads the same bytes over the same Worker again: on 2026-12-04 that was
// 582 nodes behind a single domain, 4.67 GB in 80 minutes, and Cloudflare
// answered with a Network-abuse report that 403'd the domain and emptied 54% of
// the pool. One representative per back end measures the same thing for 1/582
// of the traffic.
//
// The key is the Worker identity (SNI, else Host, else server), matching what
// core already uses to cap a Worker's share of the subscription.
func dedupeSpeedTargets(nodes []client.Node) []client.Node {
	out := make([]client.Node, 0, len(nodes))
	seen := make(map[string]struct{}, len(nodes))
	for _, n := range nodes {
		key := speedBackendKey(n)
		if key != "" {
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
		}
		out = append(out, n)
	}
	return out
}

// speedBackendKey names the back end a node ultimately reaches. An empty key
// means "unknown", and those nodes are always measured rather than deduped away.
func speedBackendKey(n client.Node) string {
	if n.Raw == nil {
		return ""
	}
	for _, field := range []string{"servername", "sni"} {
		if v, ok := n.Raw[field].(string); ok && v != "" {
			return "sni:" + v
		}
	}
	if opts, ok := n.Raw["ws-opts"].(map[string]any); ok {
		if headers, ok := opts["headers"].(map[string]any); ok {
			if v, ok := headers["Host"].(string); ok && v != "" {
				return "sni:" + v
			}
		}
	}
	if v, ok := n.Raw["server"].(string); ok && v != "" {
		return "server:" + v
	}
	return ""
}
