package automation

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/store"
)

// This file is the offline regression suite for the Phase C review findings
// B1-B3. Each test is named for the finding it pins, so a reviewer can check the
// claim directly.

// B1: the consumer must evaluate events oldest-first and must not lose any of them
// when a single page cannot hold the whole backlog.
//
// The original bug: the consumer used the admin read API's *descending* paged
// query, dropped the page token, and advanced its watermark to the newest timestamp
// it saw. With more events than one page, everything older than that page was
// skipped forever; even with two events, the boundary `seen` filter stopped working
// as soon as the first new event moved the watermark.
func TestB1ConsumerDrainsBacklogOldestFirstWithoutLoss(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeNotifyOnly))

	// Five events, in three groups: two sharing the earliest timestamp, one alone,
	// then two more sharing a later timestamp. BatchSize=2 means the scan needs at
	// least three pages, so a page boundary lands inside a timestamp group — the case
	// a timestamp-only cursor cannot resume from.
	base := testNow.Add(-time.Minute)
	w.seedFiringAlert("tw1", "gaep_b1_1", "gaev_b1_1", "HighCPU", base)
	w.seedFiringAlert("tw1", "gaep_b1_2", "gaev_b1_2", "HighCPU", base)
	w.seedFiringAlert("tw1", "gaep_b1_3", "gaev_b1_3", "HighCPU", base.Add(time.Second))
	w.seedFiringAlert("tw1", "gaep_b1_4", "gaev_b1_4", "HighCPU", base.Add(2*time.Second))
	w.seedFiringAlert("tw1", "gaep_b1_5", "gaev_b1_5", "HighCPU", base.Add(2*time.Second))

	engine := newTestEngine(w)
	cursor := &fakeCursor{}
	consumer := NewConsumer(engine, w, cursor, nil, ConsumerConfig{
		BatchSize: 2, Clock: func() time.Time { return w.now },
	})

	// Run enough passes to drain the backlog. One pass must not be assumed
	// sufficient: MaxPagesPerPass bounds it.
	for i := 0; i < 5; i++ {
		consumer.RunOnce(context.Background())
	}

	// All five were evaluated, and each exactly once: five distinct episodes, so
	// five claims.
	if got := w.claimCount(); got != 5 {
		t.Fatalf("claims = %d, want 5 (every event evaluated exactly once)", got)
	}
	// No event was evaluated twice: the notification count equals the episode count.
	if got := w.notificationCount(); got != 5 {
		t.Fatalf("notifications = %d, want 5 (no duplicate evaluation)", got)
	}
	// The cursor ended at the newest timestamp.
	newest := base.Add(2 * time.Second)
	if !cursor.cursor.ReceivedAt.Equal(newest) {
		t.Fatalf("cursor watermark = %v, want %v", cursor.cursor.ReceivedAt, newest)
	}
	// No episode was left unevaluated.
	for _, id := range []string{"gaep_b1_1", "gaep_b1_2", "gaep_b1_3", "gaep_b1_4", "gaep_b1_5"} {
		if _, err := w.GetIPRotationPolicyEpisode(context.Background(), "tw1", id); err != nil {
			t.Errorf("episode %s was never evaluated: %v", id, err)
		}
	}
}

// B1 (boundary): an event already decided at the cursor's instant must not be
// re-evaluated when new events arrive at a later instant.
func TestB1BoundarySeenIsNotBypassedByNewerEvents(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeNotifyOnly))

	t1 := testNow.Add(-time.Minute)
	t2 := testNow.Add(-30 * time.Second)
	w.seedFiringAlert("tw1", "gaep_e1", "gaev_e1", "HighCPU", t1)

	engine := newTestEngine(w)
	cursor := &fakeCursor{}
	consumer := NewConsumer(engine, w, cursor, nil, ConsumerConfig{
		BatchSize: 10, Clock: func() time.Time { return w.now },
	})

	consumer.RunOnce(context.Background())
	if got := w.notificationCount(); got != 1 {
		t.Fatalf("notifications = %d, want 1", got)
	}
	if !cursor.cursor.ReceivedAt.Equal(t1) {
		t.Fatalf("cursor = %v, want %v", cursor.cursor.ReceivedAt, t1)
	}

	// A newer event arrives. The scan resumes strictly after the stored compound
	// position (received_at, event_id), so e1 is not even re-read — that is the
	// structural guarantee, and it is stronger than filtering after the fact.
	decisionsAfterFirst := len(w.decisionsFor(""))
	w.seedFiringAlert("tw1", "gaep_e2", "gaev_e2", "HighCPU", t2)
	consumer.RunOnce(context.Background())

	// e2 was evaluated; e1 was not evaluated a second time.
	if got := w.notificationCount(); got != 2 {
		t.Fatalf("notifications = %d, want 2 (e1 must not be re-evaluated)", got)
	}
	if got := w.claimCount(); got != 2 {
		t.Fatalf("claims = %d, want 2", got)
	}
	// The observable proof that e1 was not re-evaluated: exactly one new decision row
	// appeared (e2's), not two.
	if got := len(w.decisionsFor("")); got != decisionsAfterFirst+1 {
		t.Fatalf("decisions = %d, want %d: the boundary event was re-evaluated",
			got, decisionsAfterFirst+1)
	}
	if !cursor.cursor.ReceivedAt.Equal(t2) {
		t.Fatalf("cursor = %v, want %v", cursor.cursor.ReceivedAt, t2)
	}
}

