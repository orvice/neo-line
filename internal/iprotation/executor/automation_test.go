package executor

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/store"
)

// countingGuard is a fake AutomationGuard with a fixed verdict that counts how
// often it was consulted.
type countingGuard struct {
	allow  bool
	reason string
	calls  int32
	err    error
}

func (g *countingGuard) CheckAutomation(context.Context, store.IPRotationOperation, time.Time) (string, bool, error) {
	atomic.AddInt32(&g.calls, 1)
	if g.err != nil {
		return "", false, g.err
	}
	return g.reason, g.allow, nil
}

func (g *countingGuard) callCount() int { return int(atomic.LoadInt32(&g.calls)) }

const autoIP = "203.0.113.9"

// automatedEnv builds a Service with a guard installed, over the shared fake store.
func automatedEnv(t *testing.T, guard AutomationGuard) (*Service, *fakeStore, *fakeProvider) {
	t.Helper()
	st := newFakeStore()
	st.seed("tw1", autoIP, nil)
	prov := &fakeProvider{result: iprotation.Result{
		Outcome: iprotation.OutcomeUnchanged, ErrorCode: iprotation.ErrCodeIPNotChanged,
	}}
	svc := newTestService(st, &fakeFactory{provider: prov}, &fakeObserver{})
	if guard != nil {
		WithAutomationGuard(guard)(svc)
	}
	return svc, st, prov
}

func autoRequest(episodeID string) AutomatedRequest {
	return AutomatedRequest{
		ServerID: "tw1", Trigger: iprotation.TriggerAutomatic,
		PolicyRevision: 7, AlertEpisodeID: episodeID, AlertEventID: "gaev_" + episodeID,
		Actor: "policy:automation", AuthorizedBy: "grantor@example.test",
		ExpectedIP: autoIP, Reason: "automatic policy",
	}
}

// SubmitAutomated must record an operation with the automated provenance and the
// deterministic idempotency key, and a replay must return the original.
func TestSubmitAutomatedRecordsProvenanceAndReplays(t *testing.T) {
	svc, _, _ := automatedEnv(t, &countingGuard{allow: true})

	op, replayed, err := svc.SubmitAutomated(context.Background(), autoRequest("gaep_abc12345"))
	if err != nil {
		t.Fatalf("SubmitAutomated: %v", err)
	}
	if replayed {
		t.Error("the first submit must not be a replay")
	}
	a := op.Authorization
	if a.Trigger != string(iprotation.TriggerAutomatic) {
		t.Errorf("trigger = %q", a.Trigger)
	}
	if a.Source != string(iprotation.SourcePolicy) {
		t.Errorf("source = %q", a.Source)
	}
	if a.PolicyRevision != 7 || a.AlertEpisodeID != "gaep_abc12345" || a.AlertEventID != "gaev_gaep_abc12345" {
		t.Errorf("provenance = %+v", a)
	}
	if a.AuthorizedBy != "grantor@example.test" {
		t.Errorf("authorized_by = %q", a.AuthorizedBy)
	}
	if op.IdempotencyKey != "auto_gaep_abc12345" {
		t.Errorf("idempotency_key = %q", op.IdempotencyKey)
	}
	if op.Status != string(iprotation.StatusAccepted) || op.ExecutionState != string(iprotation.ExecutionPendingDispatch) {
		t.Errorf("status/execution_state = %q/%q", op.Status, op.ExecutionState)
	}

	again, replayed, err := svc.SubmitAutomated(context.Background(), autoRequest("gaep_abc12345"))
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !replayed || again.ID != op.ID {
		t.Errorf("replay = %q %t, want the original operation", again.ID, replayed)
	}
}

// The trigger/source combinations must be enforced here too, not only in the store.
func TestSubmitAutomatedTriggerValidation(t *testing.T) {
	svc, _, _ := automatedEnv(t, &countingGuard{allow: true})
	cases := map[string]func(*AutomatedRequest){
		"approval without id":       func(r *AutomatedRequest) { r.Trigger = iprotation.TriggerApproval },
		"automatic with approval":   func(r *AutomatedRequest) { r.ApprovalID = "iprap_abc12345" },
		"manual trigger":            func(r *AutomatedRequest) { r.Trigger = iprotation.TriggerManual },
		"missing episode":           func(r *AutomatedRequest) { r.AlertEpisodeID = "" },
		"missing event":             func(r *AutomatedRequest) { r.AlertEventID = "" },
		"missing authorizing human": func(r *AutomatedRequest) { r.AuthorizedBy = "" },
		"invalid expected ip":       func(r *AutomatedRequest) { r.ExpectedIP = "10.0.0.1" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := autoRequest("gaep_bad")
			mutate(&req)
			if _, _, err := svc.SubmitAutomated(context.Background(), req); err == nil {
				t.Errorf("%s must be refused", name)
			}
		})
	}
}

// The guard must be consulted before the POST, and a refusal must send nothing and
// settle the operation as failed without ever claiming the dispatch marker.
func TestGuardBlocksBeforePost(t *testing.T) {
	guard := &countingGuard{allow: false, reason: "the explicit auto-authorization was revoked"}
	svc, st, prov := automatedEnv(t, guard)

	op, _, err := svc.SubmitAutomated(context.Background(), autoRequest("gaep_blk1"))
	if err != nil {
		t.Fatal(err)
	}
	svc.RunOnce(context.Background())

	if got := guard.callCount(); got == 0 {
		t.Error("the guard was never consulted")
	}
	if got := prov.submitCount(); got != 0 {
		t.Fatalf("provider POSTs = %d, want 0", got)
	}
	settled := st.ops[op.ID]
	if settled.Status != string(iprotation.StatusFailed) {
		t.Errorf("status = %q, want failed", settled.Status)
	}
	if settled.ErrorCode != string(iprotation.ErrCodeAutomationBlocked) {
		t.Errorf("error_code = %q, want automation_blocked", settled.ErrorCode)
	}
	if settled.ExecutionState == string(iprotation.ExecutionDispatching) {
		t.Error("a blocked operation must never reach DISPATCHING")
	}
	// The summary must be the guard's redacted reason.
	if settled.Summary == "" {
		t.Error("the failure summary is empty")
	}
}

