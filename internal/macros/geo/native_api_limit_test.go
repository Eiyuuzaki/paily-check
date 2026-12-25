package geo

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReadGeoBodyLimit(t *testing.T) {
	if _, err := readGeoBody(bytes.NewReader([]byte("1234567890")), 10); err != nil {
		t.Fatalf("body at limit must pass: %v", err)
	}
	if _, err := readGeoBody(bytes.NewReader([]byte("12345678901")), 10); err == nil {
		t.Fatal("body over limit must fail")
	}
}

func TestNativeGeoRequestRejectsOversizedBody(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(make([]byte, (1<<20)+1))
	}))
	defer s.Close()
	if _, err := doNativeGeoRequest(context.Background(), nil, s.URL, nil); err == nil {
		t.Fatal("response over 1MiB must be rejected")
	}

	small := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ip=192.0.2.1"))
	}))
	defer small.Close()
	if _, err := doNativeGeoRequest(context.Background(), nil, small.URL, nil); err != nil {
		t.Fatalf("small body must succeed: %v", err)
	}
}
