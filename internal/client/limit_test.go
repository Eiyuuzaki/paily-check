package client

import (
	"bytes"
	"context"
	"testing"
)

func TestReadCoreBodyLimit(t *testing.T) {
	if got, err := readCoreBody(bytes.NewReader([]byte("1234567890")), 10); err != nil || len(got) != 10 {
		t.Fatalf("body at limit: got=%q err=%v", got, err)
	}
	if _, err := readCoreBody(bytes.NewReader([]byte("12345678901")), 10); err == nil {
		t.Fatal("body over limit must return an error")
	}
}

func TestCoreEndpointsRejectOversizedBodyWithoutPartialSuccess(t *testing.T) {
	orig := maxCoreBodyLimit
	defer func() { maxCoreBodyLimit = orig }()

	// Each body is complete valid JSON plus trailing whitespace past the small cap;
	// an unbounded streaming decoder would happily accept it.
	validPrefix := map[string]string{
		"nodes":   `{"nodes":[{"id":"n1"}]}`,
		"pending": `{"pending":0}`,
	}
	for _, kind := range []string{"nodes", "pending"} {
		maxCoreBodyLimit = int64(len(validPrefix[kind])) + 8
		cl, err := New("https://example.invalid", "")
		if err != nil {
			t.Fatal(err)
		}
		cl.http.Transport = payloadTransport(validPrefix[kind] + "          ")
		switch kind {
		case "nodes":
			nodes, err := cl.GetNodes(context.Background())
			if err == nil || nodes != nil {
				t.Fatalf("oversized nodes must fail without partial nodes: nodes=%v err=%v", nodes, err)
			}
		case "pending":
			if _, err := cl.UrgentPending(context.Background()); err == nil {
				t.Fatal("oversized pending response must fail")
			}
		}
	}

	maxCoreBodyLimit = 16
	cl, err := New("https://example.invalid", "")
	if err != nil {
		t.Fatal(err)
	}
	cl.http.Transport = payloadTransport(`{"ok":true}` + `                  `)
	if err := cl.PostResults(context.Background(), "run-1", false, nil); err == nil {
		t.Fatal("oversized PostResults response must fail")
	}
}
