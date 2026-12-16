package client

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

type blockedRequest struct {
	cancel context.CancelFunc
}

func (b blockedRequest) RoundTrip(req *http.Request) (*http.Response, error) {
	b.cancel()
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-time.After(time.Second):
		return nil, errors.New("request outlived shutdown")
	}
}

func TestCoreRequestsRespectInFlightCancellation(t *testing.T) {
	for _, action := range []string{"pending", "nodes", "urgent", "results"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cl, err := New("https://example.invalid", "")
			if err != nil {
				t.Fatal(err)
			}
			cl.http.Transport = blockedRequest{cancel: cancel}
			switch action {
			case "pending":
				_, err = cl.UrgentPending(ctx)
			case "nodes":
				_, err = cl.GetNodes(ctx)
			case "urgent":
				_, err = cl.GetUrgentNodes(ctx, "fixture", 10)
			case "results":
				err = cl.PostResults(ctx, "fixture", true, []CheckResult{{NodeID: "example"}})
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected cancellation, got %v", err)
			}
		})
	}
}
