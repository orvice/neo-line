package iphistory

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/store"
)

// newReplica builds a manager that looks like an independent process: its own
// replica id, its own concurrency budget, and the shared store and resolver.
func newReplica(st Store, resolver DNSResolver, clock Clock, id string) *Manager {
	m := NewManager(st, resolver, Config{})
	m.SetClock(clock)
	m.SetReplicaID(id)
	return m
}

// TestWorkerManyReplicasClaimOneTracker covers scenario 7: several replicas
// polling the same due tracker produce exactly one observation and one history
// row, because the lease admits a single winner.
func TestWorkerManyReplicasClaimOneTracker(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	clock := newFakeClock(fixedNow)

	const replicas = 8
	managers := make([]*Manager, 0, replicas)
	for i := 0; i < replicas; i++ {
		m := newReplica(st, resolver, clock, "replica-"+string(rune('a'+i)))
		claimForTest(m)
		managers = append(managers, m)
	}

	var wg sync.WaitGroup
	for _, m := range managers {
		wg.Add(1)
		go func(m *Manager) {
			defer wg.Done()
			m.pollOnce(context.Background())
		}(m)
	}
	wg.Wait()

	// The polling goroutines are asynchronous; wait for them to settle.
	waitFor(t, 5*time.Second, func() bool {
		return st.tracker("srv_1").LastObservedAt.Equal(fixedNow)
	})

	if st.historyLen() != 1 {
		t.Fatalf("history rows = %d, want 1", st.historyLen())
	}
	if got := resolver.peakConcurrency(); got > 1 {
		t.Fatalf("concurrent lookups peaked at %d, want at most 1", got)
	}
	if got := resolver.callCount("ddns.example.com"); got != 1 {
		t.Fatalf("dns lookups = %d, want 1", got)
	}
	for _, m := range managers {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		m.WaitForInflight(ctx)
		cancel()
	}
}

// TestWorkerSkipsTrackerAlreadyInflight covers the per-replica in-flight guard:
// two polls in a row never start two observations of the same Server.
func TestWorkerSkipsTrackerAlreadyInflight(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	// Hold the lookup so the tracker stays in flight between the two polls.
	resolver.gate = make(chan struct{})
	m := newTestManager(st, resolver, newFakeClock(fixedNow))
	claimForTest(m)

	m.pollOnce(context.Background())
	select {
	case <-resolver.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the first poll did not start a lookup")
	}
	// The second poll must be a no-op while the first is in flight.
	m.pollOnce(context.Background())

	close(resolver.gate)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	m.WaitForInflight(ctx)
	cancel()

	if got := resolver.callCount("ddns.example.com"); got != 1 {
		t.Fatalf("dns lookups = %d, want 1", got)
	}
	if got := resolver.peakConcurrency(); got > 1 {
		t.Fatalf("concurrent lookups peaked at %d, want at most 1", got)
	}
	if st.historyLen() != 1 {
		t.Fatalf("history rows = %d, want 1", st.historyLen())
	}
}

// TestWorkerStopsClaimingOnShutdown covers graceful shutdown: after
// StopClaiming, no new tracker is claimed, while the in-flight observation still
// commits its result.
func TestWorkerStopsClaimingOnShutdown(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	resolver.gate = make(chan struct{})
	clock := newFakeClock(fixedNow)
	m := newTestManager(st, resolver, clock)
	claimForTest(m)

	m.pollOnce(context.Background())
	select {
	case <-resolver.started:
	case <-time.After(5 * time.Second):
		t.Fatal("no lookup started")
	}

	// Shutdown begins while the lookup is still running.
	m.StopClaiming()
	m.pollOnce(context.Background())

	close(resolver.gate)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	m.WaitForInflight(ctx)
	cancel()

	// The in-flight observation still committed, so its result is not lost.
	if st.historyLen() != 1 {
		t.Fatalf("history rows = %d, want the in-flight observation committed", st.historyLen())
	}
	if got := resolver.callCount("ddns.example.com"); got != 1 {
		t.Fatalf("dns lookups = %d, want 1", got)
	}

	// After shutdown no new tracker is claimed.
	m.pollOnce(context.Background())
	if got := resolver.callCount("ddns.example.com"); got != 1 {
		t.Fatalf("a stopped worker still sampled: lookups = %d", got)
	}
}