// B1 (defensive): the seen filter must protect against a scanner that returns
// events at or before the cursor position.
//
// With the compound cursor the scan resumes strictly after (received_at, event_id),
// so the boundary instant is normally not re-read at all and the filter is redundant.
// It is kept as a second line of defence — a scanner that honours only the timestamp,
// or a future change to the resume semantics, must not turn into a duplicate
// evaluation. This test pins that defence by handing the consumer a scanner that
// ignores the position entirely.
func TestB1SeenFilterDefendsAgainstAPositionIgnoringScanner(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeNotifyOnly))

	t1 := testNow.Add(-time.Minute)
	w.seedFiringAlert("tw1", "gaep_def", "gaev_def", "HighCPU", t1)

	engine := newTestEngine(w)
	cursor := &fakeCursor{}
	consumer := NewConsumer(engine, w, cursor, nil, ConsumerConfig{
		BatchSize: 10, Clock: func() time.Time { return w.now },
	})
	consumer.RunOnce(context.Background())
	if got := w.notificationCount(); got != 1 {
		t.Fatalf("notifications = %d, want 1", got)
	}

	// Replace the scanner with one that ignores the resume position, as a
	// timestamp-only implementation would.
	ignoring := NewConsumer(engine, ignoringPositionScanner{fake: w}, cursor, nil, ConsumerConfig{
		BatchSize: 10, Clock: func() time.Time { return w.now },
	})
	before := len(w.decisionsFor(""))
	ignoring.RunOnce(context.Background())

	// The event at the cursor instant is re-delivered by the scanner but must be
	// filtered by the seen set, so no new decision is written.
	if got := len(w.decisionsFor("")); got != before {
		t.Fatalf("decisions grew from %d to %d: the seen filter did not protect the boundary",
			before, got)
	}
	if got := w.notificationCount(); got != 1 {
		t.Fatalf("notifications = %d, want 1", got)
	}
}

// ignoringPositionScanner always scans from the beginning, ignoring the resume
// position.
type ignoringPositionScanner struct {
	fake *fakeWorld
}

func (s ignoringPositionScanner) ScanIPRotationPolicyEvents(ctx context.Context, _ store.IPRotationPolicyScanPosition, limit int64) (store.IPRotationPolicyScanPage, error) {
	return s.fake.ScanIPRotationPolicyEvents(ctx, store.IPRotationPolicyScanPosition{}, limit)
}

// B1 (failure): a failed evaluation must not let the cursor pass the failing event.
//
// The original bug: a transient error `continue`d, and the watermark still advanced
// past it, so the event was dropped forever. If that event were a `resolved`, a
// pending approval would stay decidable for an alert that already recovered.
func TestB1CursorDoesNotPassAFailedEvent(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeNotifyOnly))

	t1 := testNow.Add(-2 * time.Minute)
	t2 := testNow.Add(-time.Minute)
	w.seedFiringAlert("tw1", "gaep_ok", "gaev_ok", "HighCPU", t1)
	w.seedFiringAlert("tw1", "gaep_fail", "gaev_fail", "HighCPU", t2)

	engine := newTestEngine(w)
	// Make the second event's evaluation fail. A world whose episode lookup errors
	// hard (not "not found") does that.
	failing := &failingEngine{Engine: engine, failEventID: "gaev_fail"}
	cursor := &fakeCursor{}
	consumer := NewConsumer(failing, w, cursor, nil, ConsumerConfig{
		BatchSize: 10, Clock: func() time.Time { return w.now },
	})

	consumer.RunOnce(context.Background())

	// The first event was evaluated, so the cursor advanced to t1...
	if !cursor.cursor.ReceivedAt.Equal(t1) {
		t.Fatalf("cursor = %v, want %v (must not pass the failed event)", cursor.cursor.ReceivedAt, t1)
	}
	// ...but not to t2, so the failed event is still ahead of the cursor.
	if cursor.cursor.ReceivedAt.Equal(t2) {
		t.Fatal("the cursor passed a failed event; it would be dropped forever")
	}

	// Once the failure clears, the next pass picks the event up.
	failing.failEventID = ""
	consumer.RunOnce(context.Background())
	if _, err := w.GetIPRotationPolicyEpisode(context.Background(), "tw1", "gaep_fail"); err != nil {
		t.Fatalf("the previously failing event was never evaluated: %v", err)
	}
	if !cursor.cursor.ReceivedAt.Equal(t2) {
		t.Fatalf("cursor = %v, want %v after the retry", cursor.cursor.ReceivedAt, t2)
	}
}

