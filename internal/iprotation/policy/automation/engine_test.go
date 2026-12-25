package automation

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/store"
)

var testNow = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

func newTestEngine(w *fakeWorld) *Engine {
	return New(w, w, w, w,
		WithEventScanner(w),
		WithNotifier(w),
		WithTrackerReader(w),
		WithClock(func() time.Time { return w.now }),
	)
}

// actingPolicy is the minimal policy that can act, used as the base of the
// mode-specific tests.
func actingPolicy(serverID string, mode policy.Mode) policy.Policy {
	return policy.Policy{
		ServerID: serverID, Mode: mode, Revision: 1,
		Match:              policy.MatchRules{AlertNames: []string{"HighCPU"}},
		MaxEventAgeSeconds: 300, ApprovalTTLSeconds: 900,
		NotifyGroupIDs: []string{"ntf_ops"},
	}
}

// Every mode must be honoured, and a Server with no policy must never act. This is
// the primary "default off" guarantee for TW1/VN1/PH1.
func TestModesBehaveAsConfigured(t *testing.T) {
	cases := []struct {
		name          string
		policy        *policy.Policy
		grant         bool
		wantOutcome   policy.Outcome
		wantOps       int
		wantApprovals int
		wantNotified  int
	}{
		{name: "no policy is disabled", policy: nil, wantOutcome: policy.OutcomeBlocked, wantOps: 0},
		{name: "disabled", policy: ptr(actingPolicy("tw1", policy.ModeDisabled)), wantOutcome: policy.OutcomeBlocked},
		{name: "notify only", policy: ptr(actingPolicy("tw1", policy.ModeNotifyOnly)), wantOutcome: policy.OutcomeNotified, wantNotified: 1},
		{name: "require approval", policy: ptr(actingPolicy("tw1", policy.ModeRequireApproval)), wantOutcome: policy.OutcomeApprovalPending, wantApprovals: 1, wantNotified: 1},
		{name: "automatic without grant", policy: ptr(actingPolicy("tw1", policy.ModeAutomatic)), wantOutcome: policy.OutcomeBlocked},
		{name: "automatic with grant", policy: ptr(actingPolicy("tw1", policy.ModeAutomatic)), grant: true, wantOutcome: policy.OutcomeExecuted, wantOps: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newFakeWorld(testNow)
			w.seedReadyServer("tw1")
			if c.policy != nil {
				w.seedPolicy(*c.policy)
			}
			if c.grant {
				w.seedGrant("tw1", "admin@example.test")
			}
			w.seedFiringAlert("tw1", "gaep_1", "gaev_1", "HighCPU", testNow.Add(-10*time.Second))
			e := newTestEngine(w)

			res, err := e.Evaluate(context.Background(), "gaev_1")
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if res.Outcome != c.wantOutcome {
				t.Errorf("outcome = %q, want %q (reason %q)", res.Outcome, c.wantOutcome, res.Decision.ReasonCode)
			}
			if got := w.operationCount(); got != c.wantOps {
				t.Errorf("operations = %d, want %d", got, c.wantOps)
			}
			if got := w.approvalCount(); got != c.wantApprovals {
				t.Errorf("approvals = %d, want %d", got, c.wantApprovals)
			}
			if got := w.notificationCount(); got != c.wantNotified {
				t.Errorf("notifications = %d, want %d", got, c.wantNotified)
			}
			// The engine never sends a provider request, in any mode.
			if w.postCount != 0 {
				t.Errorf("the engine sent %d provider requests, want 0", w.postCount)
			}
			w.assertNoLeak(t)
		})
	}
}

func ptr[T any](v T) *T { return &v }

// An automatic decision requires a live explicit authorization. Each way it can be
// invalid must block, and none may record an operation.
func TestAutomaticRequiresLiveAuthorization(t *testing.T) {
	cases := []struct {
		name       string
		mutate     func(*fakeWorld)
		wantReason policy.ReasonCode
	}{
		{
			name:       "no grant",
			mutate:     func(w *fakeWorld) {},
			wantReason: policy.ReasonAutoAuthMissing,
		},
		{
			name: "revoked",
			mutate: func(w *fakeWorld) {
				at := w.now.Add(-time.Minute)
				g := w.grants["tw1"]
				g.RevokedAt, g.RevokedBy = &at, "admin@example.test"
				w.grants["tw1"] = g
			},
			wantReason: policy.ReasonAutoAuthRevoked,
		},
		{
			name: "expired",
			mutate: func(w *fakeWorld) {
				at := w.now.Add(-time.Second)
				g := w.grants["tw1"]
				g.ExpiresAt = &at
				w.grants["tw1"] = g
			},
			wantReason: policy.ReasonAutoAuthExpired,
		},
		{
			name: "config revision changed",
			mutate: func(w *fakeWorld) {
				cfg := w.configs["tw1"]
				cfg.Revision++
				w.configs["tw1"] = cfg
			},
			wantReason: policy.ReasonAutoAuthRevisionMismatch,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newFakeWorld(testNow)
			w.seedReadyServer("tw1")
			w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
			if c.name != "no grant" {
				w.seedGrant("tw1", "admin@example.test")
			}
			c.mutate(w)
			w.seedFiringAlert("tw1", "gaep_1", "gaev_1", "HighCPU", testNow.Add(-5*time.Second))
			e := newTestEngine(w)

			res, err := e.Evaluate(context.Background(), "gaev_1")
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != policy.OutcomeBlocked {
				t.Fatalf("outcome = %q, want blocked", res.Outcome)
			}
			if res.Decision.ReasonCode != c.wantReason {
				t.Errorf("reason = %q, want %q", res.Decision.ReasonCode, c.wantReason)
			}
			if got := w.operationCount(); got != 0 {
				t.Errorf("operations = %d, want 0", got)
			}
			if w.postCount != 0 {
				t.Errorf("provider requests = %d, want 0", w.postCount)
			}
			// A refusal must not consume the lifecycle's one action.
			if got := w.claimCount(); got != 0 {
				t.Errorf("claims = %d, want 0 (a refusal must not claim)", got)
			}
		})
	}
}

