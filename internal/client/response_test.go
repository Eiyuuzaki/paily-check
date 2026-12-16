package client

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type payloadTransport string

func (p payloadTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(p)))}, nil
}

func TestMissingFieldsAreNotEmptyWork(t *testing.T) {
	cl, err := New("https://example.invalid", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{}`, `{"pending":null,"nodes":null}`, `{"pending":-1}`, `{"pending":0,"nodes":[]}`} {
		cl.http.Transport = payloadTransport(body)
		count, err := cl.UrgentPending(context.Background())
		valid := strings.Contains(body, `"pending":0`)
		if (err == nil) != valid || count != 0 {
			t.Fatalf("pending: %s => %d, %v", body, count, err)
		}
		for _, fetch := range []func(context.Context) ([]Node, error){cl.GetNodes, func(ctx context.Context) ([]Node, error) { return cl.GetUrgentNodes(ctx, "test", 30) }} {
			rows, err := fetch(context.Background())
			if (err == nil) != valid || (valid && rows == nil) {
				t.Fatalf("nodes: %s => %v, %v", body, rows, err)
			}
		}
	}
}
