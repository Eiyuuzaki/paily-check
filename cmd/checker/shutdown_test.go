package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/openpaily/paily-check/internal/config"
)

func TestShutdownDuringInitialCycle(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stuck bool
		grace time.Duration
	}{
		{"drain", false, time.Second},
		{"bounded even before cron starts", true, 20 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cfg := &config.Config{Schedule: config.ScheduleConfig{Cron: "0 0 0 * * *"}}
			started := make(chan struct{})
			finished := make(chan struct{})
			unblock := make(chan struct{})
			defer close(unblock)
			done := make(chan error, 1)
			go func() {
				done <- runSchedule(ctx, cfg, nil, func(bool) {
					close(started)
					<-ctx.Done()
					if tc.stuck {
						<-unblock
					}
					close(finished)
				}, tc.grace)
			}()
			select {
			case <-started:
				cancel()
			case <-time.After(2 * time.Second):
				t.Fatal("initial cycle never started")
			}
			select {
			case err := <-done:
				if (err != nil) != tc.stuck {
					t.Fatalf("shutdown error = %v, stuck = %t", err, tc.stuck)
				}
				if !tc.stuck {
					select {
					case <-finished:
					default:
						t.Fatal("returned before the cycle unwound")
					}
				}
			case <-time.After(2 * time.Second):
				t.Fatal("initial cycle blocked shutdown past the grace period")
			}
		})
	}
}

func TestRetryStopsOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempts := 0
	started := make(chan struct{})
	done := make(chan bool, 1)
	go func() {
		done <- retry(ctx, "fetch", 2, time.Hour, func() error {
			attempts++
			if attempts == 1 {
				close(started)
			}
			return errors.New("unavailable")
		})
	}()
	<-started
	cancel()
	select {
	case ok := <-done:
		if ok || attempts != 1 {
			t.Fatalf("cancelled request: success=%v attempts=%d", ok, attempts)
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown waited for retry backoff")
	}
}

func TestRetryPreservesLimitAndStopsAfterSuccess(t *testing.T) {
	for _, succeed := range []bool{true, false} {
		attempts := 0
		ok := retry(context.Background(), "fetch", 2, 0, func() error {
			attempts++
			if succeed && attempts == 2 {
				return nil
			}
			return errors.New("unavailable")
		})
		if ok != succeed || (ok && attempts != 2) || (!ok && attempts != 3) {
			t.Fatalf("success=%v attempts=%d", ok, attempts)
		}
	}
}
