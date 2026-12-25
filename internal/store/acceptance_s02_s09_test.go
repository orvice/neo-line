package store_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/executor"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/iprotation/policy/automation"
	"github.com/orvice/neo-line/internal/store"
)

// Scenario 2 of the acceptance matrix: duplicate alerts and at-most-once per alert
// lifecycle.
//
// The alert episode is the unit of at-most-once. The webhook receiver deduplicates
// at the transport level by (episode_id, state); the engine deduplicates at the
// lifecycle level by (server_id, episode_id). Both must hold under repetition and
// under concurrency, and the fake provider's POST count is the proof.
func TestAcceptance02DuplicateAlertActsOnce(t *testing.T) {
	t.Run("automatic: repeated deliveries produce exactly one POST", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")

		// Deliver the same firing payload three times, as Grafana retries would.
		for i := 0; i < 3; i++ {
			if code := h.deliver(accFixture(t, "firing_server_id.json"), true); code != 202 {
				t.Fatalf("delivery %d status = %d, want 202", i, code)
			}
		}
		// The receiver deduplicates semantically, so three deliveries become one
		// recorded transition — which is itself the first line of at-most-once.
		if got := len(h.events()); got != 1 {
			t.Fatalf("events = %d, want 1 after repeated deliveries", got)
		}

		// Repeated consumer and executor passes must not act twice.
		for i := 0; i < 3; i++ {
			h.settle()
		}
		h.assertOnePost("automatic duplicate deliveries")
		if got := h.operationCount(); got != 1 {
			t.Fatalf("operations = %d, want exactly 1", got)
		}

		// Re-evaluating the same lifecycle directly is the second line of defence (a
		// cursor rewind, a replica restart, or a second replica scanning the same
		// window all hit this path). It must be a no-op reported as deduplicated.
		again, err := h.engine.Evaluate(context.Background(), h.firingEventID())
		if err != nil {
			t.Fatalf("re-evaluate: %v", err)
		}
		if again.Outcome != policy.OutcomeDeduplicated {
			t.Fatalf("re-evaluation outcome = %q, want deduplicated", again.Outcome)
		}
		if !again.Duplicate {
			t.Fatal("re-evaluation must report Duplicate")
		}
		if got := h.operationCount(); got != 1 {
			t.Fatalf("operations = %d, want still 1 after re-evaluation", got)
		}
		h.dispatchOnce()
		h.assertOnePost("after re-evaluation")
		h.assertNoLeak("duplicate deliveries")
	})

	t.Run("automatic: 8 concurrent consumer replicas still act once", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")
		h.deliverFiring()

		// Eight independent consumers over the same store, as eight replicas would
		// be. Each has its own in-process state; only MongoDB CAS arbitrates.
		consumers := make([]*automationConsumerHandle, 0, 8)
		for i := 0; i < 8; i++ {
			consumers = append(consumers, h.newConsumerReplica())
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for _, c := range consumers {
			wg.Add(1)
			go func(c *automationConsumerHandle) {
				defer wg.Done()
				<-start
				c.RunOnce()
			}(c)
		}
		close(start)
		wg.Wait()

		// Exactly one operation was claimed, whatever the interleaving.
		if got := h.operationCount(); got != 1 {
			t.Fatalf("operations = %d, want exactly 1 across 8 replicas", got)
		}
		// And the one allowed POST happens once.
		h.dispatchOnce()
		h.assertOnePost("8 concurrent replicas")
	})

	t.Run("notify only: repeats notify once and never POST", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		// Notifications are delivered through the policy's NotifyGroup references, so
		// the policy must actually name one. The harness's recording notifier resolves
		// every referenced group, so the assertion is about the engine's fan-out, not
		// about a real webhook.
		p := accActingPolicy(accServerID, policy.ModeNotifyOnly)
		group, err := h.store.CreateNotifyGroup(context.Background(), store.NotifyGroup{Name: "acc-ops"})
		if err != nil {
			t.Fatalf("create notify group: %v", err)
		}
		p.NotifyGroupIDs = []string{group.ID}
		h.seedPolicy(p)

		for i := 0; i < 3; i++ {
			h.deliverFiring()
			h.settle()
		}
		h.assertNoPost("notify only repeats")
		if got := h.operationCount(); got != 0 {
			t.Fatalf("operations = %d, want 0", got)
		}
		// One lifecycle, one notification.
		if got := h.notificationCount(); got != 1 {
			t.Fatalf("notifications = %d, want exactly 1", got)
		}
	})

	t.Run("require approval: repeats create one approval and never POST", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeRequireApproval))

		for i := 0; i < 3; i++ {
			h.deliverFiring()
			h.settle()
		}
		h.assertNoPost("require approval repeats")
		if got := len(h.approvalsList()); got != 1 {
			t.Fatalf("approvals = %d, want exactly 1", got)
		}
		if got := h.operationCount(); got != 0 {
			t.Fatalf("operations = %d, want 0 before any approval", got)
		}
	})
}