// Revoking the authorization must not touch the policy's mode or match rules, so a
// re-grant restores exactly the previous behaviour.
func TestRevocationPreservesPolicyAndRegrantRestores(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
	w.seedGrant("tw1", "admin@example.test")
	w.seedFiringAlert("tw1", "gaep_1", "gaev_1", "HighCPU", testNow.Add(-5*time.Second))
	e := newTestEngine(w)

	if res, err := e.Evaluate(context.Background(), "gaev_1"); err != nil || res.Outcome != policy.OutcomeExecuted {
		t.Fatalf("first evaluation: %v %q", err, res.Outcome)
	}
	// The first operation occupies the Server's one rotation slot; let it finish
	// before a second episode may act, exactly as production requires.
	w.completeOperations()

	// Revoke and try a new episode.
	at := w.now
	g := w.grants["tw1"]
	g.RevokedAt, g.RevokedBy = &at, "admin@example.test"
	w.grants["tw1"] = g
	w.seedFiringAlert("tw1", "gaep_2", "gaev_2", "HighCPU", testNow.Add(-5*time.Second))
	res, err := e.Evaluate(context.Background(), "gaev_2")
	if err != nil {
		t.Fatal(err)
	}
	if res.Decision.ReasonCode != policy.ReasonAutoAuthRevoked {
		t.Errorf("reason = %q, want auto_auth_revoked", res.Decision.ReasonCode)
	}
	// The policy itself is untouched.
	p := w.policies["tw1"]
	if p.Mode != policy.ModeAutomatic || len(p.Match.AlertNames) != 1 {
		t.Errorf("revoking the grant changed the policy: %+v", p)
	}
	if got := w.operationCount(); got != 1 {
		t.Errorf("operations = %d, want 1 (only the first episode)", got)
	}

	// Re-granting restores action for a new episode. The previous operation still
	// holds the slot, so it is settled first: a second rotation on the same Server
	// must wait for the first to finish.
	w.completeOperations()
	w.seedGrant("tw1", "admin@example.test")
	w.seedFiringAlert("tw1", "gaep_3", "gaev_3", "HighCPU", testNow.Add(-5*time.Second))
	if res, err := e.Evaluate(context.Background(), "gaev_3"); err != nil || res.Outcome != policy.OutcomeExecuted {
		t.Fatalf("after re-grant: %v %q", err, res.Outcome)
	}
}

// Repeated and concurrent evaluation of the same alert lifecycle must produce at
// most one action, and exactly one provider request at most.
func TestDuplicateAndConcurrentEvaluationActsOnce(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
	w.seedGrant("tw1", "admin@example.test")
	w.seedFiringAlert("tw1", "gaep_dup", "gaev_dup", "HighCPU", testNow.Add(-5*time.Second))
	e := newTestEngine(w)

	// Sequential repeats: the first acts, the rest are deduplicated.
	for i := 0; i < 3; i++ {
		res, err := e.Evaluate(context.Background(), "gaev_dup")
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && res.Outcome != policy.OutcomeExecuted {
			t.Fatalf("first evaluation = %q, want executed", res.Outcome)
		}
		if i > 0 && res.Outcome != policy.OutcomeDeduplicated {
			t.Errorf("repeat %d = %q, want deduplicated", i, res.Outcome)
		}
	}
	if got := w.operationCount(); got != 1 {
		t.Errorf("operations = %d, want 1", got)
	}

	// Concurrent evaluation of a fresh episode. The first operation is settled
	// first so the slot is free, which is what isolates the race under test: the
	// competition is for the episode claim, not for the slot.
	w.completeOperations()
	w.seedFiringAlert("tw1", "gaep_race", "gaev_race", "HighCPU", testNow.Add(-5*time.Second))
	const racers = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	var mu sync.Mutex
	outcomes := map[policy.Outcome]int{}
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := e.Evaluate(context.Background(), "gaev_race")
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("concurrent evaluate: %v", err)
				return
			}
			outcomes[res.Outcome]++
		}()
	}
	close(start)
	wg.Wait()
	if outcomes[policy.OutcomeExecuted] != 1 {
		t.Errorf("executed = %d, want exactly 1 (outcomes %v)", outcomes[policy.OutcomeExecuted], outcomes)
	}
	// The losers either lost the claim (deduplicated) or found the slot taken by
	// the winner. Both are correct refusals; what must never happen is a second
	// operation.
	if got := outcomes[policy.OutcomeDeduplicated] + outcomes[policy.OutcomeBlocked]; got != racers-1 {
		t.Errorf("refusals = %d, want %d (outcomes %v)", got, racers-1, outcomes)
	}
	if got := w.operationCount(); got != 2 {
		t.Errorf("operations = %d, want 2 (one per episode)", got)
	}
}

