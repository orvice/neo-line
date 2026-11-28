package sshjob

import (
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Redis-specific behaviour (key layout, TTLs, index cleanup). Skipped unless
// TEST_REDIS_ADDR is set.
func TestRedisStoreRetentionAndIndexCleanup(t *testing.T) {
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR not set")
	}
	ctx := t.Context()
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = rdb.Close() })
	s := NewRedisStore(rdb, RedisStoreOptions{})

	server := "srv-" + uuid.NewString()
	m := newMeta(server)
	m.TimeoutSeconds = 120
	if err := s.Create(ctx, m, 4); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendOutput(ctx, m.JobID, StreamStdout, []byte("x")); err != nil {
		t.Fatal(err)
	}

	// While running the safety TTL is timeout + retention for meta.
	ttl := rdb.TTL(ctx, metaKey(m.JobID)).Val()
	if want := 120*time.Second + 24*time.Hour; ttl <= 0 || ttl > want {
		t.Fatalf("running meta TTL = %s, want within (0, %s]", ttl, want)
	}
	if ttl := rdb.TTL(ctx, outKey(m.JobID)).Val(); ttl <= 0 {
		t.Fatalf("running output TTL = %s, want > 0", ttl)
	}

	if ok, err := s.Finish(ctx, m.JobID, Final{Status: StatusSucceeded, FinishedAt: time.Now()}); err != nil || !ok {
		t.Fatalf("Finish = %v, %v", ok, err)
	}
	for _, key := range []string{metaKey(m.JobID), outKey(m.JobID)} {
		if ttl := rdb.TTL(ctx, key).Val(); ttl <= 0 || ttl > 24*time.Hour {
			t.Fatalf("TTL of %s after finish = %s, want within (0, 24h]", key, ttl)
		}
	}
	if n := rdb.HLen(ctx, activeKey(server)).Val(); n != 0 {
		t.Fatalf("active slots after finish = %d", n)
	}

	// An expired record disappears from listings and is pruned lazily.
	rdb.Del(ctx, metaKey(m.JobID))
	ids, err := s.ListIDs(ctx, server, 0, 10)
	if err != nil || len(ids) != 0 {
		t.Fatalf("ListIDs after expiry = %v, %v", ids, err)
	}
	if n := rdb.ZCard(ctx, serverIndexKey(server)).Val(); n != 0 {
		t.Fatalf("server index still holds %d expired members", n)
	}
}

// TestManagerOverRedis drives the manager end to end on the Redis store with
// two replicas: output streaming, cross-replica cancel and terminal states.
func TestManagerOverRedis(t *testing.T) {
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = rdb.Close() })
	e := newEnvWithStore(t, NewRedisStore(rdb, RedisStoreOptions{}), nil)
	server := "srv-" + uuid.NewString()
	b := e.newManager(t, "inst-b", nil)

	fast, err := e.mgr.Start(t.Context(), StartRequest{ServerID: server, Target: e.target, Command: "out hi; err warn; exit 4", Wait: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if fast.Meta.Status != StatusFailed || fast.Meta.ExitCode != 4 || fast.Stdout != "hi\n" || fast.Stderr != "warn\n" {
		t.Fatalf("fast job = %+v stdout=%q stderr=%q", fast.Meta, fast.Stdout, fast.Stderr)
	}

	slow, err := e.mgr.Start(t.Context(), StartRequest{ServerID: server, Target: e.target, Command: "out first; sleep 30s"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := b.Get(t.Context(), slow.Meta.JobID, "", 5*time.Second, 0)
	if err != nil || got.Stdout != "first\n" || got.Meta.Status != StatusRunning {
		t.Fatalf("replica B Get = %+v, %v", got, err)
	}
	waitFor(t, func() bool { return len(e.srv.Started()) == 2 }, "slow command started")
	res, err := b.Cancel(t.Context(), slow.Meta.JobID)
	if err != nil || res.Status != StatusCanceled || !res.Canceled {
		t.Fatalf("cross-replica Cancel = %+v, %v", res, err)
	}
	list, err := b.List(t.Context(), ListRequest{ServerID: server})
	if err != nil || len(list) != 2 || list[0].JobID != slow.Meta.JobID {
		t.Fatalf("List = %+v, %v", list, err)
	}
}
