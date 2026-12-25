package speed

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openpaily/paily-check/internal/interfaces"
)

type speedTestVendor struct {
	interfaces.Vendor
	addr string
}

func (v speedTestVendor) DialTCP(ctx context.Context, _ string, _ interfaces.RequestOptionsNetwork) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "tcp", v.addr)
}

func TestDownloadOnceRejectsNon2xx(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			_, _ = w.Write(make([]byte, 8192))
			return
		}
		code := http.StatusInternalServerError
		if r.URL.Path == "/404" {
			code = http.StatusNotFound
		}
		w.WriteHeader(code)
		_, _ = w.Write(make([]byte, 32<<10))
	}))
	defer s.Close()

	client := s.Client()
	for _, path := range []string{"/404", "/500"} {
		wc := &writeCounter{}
		err := downloadOnce(context.Background(), client, s.URL+path, wc)
		if err == nil {
			t.Fatalf("%s must return an error", path)
		}
		if got := wc.take(); got != 0 {
			t.Fatalf("%s counted %d error-page bytes into bandwidth", path, got)
		}
	}

	wc := &writeCounter{}
	if err := downloadOnce(context.Background(), client, s.URL+"/ok", wc); err != nil {
		t.Fatalf("200 download failed: %v", err)
	}
	if got := wc.take(); got != 8192 {
		t.Fatalf("200 counted %d bytes, want 8192", got)
	}
}

func TestDownloadLoopBacksOffAndSkipsErrorBody(t *testing.T) {
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write(make([]byte, 4096))
	}))
	defer s.Close()

	wc := &writeCounter{}
	ctx, cancel := context.WithTimeout(context.Background(), 1100*time.Millisecond)
	defer cancel()
	downloadLoop(ctx, speedTestVendor{addr: s.Listener.Addr().String()}, s.URL, wc)

	got := requests.Load()
	if got < 2 || got > 5 {
		t.Fatalf("non-2xx loop made %d requests in 1.1s, want 2..5 with 500ms backoff", got)
	}
	if n := wc.take(); n != 0 {
		t.Fatalf("loop counted %d bytes from 404 responses", n)
	}
}
