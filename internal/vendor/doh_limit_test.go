package vendor

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReadDoHBodyLimit(t *testing.T) {
	if _, err := readDoHBody(bytes.NewReader(make([]byte, 32)), 32); err != nil {
		t.Fatalf("body at limit must pass: %v", err)
	}
	if _, err := readDoHBody(bytes.NewReader(make([]byte, 33)), 32); err == nil {
		t.Fatal("body over limit must fail")
	}
}

func TestDoHQueryRejectsOversizedResponse(t *testing.T) {
	// Valid JSON padded with whitespace past 1MiB would decode cleanly without a cap.
	oversized := append([]byte(`{"Status":0,"Answer":[{"name":"example.com.","type":1,"data":"192.0.2.1"}]}`), bytes.Repeat([]byte(" "), (1<<20))...)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(oversized)
	}))
	defer s.Close()

	d := newDoHResolver()
	d.endpoint = s.URL
	if _, err := d.queryDNS(context.Background(), "example.com", 1); err == nil {
		t.Fatal("oversized DoH response must fail even if valid JSON")
	}
}
