package speed

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A measurement must reuse one connection per worker thread. Before the
// transport was hoisted out of downloadOnce, every completed body forced a new
// connection: the dial counter read 8.5-20.1 dials per node against 4 threads,
// and each dial is another connection at the Cloudflare Worker.
func TestDownloadLoopReusesConnection(t *testing.T) {
	var newConns atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Small body so the loop finishes it repeatedly inside the window.
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(make([]byte, 4096))
	}))
	defer srv.Close()

	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			newConns.Add(1)
		}
	}

	transport := &http.Transport{
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}

	wc := &writeCounter{}
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			if err := downloadOnce(ctx, client, srv.URL, wc); err != nil {
				select {
				case <-ctx.Done():
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
		}
	}()
	<-done

	if got := newConns.Load(); got > 2 {
		t.Fatalf("%d new connections for one measurement; the transport must be reused, not rebuilt per request", got)
	}
	if wc.take() == 0 {
		t.Fatal("no bytes counted")
	}
}
