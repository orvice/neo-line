package automation

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/store"
)

// Config tunes the engine. All fields are optional.
type Config struct {
	// Clock is overridable in tests; nil uses time.Now.
	Clock func() time.Time
}

// Engine evaluates recorded alerts against policies.
//
// It holds no mutable state: every decision reads the live state through its
// ports, so a replica that has been idle for an hour decides on current facts
// rather than a cached view.
type Engine struct {
	alerts    AlertReader
	rotations RotationReader
	trackers  TrackerReader
	policies  PolicyStore
	submitter OperationSubmitter
	notifier  Notifier
	log       *slog.Logger
	cfg       Config
}

// Option configures an Engine.
type Option func(*Engine)

// WithTrackerReader installs the optional IP tracker gate reader.
func WithTrackerReader(t TrackerReader) Option {
	return func(e *Engine) { e.trackers = t }
}

// WithNotifier installs the notification delivery used by notify_only and by the
// approval-requested notice.
func WithNotifier(n Notifier) Option {
	return func(e *Engine) { e.notifier = n }
}

// WithLogger installs the logger.
func WithLogger(l *slog.Logger) Option {
	return func(e *Engine) {
		if l != nil {
			e.log = l
		}
	}
}

// WithClock installs the clock.
func WithClock(clock func() time.Time) Option {
	return func(e *Engine) {
		if clock != nil {
			e.cfg.Clock = clock
		}
	}
}