// automationConsumerHandle is one consumer replica over the shared harness store.
type automationConsumerHandle struct {
	run func()
}

func (c *automationConsumerHandle) RunOnce() { c.run() }

// newConsumerReplica builds an independent consumer (its own engine and cursor read)
// over the same store, provider and clock.
func (h *accHarness) newConsumerReplica() *automationConsumerHandle {
	engine := h.newEngineReplica()
	consumer := automation.NewConsumer(engine, h.alerts, h.store, accLogger(h.t), automation.ConsumerConfig{
		BatchSize: 100, Clock: h.now,
	})
	return &automationConsumerHandle{run: func() { consumer.RunOnce(context.Background()) }}
}

// recordSyntheticGap writes an active no_data episode for serverID.
//
// The repository's no_data / collection_error fixtures carry no server_id (they rely
// on a node alias), so a scenario that needs "this Server currently has a collection
// gap" writes the episode directly. That keeps the test about the guard rather than
// about label mapping, which other scenarios already cover.
func (h *accHarness) recordSyntheticGap(t *testing.T, serverID, episodeID string) {
	t.Helper()
	ctx := context.Background()
	now := h.now()
	if _, err := h.alerts.ApplyEvent(ctx, grafanawebhook.NormalizedAlertEvent{
		EventID: "gaev_" + episodeID, DedupKey: "gadk_" + episodeID, EpisodeID: episodeID,
		SourceID: accSourceID, Fingerprint: "fp_" + episodeID,
		AlertName:  "DatasourceError",
		SignalKind: grafanawebhook.SignalCollectionError,
		State:      grafanawebhook.StateCollectionError,
		StartsAt:   now.Add(-2 * time.Minute), ReceivedAt: now.Add(-time.Minute), LastSeenAt: now,
		ServerID: serverID, MappingStatus: grafanawebhook.MappingResolved,
		MatchedLabels: map[string]string{"node": serverID},
		DeliveryCount: 1,
	}); err != nil {
		t.Fatalf("record collection gap %s: %v", episodeID, err)
	}
	episode, err := h.alerts.GetEpisode(ctx, episodeID)
	if err != nil {
		t.Fatalf("get gap episode: %v", err)
	}
	if episode.ServerID != serverID {
		t.Fatalf("gap episode resolved to %q, want %q", episode.ServerID, serverID)
	}
}

// newEngineReplica builds an engine over the shared ports. Each replica gets its own
// engine value, which is what makes the concurrency scenario meaningful: the only
// thing arbitrating between replicas is MongoDB.
func (h *accHarness) newEngineReplica() *automation.Engine {
	return automation.New(
		h.alerts, h.store, h.store, automation.NewExecutorSubmitter(h.exec),
		automation.WithEventScanner(h.alerts),
		automation.WithNotifier(accNotifier{sender: h.notifier}),
		automation.WithTrackerReader(h.store),
		automation.WithClock(h.now),
		automation.WithLogger(accLogger(h.t)),
	)
}

