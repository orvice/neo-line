package automation

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/store"
)

// ApprovalStore is the persistence the approval decision flow needs.
type ApprovalStore interface {
	GetIPRotationApproval(ctx context.Context, id string) (policy.Approval, error)
	DecideIPRotationApproval(ctx context.Context, id, actor, reason string, to policy.ApprovalStatus) (policy.Approval, error)
	ClaimIPRotationApprovalExecution(ctx context.Context, id, operationID string) (policy.Approval, error)
	ReopenIPRotationApproval(ctx context.Context, id string) (policy.Approval, error)
	AppendIPRotationPolicyDecision(ctx context.Context, d policy.Decision) (policy.Decision, error)
	GetIPRotationPolicyEngineState(ctx context.Context, serverID string, now time.Time) (policy.EngineState, error)
}

// ApprovalService executes and decides approval requests.
//
// It exists so Stage 3's Connect handlers stay thin: the whole "re-check every
// guard, consume the approval, submit the operation, compensate on failure"
// sequence lives here once, instead of being re-derived per transport. A handler
// that only authenticates the caller and delegates cannot get the ordering wrong.
type ApprovalService struct {
	approvals ApprovalStore
	alerts    AlertReader
	rotations RotationReader
	trackers  TrackerReader
	policies  PolicyStore
	submitter OperationSubmitter
	log       *slog.Logger
	cfg       Config
}

// NewApprovalService builds the approval service.
func NewApprovalService(
	approvals ApprovalStore,
	alerts AlertReader,
	rotations RotationReader,
	policies PolicyStore,
	submitter OperationSubmitter,
	opts ...Option,
) *ApprovalService {
	// Reuse Engine's option set so both services are configured identically, and
	// so a nil logger can never survive into a log call.
	base := New(alerts, rotations, policies, submitter, opts...)
	return &ApprovalService{
		approvals: approvals, alerts: alerts, rotations: rotations,
		trackers: base.trackers, policies: policies, submitter: submitter,
		log: base.log, cfg: base.cfg,
	}
}

func (s *ApprovalService) now() time.Time { return s.cfg.Clock().UTC() }

// ErrApprovalNotDecidable is returned when an approval can no longer be approved:
// it is already decided, expired, or was cancelled because its alert resolved.
var ErrApprovalNotDecidable = errors.New("the approval can no longer be approved")

// ErrApprovalBlocked is returned when a guard refused the execution. The approval
// stays PENDING, not approved: every guard is re-checked before the approval is
// consumed, so a refusal means the human has not approved anything that was
// refused, and the same request can be approved once the guard clears (provided it
// has not expired).
var ErrApprovalBlocked = errors.New("a guard refused the approved rotation")

// ApproveRequest carries one human approval.
type ApproveRequest struct {
	ApprovalID string
	// Actor is the authenticated human admin approving it. It is recorded as the
	// approver and as the operation's authorized_by.
	Actor string
	// ExpectedIP is the address the approver asserts is current. It must match the
	// approval's frozen value; a mismatch is refused rather than retargeted.
	ExpectedIP string
	Reason     string
}

// ApproveResult reports what an approval produced.
type ApproveResult struct {
	Approval  policy.Approval
	Decision  policy.Decision
	Operation SubmittedOperation
	// Executed is false when a guard blocked execution. The approval is still
	// approved in that case.
	Executed bool
}

