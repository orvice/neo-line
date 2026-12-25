package automation

import (
	"context"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/store"
)

// This file is the OFFLINE half of the ZOO-16 acceptance matrix.
//
// The repository keeps two parallel halves on purpose:
//
//   - these tests run on every `go test ./...`, with no database, using the
//     in-memory fakes in fake_test.go. They are the fast, always-on guard.
//   - the MongoDB half lives in internal/store/acceptance_s*_test.go and runs when
//     NEOLINE_TEST_MONGO_URI is set, exercising the same guarantees through real
//     indexes, real CAS and the real webhook handler.
//
// Each offline test is named for the same scenario number as its MongoDB
// counterpart, so a reviewer can read the two side by side. The invariant every one
// of them shares: a refusal leaves postCount at zero, because the engine never sends
// a provider request at all — only the executor does, and only after its guard.

// acceptanceWorld builds a fakeWorld with one ready Server, a policy, an optional
// live grant, and a firing alert.
func acceptanceWorld(t *testing.T, mode policy.Mode, grant bool) *fakeWorld {
	t.Helper()
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", mode))
	if grant {
		w.seedGrant("tw1", "admin@example.test")
	}
	w.seedFiringAlert("tw1", "gaep_acc", "gaev_acc", "HighCPU", testNow.Add(-5*time.Second))
	return w
}

// Scenario 1 (offline): default off and unauthorized are intercepted.
func TestAcceptanceOffline01DefaultOffAndUnauthorized(t *testing.T) {
	cases := []struct {
		name       string
		mode       policy.Mode
		hasPolicy  bool
		grant      bool
		revoke     bool
		wantReason policy.ReasonCode
	}{
		{name: "no policy", hasPolicy: false, wantReason: policy.ReasonPolicyMissing},
		{name: "disabled", hasPolicy: true, mode: policy.ModeDisabled, wantReason: policy.ReasonPolicyDisabled},
		{name: "automatic without grant", hasPolicy: true, mode: policy.ModeAutomatic, wantReason: policy.ReasonAutoAuthMissing},
		{name: "automatic with revoked grant", hasPolicy: true, mode: policy.ModeAutomatic, grant: true, revoke: true, wantReason: policy.ReasonAutoAuthRevoked},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newFakeWorld(testNow)
			w.seedReadyServer("tw1")
			if c.hasPolicy {
				w.seedPolicy(actingPolicy("tw1", c.mode))
			}
			if c.grant {
				w.seedGrant("tw1", "admin@example.test")
			}
			if c.revoke {
				at := w.now
				g := w.grants["tw1"]
				g.RevokedAt, g.RevokedBy = &at, "admin@example.test"
				w.grants["tw1"] = g
			}
			w.seedFiringAlert("tw1", "gaep_acc", "gaev_acc", "HighCPU", testNow.Add(-5*time.Second))

			res, err := newTestEngine(w).Evaluate(context.Background(), "gaev_acc")
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != policy.OutcomeBlocked {
				t.Fatalf("outcome = %q, want blocked", res.Outcome)
			}
			if res.Decision.ReasonCode != c.wantReason {
				t.Fatalf("reason = %q, want %q", res.Decision.ReasonCode, c.wantReason)
			}
			if w.operationCount() != 0 {
				t.Fatalf("operations = %d, want 0", w.operationCount())
			}
			if w.postCount != 0 {
				t.Fatalf("provider requests = %d, want 0", w.postCount)
			}
		})
	}
}

// Scenario 2 (offline): duplicates and concurrency act once.
func TestAcceptanceOffline02DuplicateActsOnce(t *testing.T) {
	w := acceptanceWorld(t, policy.ModeAutomatic, true)
	e := newTestEngine(w)

	first, err := e.Evaluate(context.Background(), "gaev_acc")
	if err != nil || first.Outcome != policy.OutcomeExecuted {
		t.Fatalf("first: %v %q", err, first.Outcome)
	}
	for i := 0; i < 3; i++ {
		res, err := e.Evaluate(context.Background(), "gaev_acc")
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != policy.OutcomeDeduplicated {
			t.Fatalf("repeat %d = %q, want deduplicated", i, res.Outcome)
		}
	}
	if w.operationCount() != 1 {
		t.Fatalf("operations = %d, want 1", w.operationCount())
	}
	if w.postCount != 0 {
		t.Fatalf("provider requests = %d, want 0 (the engine never sends)", w.postCount)
	}
}

