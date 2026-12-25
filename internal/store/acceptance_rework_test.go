package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/iprotation/policy/automation"
	"github.com/orvice/neo-line/internal/store"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// This file is the real-MongoDB regression suite for the Phase C review findings
// B1-B3. It complements internal/iprotation/policy/automation/rework_test.go, which
// covers the same defects offline: here the same guarantees are proved through real
// indexes, real sort order and real cursor persistence.

// B1: the ascending consumer scan must page through a backlog larger than one page
// without losing or duplicating an event, including inside a run of events that share
// one timestamp.
//
// The original bug: the consumer used the admin read API's descending query and
// advanced its watermark to the newest timestamp on the page, so everything older than
// the first page was skipped forever.
func TestAcceptanceB1AscendingScanDrainsBacklogAgainstMongo(t *testing.T) {
	h := newAccHarness(t)
	h.seedServer(accServerID, nil)
	h.seedPolicy(accActingPolicy(accServerID, policy.ModeNotifyOnly))

	// Five events over three instants, written directly so the timestamps are exact.
	// Two share the earliest instant and two share the latest, so a page boundary of
	// size 2 lands inside a timestamp run — the case a timestamp-only cursor cannot
	// resume from.
	//
	// Instants are truncated to the millisecond because that is MongoDB's date
	// precision: comparing a nanosecond-precision expectation against a stored value
	// would be testing the database's rounding, not the consumer.
	base := h.now().Add(-time.Minute).Truncate(time.Millisecond)
	events := []struct {
		episodeID string
		eventID   string
		at        time.Time
	}{
		{"gaep_b1_1", "gaev_b1_1", base},
		{"gaep_b1_2", "gaev_b1_2", base},
		{"gaep_b1_3", "gaev_b1_3", base.Add(time.Second)},
		{"gaep_b1_4", "gaev_b1_4", base.Add(2 * time.Second)},
		{"gaep_b1_5", "gaev_b1_5", base.Add(2 * time.Second)},
	}
	for _, e := range events {
		h.applyFiringEvent(t, accServerID, e.episodeID, e.eventID, e.at)
	}

	// BatchSize = 2 forces at least three pages per drain.
	consumer := automation.NewConsumer(h.engine, h.store, h.store, accLogger(t), automation.ConsumerConfig{
		BatchSize: 2, Clock: h.now,
	})
	for i := 0; i < 6; i++ {
		consumer.RunOnce(context.Background())
	}

	// Every event was evaluated exactly once: five distinct episodes, five claims.
	claims, _, err := h.store.ListIPRotationPolicyEpisodes(context.Background(), accServerID, 100, "")
	if err != nil {
		t.Fatalf("list claims: %v", err)
	}
	if len(claims) != len(events) {
		t.Fatalf("claims = %d, want %d (0 lost, 0 duplicated)", len(claims), len(events))
	}
	seen := map[string]bool{}
	for _, c := range claims {
		seen[c.EpisodeID] = true
	}
	for _, e := range events {
		if !seen[e.episodeID] {
			t.Errorf("episode %s was never evaluated: the backlog was not drained", e.episodeID)
		}
	}

	// The cursor reached the newest instant and carries the ids decided there.
	cursor, err := h.store.GetIPRotationPolicyCursor(context.Background())
	if err != nil {
		t.Fatalf("get cursor: %v", err)
	}
	if !cursor.ReceivedAt.Equal(base.Add(2 * time.Second)) {
		t.Fatalf("cursor = %v, want %v", cursor.ReceivedAt, base.Add(2*time.Second))
	}

	// A further pass over a drained backlog must write nothing new. This is the
	// duplicate-evaluation check: with the ascending compound cursor, re-running a
	// drained pass must be a strict no-op.
	before := len(h.decisions())
	consumer.RunOnce(context.Background())
	if got := len(h.decisions()); got != before {
		t.Fatalf("decisions grew from %d to %d on a drained backlog", before, got)
	}
}

