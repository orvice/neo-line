package sshjob

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	nlssh "github.com/orvice/neo-line/internal/ssh"
	"github.com/orvice/neo-line/internal/ssh/sshtest"
)

type env struct {
	srv    *sshtest.Server
	runner *nlssh.Runner
	store  Store
	mem    *MemoryStore // nil when running against Redis
	mgr    *Manager
	target nlssh.Target
}

func newEnv(t *testing.T, mutate func(*Config)) *env {
	t.Helper()
	mem := NewMemoryStore()
	e := newEnvWithStore(t, mem, mutate)
	e.mem = mem
	return e
}

func newEnvWithStore(t *testing.T, store Store, mutate func(*Config)) *env {
	t.Helper()
	srv := sshtest.Start(t)
	runner, err := nlssh.New(nlssh.Config{KeyPath: srv.KeyPath, InsecureSkipHostKey: true, User: "tester"})
	if err != nil {
		t.Fatalf("ssh.New: %v", err)
	}
	e := &env{srv: srv, runner: runner, store: store, target: nlssh.Target{Host: "127.0.0.1", Port: srv.Port}}
	e.mgr = e.newManager(t, "inst-a", mutate)
	return e
}

// newManager builds another replica sharing the same store and SSH backend.
func (e *env) newManager(t *testing.T, instance string, mutate func(*Config)) *Manager {
	t.Helper()
	cfg := Config{HeartbeatInterval: 50 * time.Millisecond, CancelWait: 3 * time.Second, InstanceID: instance}
	if mutate != nil {
		mutate(&cfg)
	}
	m := NewManager(e.store, e.runner, cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		m.Shutdown(ctx)
	})
	return m
}

func (e *env) start(t *testing.T, m *Manager, command string, mutate func(*StartRequest)) Snapshot {
	t.Helper()
	req := StartRequest{ServerID: "srv-1", Target: e.target, Command: command}
	if mutate != nil {
		mutate(&req)
	}
	snap, err := m.Start(t.Context(), req)
	if err != nil {
		t.Fatalf("Start(%q): %v", command, err)
	}
	return snap
}

func waitStatus(t *testing.T, m *Manager, id string, want Status) Snapshot {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		snap, err := m.Get(t.Context(), id, "", 0, 0)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if snap.Meta.Status == want {
			return snap
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s status = %s, want %s", id, snap.Meta.Status, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStartWithWaitReturnsFastCommandInOneCall(t *testing.T) {
	e := newEnv(t, nil)
	snap := e.start(t, e.mgr, "out hello; err warn", func(r *StartRequest) { r.Wait = 5 * time.Second })
	if snap.Meta.Status != StatusSucceeded || snap.Meta.ExitCode != 0 {
		t.Fatalf("status = %s exit = %d, error = %q", snap.Meta.Status, snap.Meta.ExitCode, snap.Meta.Error)
	}
	if snap.Stdout != "hello\n" || snap.Stderr != "warn\n" {
		t.Fatalf("stdout=%q stderr=%q", snap.Stdout, snap.Stderr)
	}
	if snap.Meta.JobID == "" || snap.Meta.Host != "127.0.0.1" || snap.Meta.FinishedAt.IsZero() || snap.NextCursor == "" || snap.HasMore {
		t.Fatalf("snapshot = %+v", snap)
	}
}

func TestStartWithWaitFallsBackToRunning(t *testing.T) {
	e := newEnv(t, nil)
	start := time.Now()
	snap := e.start(t, e.mgr, "out early; sleep 10s", func(r *StartRequest) { r.Wait = 300 * time.Millisecond })
	if snap.Meta.Status != StatusRunning {
		t.Fatalf("status = %s, want running", snap.Meta.Status)
	}
	if d := time.Since(start); d < 250*time.Millisecond || d > 3*time.Second {
		t.Fatalf("Start waited %s", d)
	}
	if snap.Stdout != "early\n" {
		t.Fatalf("stdout = %q, want the first batch of output", snap.Stdout)
	}
}

func TestStartWithoutWaitReturnsImmediatelyAndOutputIsIncremental(t *testing.T) {
	e := newEnv(t, nil)
	snap := e.start(t, e.mgr, "out one; sleep 200ms; out two; sleep 200ms; err three", nil)
	if snap.Meta.Status != StatusRunning {
		t.Fatalf("status = %s, want running", snap.Meta.Status)
	}
	var stdout, stderr strings.Builder
	stdout.WriteString(snap.Stdout)
	stderr.WriteString(snap.Stderr)
	cursor := snap.NextCursor
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, err := e.mgr.Get(t.Context(), snap.Meta.JobID, cursor, 5*time.Second, 0)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		stdout.WriteString(got.Stdout)
		stderr.WriteString(got.Stderr)
		cursor = got.NextCursor
		if got.Meta.Status.Terminal() && !got.HasMore {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not finish")
		}
	}
	if stdout.String() != "one\ntwo\n" || stderr.String() != "three\n" {
		t.Fatalf("stdout=%q stderr=%q (cursor continuity broken)", stdout.String(), stderr.String())
	}
	again, err := e.mgr.Get(t.Context(), snap.Meta.JobID, cursor, 0, 0)
	if err != nil || again.Stdout != "" || again.Stderr != "" {
		t.Fatalf("re-read at end = %+v, %v; want no duplicate output", again, err)
	}
	full, _ := e.mgr.Get(t.Context(), snap.Meta.JobID, "", 0, 0)
	if full.Stdout != "one\ntwo\n" || full.Stderr != "three\n" {
		t.Fatalf("full re-read stdout=%q stderr=%q", full.Stdout, full.Stderr)
	}
}