// A guard that allows must let exactly one POST through, even across repeated
// executor passes.
func TestGuardAllowsExactlyOnePost(t *testing.T) {
	guard := &countingGuard{allow: true}
	svc, _, prov := automatedEnv(t, guard)

	if _, _, err := svc.SubmitAutomated(context.Background(), autoRequest("gaep_ok1")); err != nil {
		t.Fatal(err)
	}
	svc.RunOnce(context.Background())
	svc.RunOnce(context.Background())
	svc.RunOnce(context.Background())

	if got := prov.submitCount(); got != 1 {
		t.Errorf("provider POSTs = %d, want exactly 1", got)
	}
	if got := guard.callCount(); got == 0 {
		t.Error("the guard was never consulted")
	}
}

// A nil guard is fail-closed: an automated operation must not be dispatched when
// nothing can prove its authorization is still live.
func TestNilGuardIsFailClosed(t *testing.T) {
	svc, st, prov := automatedEnv(t, nil)

	op, _, err := svc.SubmitAutomated(context.Background(), autoRequest("gaep_nil1"))
	if err != nil {
		t.Fatal(err)
	}
	svc.RunOnce(context.Background())
	if got := prov.submitCount(); got != 0 {
		t.Fatalf("provider POSTs = %d, want 0 with no guard", got)
	}
	if st.ops[op.ID].Status != string(iprotation.StatusFailed) {
		t.Errorf("status = %q, want failed", st.ops[op.ID].Status)
	}
}

// A guard that cannot read its state must refuse, never allow.
func TestGuardErrorIsFailClosed(t *testing.T) {
	svc, _, prov := automatedEnv(t, &countingGuard{err: errors.New("database unavailable")})

	if _, _, err := svc.SubmitAutomated(context.Background(), autoRequest("gaep_err1")); err != nil {
		t.Fatal(err)
	}
	svc.RunOnce(context.Background())
	if got := prov.submitCount(); got != 0 {
		t.Errorf("provider POSTs = %d, want 0 when the guard errors", got)
	}
}

// The manual path must not consult the automation guard at all: it is byte-for-byte
// the behaviour it had before this feature.
func TestManualPathIsNotGuarded(t *testing.T) {
	guard := &countingGuard{allow: false, reason: "should never be consulted"}
	svc, st, prov := automatedEnv(t, guard)

	confirmed(t, svc, st, "tw1", "manual-key-01", autoIP, "manual rotation")
	svc.RunOnce(context.Background())

	if got := guard.callCount(); got != 0 {
		t.Errorf("the guard was consulted %d times on a manual operation, want 0", got)
	}
	if got := prov.submitCount(); got != 1 {
		t.Errorf("provider POSTs = %d, want 1", got)
	}
}

// A blocked automated operation must not hold the slot: the next attempt must be
// able to proceed once the guard allows.
func TestBlockedOperationReleasesSlot(t *testing.T) {
	guard := &countingGuard{allow: false, reason: "paused"}
	svc, st, prov := automatedEnv(t, guard)

	if _, _, err := svc.SubmitAutomated(context.Background(), autoRequest("gaep_rel1")); err != nil {
		t.Fatal(err)
	}
	svc.RunOnce(context.Background())
	if got := prov.submitCount(); got != 0 {
		t.Fatalf("provider POSTs = %d, want 0", got)
	}

	// The guard clears; a new episode on the same Server may now act.
	guard.allow = true
	st.mu.Lock()
	st.states["tw1"] = store.IPRotationCurrentIP{
		ServerID: "tw1", Address: autoIP, State: string(iprotation.IPStateConfirmed),
	}
	st.mu.Unlock()
	if _, _, err := svc.SubmitAutomated(context.Background(), autoRequest("gaep_rel2")); err != nil {
		t.Fatalf("second submit: %v", err)
	}
	svc.RunOnce(context.Background())
	if got := prov.submitCount(); got != 1 {
		t.Errorf("provider POSTs = %d, want 1 after the guard cleared", got)
	}
}

// The automated idempotency key must be deterministic and always valid.
func TestAutomatedIdempotencyKey(t *testing.T) {
	if got := AutomatedIdempotencyKey("gaep_abc12345"); got != "auto_gaep_abc12345" {
		t.Errorf("key = %q", got)
	}
	if got := AutomatedIdempotencyKey("  gaep_abc12345  "); got != "auto_gaep_abc12345" {
		t.Errorf("key with whitespace = %q", got)
	}
	// Every key must satisfy the store's validator, whatever the episode shape.
	for _, episode := range []string{
		"gaep_abc12345", "gaep_" + "0123456789abcdef01234567", "short",
	} {
		key := AutomatedIdempotencyKey(episode)
		if err := iprotation.ValidateIdempotencyKey(key); err != nil {
			t.Errorf("key %q for episode %q is invalid: %v", key, episode, err)
		}
	}
}