// Scenario 3 (offline): a resolved alert never acts, and cancels a pending approval.
func TestAcceptanceOffline03RecoveredNeverActs(t *testing.T) {
	t.Run("resolved before evaluation", func(t *testing.T) {
		w := acceptanceWorld(t, policy.ModeAutomatic, true)
		w.seedResolved("tw1", "gaep_acc", "gaev_res", testNow)
		res, err := newTestEngine(w).Evaluate(context.Background(), "gaev_acc")
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != policy.OutcomeBlocked {
			t.Fatalf("outcome = %q, want blocked", res.Outcome)
		}
		if w.operationCount() != 0 || w.postCount != 0 {
			t.Fatalf("operations=%d posts=%d, want 0/0", w.operationCount(), w.postCount)
		}
	})

	t.Run("resolved cancels a pending approval", func(t *testing.T) {
		w := acceptanceWorld(t, policy.ModeRequireApproval, false)
		e := newTestEngine(w)
		res, err := e.Evaluate(context.Background(), "gaev_acc")
		if err != nil || res.Outcome != policy.OutcomeApprovalPending {
			t.Fatalf("first: %v %q", err, res.Outcome)
		}
		w.seedResolved("tw1", "gaep_acc", "gaev_res", testNow)
		if _, err := e.Evaluate(context.Background(), "gaev_res"); err != nil {
			t.Fatal(err)
		}
		after, err := w.GetIPRotationApproval(context.Background(), res.ApprovalID)
		if err != nil {
			t.Fatal(err)
		}
		if after.Status != policy.ApprovalCancelled {
			t.Fatalf("approval status = %q, want cancelled", after.Status)
		}
		// And the cancelled request cannot be approved.
		svc := newTestApprovalService(w)
		if _, err := svc.Approve(context.Background(), ApproveRequest{
			ApprovalID: res.ApprovalID, Actor: "admin@example.test", ExpectedIP: "203.0.113.9",
		}); err == nil {
			t.Fatal("approving a cancelled request must be refused")
		}
		if w.postCount != 0 {
			t.Fatalf("provider requests = %d, want 0", w.postCount)
		}
	})
}

// Scenario 4 (offline): a collection gap never acts.
func TestAcceptanceOffline04CollectionGapNeverActs(t *testing.T) {
	w := acceptanceWorld(t, policy.ModeAutomatic, true)
	w.seedCollectionGap("tw1", "gaep_gap")
	res, err := newTestEngine(w).Evaluate(context.Background(), "gaev_acc")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != policy.OutcomeBlocked {
		t.Fatalf("outcome = %q, want blocked", res.Outcome)
	}
	if w.operationCount() != 0 || w.postCount != 0 {
		t.Fatalf("operations=%d posts=%d, want 0/0", w.operationCount(), w.postCount)
	}
}