// TestWorkerWaitsForInflightBeforeReturning covers the teardown contract: the
// wait returns only after the in-flight commit finished.
func TestWorkerWaitsForInflightBeforeReturning(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	resolver.gate = make(chan struct{})
	m := newTestManager(st, resolver, newFakeClock(fixedNow))
	claimForTest(m)

	m.pollOnce(context.Background())
	select {
	case <-resolver.started:
	case <-time.After(5 * time.Second):
		t.Fatal("no lookup started")
	}

	// A short wait times out while the lookup is still blocked.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	m.WaitForInflight(shortCtx)
	shortCancel()
	if !errors.Is(shortCtx.Err(), context.DeadlineExceeded) {
		t.Fatal("expected the short wait to time out")
	}
	if st.historyLen() != 0 {
		t.Fatalf("history rows = %d, want 0 while the lookup is blocked", st.historyLen())
	}

	close(resolver.gate)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	m.WaitForInflight(ctx)
	waitErr := ctx.Err()
	cancel()
	if waitErr != nil {
		t.Fatalf("the wait did not return after the lookup finished: %v", waitErr)
	}
	if st.historyLen() != 1 {
		t.Fatalf("history rows = %d, want 1 after the wait returned", st.historyLen())
	}
}

// TestWorkerStartAndCancelStopsTheLoop covers the background lifecycle: a
// canceled context ends the poll loop and leaves the replica not claiming.
func TestWorkerStartAndCancelStopsTheLoop(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	m := NewManager(st, resolver, Config{PollInterval: 10 * time.Millisecond})
	m.SetClock(newFakeClock(fixedNow))
	m.SetReplicaID("replica-loop")

	ctx, cancel := context.WithCancel(context.Background())
	m.StartBackground(ctx)

	waitFor(t, 5*time.Second, func() bool { return st.historyLen() == 1 })
	if !m.claiming.Load() {
		t.Fatal("the worker must be claiming while it runs")
	}

	cancel()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	m.WaitForInflight(ctx2)
	waitErr := ctx2.Err()
	cancel2()
	if waitErr != nil {
		t.Fatalf("the worker did not stop after the context was canceled: %v", waitErr)
	}
	if m.claiming.Load() {
		t.Fatal("the worker still claims leases after shutdown")
	}
}

// TestWorkerFindDueFailureIsTolerated covers a transient store error: one failed
// poll logs and returns instead of panicking or stopping the loop.
func TestWorkerFindDueFailureIsTolerated(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	st.findErr = errors.New("mongo unavailable")
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	m := newTestManager(st, resolver, newFakeClock(fixedNow))
	claimForTest(m)

	m.pollOnce(context.Background())
	if got := resolver.callCount("ddns.example.com"); got != 0 {
		t.Fatalf("a failed scan still sampled: %d lookups", got)
	}

	// The next poll recovers once the store answers again.
	st.mu.Lock()
	st.findErr = nil
	st.mu.Unlock()
	m.pollOnce(context.Background())
	waitFor(t, 5*time.Second, func() bool { return st.historyLen() == 1 })
}

// TestWorkerConcurrencyLimitSkipsInsteadOfQueueing covers the per-replica
// concurrency budget: with one slot, a second Server is deferred to a later poll
// rather than queued unboundedly.
func TestWorkerConcurrencyLimitSkipsInsteadOfQueueing(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "one.example.com")
	mustPutTracker(st, "srv_2", "two.example.com")
	resolver := newFakeResolver()
	resolver.resolveOK("one.example.com", []string{"192.0.2.10"}, nil, 120)
	resolver.resolveOK("two.example.com", []string{"192.0.2.20"}, nil, 120)
	resolver.gate = make(chan struct{})

	m := NewManager(st, resolver, Config{MaxConcurrent: 1})
	m.SetClock(newFakeClock(fixedNow))
	m.SetReplicaID("replica-limit")
	claimForTest(m)

	m.pollOnce(context.Background())
	select {
	case <-resolver.started:
	case <-time.After(5 * time.Second):
		t.Fatal("no lookup started")
	}
	close(resolver.gate)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	m.WaitForInflight(ctx)
	cancel()

	// One of the two trackers was sampled, the other waits for the next poll.
	if got := resolver.callCount("one.example.com") + resolver.callCount("two.example.com"); got != 1 {
		t.Fatalf("lookups = %d, want exactly 1 under a one-slot budget", got)
	}
}

