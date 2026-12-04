package checker

import (
	"testing"

	"github.com/openpaily/paily-check/internal/client"
)

// The 2026-12-04 incident: 582 nodes shared one Cloudflare Worker and every one
// was measured, so the same 4.6 GB crossed the same domain and Cloudflare read
// it as abuse. One representative per back end must survive dedupe.
func TestDedupeSpeedTargetsKeepsOnePerBackend(t *testing.T) {
	mk := func(name, sni, server string) client.Node {
		raw := map[string]any{"server": server}
		if sni != "" {
			raw["servername"] = sni
		}
		return client.Node{ID: name, Raw: raw}
	}
	in := []client.Node{
		mk("a", "dcf1.example.dev", "1.1.1.1"),
		mk("b", "dcf1.example.dev", "2.2.2.2"),
		mk("c", "dcf1.example.dev", "3.3.3.3"),
		mk("d", "other.example.dev", "4.4.4.4"),
		mk("e", "", "5.5.5.5"),
		mk("f", "", "5.5.5.5"),
	}
	// a/b/c collapse to one (same Worker); d is its own Worker; e/f collapse to
	// one because an identical server with no SNI is the same back end.
	got := dedupeSpeedTargets(in)
	if len(got) != 3 {
		t.Fatalf("got %d targets, want 3 (one per shared back end)", len(got))
	}
	if got[0].ID != "a" {
		t.Errorf("first representative = %q, want a", got[0].ID)
	}
	seen := map[string]bool{}
	for _, n := range got {
		seen[n.ID] = true
	}
	if !seen["d"] {
		t.Error("distinct SNI was dropped")
	}
}

// A node whose back end cannot be identified must still be measured: dropping it
// would silently stop collecting a reading for that node forever.
func TestDedupeSpeedTargetsKeepsUnknownBackend(t *testing.T) {
	in := []client.Node{
		{ID: "x", Raw: nil},
		{ID: "y", Raw: map[string]any{}},
	}
	got := dedupeSpeedTargets(in)
	if len(got) != 2 {
		t.Fatalf("got %d targets, want 2 (unknown back ends are never deduped)", len(got))
	}
}