// Approve decides an approval and, if every guard still holds, submits the
// operation.
//
// The ordering is the safety property, and it is deliberate:
//
//  1. the approval must still be decidable (pending, unexpired);
//  2. every guard is re-checked against live state — this is the moment a pause,
//     a revocation, a config change or a resolved alert must take effect;
//  3. only then is the approval consumed (CAS pending -> approved);
//  4. only then is the operation recorded;
//  5. if step 4 fails, the approval is put back to pending so a transient failure
//     does not strand it.
//
// A guard failure at step 2 leaves the approval pending: the human has not
// approved anything that was refused, and once the guard clears they can approve
// the same request.
func (s *ApprovalService) Approve(ctx context.Context, req ApproveRequest) (ApproveResult, error) {
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		return ApproveResult{}, errors.New("the approving actor is required")
	}
	approval, err := s.approvals.GetIPRotationApproval(ctx, req.ApprovalID)
	if err != nil {
		return ApproveResult{}, err
	}
	now := s.now()
	if !approval.Decidable(now) {
		return ApproveResult{Approval: approval}, ErrApprovalNotDecidable
	}

	// The approver asserts the address. A mismatch means the world moved since the
	// request was created, and the safe answer is to refuse rather than rotate from
	// an address nobody confirmed.
	if strings.TrimSpace(req.ExpectedIP) != "" {
		canonical, cerr := iprotation.CanonicalIPv4(req.ExpectedIP)
		if cerr != nil {
			return ApproveResult{Approval: approval}, cerr
		}
		if canonical != approval.ExpectedCurrentIP {
			return ApproveResult{Approval: approval}, errors.New("the asserted current address does not match the approval request")
		}
	}

	// Re-run the full guard pipeline against live state. The evaluation uses the
	// approval's own frozen revisions to detect drift.
	guardReason, guardCode, blocked, err := s.recheck(ctx, approval, now)
	if err != nil {
		return ApproveResult{}, err
	}
	if blocked {
		decision, derr := s.approvals.AppendIPRotationPolicyDecision(ctx, policy.Decision{
			ServerID:       approval.ServerID,
			EpisodeID:      approval.EpisodeID,
			EventID:        approval.EventID,
			Mode:           policy.ModeRequireApproval,
			Outcome:        policy.OutcomeBlocked,
			ReasonCode:     guardCode,
			PolicyRevision: approval.PolicyRevision,
			ConfigRevision: approval.ConfigRevision,
			ApprovalID:     approval.ID,
			Summary:        iprotation.RedactSummary(guardReason),
			DecidedAt:      now,
		})
		if derr != nil {
			return ApproveResult{}, derr
		}
		return ApproveResult{Approval: approval, Decision: decision}, ErrApprovalBlocked
	}

	// A missing submitter is a deployment fault, not a decision. Refuse before the
	// approval is consumed, so the human has not approved something that provably
	// cannot execute.
	if s.submitter == nil {
		return ApproveResult{Approval: approval}, errors.New("no operation submitter is configured")
	}

	decided, err := s.approvals.DecideIPRotationApproval(ctx, approval.ID, actor, req.Reason, policy.ApprovalApproved)
	if err != nil {
		return ApproveResult{Approval: approval}, err
	}
	op, replayed, err := s.submitter.SubmitAutomated(ctx, AutomatedSubmit{
		ServerID:       approval.ServerID,
		Trigger:        string(iprotation.TriggerApproval),
		PolicyRevision: approval.PolicyRevision,
		AlertEpisodeID: approval.EpisodeID,
		AlertEventID:   approval.EventID,
		ApprovalID:     approval.ID,
		Actor:          "policy:approval",
		AuthorizedBy:   actor,
		ExpectedIP:     approval.ExpectedCurrentIP,
		Reason:         "approved rotation for alert " + approval.EventID,
	})
	if err != nil {
		// Compensate: put the approval back to pending so the human can retry,
		// rather than leaving an approved request that produced no operation. This
		// uses a dedicated revert rather than the decision CAS, because the
		// decision CAS only moves out of pending.
		if _, rerr := s.approvals.ReopenIPRotationApproval(ctx, approval.ID); rerr != nil {
			s.log.Error("could not return an approved request to pending after a failed submit",
				"approval_id", approval.ID, "error", rerr.Error())
		}
		return ApproveResult{Approval: decided}, err
	}

	if _, err := s.approvals.ClaimIPRotationApprovalExecution(ctx, approval.ID, op.ID); err != nil {
		// The operation exists; failing to stamp it on the approval is a bookkeeping
		// gap, not a safety one. Log it rather than undoing a recorded operation.
		s.log.Warn("could not record the executed operation on the approval",
			"approval_id", approval.ID, "operation_id", op.ID, "error", err.Error())
	}
	updated, gerr := s.approvals.GetIPRotationApproval(ctx, approval.ID)
	if gerr != nil {
		updated = decided
	}
	decision, derr := s.approvals.AppendIPRotationPolicyDecision(ctx, policy.Decision{
		ServerID:          approval.ServerID,
		EpisodeID:         approval.EpisodeID,
		EventID:           approval.EventID,
		Mode:              policy.ModeRequireApproval,
		Outcome:           policy.OutcomeApprovalExecuted,
		ReasonCode:        policy.ReasonAllowed,
		PolicyRevision:    approval.PolicyRevision,
		ConfigRevision:    approval.ConfigRevision,
		ExpectedCurrentIP: approval.ExpectedCurrentIP,
		ApprovalID:        approval.ID,
		OperationID:       op.ID,
		Summary:           "an approved rotation was submitted",
		DecidedAt:         now,
	})
	if derr != nil {
		return ApproveResult{Approval: updated, Operation: op, Executed: true}, derr
	}
	return ApproveResult{
		Approval: updated, Decision: decision,
		Operation: op, Executed: !replayed,
	}, nil
}

