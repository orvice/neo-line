package automation

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/store"
)

func newTestApprovalService(w *fakeWorld) *ApprovalService {
	return NewApprovalService(w, w, w, w, w,
		WithClock(func() time.Time { return w.now }),
		WithTrackerReader(w),
	)
}

// seedPendingApproval creates the state a require_approval decision leaves behind.
func seedPendingApproval(t *testing.T, w *fakeWorld, episodeID string) policy.Approval {
	t.Helper()
	cfg := w.configs["tw1"]
	a, err := w.CreateIPRotationApproval(context.Background(), policy.Approval{
		ID: "iprap_" + episodeID, ServerID: "tw1", EpisodeID: episodeID, EventID: "gaev_" + episodeID,
		PolicyRevision: w.policies["tw1"].Revision, ConfigRevision: cfg.Revision,
		ExpectedCurrentIP: "203.0.113.9", AlertSummary: "HighCPU",
		ExpiresAt: w.now.Add(15 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func approvalWorld(t *testing.T) *fakeWorld {
	t.Helper()
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeRequireApproval))
	w.seedFiringAlert("tw1", "gaep_ap", "gaev_ap", "HighCPU", testNow.Add(-5*time.Second))
	return w
}

// Approving a healthy, still-live request must execute exactly one operation and
// record the approver as the operation's authorizing human.
func TestApproveExecutesOneOperation(t *testing.T) {
	w := approvalWorld(t)
	a := seedPendingApproval(t, w, "gaep_ap")
	svc := newTestApprovalService(w)

	res, err := svc.Approve(context.Background(), ApproveRequest{
		ApprovalID: a.ID, Actor: "approver@example.test",
		ExpectedIP: "203.0.113.9", Reason: "approved for maintenance",
	})
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if !res.Executed {
		t.Error("the approval must report that it executed")
	}
	if res.Approval.Status != policy.ApprovalApproved {
		t.Errorf("approval status = %q, want approved", res.Approval.Status)
	}
	if res.Approval.OperationID == "" {
		t.Error("the approval must record the operation it produced")
	}
	if got := w.operationCount(); got != 1 {
		t.Errorf("operations = %d, want 1", got)
	}
	op := w.ops[0]
	if op.Authorization.Trigger != string(iprotation.TriggerApproval) {
		t.Errorf("trigger = %q, want approval", op.Authorization.Trigger)
	}
	if op.Authorization.ApprovalID != a.ID {
		t.Errorf("approval_id = %q, want %q", op.Authorization.ApprovalID, a.ID)
	}
	// The approver is the human behind the operation, not a synthetic actor.
	if op.Authorization.AuthorizedBy != "approver@example.test" {
		t.Errorf("authorized_by = %q, want the approver", op.Authorization.AuthorizedBy)
	}
	if op.Authorization.Source != string(iprotation.SourcePolicy) {
		t.Errorf("source = %q, want policy", op.Authorization.Source)
	}
	// The engine never sends a provider request.
	if w.postCount != 0 {
		t.Errorf("provider requests = %d, want 0", w.postCount)
	}
	// The execution is audited.
	found := false
	for _, d := range w.decisionsFor(policy.OutcomeApprovalExecuted) {
		if d.ApprovalID == a.ID && d.OperationID != "" {
			found = true
		}
	}
	if !found {
		t.Error("the approved execution was not audited")
	}
}

// Every guard that can change between the request and the approval must refuse it,
// and a refusal must leave the request decidable so the human can retry.
func TestApproveRechecksEveryGuard(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*fakeWorld)
	}{
		{name: "alert resolved", mutate: func(w *fakeWorld) {
			w.seedResolved("tw1", "gaep_ap", "gaev_res", w.now)
		}},
		{name: "global pause engaged", mutate: func(w *fakeWorld) {
			w.global = policy.GlobalPause{Paused: true, PausedBy: "admin@example.test"}
		}},
		{name: "per-server pause engaged", mutate: func(w *fakeWorld) {
			p := w.policies["tw1"]
			p.Paused, p.PausedBy = true, "admin@example.test"
			w.policies["tw1"] = p
		}},
		{name: "policy revision changed", mutate: func(w *fakeWorld) {
			p := w.policies["tw1"]
			p.Revision = 2
			w.policies["tw1"] = p
		}},
		{name: "config revision changed", mutate: func(w *fakeWorld) {
			c := w.configs["tw1"]
			c.Revision++
			w.configs["tw1"] = c
		}},
		{name: "mode changed", mutate: func(w *fakeWorld) {
			p := w.policies["tw1"]
			p.Mode = policy.ModeNotifyOnly
			w.policies["tw1"] = p
		}},
		{name: "current ip changed", mutate: func(w *fakeWorld) {
			w.current["tw1"] = store.IPRotationCurrentIP{
				ServerID: "tw1", Address: "203.0.113.77", State: string(iprotation.IPStateConfirmed),
			}
		}},
		{name: "current ip unverified", mutate: func(w *fakeWorld) {
			w.current["tw1"] = store.IPRotationCurrentIP{
				ServerID: "tw1", Address: "203.0.113.9", State: string(iprotation.IPStateUnverified),
			}
		}},
		{name: "slot occupied", mutate: func(w *fakeWorld) {
			w.inFlight["server:tw1"] = store.IPRotationOperation{
				ID: "iprop_other", ServerID: "tw1", Status: string(iprotation.StatusAccepted),
			}
		}},
		{name: "collection gap appeared", mutate: func(w *fakeWorld) {
			w.seedCollectionGap("tw1", "gaep_gap")
		}},
		{name: "config disabled", mutate: func(w *fakeWorld) {
			c := w.configs["tw1"]
			c.Enabled = false
			w.configs["tw1"] = c
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := approvalWorld(t)
			a := seedPendingApproval(t, w, "gaep_ap")
			c.mutate(w)
			svc := newTestApprovalService(w)

			_, err := svc.Approve(context.Background(), ApproveRequest{
				ApprovalID: a.ID, Actor: "approver@example.test", ExpectedIP: "203.0.113.9",
			})
			if !errors.Is(err, ErrApprovalBlocked) {
				t.Fatalf("err = %v, want ErrApprovalBlocked", err)
			}
			if got := w.operationCount(); got != 0 {
				t.Errorf("operations = %d, want 0", got)
			}
			if w.postCount != 0 {
				t.Errorf("provider requests = %d, want 0", w.postCount)
			}
			// A refusal must leave the request decidable, so the human can retry
			// once the guard clears.
			after, gerr := w.GetIPRotationApproval(context.Background(), a.ID)
			if gerr != nil {
				t.Fatal(gerr)
			}
			if after.Status != policy.ApprovalPending {
				t.Errorf("approval status = %q, want still pending", after.Status)
			}
			// The refusal is audited.
			if got := len(w.decisionsFor(policy.OutcomeBlocked)); got == 0 {
				t.Error("the blocked approval was not audited")
			}
		})
	}
}

