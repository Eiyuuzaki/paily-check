package config

import (
	"strconv"
	"testing"
)

func TestScheduleOverflowIsRejectedBeforeStartup(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("values exceed the architecture's int range")
	}
	for _, key := range []string{"CHECK_CYCLE_TIMEOUT_MINUTES", "CHECK_URGENT_POLL_SECONDS"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "9223372037")
			if _, err := Load(""); err == nil {
				t.Fatal("accepted overflowing interval")
			}
		})
	}
}