// failingEngine wraps an Engine and fails one event id, simulating a transient
// store error during evaluation.
type failingEngine struct {
	*Engine
	failEventID string
}

func (f *failingEngine) Evaluate(ctx context.Context, eventID string) (Result, error) {
	if f.failEventID != "" && eventID == f.failEventID {
		return Result{}, errors.New("simulated transient store failure")
	}
	return f.Engine.Evaluate(ctx, eventID)
}

// B2: an approval-triggered operation must be dispatchable after the event freshness
// window, because its validity is bounded by the approval TTL instead.
//
// The original bug: the pre-dispatch guard applied max_event_age_seconds (default
// 300s) to approval-triggered operations too, so a human approving at t=400s got a
// success response, a terminal approval, and then a silent dispatch failure — with
// the approval unusable and no way to retry.
func TestB2ApprovalOutlivesEventAgeWindow(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	// Defaults: 300s event window, 900s approval TTL.
	p := actingPolicy("tw1", policy.ModeRequireApproval)
	p.MaxEventAgeSeconds = policy.DefaultMaxEventAgeSeconds
	p.ApprovalTTLSeconds = policy.DefaultApprovalTTLSeconds
	w.seedPolicy(p)

	firedAt := testNow.Add(-5 * time.Second)
	w.seedFiringAlert("tw1", "gaep_b2", "gaev_b2", "HighCPU", firedAt)
	engine := newTestEngine(w)

	res, err := engine.Evaluate(context.Background(), "gaev_b2")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != policy.OutcomeApprovalPending {
		t.Fatalf("outcome = %q, want approval_pending", res.Outcome)
	}

	// The human approves at t=400s: past the 300s event window, well inside the 900s
	// approval TTL. The alert episode is still firing.
	approveAt := firedAt.Add(400 * time.Second)
	w.now = approveAt
	svc := newTestApprovalService(w)
	approved, err := svc.Approve(context.Background(), ApproveRequest{
		ApprovalID: res.ApprovalID, Actor: "approver@example.test", ExpectedIP: "203.0.113.9",
	})
	if err != nil {
		t.Fatalf("Approve at t=400s: %v", err)
	}
	if !approved.Executed {
		t.Fatal("the approval must execute")
	}
	if got := w.operationCount(); got != 1 {
		t.Fatalf("operations = %d, want 1", got)
	}

	// The pre-dispatch guard must allow it: the episode is still firing, the policy is
	// unchanged, and the approval is approved.
	op := w.ops[0]
	reason, allowed, err := engine.NewGuard().CheckAutomation(context.Background(), op, approveAt)
	if err != nil {
		t.Fatal(err)
	}
	if !allowed {
		t.Fatalf("the guard refused an approval taken at t=400s: %q", reason)
	}
}

// B2 (regression): the event window must still apply to an automatic operation.
func TestB2AutomaticStillBlockedPastEventWindow(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	p := actingPolicy("tw1", policy.ModeAutomatic)
	p.MaxEventAgeSeconds = policy.DefaultMaxEventAgeSeconds
	w.seedPolicy(p)
	w.seedGrant("tw1", "admin@example.test")
	w.seedFiringAlert("tw1", "gaep_b2a", "gaev_b2a", "HighCPU", testNow.Add(-5*time.Second))

	engine := newTestEngine(w)
	if _, err := engine.Evaluate(context.Background(), "gaev_b2a"); err != nil {
		t.Fatal(err)
	}
	if got := w.operationCount(); got != 1 {
		t.Fatalf("operations = %d, want 1", got)
	}
	op := w.ops[0]

	// At t=301s past the event, the guard must refuse an automatic operation.
	later := testNow.Add(301 * time.Second)
	reason, allowed, err := engine.NewGuard().CheckAutomation(context.Background(), op, later)
	if err != nil {
		t.Fatal(err)
	}
	if allowed {
		t.Fatal("an automatic operation past the event window must be refused")
	}
	if reason == "" {
		t.Fatal("the guard must explain the refusal")
	}
}

