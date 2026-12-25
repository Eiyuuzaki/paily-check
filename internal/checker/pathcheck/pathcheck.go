// Package pathcheck verifies that a node's traffic can actually reach the
// internet, not merely that a TCP connection opens.
//
// Latency probing stops at the transport: a VLESS/WS node can answer a TCP
// handshake and still fail every request, because the WebSocket upgrade is
// rejected upstream. That is not hypothetical — measured 2026-12-05, a node
// scored 1.000 with 78 ms while every real request failed with
// "failed to dial WebSocket: unexpected status: 404 Not Found", and it kept a
// slot in the subscription because its score came from an earlier round.
//
// A node is only useful if a request completes, so that is what this package
// measures: dial through the node and fetch a 204.
package pathcheck

import (
	"context"

	"github.com/openpaily/paily-check/internal/checker/worker"
	"github.com/openpaily/paily-check/internal/client"
	"github.com/openpaily/paily-check/internal/interfaces"
	pingMacro "github.com/openpaily/paily-check/internal/macros/ping"
)

// Config bounds one verification pass.
type Config struct {
	// URL is the target to fetch. A 204 keeps the cost to a header round trip.
	URL string
	// TimeoutMS bounds a single attempt.
	TimeoutMS int
	// Concurrency bounds in-flight nodes.
	Concurrency int
	// Attempts is how many times a failing node is retried before it is
	// reported as failed. Measured 2026-12-05: manual probing of a healthy node
	// failed three times in a row because the probe itself was misconfigured,
	// and transient upstream errors are common — one attempt would misjudge a
	// working node.
	Attempts int
}

// Result is one node's verification outcome.
type Result struct {
	NodeID     string
	OK         bool
	LatencyMS  int
	FailReason string
}

// Verify probes every node and reports whether a request completed, keyed by
// node ID.
//
// Nodes are probed with their own dial snapshot, so the verification follows
// the same path a client would take.
func Verify(ctx context.Context, nodes []client.Node, vendorBase interfaces.Vendor, cfg Config) map[string]Result {
	attempts := cfg.Attempts
	if attempts <= 0 {
		attempts = 2
	}
	return worker.RunNodes(ctx, nodes, cfg.Concurrency, func(ctx context.Context, node client.Node) Result {
		v := vendorBase.Build(node.DialRaw())
		out := Result{NodeID: node.ID, LatencyMS: -1}
		for i := 0; i < attempts; i++ {
			if ctx.Err() != nil {
				out.FailReason = "aborted"
				return out
			}
			pr := pingMacro.Ping(ctx, v, pingMacro.PingConfig{
				URLs:      []string{cfg.URL},
				Avg:       1,
				TimeoutMS: cfg.TimeoutMS,
			})
			if pr.Success > 0 && pr.LatencyMS >= 0 {
				out.OK = true
				out.LatencyMS = pr.LatencyMS
				out.FailReason = ""
				return out
			}
			out.FailReason = pr.FailReason
			if out.FailReason == "" {
				out.FailReason = "timeout"
			}
		}
		return out
	})
}