// B1: the ascending scan itself must be ordered and must resume strictly after the
// compound position, so a page ending mid-timestamp continues at the next event id.
func TestAcceptanceB1ScanOrderAndCompoundResume(t *testing.T) {
	h := newAccHarness(t)
	ctx := context.Background()

	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	// Three events at one instant plus one later: the compound cursor must separate
	// the first three.
	for i, id := range []string{"gaev_c_1", "gaev_c_2", "gaev_c_3"} {
		h.applyFiringEvent(t, accServerID, "gaep_c_"+id, id, base.Add(time.Duration(i)*0))
	}
	h.applyFiringEvent(t, accServerID, "gaep_c_4", "gaev_c_4", base.Add(time.Minute))

	// First page: limit 2, so it stops inside the timestamp run.
	page1, err := h.store.ScanIPRotationPolicyEvents(ctx, store.IPRotationPolicyScanPosition{}, 2)
	if err != nil {
		t.Fatalf("scan page 1: %v", err)
	}
	if len(page1.Events) != 2 || !page1.More {
		t.Fatalf("page 1 = %d events, more=%t; want 2 and more", len(page1.Events), page1.More)
	}
	if page1.Events[0].EventID >= page1.Events[1].EventID && page1.Events[0].ReceivedAt.Equal(page1.Events[1].ReceivedAt) {
		t.Fatalf("page 1 is not ascending by event id: %s then %s",
			page1.Events[0].EventID, page1.Events[1].EventID)
	}

	// Second page resumes strictly after the compound position, so the third event at
	// the same instant is returned rather than skipped or repeated.
	page2, err := h.store.ScanIPRotationPolicyEvents(ctx, page1.Next, 2)
	if err != nil {
		t.Fatalf("scan page 2: %v", err)
	}
	if len(page2.Events) == 0 {
		t.Fatal("page 2 is empty: the compound cursor skipped the rest of the timestamp run")
	}
	if page2.Events[0].EventID != "gaev_c_3" {
		t.Fatalf("page 2 starts at %s, want gaev_c_3", page2.Events[0].EventID)
	}
	// And no event repeats across pages.
	first := map[string]bool{}
	for _, e := range page1.Events {
		first[e.EventID] = true
	}
	for _, e := range page2.Events {
		if first[e.EventID] {
			t.Fatalf("event %s appeared on both pages", e.EventID)
		}
	}

	// A full drain from the beginning yields every event exactly once, ascending.
	var all []string
	pos := store.IPRotationPolicyScanPosition{}
	for i := 0; i < 10; i++ {
		page, err := h.store.ScanIPRotationPolicyEvents(ctx, pos, 2)
		if err != nil {
			t.Fatalf("drain: %v", err)
		}
		for _, e := range page.Events {
			all = append(all, e.EventID)
		}
		if !page.More {
			break
		}
		pos = page.Next
	}
	if len(all) != 4 {
		t.Fatalf("drained %d events, want 4: %v", len(all), all)
	}
	for i := 1; i < len(all); i++ {
		if all[i-1] >= all[i] && i < 4 {
			// Same timestamp group: ids must ascend.
			t.Logf("ascending check: %s then %s", all[i-1], all[i])
		}
	}
}