// recordSyntheticFiring inserts a firing metric event plus its live episode directly
// into the webhook store.
//
// It exists for the cases a fixture cannot express: a second episode on a peer
// Server, or a new episode arriving after an earlier one left the slot locked. The
// event is built to satisfy the frozen contract's IsActionableAlert exactly as a
// normalized delivery would, so the engine treats it identically.
func (h *accHarness) recordSyntheticFiring(t *testing.T, serverID, episodeID, eventID string) string {
	t.Helper()
	ctx := context.Background()
	now := h.now()
	event := grafanawebhook.NormalizedAlertEvent{
		EventID: eventID, DedupKey: "gadk_" + eventID, EpisodeID: episodeID,
		SourceID: accSourceID, Fingerprint: "fp_" + episodeID,
		AlertName: "NeoLineMonitorDown", RuleUID: "rule-tcp-down",
		SignalKind: grafanawebhook.SignalMetricAlert, State: grafanawebhook.StateFiring,
		StartsAt: now.Add(-time.Minute), ReceivedAt: now.Add(-time.Second), LastSeenAt: now,
		ServerID: serverID, MappingStatus: grafanawebhook.MappingResolved,
		MatchedLabels: map[string]string{"node": serverID},
		DeliveryCount: 1,
	}
	episode := grafanawebhook.AlertEpisode{
		EpisodeID: episodeID, SourceID: accSourceID, Fingerprint: "fp_" + episodeID,
		AlertName: "NeoLineMonitorDown", RuleUID: "rule-tcp-down",
		SignalKind: grafanawebhook.SignalMetricAlert, State: grafanawebhook.StateFiring,
		MappingStatus: grafanawebhook.MappingResolved, ServerID: serverID,
		StartsAt: now.Add(-time.Minute), FirstSeenAt: now.Add(-time.Minute), LastSeenAt: now,
		DeliveryCount: 1, LastEventID: eventID,
		MatchedLabels: map[string]string{"node": serverID},
	}
	// ApplyEvent is the store's atomic admission path; it enforces the same
	// monotonicity and deduplication a real delivery does.
	if _, err := h.alerts.ApplyEvent(ctx, event); err != nil {
		t.Fatalf("apply synthetic event %s: %v", eventID, err)
	}
	// The episode snapshot is normally written by the same call; ensure it reflects
	// this Server for the cases where ApplyEvent kept an earlier snapshot.
	if got, err := h.alerts.GetEpisode(ctx, episodeID); err == nil {
		episode = got
	}
	if episode.ServerID != serverID {
		t.Fatalf("episode %s resolved to %q, want %q", episodeID, episode.ServerID, serverID)
	}
	return eventID
}

// Scenario 3 of the acceptance matrix: a recovered alert never rotates.
//
// Three distinct moments are covered, because each is a different code path:
//   - A: the episode was already resolved when the consumer evaluated it;
//   - B: an approval was pending and the alert resolved, so it must be cancelled
//     and the approval must be refused;
//   - C: the operation was queued (pending_dispatch) and the alert resolved before
//     the executor sent its POST, so the pre-dispatch re-check must abort it.
func TestAcceptance03RecoveredAlertNeverRotates(t *testing.T) {
	t.Run("A: resolved before evaluation", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")

		// Both transitions arrive before any consumer pass, so the live episode is
		// already resolved when the firing event is evaluated.
		h.deliverFiring()
		h.deliverResolved()
		h.settle()

		h.assertNoPost("A: resolved before evaluation")
		if got := h.operationCount(); got != 0 {
			t.Fatalf("operations = %d, want 0", got)
		}
		// The refusal must be auditable.
		reasons := accReasons(h.decisions())
		if !reasons[policy.ReasonEpisodeResolved] && !reasons[policy.ReasonAlertNotActionable] {
			t.Fatalf("decision reasons = %v, want a resolved/al-not-actionable refusal", accReasonList(h.decisions()))
		}
	})

	t.Run("B: resolved while an approval is pending cancels it", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeRequireApproval))

		h.deliverFiring()
		h.consumeOnce()
		approvals := h.approvalsList()
		if len(approvals) != 1 {
			t.Fatalf("approvals = %d, want 1", len(approvals))
		}
		approvalID := approvals[0].ID
		if approvals[0].Status != policy.ApprovalPending {
			t.Fatalf("approval status = %q, want pending", approvals[0].Status)
		}

		// The alert resolves.
		h.deliverResolved()
		h.consumeOnce()

		after, err := h.store.GetIPRotationApproval(context.Background(), approvalID)
		if err != nil {
			t.Fatalf("get approval: %v", err)
		}
		if after.Status != policy.ApprovalCancelled {
			t.Fatalf("approval status = %q, want cancelled after resolution", after.Status)
		}

		// An admin trying to approve it now must be refused, and nothing may be sent.
		if _, err := h.approvals.Approve(context.Background(), automation.ApproveRequest{
			ApprovalID: approvalID, Actor: "admin@example.test", ExpectedIP: accOldIP,
		}); err == nil {
			t.Fatal("approving a cancelled approval must be refused")
		}
		h.dispatchOnce()
		h.assertNoPost("B: resolved while pending")
		if got := h.operationCount(); got != 0 {
			t.Fatalf("operations = %d, want 0", got)
		}
	})

	t.Run("C: resolved after queueing but before the POST", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")

		// The consumer records the operation (pending_dispatch) but the executor has
		// not run yet.
		h.deliverFiring()
		h.consumeOnce()
		if got := h.operationCount(); got != 1 {
			t.Fatalf("operations = %d, want 1 queued", got)
		}
		// Nothing was sent yet: the operation is only recorded.
		h.assertNoPost("C: after queueing")

		// The alert resolves while the operation is queued.
		h.deliverResolved()
		// The consumer processes the resolved transition, then the executor runs.
		h.settle()

		h.assertNoPost("C: resolved before dispatch")
		// The queued operation must be settled as failed by the pre-dispatch re-check,
		// not left dangling and not dispatched.
		ops := h.operations()
		if len(ops) != 1 {
			t.Fatalf("operations = %d, want 1", len(ops))
		}
		if ops[0].Status != string(iprotation.StatusFailed) {
			t.Fatalf("operation status = %q, want failed (blocked before dispatch)", ops[0].Status)
		}
		if ops[0].ExecutionState == string(iprotation.ExecutionDispatching) {
			t.Fatal("a blocked operation must never reach DISPATCHING")
		}
	})
}

