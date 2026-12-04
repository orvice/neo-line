package store_test

import (
	"context"
	"strconv"
	"testing"

	"github.com/orvice/neo-line/internal/store"
	"github.com/orvice/neo-line/internal/store/storetest"
)

type auditMemory struct {
	*storetest.Memory
	saved []store.AuditLog
}

func (a *auditMemory) SaveAuditLog(_ context.Context, e store.AuditLog) error {
	a.saved = append(a.saved, e)
	return nil
}

func version(t *testing.T, m *storetest.Memory) int {
	t.Helper()
	raw, found, _ := m.CacheGet(context.Background(), store.StatusViewVersionKey)
	if !found {
		return 0
	}
	n, err := strconv.Atoi(string(raw))
	if err != nil {
		t.Fatalf("version %q: %v", raw, err)
	}
	return n
}

func TestStatusViewInvalidationBumpsOnEveryOverviewWrite(t *testing.T) {
	ctx := context.Background()
	mem := storetest.NewMemory()
	st := store.WithStatusViewInvalidation(mem)

	srv, err := st.CreateServer(ctx, store.Server{ID: "s1", Name: "s1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		name string
		do   func() error
	}{
		{"update server", func() error { _, err := st.UpdateServer(ctx, srv.ID, store.Server{Name: "s1b"}); return err }},
		{"create monitor", func() error {
			_, err := st.CreateMonitor(ctx, srv.ID, store.Monitor{ID: "m1", Name: "m1"})
			return err
		}},
		{"update monitor", func() error {
			_, err := st.UpdateMonitor(ctx, srv.ID, "m1", store.Monitor{Name: "m1b", Visibility: store.VisibilityLoginRequired})
			return err
		}},
		{"delete monitor", func() error { return st.DeleteMonitor(ctx, srv.ID, "m1") }},
		{"create group", func() error { _, err := st.CreateMonitorGroup(ctx, store.MonitorGroup{ID: "g1"}); return err }},
		{"delete server", func() error { return st.DeleteServer(ctx, srv.ID) }},
	}
	got := version(t, mem)
	if got != 1 {
		t.Fatalf("version after create server = %d, want 1", got)
	}
	for _, step := range steps {
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		next := version(t, mem)
		if next != got+1 {
			t.Fatalf("%s: version %d -> %d, want +1", step.name, got, next)
		}
		got = next
	}
}

func TestStatusViewInvalidationBumpsEvenWhenWriteFails(t *testing.T) {
	ctx := context.Background()
	mem := storetest.NewMemory()
	st := store.WithStatusViewInvalidation(mem)

	if _, err := st.UpdateServer(ctx, "missing", store.Server{}); err == nil {
		t.Fatal("expected update of a missing server to fail")
	}
	if version(t, mem) != 1 {
		t.Fatal("a failed write must still retire cached views")
	}
}

func TestStatusViewInvalidationKeepsAuditSink(t *testing.T) {
	inner := &auditMemory{Memory: storetest.NewMemory()}
	st := store.WithStatusViewInvalidation(inner)

	sink, ok := st.(interface {
		SaveAuditLog(context.Context, store.AuditLog) error
	})
	if !ok {
		t.Fatal("wrapped store lost its audit sink")
	}
	if err := sink.SaveAuditLog(context.Background(), store.AuditLog{Action: "read"}); err != nil {
		t.Fatal(err)
	}
	if len(inner.saved) != 1 {
		t.Fatalf("audit entries forwarded = %d, want 1", len(inner.saved))
	}
}