// A resolved alert must never act, and a pending approval for it must be cancelled
// so it cannot be approved later.
func TestResolvedAlertNeverActs(t *testing.T) {
	t.Run("resolved before evaluation", func(t *testing.T) {
		w := newFakeWorld(testNow)
		w.seedReadyServer("tw1")
		w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
		w.seedGrant("tw1", "admin@example.test")
		w.seedFiringAlert("tw1", "gaep_r", "gaev_fire", "HighCPU", testNow.Add(-30*time.Second))
		w.seedResolved("tw1", "gaep_r", "gaev_res", testNow.Add(-5*time.Second))
		e := newTestEngine(w)

		res, err := e.Evaluate(context.Background(), "gaev_fire")
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != policy.OutcomeBlocked {
			t.Errorf("outcome = %q, want blocked", res.Outcome)
		}
		if res.Decision.ReasonCode != policy.ReasonEpisodeResolved && res.Decision.ReasonCode != policy.ReasonAlertNotActionable {
			t.Errorf("reason = %q", res.Decision.ReasonCode)
		}
		if got := w.operationCount(); got != 0 {
			t.Errorf("operations = %d, want 0", got)
		}
		if w.postCount != 0 {
			t.Errorf("provider requests = %d, want 0", w.postCount)
		}
	})

	t.Run("resolved while approval pending cancels it", func(t *testing.T) {
		w := newFakeWorld(testNow)
		w.seedReadyServer("tw1")
		w.seedPolicy(actingPolicy("tw1", policy.ModeRequireApproval))
		w.seedFiringAlert("tw1", "gaep_a", "gaev_fire", "HighCPU", testNow.Add(-30*time.Second))
		e := newTestEngine(w)

		res, err := e.Evaluate(context.Background(), "gaev_fire")
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != policy.OutcomeApprovalPending {
			t.Fatalf("outcome = %q, want approval_pending", res.Outcome)
		}
		approval, err := w.GetIPRotationApproval(context.Background(), res.ApprovalID)
		if err != nil || approval.Status != policy.ApprovalPending {
			t.Fatalf("approval = %+v %v", approval, err)
		}

		// The alert resolves. Evaluating the resolved event must cancel the request.
		w.seedResolved("tw1", "gaep_a", "gaev_res", testNow.Add(-time.Second))
		if _, err := e.Evaluate(context.Background(), "gaev_res"); err != nil {
			t.Fatal(err)
		}
		after, err := w.GetIPRotationApproval(context.Background(), res.ApprovalID)
		if err != nil {
			t.Fatal(err)
		}
		if after.Status != policy.ApprovalCancelled {
			t.Errorf("approval status = %q, want cancelled", after.Status)
		}
		if after.Decidable(w.now) {
			t.Error("a cancelled approval must not be decidable")
		}
		// The cancellation must be audited with a stable reason.
		found := false
		for _, d := range w.decisionsFor(policy.OutcomeApprovalRejected) {
			if d.ReasonCode == policy.ReasonEpisodeResolved && d.ApprovalID == res.ApprovalID {
				found = true
			}
		}
		if !found {
			t.Error("the cancellation was not audited with reason episode_resolved")
		}
		// Cancelling must not act.
		if got := w.operationCount(); got != 0 {
			t.Errorf("operations = %d, want 0", got)
		}
	})
}

// A collection gap must block: no_data / collection_error means the observation
// pipeline is broken, so a threshold alert on top of it is not trustworthy.
func TestCollectionGapBlocks(t *testing.T) {
	t.Run("no_data event", func(t *testing.T) {
		w := newFakeWorld(testNow)
		w.seedReadyServer("tw1")
		w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
		w.seedGrant("tw1", "admin@example.test")
		w.events["gaev_nodata"] = grafanawebhook.NormalizedAlertEvent{
			EventID: "gaev_nodata", EpisodeID: "gaep_nd", ServerID: "tw1",
			SignalKind: grafanawebhook.SignalNoData, State: grafanawebhook.StateNoData,
			ReceivedAt: testNow, MappingStatus: grafanawebhook.MappingResolved,
		}
		e := newTestEngine(w)
		res, err := e.Evaluate(context.Background(), "gaev_nodata")
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != policy.OutcomeNoPolicy && res.Outcome != policy.OutcomeBlocked {
			t.Errorf("outcome = %q, want a refusal", res.Outcome)
		}
		if got := w.operationCount(); got != 0 {
			t.Errorf("operations = %d, want 0", got)
		}
	})

	t.Run("active collection_error on the same server", func(t *testing.T) {
		w := newFakeWorld(testNow)
		w.seedReadyServer("tw1")
		w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
		w.seedGrant("tw1", "admin@example.test")
		w.seedFiringAlert("tw1", "gaep_hc", "gaev_hc", "HighCPU", testNow.Add(-5*time.Second))
		w.seedCollectionGap("tw1", "gaep_gap")
		e := newTestEngine(w)

		res, err := e.Evaluate(context.Background(), "gaev_hc")
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != policy.OutcomeBlocked {
			t.Errorf("outcome = %q, want blocked", res.Outcome)
		}
		if got := w.operationCount(); got != 0 {
			t.Errorf("operations = %d, want 0", got)
		}
		if w.postCount != 0 {
			t.Errorf("provider requests = %d, want 0", w.postCount)
		}
	})
}