func TestLongPollWakesOnNewOutput(t *testing.T) {
	e := newEnv(t, nil)
	snap := e.start(t, e.mgr, "sleep 300ms; out ping; sleep 10s", nil)
	start := time.Now()
	got, err := e.mgr.Get(t.Context(), snap.Meta.JobID, snap.NextCursor, 10*time.Second, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got.Stdout != "ping\n" || got.Meta.Status != StatusRunning {
		t.Fatalf("got stdout=%q status=%s", got.Stdout, got.Meta.Status)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("long poll returned after %s, want prompt wake-up", d)
	}
}

func TestLongPollWakesOnTerminalState(t *testing.T) {
	e := newEnv(t, nil)
	snap := e.start(t, e.mgr, "sleep 300ms", nil)
	start := time.Now()
	got, err := e.mgr.Get(t.Context(), snap.Meta.JobID, snap.NextCursor, 10*time.Second, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got.Meta.Status != StatusSucceeded {
		t.Fatalf("status = %s, want succeeded", got.Meta.Status)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("long poll returned after %s", d)
	}
}

func TestLongPollReturnsAfterWaitWhenIdle(t *testing.T) {
	e := newEnv(t, nil)
	snap := e.start(t, e.mgr, "sleep 10s", nil)
	start := time.Now()
	got, err := e.mgr.Get(t.Context(), snap.Meta.JobID, snap.NextCursor, 300*time.Millisecond, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got.Meta.Status != StatusRunning || got.Stdout != "" {
		t.Fatalf("got %+v", got)
	}
	if d := time.Since(start); d < 250*time.Millisecond || d > 3*time.Second {
		t.Fatalf("idle long poll took %s", d)
	}
	if got.NextCursor != snap.NextCursor {
		t.Fatalf("cursor moved without output: %q -> %q", snap.NextCursor, got.NextCursor)
	}
}

func TestNonZeroExitIsFailed(t *testing.T) {
	e := newEnv(t, nil)
	snap := e.start(t, e.mgr, "err bad; exit 3", func(r *StartRequest) { r.Wait = 5 * time.Second })
	if snap.Meta.Status != StatusFailed || snap.Meta.ExitCode != 3 || snap.Meta.Error == "" {
		t.Fatalf("meta = %+v", snap.Meta)
	}
	if snap.Stderr != "bad\n" {
		t.Fatalf("stderr = %q", snap.Stderr)
	}
}

func TestConnectionFailureIsFailed(t *testing.T) {
	e := newEnv(t, nil)
	snap := e.start(t, e.mgr, "true", func(r *StartRequest) {
		r.Target = nlssh.Target{Host: "127.0.0.1", Port: 1}
		r.Wait = 10 * time.Second
	})
	if snap.Meta.Status != StatusFailed || snap.Meta.Error == "" {
		t.Fatalf("meta = %+v, want failed with error", snap.Meta)
	}
}

func TestTimeoutAbortsRemoteCommand(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.DefaultTimeout = 300 * time.Millisecond })
	snap := e.start(t, e.mgr, "out begin; sleep 30s", nil)
	got := waitStatus(t, e.mgr, snap.Meta.JobID, StatusTimedOut)
	if got.Meta.Error == "" || got.Stdout != "begin\n" {
		t.Fatalf("got = %+v", got)
	}
	waitFor(t, func() bool { return len(e.srv.Aborted()) == 1 }, "remote command aborted")
}

func TestExplicitTimeoutSeconds(t *testing.T) {
	e := newEnv(t, nil)
	snap := e.start(t, e.mgr, "sleep 30s", func(r *StartRequest) { r.Timeout = time.Second })
	if snap.Meta.TimeoutSeconds != 1 {
		t.Fatalf("timeout_seconds = %d", snap.Meta.TimeoutSeconds)
	}
	waitStatus(t, e.mgr, snap.Meta.JobID, StatusTimedOut)
}

func TestCancelRunningJobIsIdempotent(t *testing.T) {
	e := newEnv(t, nil)
	snap := e.start(t, e.mgr, "out up; sleep 30s", nil)
	waitFor(t, func() bool { return len(e.srv.Started()) == 1 }, "command started")
	res, err := e.mgr.Cancel(t.Context(), snap.Meta.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusCanceled || !res.Canceled {
		t.Fatalf("Cancel = %+v", res)
	}
	waitFor(t, func() bool { return len(e.srv.Aborted()) == 1 }, "remote command aborted")

	again, err := e.mgr.Cancel(t.Context(), snap.Meta.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if again.Status != StatusCanceled || again.Canceled {
		t.Fatalf("second Cancel = %+v, want status canceled with canceled=false", again)
	}
}

func TestCancelFinishedJobKeepsTerminalState(t *testing.T) {
	e := newEnv(t, nil)
	snap := e.start(t, e.mgr, "out done; exit 2", func(r *StartRequest) { r.Wait = 5 * time.Second })
	res, err := e.mgr.Cancel(t.Context(), snap.Meta.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusFailed || res.Canceled {
		t.Fatalf("Cancel = %+v", res)
	}
	got, _ := e.mgr.Get(t.Context(), snap.Meta.JobID, "", 0, 0)
	if got.Meta.Status != StatusFailed || got.Meta.ExitCode != 2 {
		t.Fatalf("terminal state was overwritten: %+v", got.Meta)
	}
}

func TestUnknownJobErrors(t *testing.T) {
	e := newEnv(t, nil)
	if _, err := e.mgr.Get(t.Context(), "nope", "", 0, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get error = %v, want ErrNotFound", err)
	}
	if _, err := e.mgr.Cancel(t.Context(), "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Cancel error = %v, want ErrNotFound", err)
	}
}

func TestOutputCapTruncatesButCommandCompletes(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.MaxOutputBytes = 40 << 10 })
	snap := e.start(t, e.mgr, "big 200000; out tail", func(r *StartRequest) { r.Wait = 10 * time.Second })
	if snap.Meta.Status != StatusSucceeded {
		t.Fatalf("status = %s, want succeeded despite truncation", snap.Meta.Status)
	}
	if !snap.Meta.Truncated {
		t.Fatal("truncated flag not set")
	}
	var total int
	cursor := ""
	for {
		got, err := e.mgr.Get(t.Context(), snap.Meta.JobID, cursor, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		total += len(got.Stdout)
		cursor = got.NextCursor
		if !got.HasMore {
			break
		}
	}
	if total != 40<<10 {
		t.Fatalf("stored %d bytes, want exactly the cap %d", total, 40<<10)
	}
	if snap.Meta.StdoutBytes != 40<<10 {
		t.Fatalf("stdout_bytes = %d", snap.Meta.StdoutBytes)
	}
}

func TestReadsArePagedByMaxBytes(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.ChunkBytes = 1024 })
	snap := e.start(t, e.mgr, "big 10000", func(r *StartRequest) { r.Wait = 10 * time.Second })
	got, err := e.mgr.Get(t.Context(), snap.Meta.JobID, "", 0, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if !got.HasMore || len(got.Stdout) != 4096 {
		t.Fatalf("first page: has_more=%v bytes=%d", got.HasMore, len(got.Stdout))
	}
	total := len(got.Stdout)
	cursor := got.NextCursor
	for got.HasMore {
		got, err = e.mgr.Get(t.Context(), snap.Meta.JobID, cursor, 0, 4096)
		if err != nil {
			t.Fatal(err)
		}
		total += len(got.Stdout)
		cursor = got.NextCursor
	}
	if total != 10000 {
		t.Fatalf("paged total = %d, want 10000", total)
	}
}

func TestPerServerConcurrencyLimit(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.MaxActivePerServer = 2 })
	a := e.start(t, e.mgr, "sleep 30s", nil)
	e.start(t, e.mgr, "sleep 30s", nil)
	_, err := e.mgr.Start(t.Context(), StartRequest{ServerID: "srv-1", Target: e.target, Command: "true"})
	if !errors.Is(err, ErrTooManyJobs) {
		t.Fatalf("third Start error = %v, want ErrTooManyJobs", err)
	}
	// A different server has its own budget.
	other, err := e.mgr.Start(t.Context(), StartRequest{ServerID: "srv-2", Target: e.target, Command: "out hi", Wait: 5 * time.Second})
	if err != nil || other.Meta.Status != StatusSucceeded {
		t.Fatalf("other server Start = %+v, %v", other.Meta, err)
	}
	if _, err := e.mgr.Cancel(t.Context(), a.Meta.JobID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.mgr.Start(t.Context(), StartRequest{ServerID: "srv-1", Target: e.target, Command: "true", Wait: 5 * time.Second}); err != nil {
		t.Fatalf("Start after a slot was freed: %v", err)
	}
}

