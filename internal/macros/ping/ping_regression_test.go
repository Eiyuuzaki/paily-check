package ping

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestPingViaTraceTReusedTLSConnectionRTT(t *testing.T) {
	var connections atomic.Int32
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(15 * time.Millisecond)
		_, _ = io.WriteString(w, "ok")
	}))
	s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	s.StartTLS()
	defer s.Close()

	dialer, tr := httpsPingFixture(s)
	defer tr.CloseIdleConnections()

	var prevRtt int64
	for i := 0; i < 2; i++ {
		rtt, req, status, err := pingViaTraceT(context.Background(), dialer, s.URL, tr)
		if err != nil {
			t.Fatalf("probe %d: %v", i+1, err)
		}
		if status != http.StatusOK {
			t.Fatalf("probe %d status = %d", i+1, status)
		}
		if rtt < 0 || rtt >= 2000 || req < 0 || req >= 2000 {
			t.Fatalf("probe %d latency out of range: rtt=%dms req=%dms", i+1, rtt, req)
		}
		if diff := rtt - req; diff > 50 || diff < -50 {
			t.Fatalf("probe %d rtt=%dms diverges from request window req=%dms (prev rtt=%dms)", i+1, rtt, req, prevRtt)
		}
		prevRtt = rtt
	}
	if got := connections.Load(); got != 1 {
		t.Fatalf("two probes opened %d connections, want 1 (second must reuse TLS)", got)
	}
}

func TestPingViaTraceTFailureAndNon2xx(t *testing.T) {
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer s.Close()
	dialer, tr := httpsPingFixture(s)
	defer tr.CloseIdleConnections()

	rtt, req, status, err := pingViaTraceT(context.Background(), dialer, s.URL, tr)
	if err == nil || status != http.StatusServiceUnavailable || rtt != 0 || req != 0 {
		t.Fatalf("503 result: rtt=%d req=%d status=%d err=%v", rtt, req, status, err)
	}

	_, _, _, err = pingViaTraceT(context.Background(), strictTestDialer{err: errors.New("fixture: connection refused")}, "https://probe.example.com/", nil)
	if err == nil {
		t.Fatal("dial failure must return an error")
	}
}

func TestPingViaNetCatStatusValidation(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Length", "2")
			_, _ = io.WriteString(w, "ok")
		case "/missing":
			w.Header().Set("Content-Length", "7")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "missing")
		default:
			w.Header().Set("Content-Length", "4")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "boom")
		}
	}))
	defer s.Close()
	dialer := strictTestDialer{addr: s.Listener.Addr().String()}

	if _, _, status, err := pingViaNetCat(context.Background(), dialer, s.URL+"/ok"); err != nil || status != http.StatusOK {
		t.Fatalf("200 probe: status=%d err=%v", status, err)
	}
	if _, _, status, err := pingViaNetCat(context.Background(), dialer, s.URL+"/missing"); err == nil || status != http.StatusNotFound {
		t.Fatalf("404 probe must fail: status=%d err=%v", status, err)
	}
	if _, _, status, err := pingViaNetCat(context.Background(), dialer, s.URL+"/error"); err == nil || status != http.StatusInternalServerError {
		t.Fatalf("500 probe must fail: status=%d err=%v", status, err)
	}

	for _, tc := range []struct {
		name    string
		first   string
		second  string
		wantErr bool
	}{
		{"malformed first status line", "GARBAGE\r\n\r\n", "", true},
		{"malformed second status line", "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n", "GARBAGE\r\n\r\n", true},
		{"non-2xx second status", "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n", "HTTP/1.1 500 Internal Server Error\r\nContent-Length: 0\r\n\r\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				c, err := ln.Accept()
				if err != nil {
					return
				}
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				r := bufio.NewReader(c)
				for i := 0; i < 2; i++ {
					for {
						line, err := r.ReadString('\n')
						if err != nil || line == "\r\n" || line == "\n" {
							break
						}
					}
					resp := tc.first
					if i == 1 {
						resp = tc.second
					}
					if resp == "" {
						return
					}
					if _, err := io.WriteString(c, resp); err != nil {
						return
					}
				}
			}()
			_, _, _, err = pingViaNetCat(context.Background(), strictTestDialer{addr: ln.Addr().String()}, "http://"+ln.Addr().String()+"/")
			ln.Close()
			<-done
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr=%v", err, tc.wantErr)
			}
		})
	}
}