// A stale event must not act: it may describe a condition that has since changed.
func TestStaleEventBlocks(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
	w.seedGrant("tw1", "admin@example.test")
	// 301 seconds old, one past the 300s window.
	w.seedFiringAlert("tw1", "gaep_old", "gaev_old", "HighCPU", testNow.Add(-301*time.Second))
	e := newTestEngine(w)

	res, err := e.Evaluate(context.Background(), "gaev_old")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != policy.OutcomeBlocked || res.Decision.ReasonCode != policy.ReasonEventStale {
		t.Errorf("outcome/reason = %q/%q, want blocked/event_stale", res.Outcome, res.Decision.ReasonCode)
	}
	if got := w.operationCount(); got != 0 {
		t.Errorf("operations = %d, want 0", got)
	}

	// Just inside the window it acts, so the boundary is not accidentally closed.
	w.seedFiringAlert("tw1", "gaep_new", "gaev_new", "HighCPU", testNow.Add(-299*time.Second))
	if res, err := e.Evaluate(context.Background(), "gaev_new"); err != nil || res.Outcome != policy.OutcomeExecuted {
		t.Fatalf("fresh event: %v %q", err, res.Outcome)
	}
}

// Slot exclusion and the unknown-outcome lock must both block, including a peer in
// the same rotation group.
func TestSlotExclusionBlocks(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*fakeWorld)
	}{
		{
			name: "accepted operation in flight",
			setup: func(w *fakeWorld) {
				w.inFlight["server:tw1"] = store.IPRotationOperation{
					ID: "iprop_busy", ServerID: "tw1", Status: string(iprotation.StatusAccepted),
				}
			},
		},
		{
			name: "outcome unknown lock",
			setup: func(w *fakeWorld) {
				w.inFlight["server:tw1"] = store.IPRotationOperation{
					ID: "iprop_unknown", ServerID: "tw1", Status: string(iprotation.StatusOutcomeUnknown),
				}
			},
		},
		{
			name: "rotation group peer holds the slot",
			setup: func(w *fakeWorld) {
				cfg := w.configs["tw1"]
				cfg.RotationGroup = "machine-a"
				w.configs["tw1"] = cfg
				w.inFlight["group:machine-a"] = store.IPRotationOperation{
					ID: "iprop_peer", ServerID: "tw1-alt", Status: string(iprotation.StatusAccepted),
				}
			},
		},
		{
			name: "current ip unverified",
			setup: func(w *fakeWorld) {
				w.current["tw1"] = store.IPRotationCurrentIP{
					ServerID: "tw1", Address: "203.0.113.9", State: string(iprotation.IPStateUnverified),
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newFakeWorld(testNow)
			w.seedReadyServer("tw1")
			w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
			w.seedGrant("tw1", "admin@example.test")
			w.seedFiringAlert("tw1", "gaep_s", "gaev_s", "HighCPU", testNow.Add(-5*time.Second))
			c.setup(w)
			e := newTestEngine(w)

			res, err := e.Evaluate(context.Background(), "gaev_s")
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != policy.OutcomeBlocked {
				t.Fatalf("outcome = %q, want blocked (reason %q)", res.Outcome, res.Decision.ReasonCode)
			}
			if got := w.operationCount(); got != 0 {
				t.Errorf("operations = %d, want 0", got)
			}
			if w.postCount != 0 {
				t.Errorf("provider requests = %d, want 0", w.postCount)
			}
		})
	}
}

// Both pauses must block, and a pause must not lose the configured mode or rules.
func TestPausesBlock(t *testing.T) {
	t.Run("global pause", func(t *testing.T) {
		w := newFakeWorld(testNow)
		w.seedReadyServer("tw1")
		w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
		w.seedGrant("tw1", "admin@example.test")
		w.global = policy.GlobalPause{Paused: true, PausedBy: "admin@example.test", Revision: 1}
		w.seedFiringAlert("tw1", "gaep_g", "gaev_g", "HighCPU", testNow.Add(-5*time.Second))
		e := newTestEngine(w)

		res, err := e.Evaluate(context.Background(), "gaev_g")
		if err != nil {
			t.Fatal(err)
		}
		if res.Decision.ReasonCode != policy.ReasonGlobalPaused {
			t.Errorf("reason = %q, want global_paused", res.Decision.ReasonCode)
		}
		if got := w.operationCount(); got != 0 {
			t.Errorf("operations = %d, want 0", got)
		}
	})

	t.Run("per-server pause preserves configuration", func(t *testing.T) {
		w := newFakeWorld(testNow)
		w.seedReadyServer("tw1")
		p := actingPolicy("tw1", policy.ModeAutomatic)
		p.Paused = true
		p.PausedBy = "admin@example.test"
		w.seedPolicy(p)
		w.seedGrant("tw1", "admin@example.test")
		w.seedFiringAlert("tw1", "gaep_p", "gaev_p", "HighCPU", testNow.Add(-5*time.Second))
		e := newTestEngine(w)

		res, err := e.Evaluate(context.Background(), "gaev_p")
		if err != nil {
			t.Fatal(err)
		}
		if res.Decision.ReasonCode != policy.ReasonPolicyPaused {
			t.Errorf("reason = %q, want policy_paused", res.Decision.ReasonCode)
		}
		if got := w.operationCount(); got != 0 {
			t.Errorf("operations = %d, want 0", got)
		}
		// The stored policy still carries its mode and rules.
		stored := w.policies["tw1"]
		if stored.Mode != policy.ModeAutomatic || len(stored.Match.AlertNames) != 1 {
			t.Errorf("pause lost configuration: %+v", stored)
		}
	})
}

