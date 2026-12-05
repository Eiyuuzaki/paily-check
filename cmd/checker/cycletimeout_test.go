package main

import (
	"testing"
	"time"

	"github.com/openpaily/paily-check/internal/config"
)

// The cycle bound must come from config, and an unset or nonsensical value must
// fall back to the default rather than producing a zero timeout that cancels
// every cycle instantly.
func TestCycleTimeoutOf(t *testing.T) {
	cases := []struct {
		name    string
		minutes int
		want    time.Duration
	}{
		{"configured", 30, 30 * time.Minute},
		{"unset falls back", 0, defaultCycleTimeout},
		{"negative falls back", -5, defaultCycleTimeout},
		{"one minute is honoured", 1, time.Minute},
	}
	for _, c := range cases {
		cfg := &config.Config{}
		cfg.Schedule.CycleTimeoutMinutes = c.minutes
		if got := cycleTimeoutOf(cfg); got != c.want {
			t.Errorf("%s: cycleTimeoutOf(%d) = %v, want %v", c.name, c.minutes, got, c.want)
		}
	}
}

// A zero timeout would cancel every cycle before it started, which is worse than
// no bound at all. Guard the default itself.
func TestDefaultCycleTimeoutIsSane(t *testing.T) {
	if defaultCycleTimeout < 10*time.Minute {
		t.Fatalf("default %v is too short to complete a real cycle", defaultCycleTimeout)
	}
	if defaultCycleTimeout > 2*time.Hour {
		t.Fatalf("default %v is long enough to burn a full period on a stall", defaultCycleTimeout)
	}
}