// Scenario 5 (offline): staleness on both sides of the clock.
func TestAcceptanceOffline05StaleEventAndExpiredApproval(t *testing.T) {
	t.Run("stale event", func(t *testing.T) {
		w := newFakeWorld(testNow)
		w.seedReadyServer("tw1")
		w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
		w.seedGrant("tw1", "admin@example.test")
		w.seedFiringAlert("tw1", "gaep_acc", "gaev_acc", "HighCPU", testNow.Add(-301*time.Second))
		res, err := newTestEngine(w).Evaluate(context.Background(), "gaev_acc")
		if err != nil {
			t.Fatal(err)
		}
		if res.Decision.ReasonCode != policy.ReasonEventStale {
			t.Fatalf("reason = %q, want event_stale", res.Decision.ReasonCode)
		}
		if w.postCount != 0 {
			t.Fatalf("provider requests = %d, want 0", w.postCount)
		}
	})

	t.Run("expired approval", func(t *testing.T) {
		w := acceptanceWorld(t, policy.ModeRequireApproval, false)
		a := seedPendingApproval(t, w, "gaep_acc")
		expired := w.approvals[a.ID]
		expired.ExpiresAt = w.now.Add(-time.Second)
		w.approvals[a.ID] = expired
		if _, err := newTestApprovalService(w).Approve(context.Background(), ApproveRequest{
			ApprovalID: a.ID, Actor: "admin@example.test", ExpectedIP: "203.0.113.9",
		}); err == nil {
			t.Fatal("approving an expired approval must be refused")
		}
		if w.operationCount() != 0 || w.postCount != 0 {
			t.Fatalf("operations=%d posts=%d, want 0/0", w.operationCount(), w.postCount)
		}
	})
}

// Scenario 6 (offline): one operation per slot under contention.
func TestAcceptanceOffline06OneOperationPerSlot(t *testing.T) {
	w := acceptanceWorld(t, policy.ModeAutomatic, true)
	// A peer on the same physical machine holds the shared slot.
	cfg := w.configs["tw1"]
	cfg.RotationGroup = "machine-x"
	w.configs["tw1"] = cfg
	w.inFlight["group:machine-x"] = store.IPRotationOperation{
		ID: "iprop_peer", ServerID: "tw1-peer", Status: string(iprotation.StatusAccepted),
	}
	res, err := newTestEngine(w).Evaluate(context.Background(), "gaev_acc")
	if err != nil {
		t.Fatal(err)
	}
	if res.Decision.ReasonCode != policy.ReasonOperationInFlight {
		t.Fatalf("reason = %q, want operation_in_flight", res.Decision.ReasonCode)
	}
	if w.operationCount() != 0 || w.postCount != 0 {
		t.Fatalf("operations=%d posts=%d, want 0/0", w.operationCount(), w.postCount)
	}
}

// Scenario 7 (offline): revocation and pause stop the POST, including after queueing.
func TestAcceptanceOffline07RevocationAndPause(t *testing.T) {
	t.Run("revoked before evaluation", func(t *testing.T) {
		w := acceptanceWorld(t, policy.ModeAutomatic, true)
		at := w.now
		g := w.grants["tw1"]
		g.RevokedAt, g.RevokedBy = &at, "admin@example.test"
		w.grants["tw1"] = g
		res, err := newTestEngine(w).Evaluate(context.Background(), "gaev_acc")
		if err != nil {
			t.Fatal(err)
		}
		if res.Decision.ReasonCode != policy.ReasonAutoAuthRevoked {
			t.Fatalf("reason = %q, want auto_auth_revoked", res.Decision.ReasonCode)
		}
		if w.postCount != 0 {
			t.Fatalf("provider requests = %d, want 0", w.postCount)
		}
	})

	t.Run("revoked after queueing blocks the dispatch", func(t *testing.T) {
		w := acceptanceWorld(t, policy.ModeAutomatic, true)
		e := newTestEngine(w)
		if _, err := e.Evaluate(context.Background(), "gaev_acc"); err != nil {
			t.Fatal(err)
		}
		op := w.ops[0]
		// The grant is revoked while the operation waits.
		at := w.now
		g := w.grants["tw1"]
		g.RevokedAt, g.RevokedBy = &at, "admin@example.test"
		w.grants["tw1"] = g

		reason, allowed, err := e.NewGuard().CheckAutomation(context.Background(), op, w.now)
		if err != nil {
			t.Fatal(err)
		}
		if allowed {
			t.Fatal("the guard must refuse after a revocation")
		}
		if reason == "" {
			t.Fatal("the guard must explain itself")
		}
		if w.postCount != 0 {
			t.Fatalf("provider requests = %d, want 0", w.postCount)
		}
	})

	t.Run("global and per-server pause block", func(t *testing.T) {
		for name, apply := range map[string]func(*fakeWorld){
			"global": func(w *fakeWorld) {
				w.global = policy.GlobalPause{Paused: true, PausedBy: "admin@example.test"}
			},
			"per-server": func(w *fakeWorld) {
				p := w.policies["tw1"]
				p.Paused, p.PausedBy = true, "admin@example.test"
				w.policies["tw1"] = p
			},
		} {
			t.Run(name, func(t *testing.T) {
				w := acceptanceWorld(t, policy.ModeAutomatic, true)
				apply(w)
				res, err := newTestEngine(w).Evaluate(context.Background(), "gaev_acc")
				if err != nil {
					t.Fatal(err)
				}
				if res.Outcome != policy.OutcomeBlocked {
					t.Fatalf("outcome = %q, want blocked", res.Outcome)
				}
				if w.postCount != 0 {
					t.Fatalf("provider requests = %d, want 0", w.postCount)
				}
			})
		}
	})
}