func TestStaleHeartbeatIsReportedLostAndSlotReclaimed(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.MaxActivePerServer = 1; c.LostAfter = time.Second })
	stale := newMeta("srv-1")
	stale.OwnerInstance = "crashed-instance"
	stale.HeartbeatAt = time.Now().Add(-time.Minute)
	if err := e.store.Create(t.Context(), stale, 1); err != nil {
		t.Fatal(err)
	}
	got, err := e.mgr.Get(t.Context(), stale.JobID, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got.Meta.Status != StatusLost || got.Meta.Error == "" {
		t.Fatalf("meta = %+v, want lost", got.Meta)
	}

	// A second crashed job still occupying the only slot must not block new work.
	stale2 := newMeta("srv-1")
	stale2.HeartbeatAt = time.Now().Add(-time.Minute)
	if err := e.store.Create(t.Context(), stale2, 1); err != nil {
		t.Fatal(err)
	}
	snap := e.start(t, e.mgr, "out ok", func(r *StartRequest) { r.Wait = 5 * time.Second })
	if snap.Meta.Status != StatusSucceeded {
		t.Fatalf("status = %s", snap.Meta.Status)
	}
	if after, _ := e.mgr.Get(t.Context(), stale2.JobID, "", 0, 0); after.Meta.Status != StatusLost {
		t.Fatalf("reclaimed job status = %s, want lost", after.Meta.Status)
	}
}