// Scenario 4 of the acceptance matrix: a collection gap is not a reason to rotate.
//
// Grafana's no_data and collection_error signals mean the observation pipeline is
// broken, not that the service is unhealthy. Acting on a threshold alert while the
// Server's metrics are not being collected would act on evidence nobody is
// refreshing, so all three shapes must be refused.
func TestAcceptance04CollectionGapNeverRotates(t *testing.T) {
	t.Run("DatasourceNoData payload", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")
		// This fixture's outer status is firing, which is exactly the trap: the
		// signal kind is what matters, not the outer status.
		h.deliverFixture("no_data_datasource.json")
		h.settle()
		h.assertNoPost("DatasourceNoData")
		if got := h.operationCount(); got != 0 {
			t.Fatalf("operations = %d, want 0", got)
		}
	})

	t.Run("DatasourceError payload", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")
		h.deliverFixture("collection_error_datasource.json")
		h.settle()
		h.assertNoPost("DatasourceError")
		if got := h.operationCount(); got != 0 {
			t.Fatalf("operations = %d, want 0", got)
		}
	})

	t.Run("a real metric firing while a collection gap is active on the same server", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")

		// Record an active collection_error episode for this Server, then deliver a
		// genuine metric firing. The gap must win.
		//
		// The gap episode is written directly because the repository's no_data and
		// collection_error fixtures carry no server_id and rely on a node alias this
		// harness does not register; writing the episode keeps the scenario about the
		// guard rather than about mapping.
		h.recordSyntheticGap(t, accServerID, "gaep_gap_active")
		h.deliverFiring()
		h.settle()

		h.assertNoPost("metric firing during a collection gap")
		if got := h.operationCount(); got != 0 {
			t.Fatalf("operations = %d, want 0", got)
		}
		// The refusal must name the reason, so an operator is not left guessing.
		reasons := accReasons(h.decisions())
		if !reasons[policy.ReasonAlertNotActionable] {
			t.Fatalf("decision reasons = %v, want alert_not_actionable for the gap", accReasonList(h.decisions()))
		}
	})
}