// A policy whose match rules are empty must never act, whatever its mode.
func TestEmptyMatchRulesNeverAct(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	p := actingPolicy("tw1", policy.ModeAutomatic)
	p.Match = policy.MatchRules{}
	w.seedPolicy(p)
	w.seedGrant("tw1", "admin@example.test")
	w.seedFiringAlert("tw1", "gaep_e", "gaev_e", "HighCPU", testNow.Add(-5*time.Second))
	e := newTestEngine(w)

	res, err := e.Evaluate(context.Background(), "gaev_e")
	if err != nil {
		t.Fatal(err)
	}
	if res.Decision.ReasonCode != policy.ReasonNoMatchRules {
		t.Errorf("reason = %q, want no_match_rules", res.Decision.ReasonCode)
	}
	if got := w.operationCount(); got != 0 {
		t.Errorf("operations = %d, want 0", got)
	}
}

// An alert that does not match the whitelist must be refused, and so must one that
// matches the name but not the labels.
func TestNonMatchingAlertBlocks(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	p := actingPolicy("tw1", policy.ModeAutomatic)
	p.Match = policy.MatchRules{AlertNames: []string{"HighCPU"}, MatchLabels: map[string]string{"node": "tw1"}}
	w.seedPolicy(p)
	w.seedGrant("tw1", "admin@example.test")
	w.seedFiringAlert("tw1", "gaep_m", "gaev_m", "DiskFull", testNow.Add(-5*time.Second))
	e := newTestEngine(w)

	res, err := e.Evaluate(context.Background(), "gaev_m")
	if err != nil {
		t.Fatal(err)
	}
	if res.Decision.ReasonCode != policy.ReasonAlertNotMatched {
		t.Errorf("reason = %q, want alert_not_matched", res.Decision.ReasonCode)
	}
	if got := w.operationCount(); got != 0 {
		t.Errorf("operations = %d, want 0", got)
	}
}

// The optional IP tracker gate must fail closed when the tracker is not explicitly
// healthy, and must be inert when the gate is off.
func TestIPTrackerGate(t *testing.T) {
	run := func(t *testing.T, gate bool, health store.ServerIPObservationHealth) policy.Outcome {
		t.Helper()
		w := newFakeWorld(testNow)
		w.seedReadyServer("tw1")
		p := actingPolicy("tw1", policy.ModeAutomatic)
		p.RequireIPTrackerHealthy = gate
		w.seedPolicy(p)
		w.seedGrant("tw1", "admin@example.test")
		w.trackers["tw1"] = store.ServerIPTracker{ServerID: "tw1", Health: health}
		w.seedFiringAlert("tw1", "gaep_t", "gaev_t", "HighCPU", testNow.Add(-5*time.Second))
		res, err := newTestEngine(w).Evaluate(context.Background(), "gaev_t")
		if err != nil {
			t.Fatal(err)
		}
		return res.Outcome
	}
	if got := run(t, false, store.ServerIPObservationHealthError); got != policy.OutcomeExecuted {
		t.Errorf("gate off with an unhealthy tracker = %q, want executed", got)
	}
	if got := run(t, true, store.ServerIPObservationHealthHealthy); got != policy.OutcomeExecuted {
		t.Errorf("gate on with a healthy tracker = %q, want executed", got)
	}
	if got := run(t, true, store.ServerIPObservationHealthError); got != policy.OutcomeBlocked {
		t.Errorf("gate on with an unhealthy tracker = %q, want blocked", got)
	}
	if got := run(t, true, store.ServerIPObservationHealthUnknown); got != policy.OutcomeBlocked {
		t.Errorf("gate on with an unknown tracker = %q, want blocked", got)
	}
}

// A rotation config that is missing, disabled or incomplete must block.
func TestRotationConfigGuards(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*fakeWorld)
	}{
		{name: "config missing", mutate: func(w *fakeWorld) { delete(w.configs, "tw1") }},
		{name: "config disabled", mutate: func(w *fakeWorld) {
			c := w.configs["tw1"]
			c.Enabled = false
			w.configs["tw1"] = c
		}},
		{name: "endpoint missing", mutate: func(w *fakeWorld) {
			c := w.configs["tw1"]
			c.EndpointURL, c.EndpointHost = "", ""
			w.configs["tw1"] = c
		}},
		{name: "server disabled", mutate: func(w *fakeWorld) {
			s := w.servers["tw1"]
			s.Enabled = false
			w.servers["tw1"] = s
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newFakeWorld(testNow)
			w.seedReadyServer("tw1")
			w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
			w.seedGrant("tw1", "admin@example.test")
			c.mutate(w)
			w.seedFiringAlert("tw1", "gaep_c", "gaev_c", "HighCPU", testNow.Add(-5*time.Second))
			res, err := newTestEngine(w).Evaluate(context.Background(), "gaev_c")
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != policy.OutcomeBlocked {
				t.Errorf("outcome = %q, want blocked", res.Outcome)
			}
			if got := w.operationCount(); got != 0 {
				t.Errorf("operations = %d, want 0", got)
			}
		})
	}
}

