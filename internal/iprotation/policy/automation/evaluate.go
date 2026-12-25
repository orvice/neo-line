package automation

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/store"
)

// Verdict is the outcome of the guard pipeline: the decision that will be
// recorded, plus the live facts the acting paths need. It is produced identically
// by Evaluate and DryRun, which is the point: a preview is only useful if it is
// the same computation as the real thing.
type Verdict struct {
	// Decision is the redacted audit record. Its Outcome and ReasonCode are the
	// pipeline's conclusion.
	Decision policy.Decision
	// Policy is the policy the verdict was computed against (zero when absent).
	Policy policy.Policy
	// Config is the live rotation config, used to freeze the approval's
	// expected_current_ip and config_revision.
	Config store.IPRotationConfig
	// CurrentIP is the recorded address at decision time.
	CurrentIP store.IPRotationCurrentIP
	// AutoAuth is the grant that permitted an automatic decision, if any.
	AutoAuth policy.AutoAuthorization
	// AuthorizedBy is the human whose authorization stands behind an acting
	// decision: the approver, or the admin who granted the auto-authorization.
	AuthorizedBy string
}

// Allowed reports whether the verdict permits the policy's action.
func (v Verdict) Allowed() bool {
	switch v.Decision.Outcome {
	case policy.OutcomeNotified, policy.OutcomeApprovalPending, policy.OutcomeExecuted, policy.OutcomeDryRun:
		return true
	default:
		return false
	}
}

// blocked builds a refusing verdict.
func (v Verdict) blocked(code policy.ReasonCode, summary string) Verdict {
	v.Decision.Outcome = policy.OutcomeBlocked
	v.Decision.ReasonCode = code
	if summary != "" {
		v.Decision.Summary = iprotation.RedactSummary(summary)
	}
	return v
}

// evaluator runs the ordered guard pipeline. It is a value so a pass can be
// assembled once and reused for many events.
type evaluator struct {
	alerts    AlertReader
	rotations RotationReader
	trackers  TrackerReader
	policies  PolicyStore
	now       time.Time
}