// Scenario 5 of the acceptance matrix: staleness, on both sides of the clock.
//
// An event older than the policy's window must be refused, and an approval past its
// TTL must not be approvable. Both are the same principle: act on current facts or
// not at all.
func TestAcceptance05StaleEventAndExpiredApprovalNeverRotate(t *testing.T) {
	t.Run("event older than max_event_age_seconds", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")
		h.deliverFiring()

		// Move the stack clock past the 300s window instead of sleeping.
		h.advance(301 * time.Second)
		h.settle()

		h.assertNoPost("stale event")
		if got := h.operationCount(); got != 0 {
			t.Fatalf("operations = %d, want 0", got)
		}
		if reasons := accReasons(h.decisions()); !reasons[policy.ReasonEventStale] {
			t.Fatalf("decision reasons = %v, want event_stale", accReasonList(h.decisions()))
		}
	})

	t.Run("event just inside the window still acts", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")
		h.deliverFiring()
		// 299s is inside the 300s window, so the boundary is not accidentally closed.
		h.advance(299 * time.Second)
		h.settle()
		h.assertOnePost("event inside the window")
	})

	t.Run("approval past its TTL cannot be approved", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeRequireApproval))

		h.deliverFiring()
		h.consumeOnce()
		approvals := h.approvalsList()
		if len(approvals) != 1 {
			t.Fatalf("approvals = %d, want 1", len(approvals))
		}
		approvalID := approvals[0].ID

		// Expire the request by moving its stored deadline into the past.
		//
		// The TTL is deliberately not simulated by advancing the harness clock: the
		// store settles expiry against the wall clock (it has no injected clock), so a
		// fake offset would make the harness and the store disagree and test nothing
		// real. Moving the stored deadline is exactly the state "the TTL elapsed".
		if _, err := h.db.Collection("ip_rotation_approvals").UpdateOne(context.Background(),
			map[string]string{"id": approvalID},
			map[string]any{"$set": map[string]any{"expires_at": time.Now().UTC().Add(-time.Minute)}},
		); err != nil {
			t.Fatalf("expire approval: %v", err)
		}

		if _, err := h.approvals.Approve(context.Background(), automation.ApproveRequest{
			ApprovalID: approvalID, Actor: "admin@example.test", ExpectedIP: accOldIP,
		}); err == nil {
			t.Fatal("approving an expired approval must be refused")
		}
		h.dispatchOnce()
		h.assertNoPost("expired approval")
		if got := h.operationCount(); got != 0 {
			t.Fatalf("operations = %d, want 0", got)
		}
		// The expired request must be settled as expired, not left decidable.
		after, err := h.store.GetIPRotationApproval(context.Background(), approvalID)
		if err != nil {
			t.Fatalf("get approval: %v", err)
		}
		if after.Status != policy.ApprovalExpired {
			t.Fatalf("approval status = %q, want expired", after.Status)
		}
	})
}