// A mismatched asserted address must be refused before anything is decided: the
// approver must be looking at the address the request froze.
func TestApproveRejectsAddressMismatch(t *testing.T) {
	w := approvalWorld(t)
	a := seedPendingApproval(t, w, "gaep_ap")
	svc := newTestApprovalService(w)

	if _, err := svc.Approve(context.Background(), ApproveRequest{
		ApprovalID: a.ID, Actor: "approver@example.test", ExpectedIP: "203.0.113.77",
	}); err == nil {
		t.Fatal("a mismatched address must be refused")
	}
	if got := w.operationCount(); got != 0 {
		t.Errorf("operations = %d, want 0", got)
	}
	after, err := w.GetIPRotationApproval(context.Background(), a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != policy.ApprovalPending {
		t.Errorf("status = %q, want still pending", after.Status)
	}
}

// An expired or already decided request must be refused, and an approval actor is
// mandatory.
func TestApproveRejectsUndecidableAndAnonymous(t *testing.T) {
	w := approvalWorld(t)
	a := seedPendingApproval(t, w, "gaep_ap")
	svc := newTestApprovalService(w)

	if _, err := svc.Approve(context.Background(), ApproveRequest{ApprovalID: a.ID}); err == nil {
		t.Error("an approval without an actor must be refused")
	}

	// Expire it.
	expired := w.approvals[a.ID]
	expired.ExpiresAt = w.now.Add(-time.Second)
	w.approvals[a.ID] = expired
	if _, err := svc.Approve(context.Background(), ApproveRequest{
		ApprovalID: a.ID, Actor: "approver@example.test",
	}); !errors.Is(err, ErrApprovalNotDecidable) {
		t.Errorf("expired approval: %v", err)
	}
	if got := w.operationCount(); got != 0 {
		t.Errorf("operations = %d, want 0", got)
	}
}

// Approving twice must produce one operation: the second call sees a decided
// request and refuses.
func TestApproveIsSingleUse(t *testing.T) {
	w := approvalWorld(t)
	a := seedPendingApproval(t, w, "gaep_ap")
	svc := newTestApprovalService(w)

	if _, err := svc.Approve(context.Background(), ApproveRequest{
		ApprovalID: a.ID, Actor: "first@example.test", ExpectedIP: "203.0.113.9",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Approve(context.Background(), ApproveRequest{
		ApprovalID: a.ID, Actor: "second@example.test", ExpectedIP: "203.0.113.9",
	}); !errors.Is(err, ErrApprovalNotDecidable) {
		t.Errorf("second approve: %v, want ErrApprovalNotDecidable", err)
	}
	if got := w.operationCount(); got != 1 {
		t.Errorf("operations = %d, want 1", got)
	}
}

// Rejecting must never require the infrastructure to be healthy: saying "no" is
// always safe.
func TestRejectWorksEvenWhenUnhealthy(t *testing.T) {
	w := approvalWorld(t)
	a := seedPendingApproval(t, w, "gaep_ap")
	// Make the world maximally unhealthy.
	w.global = policy.GlobalPause{Paused: true, PausedBy: "admin@example.test"}
	w.seedResolved("tw1", "gaep_ap", "gaev_res", w.now)
	svc := newTestApprovalService(w)

	decided, err := svc.Reject(context.Background(), a.ID, "reviewer@example.test", "not needed")
	if err != nil {
		t.Fatalf("Reject: %v", err)
	}
	if decided.Status != policy.ApprovalRejected {
		t.Errorf("status = %q, want rejected", decided.Status)
	}
	if decided.DecidedBy != "reviewer@example.test" {
		t.Errorf("decided_by = %q", decided.DecidedBy)
	}
	if got := w.operationCount(); got != 0 {
		t.Errorf("operations = %d, want 0", got)
	}
	if got := len(w.decisionsFor(policy.OutcomeApprovalRejected)); got == 0 {
		t.Error("the rejection was not audited")
	}
	// Rejecting twice is refused: the decision is terminal.
	if _, err := svc.Reject(context.Background(), a.ID, "other@example.test", ""); !errors.Is(err, ErrApprovalNotDecidable) {
		t.Errorf("second reject: %v", err)
	}
}

// A failed submit must return the approval to pending, so a transient failure does
// not strand an approved request that produced nothing.
func TestApproveCompensatesFailedSubmit(t *testing.T) {
	w := approvalWorld(t)
	a := seedPendingApproval(t, w, "gaep_ap")
	w.failSubmit = true
	svc := newTestApprovalService(w)

	if _, err := svc.Approve(context.Background(), ApproveRequest{
		ApprovalID: a.ID, Actor: "approver@example.test", ExpectedIP: "203.0.113.9",
	}); err == nil {
		t.Fatal("expected the submit failure to surface")
	}
	after, err := w.GetIPRotationApproval(context.Background(), a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != policy.ApprovalPending {
		t.Errorf("status = %q, want restored to pending", after.Status)
	}
	if after.OperationID != "" {
		t.Errorf("operation_id = %q, want empty", after.OperationID)
	}
	if got := w.operationCount(); got != 0 {
		t.Errorf("operations = %d, want 0", got)
	}

	// The retry now succeeds.
	res, err := svc.Approve(context.Background(), ApproveRequest{
		ApprovalID: a.ID, Actor: "approver@example.test", ExpectedIP: "203.0.113.9",
	})
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if !res.Executed {
		t.Error("the retry must execute")
	}
	if got := w.operationCount(); got != 1 {
		t.Errorf("operations = %d, want 1", got)
	}
}

// A cancelled request (because its alert resolved) must not be approvable.
func TestApproveRejectsCancelledRequest(t *testing.T) {
	w := approvalWorld(t)
	a := seedPendingApproval(t, w, "gaep_ap")
	// Simulate the resolution cancelling it.
	if _, changed, err := w.CancelPendingIPRotationApprovalForEpisode(
		context.Background(), "tw1", "gaep_ap", "the alert resolved",
	); err != nil || !changed {
		t.Fatalf("cancel: %v %t", err, changed)
	}
	svc := newTestApprovalService(w)
	if _, err := svc.Approve(context.Background(), ApproveRequest{
		ApprovalID: a.ID, Actor: "approver@example.test", ExpectedIP: "203.0.113.9",
	}); !errors.Is(err, ErrApprovalNotDecidable) {
		t.Errorf("approving a cancelled request: %v", err)
	}
	if got := w.operationCount(); got != 0 {
		t.Errorf("operations = %d, want 0", got)
	}
}