// B3: the optional tracker gate must be re-checked by both the approval service and
// the pre-dispatch guard.
func TestB3TrackerGateIsRechecked(t *testing.T) {
	t.Run("approval service", func(t *testing.T) {
		w := newFakeWorld(testNow)
		w.seedReadyServer("tw1")
		p := actingPolicy("tw1", policy.ModeRequireApproval)
		p.RequireIPTrackerHealthy = true
		w.seedPolicy(p)
		w.trackers["tw1"] = store.ServerIPTracker{ServerID: "tw1", Health: store.ServerIPObservationHealthHealthy}
		w.seedFiringAlert("tw1", "gaep_b3a", "gaev_b3a", "HighCPU", testNow.Add(-5*time.Second))

		engine := newTestEngine(w)
		res, err := engine.Evaluate(context.Background(), "gaev_b3a")
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != policy.OutcomeApprovalPending {
			t.Fatalf("outcome = %q, want approval_pending", res.Outcome)
		}

		// The tracker degrades while the approval waits.
		w.trackers["tw1"] = store.ServerIPTracker{ServerID: "tw1", Health: store.ServerIPObservationHealthError}

		svc := newTestApprovalService(w)
		if _, err := svc.Approve(context.Background(), ApproveRequest{
			ApprovalID: res.ApprovalID, Actor: "approver@example.test", ExpectedIP: "203.0.113.9",
		}); !errors.Is(err, ErrApprovalBlocked) {
			t.Fatalf("err = %v, want ErrApprovalBlocked", err)
		}
		if got := w.operationCount(); got != 0 {
			t.Fatalf("operations = %d, want 0", got)
		}
		// The audit must name the actual cause, not a generic config error.
		found := false
		for _, d := range w.decisionsFor(policy.OutcomeBlocked) {
			if d.ReasonCode == policy.ReasonIPTrackerUnhealthy {
				found = true
			}
		}
		if !found {
			t.Error("the blocked approval was not audited with reason ip_tracker_unhealthy")
		}
	})

	t.Run("pre-dispatch guard", func(t *testing.T) {
		w := newFakeWorld(testNow)
		w.seedReadyServer("tw1")
		p := actingPolicy("tw1", policy.ModeAutomatic)
		p.RequireIPTrackerHealthy = true
		w.seedPolicy(p)
		w.seedGrant("tw1", "admin@example.test")
		w.trackers["tw1"] = store.ServerIPTracker{ServerID: "tw1", Health: store.ServerIPObservationHealthHealthy}
		w.seedFiringAlert("tw1", "gaep_b3b", "gaev_b3b", "HighCPU", testNow.Add(-5*time.Second))

		engine := newTestEngine(w)
		if _, err := engine.Evaluate(context.Background(), "gaev_b3b"); err != nil {
			t.Fatal(err)
		}
		op := w.ops[0]

		// The tracker degrades while the operation waits.
		w.trackers["tw1"] = store.ServerIPTracker{ServerID: "tw1", Health: store.ServerIPObservationHealthError}
		reason, allowed, err := engine.NewGuard().CheckAutomation(context.Background(), op, w.now)
		if err != nil {
			t.Fatal(err)
		}
		if allowed {
			t.Fatal("the guard must refuse when the enabled tracker gate no longer holds")
		}
		if reason == "" {
			t.Fatal("the guard must explain the refusal")
		}
	})
}

// B3: an approval-triggered operation must be refused if the policy left
// require_approval mode, or was edited, after the approval was requested.
func TestB3ApprovalGuardRechecksModeAndRevision(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*fakeWorld)
	}{
		{name: "mode changed to notify_only", mutate: func(w *fakeWorld) {
			p := w.policies["tw1"]
			p.Mode = policy.ModeNotifyOnly
			w.policies["tw1"] = p
		}},
		{name: "policy revision changed", mutate: func(w *fakeWorld) {
			p := w.policies["tw1"]
			p.Revision++
			w.policies["tw1"] = p
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newFakeWorld(testNow)
			w.seedReadyServer("tw1")
			w.seedPolicy(actingPolicy("tw1", policy.ModeRequireApproval))
			w.seedFiringAlert("tw1", "gaep_b3c", "gaev_b3c", "HighCPU", testNow.Add(-5*time.Second))

			engine := newTestEngine(w)
			res, err := engine.Evaluate(context.Background(), "gaev_b3c")
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != policy.OutcomeApprovalPending {
				t.Fatalf("outcome = %q, want approval_pending", res.Outcome)
			}
			// Approve it while the policy is still valid.
			svc := newTestApprovalService(w)
			if _, err := svc.Approve(context.Background(), ApproveRequest{
				ApprovalID: res.ApprovalID, Actor: "approver@example.test", ExpectedIP: "203.0.113.9",
			}); err != nil {
				t.Fatalf("approve: %v", err)
			}
			op := w.ops[0]

			// The policy changes after the approval but before dispatch.
			c.mutate(w)

			reason, allowed, err := engine.NewGuard().CheckAutomation(context.Background(), op, w.now)
			if err != nil {
				t.Fatal(err)
			}
			if allowed {
				t.Fatalf("the guard allowed a dispatch after the policy changed: %q", reason)
			}
		})
	}
}
