package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/iprotation/policy"
)

// The consumer cursor is a compare-and-set hint: one replica advances it, the other
// re-reads and rescans. A lost race must never lose an event, because the episode
// claim — not the cursor — is what guarantees at-most-once.
func TestPolicyCursorIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	if err := s.EnsureIPRotationPolicyCursorIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	// Index creation must be idempotent, like every other Ensure* on startup.
	if err := s.EnsureIPRotationPolicyCursorIndexes(ctx); err != nil {
		t.Fatalf("second EnsureIPRotationPolicyCursorIndexes: %v", err)
	}

	// A missing cursor means "scan from the beginning", not an error.
	got, err := s.GetIPRotationPolicyCursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !got.ReceivedAt.IsZero() || got.Revision != 0 {
		t.Errorf("default cursor = %+v, want the zero value", got)
	}

	watermark := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	next, err := s.AdvanceIPRotationPolicyCursor(ctx, 0, IPRotationPolicyCursor{
		ReceivedAt: watermark, SeenAtWatermark: []string{"gaev_1"},
	})
	if err != nil {
		t.Fatalf("first advance: %v", err)
	}
	if next.Revision != 1 {
		t.Errorf("revision = %d, want 1", next.Revision)
	}
	stored, err := s.GetIPRotationPolicyCursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !stored.ReceivedAt.Equal(watermark) || len(stored.SeenAtWatermark) != 1 {
		t.Errorf("stored cursor = %+v", stored)
	}

	// A stale revision must be refused, so two replicas cannot both advance.
	if _, err := s.AdvanceIPRotationPolicyCursor(ctx, 0, IPRotationPolicyCursor{ReceivedAt: watermark}); !errors.Is(err, ErrIPRotationPolicyCursorConflict) {
		t.Errorf("stale advance: %v", err)
	}
	// The winner's revision advances it.
	later := watermark.Add(time.Minute)
	if _, err := s.AdvanceIPRotationPolicyCursor(ctx, 1, IPRotationPolicyCursor{ReceivedAt: later}); err != nil {
		t.Fatalf("second advance: %v", err)
	}

	// Concurrent advances from the same revision: exactly one wins.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var wins, conflicts int
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := s.AdvanceIPRotationPolicyCursor(ctx, 2, IPRotationPolicyCursor{
				ReceivedAt: later.Add(time.Duration(i) * time.Second),
			})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins++
			case errors.Is(err, ErrIPRotationPolicyCursorConflict):
				conflicts++
			default:
				t.Errorf("unexpected: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if wins != 1 {
		t.Errorf("wins = %d, want exactly 1", wins)
	}
	if conflicts != 7 {
		t.Errorf("conflicts = %d, want 7", conflicts)
	}
}

