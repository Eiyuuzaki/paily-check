package request

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestNetCatDirectDialRespectsContext(t *testing.T) {
	orig := netDialContext
	defer func() { netDialContext = orig }()

	called := make(chan struct{})
	netDialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		close(called)
		<-ctx.Done() // simulated blackhole dial that only honours ctx
		return nil, ctx.Err()
	}

	t.Run("deadline interrupts dial", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := NetCat(ctx, nil, "192.0.2.1:81", []byte("probe"), true, "tcp")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("dial did not return promptly after ctx deadline: %s", elapsed)
		}
		select {
		case <-called:
		default:
			t.Fatal("dialer seam was not called")
		}
	})

	t.Run("already canceled context fails before dial", func(t *testing.T) {
		netDialContext = orig
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		start := time.Now()
		_, err := NetCat(ctx, nil, "192.0.2.1:81", []byte("probe"), true, "tcp")
		if err == nil || time.Since(start) > 200*time.Millisecond {
			t.Fatalf("expected fast ctx failure, got err=%v after %s", err, time.Since(start))
		}
	})
}