// evaluate runs every guard in the frozen order and returns the verdict.
//
// The order is part of the contract, because the first failing guard names the
// reason and the reason is what an operator sees:
//
//  1. event is an actionable metric alert
//  2. the live episode is still firing (and no collection gap on the Server)
//  3. the event is not stale
//  4. the policy exists, is enabled, unpaused, and the alert matches it
//  5. the rotation infrastructure is ready (config, credential, current IP, slot)
//  6. the mode's authorization holds (auto-authorization, or nothing extra)
//
// A guard that cannot be evaluated returns an error, which the caller turns into
// a refusal. Nothing here writes anything.
func (e *evaluator) evaluate(ctx context.Context, event grafanawebhook.NormalizedAlertEvent, mode policy.Mode) (Verdict, error) {
	v := Verdict{Decision: policy.Decision{
		ServerID:  event.ServerID,
		EpisodeID: event.EpisodeID,
		EventID:   event.EventID,
		Mode:      mode,
		DecidedAt: e.now,
	}}

	// Guard 1: the event must itself be an actionable metric alert. Everything
	// that is not (no_data, collection_error, resolved, unmapped, ambiguous) is
	// refused here, before any state is read.
	if !event.IsActionableAlert() {
		return v.blocked(policy.ReasonAlertNotActionable, "the alert is not an actionable firing metric alert"), nil
	}
	if event.ServerID == "" || event.EpisodeID == "" {
		return v.blocked(policy.ReasonAlertNotActionable, "the alert has no resolved server or episode"), nil
	}

	// Guard 2: the recorded episode must still be firing. An event says what was
	// true when it was received; the episode is the live truth. This is also where
	// a collection gap on the same Server blocks the action, because acting on a
	// threshold alert while the Server's metrics are not being collected would act
	// on stale evidence.
	episode, err := e.alerts.GetEpisode(ctx, event.EpisodeID)
	switch {
	case err == nil:
		if !episode.IsActionableAlert() {
			if episode.State == grafanawebhook.StateResolved {
				return v.blocked(policy.ReasonEpisodeResolved, "the alert episode is no longer firing"), nil
			}
			return v.blocked(policy.ReasonAlertNotActionable, "the alert episode is no longer an actionable metric alert"), nil
		}
	case errors.Is(err, grafanawebhook.ErrEpisodeNotFound):
		return v.blocked(policy.ReasonEpisodeResolved, "the alert episode no longer exists"), nil
	default:
		return v, err
	}
	gap, err := e.collectionGap(ctx, event.ServerID)
	if err != nil {
		return v, err
	}
	if gap {
		return v.blocked(policy.ReasonAlertNotActionable, "the server has an active no-data or collection-error alert"), nil
	}

	// Guard 3 needs the policy's window, so the policy is loaded first. A missing
	// policy is not an error: it means disabled.
	state, err := e.policies.GetIPRotationPolicyEngineState(ctx, event.ServerID, e.now)
	if err != nil {
		return v, err
	}
	v.Policy = state.Policy
	v.Config = store.IPRotationConfig{ServerID: event.ServerID}
	if cfg, cerr := e.rotations.GetIPRotationConfig(ctx, event.ServerID); cerr == nil {
		v.Config = cfg
	} else if !store.IsNotFound(cerr) {
		return v, cerr
	}

	// Guard 3: the event must be fresh. An old event may describe a condition that
	// has since changed, so acting on it would act on history.
	maxAge := time.Duration(state.Policy.MaxEventAgeSeconds) * time.Second
	if maxAge <= 0 {
		maxAge = time.Duration(policy.DefaultMaxEventAgeSeconds) * time.Second
	}
	if !event.ReceivedAt.IsZero() && e.now.Sub(event.ReceivedAt) > maxAge {
		return v.blocked(policy.ReasonEventStale, "the alert event is older than the policy allows"), nil
	}

	// Guard 4: the state-level policy gates, in the operator's order (global
	// pause, missing policy, disabled, per-Server pause, empty rules,
	// auto-authorization).
	if code, blocked := state.BlockedReason(); blocked {
		return v.blocked(code, blockSummary(code)), nil
	}

	// Guard 4 (continued): the alert must match the policy's whitelist.
	if !state.Policy.Match.Matches(alertFacts(event)) {
		return v.blocked(policy.ReasonAlertNotMatched, "the alert does not match the policy's match rules"), nil
	}

	// Guard 5: the rotation infrastructure must be ready. This reuses the same
	// checks a manual preflight applies, so automation can never start from a
	// state an operator could not have submitted from either.
	if code, summary := e.rotationGuard(ctx, v.Config); code != "" {
		return v.blocked(code, summary), nil
	}
	cur, err := e.rotations.GetIPRotationCurrentIP(ctx, event.ServerID)
	if err != nil {
		return v, err
	}
	v.CurrentIP = cur
	if cur.State != string(iprotation.IPStateConfirmed) {
		return v.blocked(policy.ReasonCurrentIPUnverified, "the recorded current address is not confirmed"), nil
	}
	if cur.Address == "" {
		return v.blocked(policy.ReasonCurrentIPUnverified, "the recorded current address is empty"), nil
	}
	slot := v.Config.SlotKey()
	for _, key := range []string{slot, "server:" + event.ServerID} {
		op, ferr := e.rotations.FindIPRotationInFlightForSlot(ctx, key)
		if ferr == nil {
			// Any in-flight operation blocks, including outcome_unknown: an
			// unresolved outcome means the address may already be changing.
			return v.blocked(policy.ReasonOperationInFlight,
				"the rotation slot already has an operation in flight ("+op.Status+")"), nil
		}
		if !store.IsNotFound(ferr) {
			return v, ferr
		}
	}
	if state.Policy.RequireIPTrackerHealthy {
		healthy, terr := e.trackerHealthy(ctx, event.ServerID)
		if terr != nil {
			return v, terr
		}
		if !healthy {
			return v.blocked(policy.ReasonIPTrackerUnhealthy, "the optional IP tracker gate is enabled and the tracker is not healthy"), nil
		}
	}

	// Guard 6: the mode decides what happens next.
	v.Decision.ConfigRevision = v.Config.Revision
	v.Decision.ExpectedCurrentIP = cur.Address
	v.Decision.PolicyRevision = state.Policy.Revision
	v.AutoAuth = state.AutoAuth
	switch state.Policy.Mode {
	case policy.ModeNotifyOnly:
		v.Decision.Outcome = policy.OutcomeNotified
		v.Decision.ReasonCode = policy.ReasonAllowed
	case policy.ModeRequireApproval:
		v.Decision.Outcome = policy.OutcomeApprovalPending
		v.Decision.ReasonCode = policy.ReasonAllowed
	case policy.ModeAutomatic:
		// BlockedReason already proved the grant is live; keep the grantor so the
		// operation can record who stands behind it.
		v.AuthorizedBy = state.AutoAuth.GrantedBy
		v.Decision.Outcome = policy.OutcomeExecuted
		v.Decision.ReasonCode = policy.ReasonAllowed
	default:
		// ModeDisabled and anything unknown.
		return v.blocked(policy.ReasonPolicyDisabled, "the policy does not act"), nil
	}
	return v, nil
}