func TestLiveJobIsNotMarkedLost(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.LostAfter = 200 * time.Millisecond })
	snap := e.start(t, e.mgr, "sleep 1s; out alive", func(r *StartRequest) { r.Wait = 10 * time.Second })
	if snap.Meta.Status != StatusSucceeded {
		t.Fatalf("status = %s (%s), want succeeded: heartbeats must keep it alive", snap.Meta.Status, snap.Meta.Error)
	}
}

func TestShutdownAbortsOwnedJobsAsLost(t *testing.T) {
	e := newEnv(t, nil)
	snap := e.start(t, e.mgr, "out up; sleep 30s", nil)
	waitFor(t, func() bool { return len(e.srv.Started()) == 1 }, "command started")

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	e.mgr.Shutdown(ctx)

	other := e.newManager(t, "inst-b", nil)
	got, err := other.Get(t.Context(), snap.Meta.JobID, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got.Meta.Status != StatusLost {
		t.Fatalf("status = %s, want lost", got.Meta.Status)
	}
	waitFor(t, func() bool { return len(e.srv.Aborted()) == 1 }, "remote command aborted")

	_, err = e.mgr.Start(t.Context(), StartRequest{ServerID: "srv-1", Target: e.target, Command: "true"})
	if !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("Start after shutdown error = %v, want ErrShuttingDown", err)
	}
}