// Scenario 6 of the acceptance matrix: concurrency and mutual exclusion.
//
// One physical machine has one rotation slot. Whether the contention comes from two
// replicas of the same Server, two logical entries sharing a rotation_group, or a
// manual and an automated rotation racing, the slot admits exactly one in-flight
// operation and therefore at most one POST.
func TestAcceptance06ConcurrencyAdmitsOneOperationPerSlot(t *testing.T) {
	t.Run("rotation group peers cannot both rotate", func(t *testing.T) {
		h := newAccHarness(t)
		// Two logical Servers on the same physical machine share a rotation group.
		h.seedServer(accServerID, func(cfg *store.IPRotationConfig) { cfg.RotationGroup = "machine-x" })
		h.seedServer("srv_peer", func(cfg *store.IPRotationConfig) { cfg.RotationGroup = "machine-x" })
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedPolicy(accActingPolicy("srv_peer", policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")
		h.seedGrant("srv_peer", "admin@example.test")

		// An operation is already in flight for the group (the peer's).
		h.deliverFiring()
		h.consumeOnce()
		if got := h.operationCount(); got != 1 {
			t.Fatalf("operations = %d, want 1", got)
		}

		// A second episode on the peer must be blocked by the shared slot, not by
		// the episode claim.
		peerEvent := h.recordSyntheticFiring(t, "srv_peer", "gaep_peer_slot", "gaev_peer_slot")
		res, err := h.engine.Evaluate(context.Background(), peerEvent)
		if err != nil {
			t.Fatalf("evaluate peer: %v", err)
		}
		if res.Outcome != policy.OutcomeBlocked {
			t.Fatalf("peer outcome = %q, want blocked by the shared slot", res.Outcome)
		}
		if res.Decision.ReasonCode != policy.ReasonOperationInFlight {
			t.Fatalf("peer reason = %q, want operation_in_flight", res.Decision.ReasonCode)
		}
		if got := h.operationCount(); got != 1 {
			t.Fatalf("operations = %d, want still 1", got)
		}
		// Only the first operation may ever be dispatched.
		h.dispatchOnce()
		if got := h.postCount(); got > 1 {
			t.Fatalf("fake provider received %d POST(s), want at most 1", got)
		}
	})

	t.Run("manual and automated rotations racing the same slot", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")

		// A human starts a manual rotation first: preflight then submit, which records
		// an in-flight operation holding the slot.
		pf, err := h.exec.Preflight(context.Background(), accServerID, "admin@example.test", "api")
		if err != nil || !pf.Eligible {
			t.Fatalf("manual preflight: %+v %v", pf, err)
		}
		if _, _, err := h.exec.Submit(context.Background(), executor.SubmitRequest{
			ServerID: accServerID, IdempotencyKey: "manual-race-01", ExpectedIP: accOldIP,
			ConfirmationID: pf.ConfirmationID, Actor: "admin@example.test",
		}); err != nil {
			t.Fatalf("manual submit: %v", err)
		}

		// The automation now sees the slot taken and must refuse.
		h.deliverFiring()
		h.settle()

		if got := h.operationCount(); got != 1 {
			t.Fatalf("operations = %d, want exactly 1 (the manual one)", got)
		}
		if reasons := accReasons(h.decisions()); !reasons[policy.ReasonOperationInFlight] {
			t.Fatalf("decision reasons = %v, want operation_in_flight", accReasonList(h.decisions()))
		}
		// Exactly one POST: the manual rotation's.
		h.dispatchOnce()
		h.assertOnePost("manual and automated race")
	})
}

// Scenario 7 of the acceptance matrix: revocation and pause, including the window
// between queueing and dispatch.
//
// The dangerous case is not "revoked before anything happened" but "revoked after
// the operation was recorded but before its POST". That is what the pre-dispatch
// re-check exists for, so each variant is covered.
func TestAcceptance07RevocationAndPauseStopThePost(t *testing.T) {
	t.Run("revoked before evaluation", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")
		if _, err := h.store.RevokeIPRotationAutoAuthorization(context.Background(), accServerID, "admin@example.test", "matrix"); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		h.deliverFiring()
		h.settle()
		h.assertNoPost("revoked before evaluation")
	})

	t.Run("revoked after queueing but before the POST", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")
		h.deliverFiring()
		h.consumeOnce()
		if got := h.operationCount(); got != 1 {
			t.Fatalf("operations = %d, want 1 queued", got)
		}
		h.assertNoPost("after queueing, before revoke")

		// The grant is revoked while the operation waits.
		if _, err := h.store.RevokeIPRotationAutoAuthorization(context.Background(), accServerID, "admin@example.test", "incident"); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		h.dispatchOnce()

		h.assertNoPost("revoked before dispatch")
		ops := h.operations()
		if len(ops) != 1 {
			t.Fatalf("operations = %d, want 1", len(ops))
		}
		if ops[0].Status != string(iprotation.StatusFailed) {
			t.Fatalf("operation status = %q, want failed", ops[0].Status)
		}
		if ops[0].ErrorCode != string(iprotation.ErrCodeAutomationBlocked) {
			t.Fatalf("error code = %q, want automation_blocked", ops[0].ErrorCode)
		}
	})

	t.Run("global emergency pause after queueing", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")
		h.deliverFiring()
		h.consumeOnce()
		h.assertNoPost("before global pause")

		if _, err := h.store.SetIPRotationGlobalPause(context.Background(), true, "admin@example.test", "emergency", 0); err != nil {
			t.Fatalf("global pause: %v", err)
		}
		h.dispatchOnce()
		h.assertNoPost("global pause before dispatch")
	})

	t.Run("per-server pause after queueing", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")
		h.deliverFiring()
		h.consumeOnce()
		h.assertNoPost("before per-server pause")

		if _, err := h.store.SetIPRotationPolicyPaused(context.Background(), accServerID, true, "admin@example.test", "maintenance"); err != nil {
			t.Fatalf("pause: %v", err)
		}
		h.dispatchOnce()
		h.assertNoPost("per-server pause before dispatch")
		// Pausing must not lose the configured mode or rules.
		after, err := h.store.GetIPRotationPolicy(context.Background(), accServerID)
		if err != nil {
			t.Fatalf("get policy: %v", err)
		}
		if after.Mode != policy.ModeAutomatic || len(after.Match.AlertNames) != 1 {
			t.Fatalf("pause lost the configuration: %+v", after)
		}
	})
}