// Reject decides an approval as rejected. It re-checks nothing: refusing a
// rotation is always safe, and requiring the infrastructure to be healthy in order
// to say "no" would be absurd.
func (s *ApprovalService) Reject(ctx context.Context, approvalID, actor, reason string) (policy.Approval, error) {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return policy.Approval{}, errors.New("the rejecting actor is required")
	}
	approval, err := s.approvals.GetIPRotationApproval(ctx, approvalID)
	if err != nil {
		return policy.Approval{}, err
	}
	if !approval.Decidable(s.now()) {
		return approval, ErrApprovalNotDecidable
	}
	decided, err := s.approvals.DecideIPRotationApproval(ctx, approvalID, actor, reason, policy.ApprovalRejected)
	if err != nil {
		return policy.Approval{}, err
	}
	_, derr := s.approvals.AppendIPRotationPolicyDecision(ctx, policy.Decision{
		ServerID:       approval.ServerID,
		EpisodeID:      approval.EpisodeID,
		EventID:        approval.EventID,
		Mode:           policy.ModeRequireApproval,
		Outcome:        policy.OutcomeApprovalRejected,
		ReasonCode:     policy.ReasonApprovalRejected,
		PolicyRevision: approval.PolicyRevision,
		ConfigRevision: approval.ConfigRevision,
		ApprovalID:     approval.ID,
		Summary:        iprotation.RedactSummary("the approval was rejected: " + reason),
		DecidedAt:      s.now(),
	})
	return decided, derr
}

// recheck re-runs the guards for an approval's frozen context.
//
// It returns the human-readable reason, the stable reason code for the audit, and
// whether a guard refused. The code is what an operator filters on, so it must name
// the actual cause rather than a generic "config not ready".
func (s *ApprovalService) recheck(ctx context.Context, approval policy.Approval, now time.Time) (string, policy.ReasonCode, bool, error) {
	state, err := s.approvals.GetIPRotationPolicyEngineState(ctx, approval.ServerID, now)
	if err != nil {
		return "", "", false, err
	}
	if code, blocked := state.BlockedReason(); blocked {
		return blockSummary(code), code, true, nil
	}
	if state.Policy.Revision != approval.PolicyRevision {
		return "the policy changed after the approval was requested", policy.ReasonConfigNotReady, true, nil
	}
	if state.ConfigRevision != approval.ConfigRevision {
		return "the rotation config changed after the approval was requested", policy.ReasonConfigNotReady, true, nil
	}
	if state.Policy.Mode != policy.ModeRequireApproval {
		return "the policy is no longer in require_approval mode", policy.ReasonPolicyDisabled, true, nil
	}

	// The alert must still be live: approving a resolved alert would rotate a
	// server for a condition that already ended.
	episode, eerr := s.alerts.GetEpisode(ctx, approval.EpisodeID)
	switch {
	case eerr == nil:
		if !episode.IsActionableAlert() {
			return "the alert episode is no longer firing", policy.ReasonEpisodeResolved, true, nil
		}
	case errors.Is(eerr, grafanawebhook.ErrEpisodeNotFound):
		return "the alert episode no longer exists", policy.ReasonEpisodeResolved, true, nil
	default:
		return "", "", false, eerr
	}

	ev := &evaluator{
		alerts: s.alerts, rotations: s.rotations, trackers: s.trackers,
		policies: s.policies, now: now,
	}
	gap, gerr := ev.collectionGap(ctx, approval.ServerID)
	if gerr != nil {
		return "", "", false, gerr
	}
	if gap {
		return "the server now has an active no-data or collection-error alert", policy.ReasonAlertNotActionable, true, nil
	}
	// The optional tracker gate must still hold: an operator who asked for it wants
	// automation to stop when the tracker degrades, and that applies to an approval
	// granted earlier just as much as to an automatic decision.
	if state.Policy.RequireIPTrackerHealthy {
		healthy, terr := ev.trackerHealthy(ctx, approval.ServerID)
		if terr != nil {
			return "", "", false, terr
		}
		if !healthy {
			return "the optional IP tracker gate is enabled and the tracker is not healthy", policy.ReasonIPTrackerUnhealthy, true, nil
		}
	}
	cfg, cerr := s.rotations.GetIPRotationConfig(ctx, approval.ServerID)
	if cerr != nil {
		if store.IsNotFound(cerr) {
			return "the server no longer has a rotation config", policy.ReasonConfigNotReady, true, nil
		}
		return "", "", false, cerr
	}
	if code, summary := ev.rotationGuard(ctx, cfg); code != "" {
		return summary, code, true, nil
	}
	cur, cerr := s.rotations.GetIPRotationCurrentIP(ctx, approval.ServerID)
	if cerr != nil {
		return "", "", false, cerr
	}
	if cur.State != string(iprotation.IPStateConfirmed) || cur.Address != approval.ExpectedCurrentIP {
		return "the recorded current address changed after the approval was requested", policy.ReasonCurrentIPUnverified, true, nil
	}
	for _, key := range []string{cfg.SlotKey(), "server:" + approval.ServerID} {
		if op, ferr := s.rotations.FindIPRotationInFlightForSlot(ctx, key); ferr == nil {
			return "the rotation slot already has an operation in flight (" + op.Status + ")", policy.ReasonOperationInFlight, true, nil
		} else if !store.IsNotFound(ferr) {
			return "", "", false, ferr
		}
	}
	return "", "", false, nil
}