func TestOtherReplicaReadsOutputAndCancels(t *testing.T) {
	e := newEnv(t, nil)
	a := e.mgr
	b := e.newManager(t, "inst-b", nil)

	snap := e.start(t, a, "out from-a; sleep 30s", nil)
	got, err := b.Get(t.Context(), snap.Meta.JobID, "", 5*time.Second, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got.Stdout != "from-a\n" || got.Meta.Status != StatusRunning {
		t.Fatalf("replica B saw stdout=%q status=%s", got.Stdout, got.Meta.Status)
	}

	res, err := b.Cancel(t.Context(), snap.Meta.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusCanceled || !res.Canceled {
		t.Fatalf("cross-instance Cancel = %+v", res)
	}
	waitFor(t, func() bool { return len(e.srv.Aborted()) == 1 }, "remote command aborted by owner")
}

func TestListFiltersAndOrders(t *testing.T) {
	e := newEnv(t, nil)
	first := e.start(t, e.mgr, "out a", func(r *StartRequest) { r.Wait = 5 * time.Second })
	time.Sleep(5 * time.Millisecond)
	second := e.start(t, e.mgr, "sleep 30s", nil)
	third := e.start(t, e.mgr, "out c", func(r *StartRequest) { r.ServerID = "srv-2"; r.Wait = 5 * time.Second })

	all, err := e.mgr.List(t.Context(), ListRequest{})
	if err != nil || len(all) != 3 {
		t.Fatalf("List = %d items, %v", len(all), err)
	}
	if all[0].JobID != third.Meta.JobID || all[1].JobID != second.Meta.JobID || all[2].JobID != first.Meta.JobID {
		t.Fatalf("order = %v", []string{all[0].JobID, all[1].JobID, all[2].JobID})
	}
	byServer, _ := e.mgr.List(t.Context(), ListRequest{ServerID: "srv-1"})
	if len(byServer) != 2 {
		t.Fatalf("server filter returned %d", len(byServer))
	}
	running, _ := e.mgr.List(t.Context(), ListRequest{Status: StatusRunning})
	if len(running) != 1 || running[0].JobID != second.Meta.JobID {
		t.Fatalf("status filter = %+v", running)
	}
	limited, _ := e.mgr.List(t.Context(), ListRequest{Limit: 2})
	if len(limited) != 2 {
		t.Fatalf("limit returned %d", len(limited))
	}
	// Expired records drop out of listings.
	e.mem.Expire(first.Meta.JobID)
	if after, _ := e.mgr.List(t.Context(), ListRequest{ServerID: "srv-1"}); len(after) != 1 {
		t.Fatalf("after expiry List = %d", len(after))
	}
}

func TestInvalidArguments(t *testing.T) {
	e := newEnv(t, nil)
	cases := map[string]func() error{
		"blank command": func() error {
			_, err := e.mgr.Start(t.Context(), StartRequest{ServerID: "s", Target: e.target, Command: "  \n"})
			return err
		},
		"no server": func() error {
			_, err := e.mgr.Start(t.Context(), StartRequest{Target: e.target, Command: "true"})
			return err
		},
		"timeout too big": func() error {
			_, err := e.mgr.Start(t.Context(), StartRequest{ServerID: "s", Target: e.target, Command: "true", Timeout: 2 * time.Hour})
			return err
		},
		"negative timeout": func() error {
			_, err := e.mgr.Start(t.Context(), StartRequest{ServerID: "s", Target: e.target, Command: "true", Timeout: -time.Second})
			return err
		},
		"wait too big": func() error {
			_, err := e.mgr.Start(t.Context(), StartRequest{ServerID: "s", Target: e.target, Command: "true", Wait: time.Minute})
			return err
		},
		"get wait too big": func() error { _, err := e.mgr.Get(t.Context(), "id", "", time.Minute, 0); return err },
		"bad cursor":       func() error { _, err := e.mgr.Get(t.Context(), "id", "$", 0, 0); return err },
		"max_bytes big":    func() error { _, err := e.mgr.Get(t.Context(), "id", "", 0, 1<<20); return err },
		"no job id":        func() error { _, err := e.mgr.Get(t.Context(), "", "", 0, 0); return err },
		"cancel no id":     func() error { _, err := e.mgr.Cancel(t.Context(), ""); return err },
		"bad status":       func() error { _, err := e.mgr.List(t.Context(), ListRequest{Status: "weird"}); return err },
		"bad limit":        func() error { _, err := e.mgr.List(t.Context(), ListRequest{Limit: 101}); return err },
	}
	for name, fn := range cases {
		if err := fn(); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%s: error = %v, want ErrInvalidArgument", name, err)
		}
	}
	if len(e.srv.Started()) != 0 {
		t.Fatalf("invalid requests reached the SSH server: %v", e.srv.Started())
	}
}

func TestStoreOutageFailsFast(t *testing.T) {
	e := newEnv(t, nil)
	e.mem.SetFailure(errors.New("connection refused"))
	start := time.Now()
	_, err := e.mgr.Start(t.Context(), StartRequest{ServerID: "srv-1", Target: e.target, Command: "true"})
	if !errors.Is(err, ErrStoreUnavailable) {
		t.Fatalf("Start error = %v, want ErrStoreUnavailable", err)
	}
	if _, err := e.mgr.Get(t.Context(), "x", "", 0, 0); !errors.Is(err, ErrStoreUnavailable) {
		t.Fatalf("Get error = %v, want ErrStoreUnavailable", err)
	}
	if _, err := e.mgr.List(t.Context(), ListRequest{}); !errors.Is(err, ErrStoreUnavailable) {
		t.Fatalf("List error = %v, want ErrStoreUnavailable", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("outage took %s to surface", time.Since(start))
	}
	if len(e.srv.Started()) != 0 {
		t.Fatal("a command was started without a store")
	}
}

func TestLongCommandTextIsTruncatedInMeta(t *testing.T) {
	e := newEnv(t, nil)
	long := "out " + strings.Repeat("a", 5000)
	snap := e.start(t, e.mgr, long, func(r *StartRequest) { r.Wait = 5 * time.Second })
	if !strings.HasSuffix(snap.Meta.Command, "…") || len(snap.Meta.Command) > 2010 {
		t.Fatalf("command not truncated: %d bytes", len(snap.Meta.Command))
	}
	if snap.Meta.Status != StatusSucceeded || len(snap.Stdout) != 5001 {
		t.Fatalf("the full command must still run: status=%s stdout=%d", snap.Meta.Status, len(snap.Stdout))
	}
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