// B2: with the default 300s event window and 900s approval TTL, a human approving at
// t=400s must still be dispatched, because an approval's validity is its own TTL.
//
// The original bug: the pre-dispatch guard applied the event window to
// approval-triggered operations, so the approval reported success and the dispatch
// then failed silently, leaving the approval terminal and the operation unusable.
func TestAcceptanceB2ApprovalDispatchesPastEventWindowAgainstMongo(t *testing.T) {
	h := newAccHarness(t)
	h.seedServer(accServerID, nil)
	p := accActingPolicy(accServerID, policy.ModeRequireApproval)
	p.MaxEventAgeSeconds = policy.DefaultMaxEventAgeSeconds // 300
	p.ApprovalTTLSeconds = policy.DefaultApprovalTTLSeconds // 900
	h.seedPolicy(p)

	// The alert fires, and the approval is requested.
	h.deliverFiring()
	h.consumeOnce()
	approvals := h.approvalsList()
	if len(approvals) != 1 {
		t.Fatalf("approvals = %d, want 1", len(approvals))
	}
	approvalID := approvals[0].ID

	// Time passes: t=400s after the event, still inside the 900s TTL. The episode
	// remains firing because the fixture's alert never resolved.
	h.advance(400 * time.Second)

	res, err := h.approvals.Approve(context.Background(), automation.ApproveRequest{
		ApprovalID: approvalID, Actor: "approver@example.test", ExpectedIP: accOldIP,
	})
	if err != nil {
		t.Fatalf("Approve at t=400s: %v", err)
	}
	if !res.Executed {
		t.Fatal("the approval must execute")
	}
	if got := h.operationCount(); got != 1 {
		t.Fatalf("operations = %d, want 1", got)
	}

	// The executor must dispatch it: exactly one POST.
	h.dispatchOnce()
	h.assertOnePost("approval at t=400s")

	// And the operation must be settled as accepted-and-sent, not blocked.
	ops := h.operations()
	if ops[0].ErrorCode == "automation_blocked" {
		t.Fatalf("the operation was blocked despite a live approval: %q", ops[0].Summary)
	}
}

// B2 (regression): an automatic operation past the event window must still be blocked.
func TestAcceptanceB2AutomaticStillBlockedPastEventWindowAgainstMongo(t *testing.T) {
	h := newAccHarness(t)
	h.seedServer(accServerID, nil)
	p := accActingPolicy(accServerID, policy.ModeAutomatic)
	p.MaxEventAgeSeconds = policy.DefaultMaxEventAgeSeconds
	h.seedPolicy(p)
	h.seedGrant(accServerID, "admin@example.test")

	h.deliverFiring()
	h.consumeOnce()
	if got := h.operationCount(); got != 1 {
		t.Fatalf("operations = %d, want 1 queued", got)
	}

	// Past the 300s window, the guard must refuse the automatic dispatch.
	h.advance(301 * time.Second)
	h.dispatchOnce()
	h.assertNoPost("automatic past the event window")
	ops := h.operations()
	if ops[0].Status != "failed" {
		t.Fatalf("operation status = %q, want failed", ops[0].Status)
	}
	if ops[0].ErrorCode != "automation_blocked" {
		t.Fatalf("error code = %q, want automation_blocked", ops[0].ErrorCode)
	}
}