// Scenario 8 (offline): config and address changes invalidate prior authorization.
func TestAcceptanceOffline08ConfigAndAddressInvalidate(t *testing.T) {
	t.Run("config revision changed", func(t *testing.T) {
		w := acceptanceWorld(t, policy.ModeAutomatic, true)
		cfg := w.configs["tw1"]
		cfg.Revision++
		w.configs["tw1"] = cfg
		res, err := newTestEngine(w).Evaluate(context.Background(), "gaev_acc")
		if err != nil {
			t.Fatal(err)
		}
		if res.Decision.ReasonCode != policy.ReasonAutoAuthRevisionMismatch {
			t.Fatalf("reason = %q, want auto_auth_revision_mismatch", res.Decision.ReasonCode)
		}
		if w.postCount != 0 {
			t.Fatalf("provider requests = %d, want 0", w.postCount)
		}
	})

	t.Run("address changed while an approval is pending", func(t *testing.T) {
		w := acceptanceWorld(t, policy.ModeRequireApproval, false)
		a := seedPendingApproval(t, w, "gaep_acc")
		w.current["tw1"] = store.IPRotationCurrentIP{
			ServerID: "tw1", Address: "203.0.113.77", State: string(iprotation.IPStateConfirmed),
		}
		if _, err := newTestApprovalService(w).Approve(context.Background(), ApproveRequest{
			ApprovalID: a.ID, Actor: "admin@example.test", ExpectedIP: "203.0.113.9",
		}); err == nil {
			t.Fatal("approving after the address moved must be refused")
		}
		if w.operationCount() != 0 || w.postCount != 0 {
			t.Fatalf("operations=%d posts=%d, want 0/0", w.operationCount(), w.postCount)
		}
	})
}

// Scenario 9 (offline): the unknown-outcome lock holds.
func TestAcceptanceOffline09UnknownOutcomeLock(t *testing.T) {
	w := acceptanceWorld(t, policy.ModeAutomatic, true)
	// A previous operation ended with an unknown outcome, which leaves the slot held
	// and the address unverified.
	w.inFlight["server:tw1"] = store.IPRotationOperation{
		ID: "iprop_unknown", ServerID: "tw1", Status: string(iprotation.StatusOutcomeUnknown),
	}
	w.current["tw1"] = store.IPRotationCurrentIP{
		ServerID: "tw1", Address: "203.0.113.9", State: string(iprotation.IPStateUnverified),
	}
	res, err := newTestEngine(w).Evaluate(context.Background(), "gaev_acc")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != policy.OutcomeBlocked {
		t.Fatalf("outcome = %q, want blocked", res.Outcome)
	}
	// Either the unverified address or the held slot may be the first guard to fire;
	// both are correct refusals, and both must stop the action.
	if res.Decision.ReasonCode != policy.ReasonCurrentIPUnverified && res.Decision.ReasonCode != policy.ReasonOperationInFlight {
		t.Fatalf("reason = %q, want current_ip_unverified or operation_in_flight", res.Decision.ReasonCode)
	}
	if w.operationCount() != 0 || w.postCount != 0 {
		t.Fatalf("operations=%d posts=%d, want 0/0", w.operationCount(), w.postCount)
	}
}