// The dry run must reach the same verdict as a live pass and must write nothing.
func TestDryRunIsSideEffectFreeAndAgrees(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
	w.seedGrant("tw1", "admin@example.test")
	w.seedFiringAlert("tw1", "gaep_d", "gaev_d", "HighCPU", testNow.Add(-5*time.Second))
	e := newTestEngine(w)

	preview, err := e.DryRun(context.Background(), "gaev_d")
	if err != nil {
		t.Fatal(err)
	}
	if !preview.DryRun {
		t.Error("the preview must be marked as a dry run")
	}
	if preview.Outcome != policy.OutcomeExecuted {
		t.Errorf("preview outcome = %q, want executed", preview.Outcome)
	}
	// Nothing may be written.
	if got := w.claimCount(); got != 0 {
		t.Errorf("claims = %d, want 0", got)
	}
	if got := w.approvalCount(); got != 0 {
		t.Errorf("approvals = %d, want 0", got)
	}
	if got := w.operationCount(); got != 0 {
		t.Errorf("operations = %d, want 0", got)
	}
	if got := w.notificationCount(); got != 0 {
		t.Errorf("notifications = %d, want 0", got)
	}
	if got := len(w.decisionsFor("")); got != 0 {
		t.Errorf("decisions = %d, want 0 (a dry run must not write audit)", got)
	}
	if w.postCount != 0 {
		t.Errorf("provider requests = %d, want 0", w.postCount)
	}

	// The live pass must reach the same conclusion.
	live, err := e.Evaluate(context.Background(), "gaev_d")
	if err != nil {
		t.Fatal(err)
	}
	if live.Outcome != preview.Outcome {
		t.Errorf("live outcome %q != preview %q", live.Outcome, preview.Outcome)
	}
}

// A blocking dry run must agree with the live refusal too, including the reason.
func TestDryRunAgreesOnRefusal(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
	// No grant: both paths must say auto_auth_missing.
	w.seedFiringAlert("tw1", "gaep_x", "gaev_x", "HighCPU", testNow.Add(-5*time.Second))
	e := newTestEngine(w)

	preview, err := e.DryRun(context.Background(), "gaev_x")
	if err != nil {
		t.Fatal(err)
	}
	live, err := e.Evaluate(context.Background(), "gaev_x")
	if err != nil {
		t.Fatal(err)
	}
	if preview.Outcome != live.Outcome {
		t.Errorf("preview outcome %q != live %q", preview.Outcome, live.Outcome)
	}
	if preview.ReasonCode != live.Decision.ReasonCode {
		t.Errorf("preview reason %q != live %q", preview.ReasonCode, live.Decision.ReasonCode)
	}
	if got := w.operationCount(); got != 0 {
		t.Errorf("operations = %d, want 0", got)
	}
}

// Notification content must be redacted: no endpoint, credential or raw payload.
func TestNotificationIsRedacted(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	p := actingPolicy("tw1", policy.ModeNotifyOnly)
	w.seedPolicy(p)
	w.seedFiringAlert("tw1", "gaep_n", "gaev_n", "HighCPU", testNow.Add(-5*time.Second))
	e := newTestEngine(w)

	if _, err := e.Evaluate(context.Background(), "gaev_n"); err != nil {
		t.Fatal(err)
	}
	if w.notificationCount() != 1 {
		t.Fatalf("notifications = %d, want 1", w.notificationCount())
	}
	note := w.notifications[0]
	if note.ServerID != "tw1" || note.EpisodeID != "gaep_n" {
		t.Errorf("notification identity = %+v", note)
	}
	for _, bad := range rawSecretSamples {
		if strings.Contains(note.Summary, bad) {
			t.Errorf("notification summary leaked %q: %q", bad, note.Summary)
		}
	}
	w.assertNoLeak(t)
}

// A failed notification must not roll back the decision: the lifecycle already had
// its one action, and retrying would re-notify forever.
func TestNotificationFailureDoesNotUndoDecision(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeNotifyOnly))
	w.seedFiringAlert("tw1", "gaep_f", "gaev_f", "HighCPU", testNow.Add(-5*time.Second))
	w.notifyErr = errors.New("webhook down")
	e := newTestEngine(w)

	res, err := e.Evaluate(context.Background(), "gaev_f")
	if err != nil {
		t.Fatalf("a delivery failure must not fail the evaluation: %v", err)
	}
	if res.Outcome != policy.OutcomeNotified {
		t.Errorf("outcome = %q, want notified", res.Outcome)
	}
	if got := w.claimCount(); got != 1 {
		t.Errorf("claims = %d, want 1 (the decision stands)", got)
	}
	// A repeat is still deduplicated, so it does not retry the notification.
	res2, err := e.Evaluate(context.Background(), "gaev_f")
	if err != nil {
		t.Fatal(err)
	}
	if res2.Outcome != policy.OutcomeDeduplicated {
		t.Errorf("repeat outcome = %q, want deduplicated", res2.Outcome)
	}
}

// A transient submit failure must refund the claim, so the episode can act once it
// recovers rather than being silently consumed.
func TestSubmitFailureRefundsClaim(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
	w.seedGrant("tw1", "admin@example.test")
	w.seedFiringAlert("tw1", "gaep_sf", "gaev_sf", "HighCPU", testNow.Add(-5*time.Second))
	w.failSubmit = true
	e := newTestEngine(w)

	if _, err := e.Evaluate(context.Background(), "gaev_sf"); err == nil {
		t.Fatal("expected the submit failure to surface")
	}
	if got := w.claimCount(); got != 0 {
		t.Errorf("claims = %d, want 0 after a refund", got)
	}
	// The retry now succeeds and acts exactly once.
	res, err := e.Evaluate(context.Background(), "gaev_sf")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != policy.OutcomeExecuted {
		t.Errorf("retry outcome = %q, want executed", res.Outcome)
	}
	if got := w.operationCount(); got != 1 {
		t.Errorf("operations = %d, want 1", got)
	}
}