// TestWorkerDisabledTrackerIsNotSampled covers the enabled gate: the background
// worker ignores a disabled tracker, while a manual refresh still works.
func TestWorkerDisabledTrackerIsNotSampled(t *testing.T) {
	st := newFakeTrackerStore()
	tracker := mustPutTracker(st, "srv_1", "ddns.example.com")
	tracker.Enabled = false
	st.put(tracker)
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	m := newTestManager(st, resolver, newFakeClock(fixedNow))
	claimForTest(m)

	m.pollOnce(context.Background())
	time.Sleep(50 * time.Millisecond)
	if got := resolver.callCount("ddns.example.com"); got != 0 {
		t.Fatalf("a disabled tracker was sampled: %d lookups", got)
	}

	// The manual path is independent of the enabled flag.
	if _, err := m.RefreshServerIP(context.Background(), "srv_1"); err != nil {
		t.Fatalf("manual refresh of a disabled tracker: %v", err)
	}
}

// TestWorkerDueFilterRespectsNextSampleAt covers scheduling: a tracker whose
// next_sample_at is in the future is not sampled yet.
func TestWorkerDueFilterRespectsNextSampleAt(t *testing.T) {
	st := newFakeTrackerStore()
	tracker := mustPutTracker(st, "srv_1", "ddns.example.com")
	tracker.NextSampleAt = fixedNow.Add(2 * time.Minute)
	st.put(tracker)
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	clock := newFakeClock(fixedNow)
	m := newTestManager(st, resolver, clock)
	claimForTest(m)

	m.pollOnce(context.Background())
	time.Sleep(50 * time.Millisecond)
	if got := resolver.callCount("ddns.example.com"); got != 0 {
		t.Fatalf("a tracker that is not due was sampled: %d lookups", got)
	}

	// Once the due time passes it is sampled.
	clock.Advance(3 * time.Minute)
	m.pollOnce(context.Background())
	waitFor(t, 5*time.Second, func() bool { return st.historyLen() == 1 })
}

// TestWorkerFailedSampleBacksOffUntilDue covers the failure schedule in the
// worker: after a failure the tracker is not retried before its backoff elapses.
func TestWorkerFailedSampleBacksOffUntilDue(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveErr("ddns.example.com", errLookupFailure)
	clock := newFakeClock(fixedNow)
	m := newTestManager(st, resolver, clock)
	claimForTest(m)

	m.pollOnce(context.Background())
	waitFor(t, 5*time.Second, func() bool {
		return st.tracker("srv_1").ConsecutiveFailures == 1
	})
	firstBackoff := st.tracker("srv_1").NextSampleAt
	if got := firstBackoff.Sub(fixedNow); got != 60*time.Second {
		t.Fatalf("first backoff = %v, want 60s", got)
	}

	// A poll before the backoff elapses does nothing.
	clock.Advance(30 * time.Second)
	m.pollOnce(context.Background())
	time.Sleep(50 * time.Millisecond)
	if got := resolver.callCount("ddns.example.com"); got != 1 {
		t.Fatalf("the tracker was retried before its backoff: %d lookups", got)
	}

	// A poll after the backoff retries and doubles it.
	clock.Advance(40 * time.Second)
	m.pollOnce(context.Background())
	waitFor(t, 5*time.Second, func() bool {
		return st.tracker("srv_1").ConsecutiveFailures == 2
	})
	if got := resolver.callCount("ddns.example.com"); got != 2 {
		t.Fatalf("lookups = %d, want 2", got)
	}
	if got := st.tracker("srv_1").NextSampleAt.Sub(clock.Now()); got != 120*time.Second {
		t.Fatalf("second backoff = %v, want 120s", got)
	}
}

