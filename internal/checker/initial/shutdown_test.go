package initial

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openpaily/paily-check/internal/client"
	"github.com/openpaily/paily-check/internal/config"
	"github.com/openpaily/paily-check/internal/interfaces"
)

type stopOnBuild struct {
	interfaces.Vendor
	cancel context.CancelFunc
	calls  atomic.Int32
}

func (v *stopOnBuild) Build(map[string]any) interfaces.Vendor {
	v.calls.Add(1)
	v.cancel()
	panic("invalid node at shutdown")
}

func TestFailedMeasurementCarriesTimeBeforeSubmission(t *testing.T) {
	v := &stopOnBuild{cancel: func() {}}
	before := time.Now()
	got := RunAll(context.Background(), []client.Node{{ID: "bad-config"}}, v, &config.InitialConfig{Concurrency: 1}, nil)
	if len(got) != 1 || got[0].Initial.FailReason != "panic" || got[0].CheckedAt.Before(before) || got[0].CheckedAt.After(time.Now()) {
		t.Fatal("failed observation lost its measurement timestamp")
	}
}

func TestCancelledInitialPassDoesNotDispatchOrReportUnvisitedNodes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v := &stopOnBuild{cancel: cancel}
	nodes := []client.Node{{ID: "first"}, {ID: "second"}, {ID: "third"}}
	got := RunAll(ctx, nodes, v, &config.InitialConfig{Concurrency: 1}, nil)
	if len(got) != 0 || v.calls.Load() != 1 {
		t.Fatalf("cancelled pass: %d builds, %d results", v.calls.Load(), len(got))
	}
}
