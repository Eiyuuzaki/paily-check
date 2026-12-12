package main

import "testing"

// A poll that arrives mid-cycle must not vanish: the gate remembers it and
// the finishing cycle drains exactly one follow-up. A cron trigger in the
// same window must not create that follow-up.
func TestCycleGateDefersUrgentUntilRelease(t *testing.T) {
	g := &cycleGate{}
	if !g.acquire(false) {
		t.Fatal("first acquire = false, want true")
	}
	defer g.release()

	if g.acquire(true) {
		t.Fatal("overlapping urgent acquire = true, want false")
	}
	if g.acquire(false) {
		t.Fatal("overlapping cron acquire = true, want false")
	}
	if !g.takeDeferredUrgent() {
		t.Fatal("deferred urgent = false, want true")
	}
	if g.takeDeferredUrgent() {
		t.Fatal("second take = true, want one-shot drain")
	}
}

func TestCycleGateNonUrgentDoesNotDefer(t *testing.T) {
	g := &cycleGate{}
	if !g.acquire(false) {
		t.Fatal("first acquire = false, want true")
	}
	defer g.release()

	if g.acquire(false) {
		t.Fatal("overlapping cron acquire = true, want false")
	}
	if g.takeDeferredUrgent() {
		t.Fatal("cron overlap deferred an urgent round")
	}
}

func TestCycleGateIsRunning(t *testing.T) {
	g := &cycleGate{}
	if g.isRunning() {
		t.Fatal("fresh gate reports running")
	}
	if !g.acquire(true) {
		t.Fatal("acquire = false, want true")
	}
	if !g.isRunning() {
		t.Fatal("held gate reports not running")
	}
	g.release()
	if g.isRunning() {
		t.Fatal("released gate still reports running")
	}
	// Re-acquiring after release must succeed again for the follow-up round.
	if !g.acquire(true) {
		t.Fatal("re-acquire after release = false, want true")
	}
	g.release()
}
