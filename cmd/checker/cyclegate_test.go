package main

import (
	"context"
	"slices"
	"testing"
)

// A poll that arrives mid-cycle must not vanish: the gate remembers it and
// the finishing cycle drains exactly one follow-up. A cron trigger in the
// same window must not create that follow-up.
func TestCycleGateDefersUrgentUntilRelease(t *testing.T) {
	g := &cycleGate{}
	if !g.acquire(false) {
		t.Fatal("first acquire = false, want true")
	}
	if g.acquire(true) {
		t.Fatal("overlapping urgent acquire = true, want false")
	}
	if g.acquire(false) {
		t.Fatal("overlapping cron acquire = true, want false")
	}
	if !g.release() {
		t.Fatal("deferred urgent = false, want true")
	}
	if !g.acquire(true) || g.release() {
		t.Fatal("follow-up must acquire the released gate without another deferral")
	}
}

func TestCycleGateNonUrgentDoesNotDefer(t *testing.T) {
	g := &cycleGate{}
	if !g.acquire(false) {
		t.Fatal("first acquire = false, want true")
	}
	if g.acquire(false) {
		t.Fatal("overlapping cron acquire = true, want false")
	}
	if g.release() {
		t.Fatal("cron overlap deferred an urgent round")
	}
}

func TestCycleGateDrainsOnlyWhileRunning(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cancel  bool
		pending int
		want    []bool
	}{
		{"pending", false, 1, []bool{false, true}},
		{"already consumed", false, 0, []bool{false}},
		{"shutdown", true, 1, []bool{false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var g cycleGate
			var rounds []bool
			pending := func(ctx context.Context) (int, error) {
				if ctx.Err() != nil {
					t.Fatal("pending poll started after shutdown")
				}
				return tc.pending, nil
			}
			g.run(ctx, false, pending, func(urgent bool) {
				rounds = append(rounds, urgent)
				if !urgent {
					for range 2 {
						g.run(ctx, true, pending, func(bool) { t.Fatal("concurrent cycle") })
					}
					if tc.cancel {
						cancel()
					}
				}
			})
			if !slices.Equal(rounds, tc.want) {
				t.Fatalf("cycles = %v, want %v", rounds, tc.want)
			}
			cancel()
			g.run(ctx, false, pending, func(bool) { t.Fatal("cycle started after shutdown") })
		})
	}
}