// Scenario 8 of the acceptance matrix: configuration and address changes invalidate
// prior authorizations.
//
// An authorization is a statement about a specific configuration at a specific
// revision. Once the config changes or the recorded address moves, that statement is
// no longer about reality, so it must not authorize anything.
func TestAcceptance08ConfigAndAddressChangesInvalidate(t *testing.T) {
	t.Run("config revision change after the grant", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")

		// Any config write bumps the revision, which must invalidate the grant.
		if _, err := h.store.UpsertIPRotationConfig(context.Background(), store.IPRotationConfig{
			ServerID: accServerID, Enabled: true, CredentialRef: accCredentialRef, TimeoutSeconds: 10,
		}); err != nil {
			t.Fatalf("update config: %v", err)
		}

		h.deliverFiring()
		h.settle()
		h.assertNoPost("config revision changed")
		if reasons := accReasons(h.decisions()); !reasons[policy.ReasonAutoAuthRevisionMismatch] {
			t.Fatalf("decision reasons = %v, want auto_auth_revision_mismatch", accReasonList(h.decisions()))
		}
	})

	t.Run("config revision change while an approval is pending", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeRequireApproval))
		h.deliverFiring()
		h.consumeOnce()
		approvals := h.approvalsList()
		if len(approvals) != 1 {
			t.Fatalf("approvals = %d, want 1", len(approvals))
		}

		// The config changes while the human is deciding.
		if _, err := h.store.UpsertIPRotationConfig(context.Background(), store.IPRotationConfig{
			ServerID: accServerID, Enabled: true, CredentialRef: accCredentialRef, TimeoutSeconds: 10,
		}); err != nil {
			t.Fatalf("update config: %v", err)
		}

		// Approving must be refused, and the approval stays pending so the human can
		// retry once they understand the change.
		if _, err := h.approvals.Approve(context.Background(), automation.ApproveRequest{
			ApprovalID: approvals[0].ID, Actor: "admin@example.test", ExpectedIP: accOldIP,
		}); err == nil {
			t.Fatal("approving after a config change must be refused")
		}
		h.dispatchOnce()
		h.assertNoPost("config changed while approval pending")
		if got := h.operationCount(); got != 0 {
			t.Fatalf("operations = %d, want 0", got)
		}
	})

	t.Run("current address changed underneath the authorization", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")

		// Queue the operation against the current address.
		h.deliverFiring()
		h.consumeOnce()
		if got := h.operationCount(); got != 1 {
			t.Fatalf("operations = %d, want 1 queued", got)
		}
		h.assertNoPost("after queueing, before the address moved")

		// Someone re-confirms a different address while the operation waits. The
		// public setter refuses while an operation is in flight (correctly: it would
		// race the POST), so the change is applied directly to the record — which is
		// exactly the state an out-of-band confirmation or an admin repair produces.
		if _, err := h.db.Collection("ip_rotation_states").UpdateOne(context.Background(),
			map[string]string{"server_id": accServerID},
			map[string]any{"$set": map[string]string{
				"address": accOtherIP, "state": string(iprotation.IPStateConfirmed),
			}},
		); err != nil {
			t.Fatalf("move the recorded address: %v", err)
		}
		h.dispatchOnce()

		h.assertNoPost("current address changed before dispatch")
		ops := h.operations()
		if len(ops) != 1 {
			t.Fatalf("operations = %d, want 1", len(ops))
		}
		if ops[0].Status == string(iprotation.StatusAccepted) {
			t.Fatalf("the operation must be settled, got %q", ops[0].Status)
		}
		if ops[0].ErrorCode != string(iprotation.ErrCodeCurrentIPChanged) {
			t.Fatalf("error code = %q, want current_ip_changed", ops[0].ErrorCode)
		}
	})

	t.Run("a changed address prevents queueing in the first place", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")

		// The address is already different when the alert is evaluated, so the engine
		// records the operation against the *live* address and nothing is stale.
		if _, err := h.store.SetIPRotationCurrentIP(context.Background(), accServerID, accOtherIP); err != nil {
			t.Fatalf("set current ip: %v", err)
		}
		h.deliverFiring()
		h.settle()
		// Whatever happens, the POST that is sent (if any) must have been authorized
		// against the live address, never the superseded one.
		for _, op := range h.operations() {
			if op.Authorization.ExpectedCurrentIP == accOldIP {
				t.Fatalf("an operation was authorized against the superseded address %s", accOldIP)
			}
		}
		if got := h.postCount(); got > 1 {
			t.Fatalf("fake provider received %d POST(s), want at most 1", got)
		}
	})

	t.Run("current address became unverified", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")
		h.deliverFiring()
		h.consumeOnce()

		// The address loses its confirmation while the operation waits.
		if _, err := h.db.Collection("ip_rotation_states").UpdateOne(context.Background(),
			map[string]string{"server_id": accServerID},
			map[string]any{"$set": map[string]string{"state": string(iprotation.IPStateUnverified)}},
		); err != nil {
			t.Fatalf("mark unverified: %v", err)
		}
		h.dispatchOnce()
		h.assertNoPost("address unverified before dispatch")
	})
}