// TestWorkerManyServersAreSampledIndependently covers fan-out: every due tracker
// is sampled once, and one failure does not stop the others.
func TestWorkerManyServersAreSampledIndependently(t *testing.T) {
	st := newFakeTrackerStore()
	servers := []string{"srv_1", "srv_2", "srv_3", "srv_4"}
	for _, id := range servers {
		mustPutTracker(st, id, id+".example.com")
	}
	resolver := newFakeResolver()
	resolver.resolveOK("srv_1.example.com", []string{"192.0.2.1"}, nil, 120)
	resolver.resolveErr("srv_2.example.com", errLookupFailure)
	resolver.resolveOK("srv_3.example.com", []string{"192.0.2.3"}, nil, 120)
	resolver.resolveOK("srv_4.example.com", nil, []string{"2001:db8::4"}, 120)
	m := newTestManager(st, resolver, newFakeClock(fixedNow))
	claimForTest(m)

	m.pollOnce(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	m.WaitForInflight(ctx)
	cancel()

	for _, id := range servers {
		if got := resolver.callCount(id + ".example.com"); got != 1 {
			t.Fatalf("%s lookups = %d, want 1", id, got)
		}
	}
	if st.historyLen() != 3 {
		t.Fatalf("history rows = %d, want 3 (the failing server records none)", st.historyLen())
	}
	for _, entry := range st.historyRows() {
		if entry.ServerID == "srv_2" {
			t.Fatalf("the failing server produced a history row: %+v", entry)
		}
	}
	if got := st.tracker("srv_2"); got.Health != store.ServerIPObservationHealthError {
		t.Fatalf("srv_2 health = %q, want Error", got.Health)
	}
}

// TestWorkerBatchSizeBoundsOnePoll covers the batch limit: one poll considers at
// most BatchSize trackers.
func TestWorkerBatchSizeBoundsOnePoll(t *testing.T) {
	st := newFakeTrackerStore()
	for i := 0; i < 5; i++ {
		id := "srv_" + string(rune('a'+i))
		mustPutTracker(st, id, id+".example.com")
	}
	resolver := newFakeResolver()
	for i := 0; i < 5; i++ {
		id := "srv_" + string(rune('a'+i))
		resolver.resolveOK(id+".example.com", []string{"192.0.2.10"}, nil, 120)
	}
	m := NewManager(st, resolver, Config{BatchSize: 2})
	m.SetClock(newFakeClock(fixedNow))
	m.SetReplicaID("replica-batch")
	claimForTest(m)

	m.pollOnce(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	m.WaitForInflight(ctx)
	cancel()

	if st.historyLen() != 2 {
		t.Fatalf("history rows = %d, want 2 with a batch of 2", st.historyLen())
	}
}

// TestWorkerStartsClaimingOnlyWhileRunning covers the claim gate: a manager that
// was never started does not claim, so an unstarted replica stays idle.
func TestWorkerStartsClaimingOnlyWhileRunning(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	m := newTestManager(st, resolver, newFakeClock(fixedNow))

	if m.claiming.Load() {
		t.Fatal("a fresh manager must not claim leases")
	}
	m.pollOnce(context.Background())
	time.Sleep(50 * time.Millisecond)
	if got := resolver.callCount("ddns.example.com"); got != 0 {
		t.Fatalf("an unstarted manager sampled: %d lookups", got)
	}
}

// TestManagerScheduleExposesDefaults covers the effective schedule used for the
// TTL window.
func TestManagerScheduleExposesDefaults(t *testing.T) {
	m := NewManager(newFakeTrackerStore(), newFakeResolver(), Config{})
	got := m.Schedule()
	if got.MinInterval != DefaultMinSampleInterval || got.MaxInterval != DefaultMaxSampleInterval {
		t.Fatalf("schedule = %+v, want the 60s..300s defaults", got)
	}
}

// waitFor polls cond until it holds or the timeout elapses.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("condition not met within the timeout")
}

// TestWorkerCancellationDoesNotOrphanTheLease is the N1 regression.
//
// Shutdown cancels the worker context and then waits for in-flight work. If the
// attempt inherited that canceled context, its lookup would fail with
// context.Canceled and its commit would fail too, leaving the tracker lease held
// for the full LeaseDuration on a replica that is going away. The attempt must
// therefore run on a detached, lease-bounded context so Teardown really observes
// it finish and the lease is released.
func TestWorkerCancellationDoesNotOrphanTheLease(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	// Hold the lookup so the cancellation lands while it is in flight.
	resolver.gate = make(chan struct{})
	m := newTestManager(st, resolver, newFakeClock(fixedNow))
	claimForTest(m)

	workerCtx, cancelWorker := context.WithCancel(context.Background())
	m.sampleTracker(workerCtx, "srv_1")
	select {
	case <-resolver.started:
	case <-time.After(5 * time.Second):
		t.Fatal("no lookup started")
	}

	// Shutdown begins while the lookup is still blocked.
	m.StopClaiming()
	cancelWorker()

	// Release the lookup: the detached attempt must still commit.
	close(resolver.gate)
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	m.WaitForInflight(waitCtx)
	waitErr := waitCtx.Err()
	waitCancel()
	if waitErr != nil {
		t.Fatalf("in-flight work did not finish after cancellation: %v", waitErr)
	}

	tracker := st.tracker("srv_1")
	if tracker.LeaseOwner != "" || tracker.LeaseExpiresAt != nil {
		t.Fatalf("a canceled worker orphaned the lease: owner=%q expires=%v",
			tracker.LeaseOwner, tracker.LeaseExpiresAt)
	}
	if st.historyLen() != 1 {
		t.Fatalf("history rows = %d, want the observation committed despite shutdown", st.historyLen())
	}
	if !sameSet(tracker.IPv4Addresses, []string{"192.0.2.10"}) {
		t.Fatalf("ipv4 = %v, want the resolved address", tracker.IPv4Addresses)
	}
}

// TestDetachedSampleContextIsBounded proves the detached context still carries a
// deadline, so a hung lookup cannot outlive the lease it holds and block takeover
// by another replica.
func TestDetachedSampleContextIsBounded(t *testing.T) {
	m := NewManager(newFakeTrackerStore(), newFakeResolver(), Config{LeaseDuration: 3 * time.Second})
	m.SetReplicaID("replica-bounded")

	parent, cancelParent := context.WithCancel(context.Background())
	cancelParent() // the parent is already canceled, like a shutdown

	ctx, cancel := m.sampleDetachedContext(parent)
	defer cancel()

	if err := ctx.Err(); err != nil {
		t.Fatalf("detached context must survive parent cancellation, got %v", err)
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("detached context must be bounded by the lease duration")
	}
	if remaining := time.Until(deadline); remaining > 3*time.Second {
		t.Fatalf("detached deadline = %v away, want at most the 3s lease", remaining)
	}
}

// TestStartBackgroundShutdownWithoutInflightReturnsPromptly is the B5 regression.
//
// It reproduces the production shutdown order through the real StartBackground
// path. The worker's pollLoop is a taskWG member that only exits on ctx.Done(), so
// waiting for it before cancelling the worker context deadlocks for the whole
// teardown timeout — which is what cmd/server/main.go did after the N1 fix.
//
// The correct order is: stop admission, cancel the worker context so the loop can
// observe Done, then wait for the loop and any detached in-flight attempt.
func TestStartBackgroundShutdownWithoutInflightReturnsPromptly(t *testing.T) {
	st := newFakeTrackerStore()
	resolver := newFakeResolver()
	m := NewManager(st, resolver, Config{PollInterval: 5 * time.Millisecond})
	m.SetClock(newFakeClock(fixedNow))
	m.SetReplicaID("replica-b5")

	workerCtx, cancelWorker := context.WithCancel(context.Background())
	m.StartBackground(workerCtx)
	if !m.claiming.Load() {
		t.Fatal("StartBackground must mark the worker as claiming")
	}

	// Let the loop tick at least once so it is genuinely running.
	time.Sleep(20 * time.Millisecond)

	// Production order: stop admission, cancel the loop, then wait.
	m.StopClaiming()
	cancelWorker()

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
	start := time.Now()
	m.WaitForInflight(waitCtx)
	elapsed := time.Since(start)
	waitErr := waitCtx.Err()
	waitCancel()

	if waitErr != nil {
		t.Fatalf("WaitForInflight timed out after %v: the poll loop never observed cancellation "+
			"(this is the B5 deadlock)", elapsed)
	}
	if elapsed > time.Second {
		t.Fatalf("shutdown took %v, want an immediate return", elapsed)
	}
	if m.claiming.Load() {
		t.Fatal("the worker still claims after shutdown")
	}
}

// TestStartBackgroundShutdownWithInflightCommitsAndReleasesLease covers the other
// half of the contract: cancelling the worker while a lookup is blocked must not
// abort the observation. The detached, lease-bounded attempt still commits and
// releases the lease, and the wait then returns promptly.
func TestStartBackgroundShutdownWithInflightCommitsAndReleasesLease(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	resolver.gate = make(chan struct{})

	m := NewManager(st, resolver, Config{PollInterval: 5 * time.Millisecond})
	m.SetClock(newFakeClock(fixedNow))
	m.SetReplicaID("replica-b5-inflight")

	workerCtx, cancelWorker := context.WithCancel(context.Background())
	m.StartBackground(workerCtx)

	// Wait until the loop has started an observation and it is blocked.
	select {
	case <-resolver.started:
	case <-time.After(5 * time.Second):
		cancelWorker()
		t.Fatal("the poll loop never started a lookup")
	}

	// Shutdown while the lookup is in flight.
	m.StopClaiming()
	cancelWorker()
	close(resolver.gate)

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	m.WaitForInflight(waitCtx)
	waitErr := waitCtx.Err()
	waitCancel()
	if waitErr != nil {
		t.Fatalf("WaitForInflight timed out: %v", waitErr)
	}

	tracker := st.tracker("srv_1")
	if tracker.LeaseOwner != "" || tracker.LeaseExpiresAt != nil {
		t.Fatalf("shutdown orphaned the lease: owner=%q expires=%v",
			tracker.LeaseOwner, tracker.LeaseExpiresAt)
	}
	if st.historyLen() != 1 {
		t.Fatalf("history rows = %d, want the in-flight observation committed", st.historyLen())
	}
	if !sameSet(tracker.IPv4Addresses, []string{"192.0.2.10"}) {
		t.Fatalf("ipv4 = %v, want the resolved address", tracker.IPv4Addresses)
	}
}

// TestWaitBeforeCancelDeadlocks documents the wrong order as a guard against
// reintroducing it: waiting for the worker before cancelling it cannot return.
// It asserts the timeout path is reachable rather than hanging the suite.
func TestWaitBeforeCancelDeadlocks(t *testing.T) {
	st := newFakeTrackerStore()
	m := NewManager(st, newFakeResolver(), Config{PollInterval: time.Hour})
	m.SetReplicaID("replica-b5-deadlock")

	workerCtx, cancelWorker := context.WithCancel(context.Background())
	m.StartBackground(workerCtx)
	// Deliberately cancel only after the wait, and let cleanup fix it up.
	defer cancelWorker()

	// A short timeout must expire: the loop cannot exit without cancellation.
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	m.WaitForInflight(waitCtx)
	expired := waitCtx.Err() != nil
	waitCancel()

	if !expired {
		t.Fatal("waiting before cancelling unexpectedly returned; the B5 deadlock guard is stale")
	}
	// Unblock the loop so the goroutine does not leak past the test.
	cancelWorker()
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
	m.WaitForInflight(cleanupCtx)
	cleanupCancel()
}