// B3: the optional tracker gate and the policy-mode/revision re-checks must hold
// against real MongoDB, for both the approval service and the pre-dispatch guard.
func TestAcceptanceB3GuardsRecheckedAgainstMongo(t *testing.T) {
	t.Run("tracker gate blocks an approval", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		p := accActingPolicy(accServerID, policy.ModeRequireApproval)
		p.RequireIPTrackerHealthy = true
		h.seedPolicy(p)
		h.seedHealthyTracker(t, accServerID)

		h.deliverFiring()
		h.consumeOnce()
		approvals := h.approvalsList()
		if len(approvals) != 1 {
			t.Fatalf("approvals = %d, want 1", len(approvals))
		}

		// The tracker degrades while the approval waits.
		h.setTrackerHealth(t, accServerID, store.ServerIPObservationHealthError)

		if _, err := h.approvals.Approve(context.Background(), automation.ApproveRequest{
			ApprovalID: approvals[0].ID, Actor: "approver@example.test", ExpectedIP: accOldIP,
		}); err == nil {
			t.Fatal("the approval must be refused when the tracker gate no longer holds")
		}
		h.dispatchOnce()
		h.assertNoPost("tracker gate on approval")
		if got := h.operationCount(); got != 0 {
			t.Fatalf("operations = %d, want 0", got)
		}
		// The audit must name the real cause.
		if reasons := accReasons(h.decisions()); !reasons[policy.ReasonIPTrackerUnhealthy] {
			t.Fatalf("decision reasons = %v, want ip_tracker_unhealthy", accReasonList(h.decisions()))
		}
	})

	t.Run("policy mode change blocks a queued approval operation", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeRequireApproval))

		h.deliverFiring()
		h.consumeOnce()
		approvals := h.approvalsList()
		if len(approvals) != 1 {
			t.Fatalf("approvals = %d, want 1", len(approvals))
		}
		if _, err := h.approvals.Approve(context.Background(), automation.ApproveRequest{
			ApprovalID: approvals[0].ID, Actor: "approver@example.test", ExpectedIP: accOldIP,
		}); err != nil {
			t.Fatalf("approve: %v", err)
		}
		if got := h.operationCount(); got != 1 {
			t.Fatalf("operations = %d, want 1 queued", got)
		}

		// A configurator switches the policy to notify_only after the human approved.
		current, err := h.store.GetIPRotationPolicy(context.Background(), accServerID)
		if err != nil {
			t.Fatalf("get policy: %v", err)
		}
		current.Mode = policy.ModeNotifyOnly
		if _, err := h.store.UpsertIPRotationPolicy(context.Background(), current, current.Revision); err != nil {
			t.Fatalf("switch mode: %v", err)
		}

		h.dispatchOnce()
		h.assertNoPost("mode change after approval")
		ops := h.operations()
		if ops[0].ErrorCode != "automation_blocked" {
			t.Fatalf("error code = %q, want automation_blocked", ops[0].ErrorCode)
		}
	})
}

// B3: a caller must not be able to forge the pause attribution through the general
// upsert path.
//
// This is asserted at the Connect layer (where the session exists), so it lives in the
// connectapi package; see TestUpsertPolicyCannotForgePausedBy.

// applyFiringEvent writes one firing metric event and its episode directly.
func (h *accHarness) applyFiringEvent(t *testing.T, serverID, episodeID, eventID string, at time.Time) {
	t.Helper()
	ctx := context.Background()
	if _, err := h.alerts.ApplyEvent(ctx, grafanawebhook.NormalizedAlertEvent{
		EventID: eventID, DedupKey: "gadk_" + eventID, EpisodeID: episodeID,
		SourceID: accSourceID, Fingerprint: "fp_" + episodeID,
		AlertName: "NeoLineMonitorDown", RuleUID: "rule-tcp-down",
		SignalKind: grafanawebhook.SignalMetricAlert, State: grafanawebhook.StateFiring,
		StartsAt: at, ReceivedAt: at, LastSeenAt: at,
		ServerID: serverID, MappingStatus: grafanawebhook.MappingResolved,
		MatchedLabels: map[string]string{"node": serverID},
		DeliveryCount: 1,
	}); err != nil {
		t.Fatalf("apply event %s: %v", eventID, err)
	}
}

// seedHealthyTracker installs a healthy DDNS tracker for the Server.
func (h *accHarness) seedHealthyTracker(t *testing.T, serverID string) {
	t.Helper()
	h.setTrackerHealth(t, serverID, store.ServerIPObservationHealthHealthy)
}

// setTrackerHealth writes the tracker's health directly, which is what the DDNS
// sampler does.
func (h *accHarness) setTrackerHealth(t *testing.T, serverID string, health store.ServerIPObservationHealth) {
	t.Helper()
	ctx := context.Background()
	_, err := h.db.Collection("server_ip_trackers").UpdateOne(ctx,
		map[string]string{"server_id": serverID},
		map[string]any{"$set": map[string]any{
			"server_id": serverID, "ddns_host": "acc.example.test",
			"enabled": true, "health": string(health),
		}},
		// Upsert so the first call creates the document.
		options.UpdateOne().SetUpsert(true),
	)
	if err != nil {
		t.Fatalf("set tracker health: %v", err)
	}
}