// collectionGap reports whether the Server currently has an active no_data or
// collection_error episode. Those states mean the observation pipeline is broken,
// not that the service is healthy, so acting on a threshold alert meanwhile would
// act on evidence nobody is refreshing.
func (e *evaluator) collectionGap(ctx context.Context, serverID string) (bool, error) {
	for _, kind := range []grafanawebhook.SignalKind{
		grafanawebhook.SignalNoData, grafanawebhook.SignalCollectionError,
	} {
		episodes, _, err := e.alerts.ListActiveAlerts(ctx, grafanawebhook.ActiveAlertFilter{
			ServerID: serverID, SignalKind: kind,
		}, 1, "")
		if err != nil {
			return false, err
		}
		if len(episodes) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// rotationGuard checks the rotation config is usable. It returns a reason code and
// summary on refusal, and ("","") when the config is ready.
func (e *evaluator) rotationGuard(ctx context.Context, cfg store.IPRotationConfig) (policy.ReasonCode, string) {
	if cfg.ServerID == "" {
		return policy.ReasonConfigNotReady, "the server has no rotation config"
	}
	if !cfg.Enabled {
		return policy.ReasonConfigNotReady, "the rotation config is disabled"
	}
	if !cfg.EndpointConfigured() {
		return policy.ReasonConfigNotReady, "the rotation config has no endpoint"
	}
	server, err := e.rotations.GetServer(ctx, cfg.ServerID)
	if err != nil {
		if store.IsNotFound(err) || errors.Is(err, store.ErrInvalidServerIDs) {
			return policy.ReasonConfigNotReady, "the server no longer exists"
		}
		return policy.ReasonConfigNotReady, "the server could not be read reliably"
	}
	if !server.Enabled {
		return policy.ReasonConfigNotReady, "the server is disabled"
	}
	return "", ""
}

func (e *evaluator) trackerHealthy(ctx context.Context, serverID string) (bool, error) {
	if e.trackers == nil {
		// The gate is on but no tracker reader is wired: fail closed rather than
		// silently treating "unknown" as healthy.
		return false, nil
	}
	t, err := e.trackers.GetServerIPTracker(ctx, serverID)
	if err != nil {
		if store.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	// Only an explicit Healthy passes. Unknown means the tracker has never
	// succeeded, which is exactly the condition this optional gate exists to
	// catch.
	return t.Health == store.ServerIPObservationHealthHealthy, nil
}

func alertFacts(event grafanawebhook.NormalizedAlertEvent) policy.AlertFacts {
	return policy.AlertFacts{
		AlertName: event.AlertName,
		RuleUID:   event.RuleUID,
		Labels:    event.MatchedLabels,
	}
}

func blockSummary(code policy.ReasonCode) string {
	switch code {
	case policy.ReasonPolicyMissing:
		return "no automation policy is configured for this server"
	case policy.ReasonPolicyDisabled:
		return "the automation policy is disabled"
	case policy.ReasonPolicyPaused:
		return "the automation policy is paused"
	case policy.ReasonGlobalPaused:
		return "automation is paused globally"
	case policy.ReasonNoMatchRules:
		return "the policy has no match rules, so it matches nothing"
	case policy.ReasonAutoAuthMissing:
		return "automatic mode requires an explicit auto-authorization and none exists"
	case policy.ReasonAutoAuthRevoked:
		return "the explicit auto-authorization was revoked"
	case policy.ReasonAutoAuthExpired:
		return "the explicit auto-authorization expired"
	case policy.ReasonAutoAuthRevisionMismatch:
		return "the explicit auto-authorization was granted for a different rotation config revision"
	default:
		return "the policy does not permit this action"
	}
}

// sanitizeEpisodeSummary builds the redacted one-line summary stored on decisions,
// approvals and notifications. It uses only whitelisted fields and never the raw
// payload.
func sanitizeEpisodeSummary(event grafanawebhook.NormalizedAlertEvent, extra string) string {
	parts := make([]string, 0, 3)
	if event.AlertName != "" {
		parts = append(parts, "alert "+event.AlertName)
	}
	if event.Severity != "" {
		parts = append(parts, "severity "+event.Severity)
	}
	base := strings.Join(parts, ", ")
	if base == "" {
		base = "alert " + event.EventID
	}
	if extra != "" {
		base = base + ": " + extra
	}
	return iprotation.RedactSummary(base)
}