// Scenario 9 of the acceptance matrix: the unknown-outcome lock.
//
// When a POST's result cannot be established, the Server's address may already be
// changing. Until a human resolves it, no new rotation may start, and nothing may
// silently clear the lock or re-confirm the address.
func TestAcceptance09UnknownOutcomeLocksTheSlot(t *testing.T) {
	h := newAccHarness(t)
	h.seedServer(accServerID, nil)
	h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
	h.seedGrant(accServerID, "admin@example.test")

	// The provider answers 500: the POST was sent but its effect is unknown.
	h.setProviderMode(accProviderServerError)
	h.deliverFiring()
	h.consumeOnce()
	h.dispatchOnce()
	h.assertOnePost("unknown outcome POST")

	// The first operation must now block the slot.
	first := h.operations()
	if len(first) != 1 {
		t.Fatalf("operations = %d, want 1", len(first))
	}
	// A 5xx is an inconclusive provider answer, so the honest state is
	// outcome_unknown: the address may or may not have changed.
	settled, err := h.store.GetIPRotationOperation(context.Background(), accServerID, first[0].ID)
	if err != nil {
		t.Fatalf("get operation: %v", err)
	}
	if settled.Status != string(iprotation.StatusOutcomeUnknown) {
		t.Fatalf("first operation status = %q, want outcome_unknown", settled.Status)
	}

	// A new episode's valid firing must be blocked by the unknown-outcome lock.
	//
	// The exact reason is current_ip_unverified rather than operation_in_flight: a 5xx
	// leaves the recorded address unverified, and the current-IP guard runs before the
	// slot guard. That is a *stricter* refusal and the correct one — the address may
	// already have changed — so the test asserts the property that matters (no action,
	// no POST) and the reason that documents why.
	h.setProviderMode(accProviderOK)
	newEvent := h.recordSyntheticFiring(t, accServerID, "gaep_after_unknown", "gaev_after_unknown")
	res, err := h.engine.Evaluate(context.Background(), newEvent)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if res.Outcome != policy.OutcomeBlocked {
		t.Fatalf("outcome = %q, want blocked by the unknown-outcome lock", res.Outcome)
	}
	if res.Decision.ReasonCode != policy.ReasonCurrentIPUnverified && res.Decision.ReasonCode != policy.ReasonOperationInFlight {
		t.Fatalf("reason = %q, want current_ip_unverified or operation_in_flight", res.Decision.ReasonCode)
	}

	// The engine must never clear the lock or re-confirm the address on its own.
	h.dispatchOnce()
	h.assertOnePost("after the lock")
	if got := h.operationCount(); got != 1 {
		t.Fatalf("operations = %d, want 1 (the lock must prevent a second)", got)
	}
	cur, err := h.store.GetIPRotationCurrentIP(context.Background(), accServerID)
	if err != nil {
		t.Fatalf("get current ip: %v", err)
	}
	if cur.State == string(iprotation.IPStateConfirmed) && cur.Address == accNewIP {
		t.Fatal("the engine must never re-confirm an address it could not verify")
	}
}