// A pending approval must be cancellable exactly once, and a cancelled request must
// never be reopened or approved.
func TestCancelApprovalIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	cfg := seedPolicyServer(t, s, "tw1")

	a, err := s.CreateIPRotationApproval(ctx, policy.Approval{
		ID: "iprap_cancel", ServerID: "tw1", EpisodeID: "gaep_cancel", EventID: "gaev_cancel",
		PolicyRevision: 1, ConfigRevision: cfg.Revision, ExpectedCurrentIP: "203.0.113.9",
		AlertSummary: "HighCPU", ExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}

	cancelled, changed, err := s.CancelPendingIPRotationApprovalForEpisode(
		ctx, "tw1", "gaep_cancel", "the alert resolved before the approval was decided",
	)
	if err != nil || !changed {
		t.Fatalf("cancel: %v changed=%t", err, changed)
	}
	if cancelled.Status != policy.ApprovalCancelled {
		t.Errorf("status = %q, want cancelled", cancelled.Status)
	}
	if cancelled.DecisionReason == "" {
		t.Error("the cancellation reason was not recorded")
	}
	// A second cancel finds nothing to do: the decision is terminal.
	if _, changed, err := s.CancelPendingIPRotationApprovalForEpisode(ctx, "tw1", "gaep_cancel", "again"); err != nil || changed {
		t.Errorf("second cancel: %v changed=%t", err, changed)
	}
	// Cancelling must not be possible through the decision CAS either: the domain
	// state machine refuses the move before any write is attempted.
	if _, err := s.DecideIPRotationApproval(ctx, a.ID, "admin@example.test", "", policy.ApprovalApproved); err == nil {
		t.Error("approving a cancelled request must be refused")
	}
	// Reopening only applies to an approved, unexecuted request.
	if _, err := s.ReopenIPRotationApproval(ctx, a.ID); !errors.Is(err, ErrIPRotationApprovalConflict) {
		t.Errorf("reopening a cancelled request: %v", err)
	}
	// A human decision that already happened must never be overwritten by a cancel.
	b, err := s.CreateIPRotationApproval(ctx, policy.Approval{
		ID: "iprap_decided", ServerID: "tw1", EpisodeID: "gaep_decided", EventID: "gaev_decided",
		PolicyRevision: 1, ConfigRevision: cfg.Revision, ExpectedCurrentIP: "203.0.113.9",
		ExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DecideIPRotationApproval(ctx, b.ID, "admin@example.test", "ok", policy.ApprovalApproved); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := s.CancelPendingIPRotationApprovalForEpisode(ctx, "tw1", "gaep_decided", "late"); err != nil || changed {
		t.Errorf("cancelling a decided approval: %v changed=%t", err, changed)
	}
	stored, err := s.GetIPRotationApproval(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != policy.ApprovalApproved {
		t.Errorf("status = %q, want the human decision to stand", stored.Status)
	}
}

// Reopening must only be possible for an approved request that produced no
// operation, so a compensated failure can be retried but a real execution cannot be
// undone.
func TestReopenApprovalIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	cfg := seedPolicyServer(t, s, "tw1")

	a, err := s.CreateIPRotationApproval(ctx, policy.Approval{
		ID: "iprap_reopen", ServerID: "tw1", EpisodeID: "gaep_reopen", EventID: "gaev_reopen",
		PolicyRevision: 1, ConfigRevision: cfg.Revision, ExpectedCurrentIP: "203.0.113.9",
		ExpiresAt: time.Now().UTC().Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	// A still-pending request has nothing to reopen.
	if _, err := s.ReopenIPRotationApproval(ctx, a.ID); !errors.Is(err, ErrIPRotationApprovalConflict) {
		t.Errorf("reopening a pending request: %v", err)
	}
	if _, err := s.DecideIPRotationApproval(ctx, a.ID, "admin@example.test", "ok", policy.ApprovalApproved); err != nil {
		t.Fatal(err)
	}
	reopened, err := s.ReopenIPRotationApproval(ctx, a.ID)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if reopened.Status != policy.ApprovalPending {
		t.Errorf("status = %q, want pending", reopened.Status)
	}
	if reopened.DecidedBy != "" || reopened.DecidedAt != nil {
		t.Errorf("decision metadata was not cleared: %+v", reopened)
	}
	// It is decidable again, so the retry can be approved.
	if !reopened.Decidable(time.Now().UTC()) {
		t.Error("a reopened request must be decidable")
	}

	// Once an operation is attached, reopening must be refused.
	if _, err := s.DecideIPRotationApproval(ctx, a.ID, "admin@example.test", "ok", policy.ApprovalApproved); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimIPRotationApprovalExecution(ctx, a.ID, "iprop_executed"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReopenIPRotationApproval(ctx, a.ID); !errors.Is(err, ErrIPRotationApprovalConflict) {
		t.Errorf("reopening an executed approval: %v", err)
	}
}

// Releasing a claim must free the episode for a later evaluation, and must be
// scoped to the exact claim id so it can never remove someone else's action.
func TestReleaseEpisodeClaimIntegration(t *testing.T) {
	s := newPolicyTestStore(t)
	ctx := context.Background()
	seedPolicyServer(t, s, "tw1")

	c, err := s.ClaimIPRotationPolicyEpisode(ctx, policy.EpisodeClaim{
		ServerID: "tw1", EpisodeID: "gaep_release", EventID: "gaev_release",
		Outcome: policy.OutcomeExecuted, PolicyRevision: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	// A second claim is refused while it exists.
	if _, err := s.ClaimIPRotationPolicyEpisode(ctx, policy.EpisodeClaim{
		ServerID: "tw1", EpisodeID: "gaep_release", EventID: "gaev_release",
		Outcome: policy.OutcomeExecuted, PolicyRevision: 1,
	}); !errors.Is(err, ErrIPRotationEpisodeClaimed) {
		t.Fatalf("second claim: %v", err)
	}
	if err := s.ReleaseIPRotationPolicyEpisodeClaim(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	// Now it can be claimed again, which is what makes a transient-failure retry
	// possible.
	if _, err := s.ClaimIPRotationPolicyEpisode(ctx, policy.EpisodeClaim{
		ServerID: "tw1", EpisodeID: "gaep_release", EventID: "gaev_release",
		Outcome: policy.OutcomeExecuted, PolicyRevision: 1,
	}); err != nil {
		t.Fatalf("re-claim after release: %v", err)
	}
	// Releasing an unknown id is a no-op, not an error.
	if err := s.ReleaseIPRotationPolicyEpisodeClaim(ctx, "iprec_missing"); err != nil {
		t.Errorf("releasing an unknown claim: %v", err)
	}
	if err := s.ReleaseIPRotationPolicyEpisodeClaim(ctx, ""); err != nil {
		t.Errorf("releasing an empty claim: %v", err)
	}
}
