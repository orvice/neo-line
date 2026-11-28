package sshjob

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// storeFactory returns a fresh, isolated Store for one test.
type storeFactory func(t *testing.T) Store

func TestMemoryStoreContract(t *testing.T) {
	runStoreContract(t, func(*testing.T) Store { return NewMemoryStore() })
}

// TestRedisStoreContract runs the same behavioural contract against Redis. It
// is skipped unless TEST_REDIS_ADDR points at a reachable instance.
func TestRedisStoreContract(t *testing.T) {
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR not set")
	}
	runStoreContract(t, func(t *testing.T) Store {
		rdb := redis.NewClient(&redis.Options{Addr: addr})
		t.Cleanup(func() { _ = rdb.Close() })
		if err := rdb.Ping(t.Context()).Err(); err != nil {
			t.Fatalf("ping redis: %v", err)
		}
		return NewRedisStore(rdb, RedisStoreOptions{})
	})
}

func newMeta(server string) Meta {
	now := time.Now().UTC().Truncate(time.Millisecond)
	return Meta{
		JobID: uuid.NewString(), ServerID: server, Host: "10.0.0.1", Command: "uptime",
		Status: StatusRunning, OwnerInstance: "inst-a", CreatedAt: now, StartedAt: now,
		HeartbeatAt: now, TimeoutSeconds: 60,
	}
}