// New builds an Engine. submitter may be nil for a deployment that only notifies
// and asks for approvals; an automatic policy then refuses to act rather than
// pretending it executed.
func New(
	alerts AlertReader,
	rotations RotationReader,
	policies PolicyStore,
	submitter OperationSubmitter,
	opts ...Option,
) *Engine {
	e := &Engine{
		alerts:    alerts,
		rotations: rotations,
		policies:  policies,
		submitter: submitter,
		log:       slog.Default().With("component", "iprotation-automation"),
		cfg:       Config{Clock: func() time.Time { return time.Now().UTC() }},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e
}

func (e *Engine) now() time.Time { return e.cfg.Clock().UTC() }

// ErrEventNotActionable is returned when an event id names something that cannot
// be evaluated at all.
var ErrEventNotActionable = errors.New("alert event is not evaluable")

// Result is the outcome of one live evaluation.
type Result struct {
	// Decision is the recorded decision.
	Decision policy.Decision
	// Outcome mirrors Decision.Outcome for convenient branching.
	Outcome policy.Outcome
	// ApprovalID is set when the outcome created an approval request.
	ApprovalID string
	// OperationID is set when the outcome submitted a rotation.
	OperationID string
	// Duplicate is true when the episode was already claimed, so nothing acted.
	Duplicate bool
}

// Evaluate runs the guard pipeline for one recorded event and, if it passes, takes
// the mode's action exactly once per alert lifecycle.
//
// The claim is taken before any action, so a concurrent or repeated evaluation of
// the same episode is a no-op that returns Duplicate. Nothing here ever sends a
// provider request: an automatic decision only records the operation, which the
// executor dispatches on its own schedule after re-checking the authorization.
func (e *Engine) Evaluate(ctx context.Context, eventID string) (Result, error) {
	event, err := e.alerts.GetAlertEvent(ctx, eventID)
	if err != nil {
		return Result{}, err
	}
	// A resolved episode is the one case that must clean up after itself: a pending
	// approval for it can never be legitimately approved, so it is cancelled rather
	// than left decidable. This runs before the actionable check, because a resolved
	// event is by definition not actionable and would otherwise return early.
	if event.State == grafanawebhook.StateResolved {
		if err := e.cancelPendingApproval(ctx, event); err != nil {
			return Result{}, err
		}
	}

	if !event.IsActionableAlert() {
		// A non-actionable event is not an error, but it is also not evaluated: it
		// has no server scope, so there is no policy to consult. Recording a
		// decision for it would only add noise, and it can never act.
		return Result{Outcome: policy.OutcomeNoPolicy, Decision: policy.Decision{
			ServerID: event.ServerID, EpisodeID: event.EpisodeID, EventID: event.EventID,
			Mode: policy.ModeDisabled, Outcome: policy.OutcomeNoPolicy,
			ReasonCode: policy.ReasonAlertNotActionable, DecidedAt: e.now(),
		}}, nil
	}

	mode := e.currentMode(ctx, event.ServerID)

	// If this alert lifecycle already had its action, say so plainly and do
	// nothing. Checking before the guards matters for two reasons: the answer is
	// "deduplicated" rather than a misleading "blocked because a slot is busy"
	// (the slot is busy precisely because this lifecycle took it), and a repeat
	// cannot write a second, contradictory decision record.
	//
	// This is only a fast path. The authority is still the unique claim taken
	// below, which is what resolves a genuine concurrent race.
	if _, err := e.policies.GetIPRotationPolicyEpisode(ctx, event.ServerID, event.EpisodeID); err == nil {
		dedup := policy.Decision{
			ServerID: event.ServerID, EpisodeID: event.EpisodeID, EventID: event.EventID,
			Mode: mode, Outcome: policy.OutcomeDeduplicated,
			ReasonCode: policy.ReasonEpisodeAlreadyClaimed, DecidedAt: e.now(),
		}
		dedup.Summary = decisionSummary(event, Verdict{Decision: dedup})
		recorded, rerr := e.policies.AppendIPRotationPolicyDecision(ctx, dedup)
		if rerr != nil {
			return Result{}, rerr
		}
		return Result{Decision: recorded, Outcome: policy.OutcomeDeduplicated, Duplicate: true}, nil
	}

	ev := e.evaluator()
	verdict, err := ev.evaluate(ctx, event, mode)
	if err != nil {
		return Result{}, err
	}
	verdict.Decision.DryRun = false
	verdict.Decision.Summary = decisionSummary(event, verdict)

	// A refusing verdict is recorded for auditability, but it claims nothing: a
	// later transition of the same episode (say, the pause being lifted and the
	// alert firing again) must still be able to act.
	if !verdict.Allowed() {
		recorded, err := e.policies.AppendIPRotationPolicyDecision(ctx, verdict.Decision)
		if err != nil {
			return Result{}, err
		}
		return Result{Decision: recorded, Outcome: recorded.Outcome}, nil
	}

	claim, won, err := e.claim(ctx, event, verdict)
	if err != nil {
		return Result{}, err
	}
	if !won {
		// Another evaluation already acted on this lifecycle. That is the normal
		// concurrent outcome, not a failure.
		dedup := verdict.Decision
		dedup.Outcome = policy.OutcomeDeduplicated
		dedup.ReasonCode = policy.ReasonEpisodeAlreadyClaimed
		dedup.Summary = decisionSummary(event, Verdict{Decision: dedup})
		recorded, rerr := e.policies.AppendIPRotationPolicyDecision(ctx, dedup)
		if rerr != nil {
			return Result{}, rerr
		}
		return Result{Decision: recorded, Outcome: policy.OutcomeDeduplicated, Duplicate: true}, nil
	}

	res := Result{Outcome: verdict.Decision.Outcome}
	switch verdict.Decision.Outcome {
	case policy.OutcomeNotified:
		if err := e.notify(ctx, event, verdict, claim); err != nil {
			// Delivery is best-effort and must not roll back the claim: the
			// lifecycle already had its one decision, and retrying forever would
			// re-notify on every pass.
			e.log.Warn("automation notification failed",
				"server_id", event.ServerID, "episode_id", event.EpisodeID, "error", err.Error())
		}
	case policy.OutcomeApprovalPending:
		approval, err := e.createApproval(ctx, event, verdict)
		if err != nil {
			// The claim is already taken. Refund it, exactly as the executed branch
			// does: a transient store failure must not permanently consume this alert
			// lifecycle's one action and leave no approval behind.
			e.releaseClaim(ctx, claim)
			return Result{}, err
		}
		res.ApprovalID = approval.ID
		verdict.Decision.ApprovalID = approval.ID
		if err := e.notify(ctx, event, verdict, claim); err != nil {
			e.log.Warn("approval notification failed",
				"server_id", event.ServerID, "approval_id", approval.ID, "error", err.Error())
		}
	case policy.OutcomeExecuted:
		opID, err := e.submitAutomatic(ctx, event, verdict)
		if err != nil {
			// The claim is already taken. Refund it so a transient store failure
			// does not permanently consume the episode's one action.
			e.releaseClaim(ctx, claim)
			return Result{}, err
		}
		res.OperationID = opID
		verdict.Decision.OperationID = opID
	}

	recorded, err := e.policies.AppendIPRotationPolicyDecision(ctx, verdict.Decision)
	if err != nil {
		return Result{}, err
	}
	res.Decision = recorded
	res.Outcome = recorded.Outcome
	return res, nil
}

// DryRun evaluates an event through the identical pipeline and returns the verdict
// without acting.
//
// It writes no claim, no approval, no operation and no notification. It does not
// even write a decision by default, because a preview must be safe to run against
// a production alert. The returned verdict is exactly what a live pass would
// compute from the same state.
func (e *Engine) DryRun(ctx context.Context, eventID string) (policy.Decision, error) {
	event, err := e.alerts.GetAlertEvent(ctx, eventID)
	if err != nil {
		return policy.Decision{}, err
	}
	if !event.IsActionableAlert() {
		return policy.Decision{
			ServerID: event.ServerID, EpisodeID: event.EpisodeID, EventID: event.EventID,
			Mode: policy.ModeDisabled, DryRun: true,
			Outcome: policy.OutcomeDryRun, ReasonCode: policy.ReasonAlertNotActionable,
			DecidedAt: e.now(),
		}, nil
	}
	mode := e.currentMode(ctx, event.ServerID)
	verdict, err := e.evaluator().evaluate(ctx, event, mode)
	if err != nil {
		return policy.Decision{}, err
	}
	verdict.Decision.DryRun = true
	// The pipeline's outcome says what a live pass would do; the dry run reports
	// that it did nothing.
	if verdict.Allowed() {
		verdict.Decision.ReasonCode = policy.ReasonDryRun
	}
	verdict.Decision.Summary = decisionSummary(event, verdict)
	return verdict.Decision, nil
}

// currentMode reads the policy mode for the preview's decision record. A missing
// policy yields disabled.
func (e *Engine) currentMode(ctx context.Context, serverID string) policy.Mode {
	state, err := e.policies.GetIPRotationPolicyEngineState(ctx, serverID, e.now())
	if err != nil || !state.HasPolicy {
		return policy.ModeDisabled
	}
	return state.Policy.Mode
}

func (e *Engine) evaluator() *evaluator {
	return &evaluator{
		alerts: e.alerts, rotations: e.rotations, trackers: e.trackers,
		policies: e.policies, now: e.now(),
	}
}

// claim takes the episode's one action. It reports whether this caller won.
func (e *Engine) claim(ctx context.Context, event grafanawebhook.NormalizedAlertEvent, v Verdict) (policy.EpisodeClaim, bool, error) {
	c, err := e.policies.ClaimIPRotationPolicyEpisode(ctx, policy.EpisodeClaim{
		ServerID:       event.ServerID,
		EpisodeID:      event.EpisodeID,
		EventID:        event.EventID,
		PolicyRevision: v.Policy.Revision,
		Outcome:        v.Decision.Outcome,
	})
	if err != nil {
		if errors.Is(err, store.ErrIPRotationEpisodeClaimed) {
			return policy.EpisodeClaim{}, false, nil
		}
		return policy.EpisodeClaim{}, false, err
	}
	return c, true, nil
}

// releaseClaim removes a claim that produced no action, so a transient failure
// does not consume the episode forever. It is best-effort: leaving the claim in
// place is safe (it only means no action), while removing one that did act would
// be dangerous, so it is only called on paths that provably acted on nothing.
func (e *Engine) releaseClaim(ctx context.Context, c policy.EpisodeClaim) {
	if c.ID == "" {
		return
	}
	if err := e.policies.ReleaseIPRotationPolicyEpisodeClaim(ctx, c.ID); err != nil {
		e.log.Warn("could not release an unused episode claim",
			"server_id", c.ServerID, "episode_id", c.EpisodeID, "error", err.Error())
	}
}

func (e *Engine) createApproval(ctx context.Context, event grafanawebhook.NormalizedAlertEvent, v Verdict) (policy.Approval, error) {
	ttl := time.Duration(v.Policy.ApprovalTTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = time.Duration(policy.DefaultApprovalTTLSeconds) * time.Second
	}
	a, err := e.policies.CreateIPRotationApproval(ctx, policy.Approval{
		ID:                "iprap_" + uuid.NewString(),
		ServerID:          event.ServerID,
		EpisodeID:         event.EpisodeID,
		EventID:           event.EventID,
		PolicyRevision:    v.Policy.Revision,
		ConfigRevision:    v.Config.Revision,
		ExpectedCurrentIP: v.CurrentIP.Address,
		AlertSummary:      sanitizeEpisodeSummary(event, ""),
		ExpiresAt:         e.now().Add(ttl),
	})
	if err != nil {
		return policy.Approval{}, err
	}
	return a, nil
}

// submitAutomatic records the operation for an automatic decision.
func (e *Engine) submitAutomatic(ctx context.Context, event grafanawebhook.NormalizedAlertEvent, v Verdict) (string, error) {
	if e.submitter == nil {
		return "", errors.New("no operation submitter is configured")
	}
	op, _, err := e.submitter.SubmitAutomated(ctx, AutomatedSubmit{
		ServerID:       event.ServerID,
		Trigger:        string(iprotation.TriggerAutomatic),
		PolicyRevision: v.Policy.Revision,
		AlertEpisodeID: event.EpisodeID,
		AlertEventID:   event.EventID,
		Actor:          "policy:automation",
		AuthorizedBy:   v.AuthorizedBy,
		ExpectedIP:     v.CurrentIP.Address,
		Reason:         "automatic policy for alert " + event.EventID,
	})
	if err != nil {
		return "", err
	}
	return op.ID, nil
}

func (e *Engine) notify(ctx context.Context, event grafanawebhook.NormalizedAlertEvent, v Verdict, c policy.EpisodeClaim) error {
	if e.notifier == nil || len(v.Policy.NotifyGroupIDs) == 0 {
		return nil
	}
	return e.notifier.NotifyDecision(ctx, NotificationRequest{
		ServerID:       event.ServerID,
		EpisodeID:      event.EpisodeID,
		EventID:        event.EventID,
		Mode:           v.Policy.Mode,
		Outcome:        v.Decision.Outcome,
		ReasonCode:     v.Decision.ReasonCode,
		Summary:        v.Decision.Summary,
		ApprovalID:     v.Decision.ApprovalID,
		OperationID:    v.Decision.OperationID,
		NotifyGroupIDs: v.Policy.NotifyGroupIDs,
		OccurredAt:     e.now(),
	})
}

// cancelPendingApproval settles a pending approval of a resolved episode.
func (e *Engine) cancelPendingApproval(ctx context.Context, event grafanawebhook.NormalizedAlertEvent) error {
	if event.ServerID == "" || event.EpisodeID == "" {
		return nil
	}
	cancelled, changed, err := e.policies.CancelPendingIPRotationApprovalForEpisode(
		ctx, event.ServerID, event.EpisodeID,
		"the alert resolved before the approval was decided",
	)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	// Record why it stopped being decidable, so the audit shows the resolution
	// rather than a silent disappearance.
	_, err = e.policies.AppendIPRotationPolicyDecision(ctx, policy.Decision{
		ServerID:       event.ServerID,
		EpisodeID:      event.EpisodeID,
		EventID:        event.EventID,
		Mode:           e.currentMode(ctx, event.ServerID),
		Outcome:        policy.OutcomeApprovalRejected,
		ReasonCode:     policy.ReasonEpisodeResolved,
		ApprovalID:     cancelled.ID,
		PolicyRevision: cancelled.PolicyRevision,
		ConfigRevision: cancelled.ConfigRevision,
		Summary:        "the alert resolved, so the pending approval was cancelled",
		DecidedAt:      e.now(),
	})
	return err
}

func decisionSummary(event grafanawebhook.NormalizedAlertEvent, v Verdict) string {
	switch v.Decision.Outcome {
	case policy.OutcomeExecuted:
		return sanitizeEpisodeSummary(event, "automatic rotation submitted")
	case policy.OutcomeApprovalPending:
		return sanitizeEpisodeSummary(event, "approval requested")
	case policy.OutcomeNotified:
		return sanitizeEpisodeSummary(event, "notification sent")
	case policy.OutcomeDeduplicated:
		return sanitizeEpisodeSummary(event, "this alert lifecycle already had its one action")
	case policy.OutcomeDryRun:
		return sanitizeEpisodeSummary(event, "dry run")
	default:
		if v.Decision.Summary != "" {
			return v.Decision.Summary
		}
		return sanitizeEpisodeSummary(event, string(v.Decision.ReasonCode))
	}
}

// Guard is the executor's pre-dispatch hook. It re-checks, immediately before the
// POST, that the authorization an automated operation relied on still holds.
//
// It is the TOCTOU closure: between recording the operation and sending it, an
// operator may pause automation, revoke the auto-authorization or change the
// policy, and the alert may resolve. Every one of those must stop the POST.
type Guard struct {
	engine *Engine
}

// NewGuard builds the executor hook.
func (e *Engine) NewGuard() *Guard { return &Guard{engine: e} }

// CheckAutomation implements executor.AutomationGuard.
//
// It never writes a decision of its own: the executor records the failure on the
// operation, which is the durable record of why nothing was sent.
func (g *Guard) CheckAutomation(ctx context.Context, op store.IPRotationOperation, now time.Time) (string, bool, error) {
	e := g.engine
	trigger := iprotation.Trigger(op.Authorization.Trigger)
	if !trigger.IsAutomated() {
		return "", true, nil
	}
	serverID := op.ServerID

	// The alert lifecycle must still be live. This covers both "resolved while
	// queued" and "the collection pipeline broke while queued".
	episodeID := op.Authorization.AlertEpisodeID
	if episodeID == "" {
		return "the operation carries no alert episode; request not sent", false, nil
	}
	episode, err := e.alerts.GetEpisode(ctx, episodeID)
	switch {
	case err == nil:
		if !episode.IsActionableAlert() {
			return "the alert episode is no longer firing; request not sent", false, nil
		}
	case errors.Is(err, grafanawebhook.ErrEpisodeNotFound):
		return "the alert episode no longer exists; request not sent", false, nil
	default:
		return "", false, err
	}
	gap, err := e.evaluator().collectionGap(ctx, serverID)
	if err != nil {
		return "", false, err
	}
	if gap {
		return "the server now has an active no-data or collection-error alert; request not sent", false, nil
	}

	state, err := e.policies.GetIPRotationPolicyEngineState(ctx, serverID, now)
	if err != nil {
		return "", false, err
	}
	if code, blocked := state.BlockedReason(); blocked {
		return blockSummary(code) + "; request not sent", false, nil
	}

	switch trigger {
	case iprotation.TriggerAutomatic:
		// The grant must still be live against the current config revision, and
		// the policy must still be in automatic mode. BlockedReason already
		// covered the grant; the mode is re-checked here because a policy could
		// have been changed to notify_only after the operation was recorded.
		if state.Policy.Mode != policy.ModeAutomatic {
			return "the policy is no longer in automatic mode; request not sent", false, nil
		}
		if state.Policy.Revision != op.Authorization.PolicyRevision {
			return "the policy changed after the operation was authorized; request not sent", false, nil
		}
	case iprotation.TriggerApproval:
		// An approved approval must still be approved. It cannot be un-approved,
		// so this only guards against a missing or mismatched record.
		approval, aerr := e.policies.GetIPRotationApproval(ctx, op.Authorization.ApprovalID)
		if aerr != nil {
			return "the approval could not be read; request not sent", false, nil
		}
		if approval.Status != policy.ApprovalApproved {
			return "the approval is no longer approved; request not sent", false, nil
		}
		// The policy must still require approval, and must not have been edited since
		// the approval was requested. Without this, a configurator could switch the
		// policy to notify_only after a human approved, and the already-approved
		// operation would still be dispatched — contradicting the mode the policy now
		// declares.
		if state.Policy.Mode != policy.ModeRequireApproval {
			return "the policy is no longer in require_approval mode; request not sent", false, nil
		}
		if state.Policy.Revision != op.Authorization.PolicyRevision {
			return "the policy changed after the operation was authorized; request not sent", false, nil
		}
	}

	// The optional tracker gate must still hold. It is checked here as well as at
	// decision time because a tracker can degrade between the two, and the gate is an
	// explicit operator request to stop rotating when it does.
	if state.Policy.RequireIPTrackerHealthy {
		healthy, terr := e.evaluator().trackerHealthy(ctx, serverID)
		if terr != nil {
			return "", false, terr
		}
		if !healthy {
			return "the optional IP tracker gate is enabled and the tracker is no longer healthy; request not sent", false, nil
		}
	}

	// The event freshness window applies to an *automatic* operation only.
	//
	// An automatic decision is driven by an event, so an event that has aged out means
	// the condition it described may no longer hold. An approval-triggered operation is
	// driven by a human decision instead: its validity is bounded by the approval's own
	// expiry (approval_ttl_seconds, default 900s), and applying the much shorter event
	// window here would silently kill a human approval taken a few minutes after the
	// alert fired — the approval would report success and then fail at dispatch, with
	// the approval already terminal and the operation unusable.
	if trigger == iprotation.TriggerAutomatic {
		eventID := op.Authorization.AlertEventID
		if eventID != "" {
			event, eerr := e.alerts.GetAlertEvent(ctx, eventID)
			if eerr == nil {
				maxAge := time.Duration(state.Policy.MaxEventAgeSeconds) * time.Second
				if maxAge <= 0 {
					maxAge = time.Duration(policy.DefaultMaxEventAgeSeconds) * time.Second
				}
				if !event.ReceivedAt.IsZero() && now.Sub(event.ReceivedAt) > maxAge {
					return "the alert event went stale while queued; request not sent", false, nil
				}
			} else if !errors.Is(eerr, grafanawebhook.ErrEventNotFound) {
				return "", false, eerr
			}
		}
	}
	return "", true, nil
}
