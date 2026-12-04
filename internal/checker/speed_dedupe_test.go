package checker

import (
	"testing"

	"github.com/openpaily/paily-check/internal/client"
)

// The 2026-12-04 spread: two nodes behind the SAME Worker measured 68 KB/s and
// 685 KB/s because the reverse proxy in front of it is the bottleneck. Dedupe
// must therefore key on the machine the node dials, never on the Worker.
func TestDedupeSpeedTargetsKeepsDistinctMachines(t *testing.T) {
	mk := func(id, sni, server string, port any) client.Node {
		raw := map[string]any{"server": server, "port": port}
		if sni != "" {
			raw["servername"] = sni
		}
		return client.Node{ID: id, Raw: raw}
	}
	in := []client.Node{
		mk("a", "dcf1.example.dev", "1.1.1.1", float64(443)),
		mk("b", "dcf1.example.dev", "2.2.2.2", float64(443)),
		mk("c", "dcf1.example.dev", "3.3.3.3", "8443"),
	}
	got := dedupeSpeedTargets(in)
	if len(got) != 3 {
		t.Fatalf("got %d targets, want 3: one Worker behind three proxies must stay three measurements", len(got))
	}
}

// The same machine listed twice is one measurement, regardless of port typing.
func TestDedupeSpeedTargetsCollapsesSameMachine(t *testing.T) {
	in := []client.Node{
		{ID: "a", Raw: map[string]any{"server": "1.1.1.1", "port": float64(443)}},
		{ID: "b", Raw: map[string]any{"server": "1.1.1.1", "port": "443"}},
		{ID: "c", Raw: map[string]any{"server": "1.1.1.1", "port": float64(8443)}},
	}
	got := dedupeSpeedTargets(in)
	if len(got) != 2 {
		t.Fatalf("got %d targets, want 2 (same server:443 twice, plus :8443)", len(got))
	}
}

// An unidentifiable machine must still be measured: dropping it would stop
// collecting a reading for that node forever.
func TestDedupeSpeedTargetsKeepsUnknownMachine(t *testing.T) {
	in := []client.Node{
		{ID: "x", Raw: nil},
		{ID: "y", Raw: map[string]any{}},
	}
	if got := dedupeSpeedTargets(in); len(got) != 2 {
		t.Fatalf("got %d targets, want 2 (unknown machines are never deduped)", len(got))
	}
}