func runStoreContract(t *testing.T, newStore storeFactory) {
	ctx := t.Context()

	t.Run("create and get", func(t *testing.T) {
		s := newStore(t)
		m := newMeta("srv-" + uuid.NewString())
		if err := s.Create(ctx, m, 4); err != nil {
			t.Fatalf("Create: %v", err)
		}
		got, err := s.GetMeta(ctx, m.JobID)
		if err != nil {
			t.Fatalf("GetMeta: %v", err)
		}
		if got.JobID != m.JobID || got.ServerID != m.ServerID || got.Host != m.Host || got.Command != m.Command ||
			got.Status != StatusRunning || got.OwnerInstance != "inst-a" || got.TimeoutSeconds != 60 ||
			!got.CreatedAt.Equal(m.CreatedAt) {
			t.Fatalf("GetMeta = %+v, want %+v", got, m)
		}
		if _, err := s.GetMeta(ctx, uuid.NewString()); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetMeta(missing) error = %v, want ErrNotFound", err)
		}
	})

	t.Run("per-server concurrency limit", func(t *testing.T) {
		s := newStore(t)
		server := "srv-" + uuid.NewString()
		var first Meta
		for i := 0; i < 2; i++ {
			m := newMeta(server)
			if i == 0 {
				first = m
			}
			if err := s.Create(ctx, m, 2); err != nil {
				t.Fatalf("Create #%d: %v", i, err)
			}
		}
		if err := s.Create(ctx, newMeta(server), 2); !errors.Is(err, ErrTooManyJobs) {
			t.Fatalf("Create over limit error = %v, want ErrTooManyJobs", err)
		}
		if err := s.Create(ctx, newMeta("srv-"+uuid.NewString()), 2); err != nil {
			t.Fatalf("other server must not be limited: %v", err)
		}
		if ok, err := s.Finish(ctx, first.JobID, Final{Status: StatusSucceeded, FinishedAt: time.Now()}); err != nil || !ok {
			t.Fatalf("Finish = %v, %v", ok, err)
		}
		if err := s.Create(ctx, newMeta(server), 2); err != nil {
			t.Fatalf("Create after a slot was released: %v", err)
		}
	})

	t.Run("incremental output with cursors", func(t *testing.T) {
		s := newStore(t)
		m := newMeta("srv-" + uuid.NewString())
		if err := s.Create(ctx, m, 4); err != nil {
			t.Fatal(err)
		}
		entries, more, err := s.ReadOutput(ctx, m.JobID, "", 10, 0)
		if err != nil || len(entries) != 0 || more {
			t.Fatalf("empty read = %v, %v, %v", entries, more, err)
		}
		for _, c := range []struct{ stream, data string }{{StreamStdout, "a"}, {StreamStderr, "b"}, {StreamStdout, "c"}} {
			if err := s.AppendOutput(ctx, m.JobID, c.stream, []byte(c.data)); err != nil {
				t.Fatalf("AppendOutput: %v", err)
			}
		}
		entries, more, err = s.ReadOutput(ctx, m.JobID, "", 2, 0)
		if err != nil || len(entries) != 2 || !more {
			t.Fatalf("limited read = %d entries, more=%v, err=%v", len(entries), more, err)
		}
		if entries[0].Stream != StreamStdout || string(entries[0].Data) != "a" || entries[1].Stream != StreamStderr || string(entries[1].Data) != "b" {
			t.Fatalf("entries = %+v", entries)
		}
		rest, more, err := s.ReadOutput(ctx, m.JobID, entries[1].ID, 10, 0)
		if err != nil || more || len(rest) != 1 || string(rest[0].Data) != "c" {
			t.Fatalf("read after cursor = %+v, more=%v, err=%v", rest, more, err)
		}
		none, _, err := s.ReadOutput(ctx, m.JobID, rest[0].ID, 10, 0)
		if err != nil || len(none) != 0 {
			t.Fatalf("read at end = %+v, %v", none, err)
		}
	})

	t.Run("blocking read wakes on append and times out", func(t *testing.T) {
		s := newStore(t)
		m := newMeta("srv-" + uuid.NewString())
		if err := s.Create(ctx, m, 4); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		entries, _, err := s.ReadOutput(ctx, m.JobID, "", 10, 150*time.Millisecond)
		if err != nil || len(entries) != 0 {
			t.Fatalf("idle blocking read = %+v, %v", entries, err)
		}
		if time.Since(start) < 100*time.Millisecond {
			t.Fatalf("blocking read returned after %s, want it to wait", time.Since(start))
		}

		go func() {
			time.Sleep(100 * time.Millisecond)
			_ = s.AppendOutput(context.Background(), m.JobID, StreamStdout, []byte("late"))
		}()
		start = time.Now()
		entries, _, err = s.ReadOutput(ctx, m.JobID, "", 10, 5*time.Second)
		if err != nil || len(entries) != 1 || string(entries[0].Data) != "late" {
			t.Fatalf("woken read = %+v, %v", entries, err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("read was not woken promptly: %s", time.Since(start))
		}
	})

	t.Run("finish is terminal, wakes readers and never overwrites", func(t *testing.T) {
		s := newStore(t)
		m := newMeta("srv-" + uuid.NewString())
		if err := s.Create(ctx, m, 4); err != nil {
			t.Fatal(err)
		}
		woke := make(chan []Entry, 1)
		go func() {
			entries, _, _ := s.ReadOutput(context.Background(), m.JobID, "", 10, 5*time.Second)
			woke <- entries
		}()
		time.Sleep(100 * time.Millisecond)
		fin := time.Now().UTC().Truncate(time.Millisecond)
		ok, err := s.Finish(ctx, m.JobID, Final{Status: StatusFailed, ExitCode: 7, Error: "boom", FinishedAt: fin, StdoutBytes: 10, StderrBytes: 2, Truncated: true})
		if err != nil || !ok {
			t.Fatalf("Finish = %v, %v", ok, err)
		}
		select {
		case entries := <-woke:
			if len(entries) == 0 {
				t.Fatal("blocked reader woke without an entry")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("finish did not wake the blocked reader")
		}
		ok, err = s.Finish(ctx, m.JobID, Final{Status: StatusCanceled, ExitCode: -1, FinishedAt: time.Now()})
		if err != nil || ok {
			t.Fatalf("second Finish = %v, %v, want false", ok, err)
		}
		got, err := s.GetMeta(ctx, m.JobID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != StatusFailed || got.ExitCode != 7 || got.Error != "boom" || got.StdoutBytes != 10 || got.StderrBytes != 2 || !got.Truncated || !got.FinishedAt.Equal(fin) {
			t.Fatalf("meta after finish = %+v", got)
		}
		if ok, err := s.Finish(ctx, uuid.NewString(), Final{Status: StatusSucceeded}); err != nil || ok {
			t.Fatalf("Finish(missing) = %v, %v", ok, err)
		}
	})

	t.Run("heartbeat and cancel request", func(t *testing.T) {
		s := newStore(t)
		m := newMeta("srv-" + uuid.NewString())
		if err := s.Create(ctx, m, 4); err != nil {
			t.Fatal(err)
		}
		at := m.HeartbeatAt.Add(5 * time.Second)
		state, err := s.Heartbeat(ctx, m.JobID, at, Counters{StdoutBytes: 5, StderrBytes: 1, Truncated: true})
		if err != nil || state != HeartbeatOK {
			t.Fatalf("Heartbeat = %v, %v", state, err)
		}
		got, _ := s.GetMeta(ctx, m.JobID)
		if !got.HeartbeatAt.Equal(at) || got.StdoutBytes != 5 || got.StderrBytes != 1 || !got.Truncated {
			t.Fatalf("meta after heartbeat = %+v", got)
		}
		found, err := s.RequestCancel(ctx, m.JobID)
		if err != nil || !found {
			t.Fatalf("RequestCancel = %v, %v", found, err)
		}
		if state, _ := s.Heartbeat(ctx, m.JobID, at, Counters{}); state != HeartbeatCancel {
			t.Fatalf("Heartbeat after cancel request = %v, want HeartbeatCancel", state)
		}
		if _, err := s.Finish(ctx, m.JobID, Final{Status: StatusCanceled, FinishedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if state, _ := s.Heartbeat(ctx, m.JobID, at, Counters{}); state != HeartbeatGone {
			t.Fatalf("Heartbeat after finish = %v, want HeartbeatGone", state)
		}
		if found, err := s.RequestCancel(ctx, uuid.NewString()); err != nil || found {
			t.Fatalf("RequestCancel(missing) = %v, %v", found, err)
		}
	})

	t.Run("cancel notification reaches subscriber", func(t *testing.T) {
		s := newStore(t)
		m := newMeta("srv-" + uuid.NewString())
		if err := s.Create(ctx, m, 4); err != nil {
			t.Fatal(err)
		}
		ch, release, err := s.SubscribeCancel(ctx, m.JobID)
		if err != nil {
			t.Fatalf("SubscribeCancel: %v", err)
		}
		defer release()
		if _, err := s.RequestCancel(ctx, m.JobID); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatal("no cancel notification delivered")
		}
	})

	t.Run("active jobs and manual release", func(t *testing.T) {
		s := newStore(t)
		server := "srv-" + uuid.NewString()
		m := newMeta(server)
		if err := s.Create(ctx, m, 4); err != nil {
			t.Fatal(err)
		}
		ids, err := s.ActiveJobs(ctx, server)
		if err != nil || len(ids) != 1 || ids[0] != m.JobID {
			t.Fatalf("ActiveJobs = %v, %v", ids, err)
		}
		if err := s.ReleaseActive(ctx, server, m.JobID); err != nil {
			t.Fatal(err)
		}
		if ids, _ := s.ActiveJobs(ctx, server); len(ids) != 0 {
			t.Fatalf("ActiveJobs after release = %v", ids)
		}
	})

	t.Run("list newest first with server filter and paging", func(t *testing.T) {
		s := newStore(t)
		serverA, serverB := "srv-"+uuid.NewString(), "srv-"+uuid.NewString()
		var idsA []string
		base := time.Now().UTC().Truncate(time.Millisecond)
		for i := 0; i < 3; i++ {
			m := newMeta(serverA)
			m.CreatedAt = base.Add(time.Duration(i) * time.Second)
			if err := s.Create(ctx, m, 10); err != nil {
				t.Fatal(err)
			}
			idsA = append(idsA, m.JobID)
		}
		mb := newMeta(serverB)
		mb.CreatedAt = base.Add(10 * time.Second)
		if err := s.Create(ctx, mb, 10); err != nil {
			t.Fatal(err)
		}
		got, err := s.ListIDs(ctx, serverA, 0, 10)
		if err != nil || len(got) != 3 || got[0] != idsA[2] || got[1] != idsA[1] || got[2] != idsA[0] {
			t.Fatalf("ListIDs(serverA) = %v, %v; want newest first %v", got, err, idsA)
		}
		page, err := s.ListIDs(ctx, serverA, 1, 1)
		if err != nil || len(page) != 1 || page[0] != idsA[1] {
			t.Fatalf("ListIDs page = %v, %v", page, err)
		}
		all, err := s.ListIDs(ctx, "", 0, 1)
		if err != nil || len(all) != 1 || all[0] != mb.JobID {
			t.Fatalf("ListIDs(global newest) = %v, %v; want %s", all, err, mb.JobID)
		}
		if got, _ := s.ListIDs(ctx, serverA, 5, 10); len(got) != 0 {
			t.Fatalf("ListIDs beyond end = %v", got)
		}
	})
}
