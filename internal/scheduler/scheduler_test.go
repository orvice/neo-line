package scheduler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/metric"
	"github.com/orvice/neo-line/internal/store"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// fakeStore is a non-Mongo store.Store used to prove the scheduler depends only
// on the interface. The embedded store.Store leaves unused methods unimplemented
// (they panic if ever called), so the test documents exactly what the scheduler
// touches: ListEnabledMonitors to load work and SaveCheckResult to persist it.
type fakeStore struct {
	store.Store
	monitors []store.Monitor
	metas    []store.MonitorMeta
	metaErr  error
	saved    chan store.CheckResult
}

func (f *fakeStore) ListEnabledMonitors(context.Context) ([]store.Monitor, error) {
	return f.monitors, nil
}

func (f *fakeStore) ListMonitorMeta(context.Context) ([]store.MonitorMeta, error) {
	return f.metas, f.metaErr
}

func (f *fakeStore) SaveCheckResult(_ context.Context, result store.CheckResult) (string, error) {
	f.saved <- result
	return "", nil
}

func TestReconcileDispatchesDueMonitors(t *testing.T) {
	fake := &fakeStore{
		monitors: []store.Monitor{{
			ID:              "mon_1",
			ServerID:        "srv_1",
			Kind:            "tcp",
			Host:            "127.0.0.1",
			Port:            1, // closed port: connection refused, fast and local
			IntervalSeconds: 1,
			TimeoutSeconds:  1,
			Retries:         0,
		}},
		saved: make(chan store.CheckResult, 1),
	}

	s := New(fake)
	s.logger = slog.New(slog.NewTextHandler(io.Discard, nil))

	s.reconcile(context.Background())

	select {
	case result := <-fake.saved:
		if result.MonitorID != "mon_1" {
			t.Fatalf("SaveCheckResult MonitorID = %q, want mon_1", result.MonitorID)
		}
		if result.Status != store.StatusDown {
			t.Fatalf("Status = %q, want %q", result.Status, store.StatusDown)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected scheduler to dispatch the due monitor and call SaveCheckResult")
	}
}

func TestRefreshMonitorInfoFollowsConfigAndKeepsSnapshotOnError(t *testing.T) {
	fake := &fakeStore{metas: []store.MonitorMeta{
		{ServerID: "srv_1", ServerName: "web", MonitorID: "mon_1", MonitorName: "https"},
	}}
	s := New(fake)
	s.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	t.Cleanup(func() { metric.MonitorInfo.Replace(nil) })

	s.refreshMonitorInfo(context.Background())
	if n := testutil.CollectAndCount(metric.MonitorInfo); n != 1 {
		t.Fatalf("series = %d, want 1", n)
	}

	// Attribute changes replace the old label combination.
	fake.metas = []store.MonitorMeta{
		{ServerID: "srv_1", ServerName: "web", ServerEnvironment: "prod", ServerRegion: "ap", MonitorID: "mon_1", MonitorName: "https", Kind: "https"},
	}
	s.refreshMonitorInfo(context.Background())
	if n := testutil.CollectAndCount(metric.MonitorInfo); n != 1 {
		t.Fatalf("series after attribute update = %d, want 1", n)
	}
	fake.metas = []store.MonitorMeta{
		{ServerID: "srv_1", ServerName: "web", MonitorID: "mon_1", MonitorName: "https"},
	}
	s.refreshMonitorInfo(context.Background())

	// Transient store failure keeps the previous snapshot.
	fake.metaErr = errors.New("boom")
	fake.metas = nil
	s.refreshMonitorInfo(context.Background())
	if n := testutil.CollectAndCount(metric.MonitorInfo); n != 1 {
		t.Fatalf("series after error = %d, want 1 (snapshot kept)", n)
	}

	// Deleting the monitor clears the series on the next successful refresh.
	fake.metaErr = nil
	s.refreshMonitorInfo(context.Background())
	if n := testutil.CollectAndCount(metric.MonitorInfo); n != 0 {
		t.Fatalf("series after delete = %d, want 0", n)
	}
}