// The automatic operation must carry the frozen provenance the storage layer
// requires, and the idempotency key must derive from the episode.
func TestAutomaticOperationProvenance(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
	w.seedGrant("tw1", "grantor@example.test")
	w.seedFiringAlert("tw1", "gaep_prov", "gaev_prov", "HighCPU", testNow.Add(-5*time.Second))
	e := newTestEngine(w)

	if _, err := e.Evaluate(context.Background(), "gaev_prov"); err != nil {
		t.Fatal(err)
	}
	if len(w.ops) != 1 {
		t.Fatalf("operations = %d, want 1", len(w.ops))
	}
	op := w.ops[0]
	a := op.Authorization
	if a.Trigger != string(iprotation.TriggerAutomatic) {
		t.Errorf("trigger = %q, want automatic", a.Trigger)
	}
	if a.Source != string(iprotation.SourcePolicy) {
		t.Errorf("source = %q, want policy", a.Source)
	}
	if a.PolicyRevision != 1 {
		t.Errorf("policy_revision = %d, want 1", a.PolicyRevision)
	}
	if a.AlertEpisodeID != "gaep_prov" || a.AlertEventID != "gaev_prov" {
		t.Errorf("alert identity = %+v", a)
	}
	// The grantor stands behind an automatic operation.
	if a.AuthorizedBy != "grantor@example.test" {
		t.Errorf("authorized_by = %q, want the grantor", a.AuthorizedBy)
	}
	if op.IdempotencyKey != "auto_gaep_prov" {
		t.Errorf("idempotency_key = %q", op.IdempotencyKey)
	}
}

// The executor guard is the TOCTOU closure: each condition that can change between
// the decision and the POST must stop it.
func TestGuardBlocksChangedState(t *testing.T) {
	baseOp := func() store.IPRotationOperation {
		return store.IPRotationOperation{
			ID: "iprop_g", ServerID: "tw1",
			Authorization: store.IPRotationAuthorization{
				Trigger: string(iprotation.TriggerAutomatic), Source: string(iprotation.SourcePolicy),
				PolicyRevision: 1, AlertEpisodeID: "gaep_g", AlertEventID: "gaev_g",
				ExpectedCurrentIP: "203.0.113.9",
			},
		}
	}
	setup := func() (*fakeWorld, *Guard) {
		w := newFakeWorld(testNow)
		w.seedReadyServer("tw1")
		w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
		w.seedGrant("tw1", "admin@example.test")
		w.seedFiringAlert("tw1", "gaep_g", "gaev_g", "HighCPU", testNow.Add(-5*time.Second))
		return w, newTestEngine(w).NewGuard()
	}

	t.Run("allows when nothing changed", func(t *testing.T) {
		_, g := setup()
		reason, allowed, err := g.CheckAutomation(context.Background(), baseOp(), testNow)
		if err != nil || !allowed {
			t.Fatalf("guard = %q %t %v, want allowed", reason, allowed, err)
		}
	})
	t.Run("blocks when the alert resolved", func(t *testing.T) {
		w, g := setup()
		w.seedResolved("tw1", "gaep_g", "gaev_res", testNow)
		reason, allowed, err := g.CheckAutomation(context.Background(), baseOp(), testNow)
		if err != nil {
			t.Fatal(err)
		}
		if allowed || !strings.Contains(reason, "no longer firing") {
			t.Errorf("guard = %q %t, want blocked on resolution", reason, allowed)
		}
	})
	t.Run("blocks when the global pause was engaged", func(t *testing.T) {
		w, g := setup()
		w.global = policy.GlobalPause{Paused: true, PausedBy: "admin@example.test"}
		reason, allowed, err := g.CheckAutomation(context.Background(), baseOp(), testNow)
		if err != nil {
			t.Fatal(err)
		}
		if allowed || !strings.Contains(reason, "globally") {
			t.Errorf("guard = %q %t, want blocked on global pause", reason, allowed)
		}
	})
	t.Run("blocks when the per-server pause was engaged", func(t *testing.T) {
		w, g := setup()
		p := w.policies["tw1"]
		p.Paused, p.PausedBy = true, "admin@example.test"
		w.policies["tw1"] = p
		reason, allowed, err := g.CheckAutomation(context.Background(), baseOp(), testNow)
		if err != nil {
			t.Fatal(err)
		}
		if allowed || !strings.Contains(reason, "paused") {
			t.Errorf("guard = %q %t, want blocked on pause", reason, allowed)
		}
	})
	t.Run("blocks when the grant was revoked", func(t *testing.T) {
		w, g := setup()
		at := testNow
		grant := w.grants["tw1"]
		grant.RevokedAt, grant.RevokedBy = &at, "admin@example.test"
		w.grants["tw1"] = grant
		reason, allowed, err := g.CheckAutomation(context.Background(), baseOp(), testNow)
		if err != nil {
			t.Fatal(err)
		}
		if allowed || !strings.Contains(reason, "revoked") {
			t.Errorf("guard = %q %t, want blocked on revocation", reason, allowed)
		}
	})
	t.Run("blocks when the mode changed", func(t *testing.T) {
		w, g := setup()
		p := w.policies["tw1"]
		p.Mode = policy.ModeNotifyOnly
		w.policies["tw1"] = p
		reason, allowed, err := g.CheckAutomation(context.Background(), baseOp(), testNow)
		if err != nil {
			t.Fatal(err)
		}
		if allowed {
			t.Errorf("guard allowed %q despite a mode change", reason)
		}
	})
	t.Run("blocks when the policy revision changed", func(t *testing.T) {
		w, g := setup()
		p := w.policies["tw1"]
		p.Revision = 2
		w.policies["tw1"] = p
		reason, allowed, err := g.CheckAutomation(context.Background(), baseOp(), testNow)
		if err != nil {
			t.Fatal(err)
		}
		if allowed || !strings.Contains(reason, "policy changed") {
			t.Errorf("guard = %q %t, want blocked on revision change", reason, allowed)
		}
	})
	t.Run("blocks when a collection gap appeared", func(t *testing.T) {
		w, g := setup()
		w.seedCollectionGap("tw1", "gaep_gap")
		reason, allowed, err := g.CheckAutomation(context.Background(), baseOp(), testNow)
		if err != nil {
			t.Fatal(err)
		}
		if allowed || !strings.Contains(reason, "collection-error") {
			t.Errorf("guard = %q %t, want blocked on a collection gap", reason, allowed)
		}
	})
	t.Run("blocks when the event went stale", func(t *testing.T) {
		w, g := setup()
		op := baseOp()
		later := testNow.Add(10 * time.Minute)
		reason, allowed, err := g.CheckAutomation(context.Background(), op, later)
		if err != nil {
			t.Fatal(err)
		}
		if allowed || !strings.Contains(reason, "stale") {
			t.Errorf("guard = %q %t, want blocked on staleness", reason, allowed)
		}
		_ = w
	})
	t.Run("manual operations are not guarded", func(t *testing.T) {
		_, g := setup()
		op := baseOp()
		op.Authorization.Trigger = string(iprotation.TriggerManual)
		reason, allowed, err := g.CheckAutomation(context.Background(), op, testNow)
		if err != nil || !allowed {
			t.Errorf("manual guard = %q %t %v, want allowed", reason, allowed, err)
		}
	})
}

