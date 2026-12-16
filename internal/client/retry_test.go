package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestClassifyRoundErrors(t *testing.T) {
	for _, status := range []int{301, 400, 401, 403, 404, 409, 413, 422, 501, 505} {
		if Retryable(fmt.Errorf("wrapped: %w", statusError(status))) {
			t.Errorf("retries %d", status)
		}
	}
	for _, status := range []int{408, 425, 429, 500, 502, 503, 504} {
		if !Retryable(statusError(status)) {
			t.Errorf("dropped %d", status)
		}
	}
	if Retryable(context.Canceled) || Retryable(permanent("invalid")) || !Retryable(io.ErrUnexpectedEOF) {
		t.Fatal("transport retry policy")
	}
}

type leaseTransport func(*http.Request) (*http.Response, error)

func (f leaseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLeaseRetryPreservesObservationAndIdentity(t *testing.T) {
	c, err := New("http://example.invalid", "")
	if err != nil {
		t.Fatal(err)
	}
	when := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	run := "test-round"
	attempts := 0
	c.http.Transport = leaseTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("X-Check-Run-Id") != run {
			t.Fatal("lease changed")
		}
		if r.Method == http.MethodGet {
			if r.Header.Get("X-Check-Lease-Minutes") != "300" || r.URL.Query().Get("mode") != "urgent" {
				t.Fatal("wrong queue")
			}
			h := http.Header{}
			h.Set("X-Check-Run-Id", run)
			return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(`{"nodes":[{"id":"fixture"}]}`))}, nil
		}
		var req checkResultsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Results) != 1 || !req.Results[0].CheckedAt.Equal(when) || r.Header.Get("X-Check-Urgent") != "1" {
			t.Fatal("missing lease or changed sample timestamp")
		}
		attempts++
		if attempts == 1 {
			return nil, io.ErrUnexpectedEOF
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"duplicate":true}`))}, nil
	})
	ctx := context.Background()
	nodes, err := c.GetUrgentNodes(ctx, run, 300)
	if err != nil || len(nodes) != 1 {
		t.Fatal(err)
	}
	results := []CheckResult{{NodeID: nodes[0].ID, CheckedAt: when}}
	if err := c.PostResults(ctx, run, true, results); !errors.Is(err, io.ErrUnexpectedEOF) || !Retryable(err) {
		t.Fatalf("lost response: %v", err)
	}
	if err := c.PostResults(ctx, run, true, results); err != nil {
		t.Fatal(err)
	}
}