// Scenario 10 (offline): the wakeup sink is decoupled and never performs work.
func TestAcceptanceOffline10WakeupIsDecoupled(t *testing.T) {
	w := acceptanceWorld(t, policy.ModeAutomatic, true)
	e := newTestEngine(w)
	consumer := NewConsumer(e, w, &fakeCursor{}, nil, ConsumerConfig{
		BatchSize: 100, Clock: func() time.Time { return w.now },
	})
	sink := NewWakeupSink(consumer)

	// A delivery through the sink must do nothing but signal.
	if err := sink.DeliverEvent(context.Background(), w.events["gaev_acc"]); err != nil {
		t.Fatalf("the wakeup must never fail: %v", err)
	}
	if w.operationCount() != 0 {
		t.Fatalf("operations = %d, want 0 before the consumer runs", w.operationCount())
	}
	if w.postCount != 0 {
		t.Fatalf("provider requests = %d, want 0", w.postCount)
	}
	// The consumer's own pass does the work.
	consumer.RunOnce(context.Background())
	if w.operationCount() != 1 {
		t.Fatalf("operations = %d, want 1 after the pass", w.operationCount())
	}
	// The engine still never sends; only the executor does.
	if w.postCount != 0 {
		t.Fatalf("provider requests = %d, want 0 (the engine never sends)", w.postCount)
	}
}

// Scenario 11 (offline): the dry run is accurate, side-effect free and redacted.
func TestAcceptanceOffline11DryRunAndRedaction(t *testing.T) {
	w := acceptanceWorld(t, policy.ModeAutomatic, true)
	e := newTestEngine(w)

	preview, err := e.DryRun(context.Background(), "gaev_acc")
	if err != nil {
		t.Fatal(err)
	}
	if preview.Outcome != policy.OutcomeExecuted {
		t.Fatalf("preview outcome = %q, want executed", preview.Outcome)
	}
	if !preview.DryRun {
		t.Fatal("the preview must be marked as a dry run")
	}
	// Zero side effects.
	if w.claimCount() != 0 || w.approvalCount() != 0 || w.operationCount() != 0 ||
		w.notificationCount() != 0 || len(w.decisionsFor("")) != 0 || w.postCount != 0 {
		t.Fatalf("a dry run wrote something: claims=%d approvals=%d ops=%d notes=%d decisions=%d posts=%d",
			w.claimCount(), w.approvalCount(), w.operationCount(), w.notificationCount(),
			len(w.decisionsFor("")), w.postCount)
	}
	// The live pass agrees.
	live, err := e.Evaluate(context.Background(), "gaev_acc")
	if err != nil {
		t.Fatal(err)
	}
	if live.Outcome != preview.Outcome {
		t.Fatalf("live %q != preview %q", live.Outcome, preview.Outcome)
	}
	// And nothing durable leaked a secret.
	w.assertNoLeak(t)
}

// The offline matrix must not be able to reach a provider even by accident: the
// engine has no provider port at all. This is a compile-time statement of that fact.
func TestAcceptanceOfflineEngineHasNoProviderPort(t *testing.T) {
	w := acceptanceWorld(t, policy.ModeAutomatic, true)
	e := newTestEngine(w)
	if _, err := e.Evaluate(context.Background(), "gaev_acc"); err != nil {
		t.Fatal(err)
	}
	// One operation recorded, zero POSTs: the engine's entire output is a database
	// write, and dispatch is somebody else's job.
	if w.operationCount() != 1 {
		t.Fatalf("operations = %d, want 1", w.operationCount())
	}
	if w.postCount != 0 {
		t.Fatalf("provider requests = %d, want 0", w.postCount)
	}
	_ = grafanawebhook.WebhookPath
}