// The consumer must evaluate every recorded event, and a re-run must not act twice.
func TestConsumerEvaluatesAndIsIdempotent(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
	w.seedGrant("tw1", "admin@example.test")
	w.seedFiringAlert("tw1", "gaep_c1", "gaev_c1", "HighCPU", testNow.Add(-10*time.Second))
	e := newTestEngine(w)
	cursor := &fakeCursor{}
	c := NewConsumer(e, w, cursor, nil, ConsumerConfig{BatchSize: 100, Clock: func() time.Time { return w.now }})

	c.RunOnce(context.Background())
	if got := w.operationCount(); got != 1 {
		t.Fatalf("operations = %d, want 1", got)
	}
	if cursor.cursor.ReceivedAt.IsZero() {
		t.Error("the cursor was not advanced")
	}

	// A second pass over the same window must not act again.
	c.RunOnce(context.Background())
	if got := w.operationCount(); got != 1 {
		t.Errorf("operations after a second pass = %d, want 1", got)
	}
}

// The consumer must keep going after a single unreadable event, so one poison
// event cannot stop every other alert.
func TestConsumerContinuesPastAFailingEvent(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeNotifyOnly))
	w.seedFiringAlert("tw1", "gaep_ok", "gaev_ok", "HighCPU", testNow.Add(-10*time.Second))
	// An event whose episode lookup will fail hard (not "not found").
	w.events["gaev_bad"] = grafanawebhook.NormalizedAlertEvent{
		EventID: "gaev_bad", EpisodeID: "gaep_missing", ServerID: "tw1",
		SignalKind: grafanawebhook.SignalMetricAlert, State: grafanawebhook.StateFiring,
		ReceivedAt: testNow.Add(-9 * time.Second), MappingStatus: grafanawebhook.MappingResolved,
	}
	e := newTestEngine(w)
	c := NewConsumer(e, w, &fakeCursor{}, nil, ConsumerConfig{BatchSize: 100, Clock: func() time.Time { return w.now }})

	c.RunOnce(context.Background())
	// The good event was still evaluated and notified.
	if w.notificationCount() != 1 {
		t.Errorf("notifications = %d, want 1 (the good event must still be handled)", w.notificationCount())
	}
}

// The wakeup sink must never fail and must never act: it only signals.
func TestWakeupSinkNeverFailsAndNeverActs(t *testing.T) {
	woken := 0
	sink := NewWakeupSink(wakerFunc(func() { woken++ }))
	event := grafanawebhook.NormalizedAlertEvent{EventID: "gaev_w", ServerID: "tw1", State: grafanawebhook.StateFiring}
	if err := sink.DeliverEvent(context.Background(), event); err != nil {
		t.Fatalf("DeliverEvent: %v", err)
	}
	if woken != 1 {
		t.Errorf("wakeups = %d, want 1", woken)
	}
	// A nil waker is a valid deployment: the sink is a no-op and still cannot fail.
	if err := NewWakeupSink(nil).DeliverEvent(context.Background(), event); err != nil {
		t.Errorf("nil waker: %v", err)
	}
}

type wakerFunc func()

func (f wakerFunc) Wake() { f() }

// A non-actionable event is never an error and never acts.
func TestNonActionableEventIsInert(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
	w.seedGrant("tw1", "admin@example.test")
	w.events["gaev_unmapped"] = grafanawebhook.NormalizedAlertEvent{
		EventID: "gaev_unmapped", EpisodeID: "gaep_u",
		SignalKind: grafanawebhook.SignalMetricAlert, State: grafanawebhook.StateFiring,
		ReceivedAt: testNow, MappingStatus: grafanawebhook.MappingUnmapped,
	}
	e := newTestEngine(w)
	res, err := e.Evaluate(context.Background(), "gaev_unmapped")
	if err != nil {
		t.Fatalf("a non-actionable event must not error: %v", err)
	}
	if res.Outcome == policy.OutcomeExecuted {
		t.Error("an unmapped event must never execute")
	}
	if got := w.operationCount(); got != 0 {
		t.Errorf("operations = %d, want 0", got)
	}
	if got := w.claimCount(); got != 0 {
		t.Errorf("claims = %d, want 0", got)
	}
}
