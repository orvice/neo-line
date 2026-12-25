package policy

// Mode decides what a trusted alert may do to a Server. The zero value is
// deliberately the disabled mode, so an unset field can never enable
// automation.
type Mode string

const (
	// ModeDisabled records nothing and acts on nothing. A Server without a
	// policy document is equivalent to ModeDisabled.
	ModeDisabled Mode = "disabled"
	// ModeNotifyOnly records a decision and notifies the configured
	// NotifyGroups. It never creates an approval request or an operation.
	ModeNotifyOnly Mode = "notify_only"
	// ModeRequireApproval creates an ApprovalRequest a human admin must decide.
	// Nothing executes until an approval is approved.
	ModeRequireApproval Mode = "require_approval"
	// ModeAutomatic submits an operation without human interaction, but only
	// while a live explicit AutoAuthorization bound to the current
	// IPRotationConfig revision exists.
	ModeAutomatic Mode = "automatic"
)

// Modes lists every mode in the order the API and docs present them.
var Modes = []Mode{ModeDisabled, ModeNotifyOnly, ModeRequireApproval, ModeAutomatic}

// Valid reports whether m is a known mode.
func (m Mode) Valid() bool {
	for _, v := range Modes {
		if m == v {
			return true
		}
	}
	return false
}

// RequiresAction reports whether the mode can ever produce an operation. It is
// true for the two acting modes only, so a caller can short-circuit a
// non-acting mode without inspecting the rest of the policy.
func (m Mode) RequiresAction() bool {
	return m == ModeRequireApproval || m == ModeAutomatic
}

// Outcome is the terminal conclusion of one policy evaluation.
type Outcome string

const (
	// OutcomeNoPolicy: no policy exists, or the policy is disabled, or a pause
	// is on. Nothing was recorded.
	OutcomeNoPolicy Outcome = "no_policy"
	// OutcomeNotified: a notification was sent (or would be, for a dry run).
	OutcomeNotified Outcome = "notified"
	// OutcomeApprovalPending: an approval request is waiting for a human.
	OutcomeApprovalPending Outcome = "approval_pending"
	// OutcomeApprovalExecuted: an approved approval produced an operation.
	OutcomeApprovalExecuted Outcome = "approval_executed"
	// OutcomeApprovalRejected: the approval was rejected; nothing will execute.
	OutcomeApprovalRejected Outcome = "approval_rejected"
	// OutcomeExecuted: an operation was submitted under an auto-authorization.
	OutcomeExecuted Outcome = "executed"
	// OutcomeBlocked: a guard refused the action; nothing was submitted.
	OutcomeBlocked Outcome = "blocked"
	// OutcomeDeduplicated: this (server_id, episode_id) already produced its
	// one decision.
	OutcomeDeduplicated Outcome = "deduplicated"
	// OutcomeDryRun: the decision was computed but never persisted.
	OutcomeDryRun Outcome = "dry_run"
)

// Outcomes lists every outcome.
var Outcomes = []Outcome{
	OutcomeNoPolicy, OutcomeNotified, OutcomeApprovalPending, OutcomeApprovalExecuted,
	OutcomeApprovalRejected, OutcomeExecuted, OutcomeBlocked, OutcomeDeduplicated,
	OutcomeDryRun,
}

// Valid reports whether o is a known outcome.
func (o Outcome) Valid() bool {
	for _, v := range Outcomes {
		if o == v {
			return true
		}
	}
	return false
}

// ReasonCode is the stable, redacted machine-readable reason attached to a
// decision. It never carries alert payload text, provider text or credentials.
type ReasonCode string

const (
	// ReasonPolicyMissing: the Server has no policy document, so automation is
	// disabled.
	ReasonPolicyMissing ReasonCode = "policy_missing"
	// ReasonPolicyDisabled: mode is ModeDisabled.
	ReasonPolicyDisabled ReasonCode = "policy_disabled"
	// ReasonPolicyPaused: the Server's own policy is paused.
	ReasonPolicyPaused ReasonCode = "policy_paused"
	// ReasonGlobalPaused: the global emergency pause is on.
	ReasonGlobalPaused ReasonCode = "global_paused"
	// ReasonNoMatchRules: the policy's match rules are empty, which never
	// matches anything.
	ReasonNoMatchRules ReasonCode = "no_match_rules"
	// ReasonAlertNotMatched: the alert did not match the whitelist.
	ReasonAlertNotMatched ReasonCode = "alert_not_matched"
	// ReasonAlertNotActionable: the alert is not an actionable metric alert.
	ReasonAlertNotActionable ReasonCode = "alert_not_actionable"
	// ReasonEventStale: the alert event is older than max_event_age_seconds.
	ReasonEventStale ReasonCode = "event_stale"
	// ReasonEpisodeResolved: the alert episode is no longer firing.
	ReasonEpisodeResolved ReasonCode = "episode_resolved"
	// ReasonEpisodeAlreadyClaimed: this (server_id, episode_id) already produced
	// its one decision.
	ReasonEpisodeAlreadyClaimed ReasonCode = "episode_already_claimed"
	// ReasonOperationInFlight: another rotation operation holds the slot.
	ReasonOperationInFlight ReasonCode = "operation_in_flight"
	// ReasonCurrentIPUnverified: the recorded current IPv4 is unset or
	// unverified.
	ReasonCurrentIPUnverified ReasonCode = "current_ip_unverified"
	// ReasonConfigNotReady: the rotation config is missing, disabled or
	// incomplete.
	ReasonConfigNotReady ReasonCode = "config_not_ready"
	// ReasonAutoAuthMissing: mode=automatic but no auto-authorization exists.
	ReasonAutoAuthMissing ReasonCode = "auto_auth_missing"
	// ReasonAutoAuthRevoked: the auto-authorization was revoked.
	ReasonAutoAuthRevoked ReasonCode = "auto_auth_revoked"
	// ReasonAutoAuthExpired: the auto-authorization expired.
	ReasonAutoAuthExpired ReasonCode = "auto_auth_expired"
	// ReasonAutoAuthRevisionMismatch: the auto-authorization was bound to a
	// different IPRotationConfig revision.
	ReasonAutoAuthRevisionMismatch ReasonCode = "auto_auth_revision_mismatch"
	// ReasonIPTrackerUnhealthy: the optional IP tracker gate is on and the
	// tracker is not healthy.
	ReasonIPTrackerUnhealthy ReasonCode = "ip_tracker_unhealthy"
	// ReasonApprovalPending: an approval request is still pending.
	ReasonApprovalPending ReasonCode = "approval_pending"
	// ReasonApprovalExpired: the approval request expired.
	ReasonApprovalExpired ReasonCode = "approval_expired"
	// ReasonApprovalRejected: the approval request was rejected.
	ReasonApprovalRejected ReasonCode = "approval_rejected"
	// ReasonApprovalAlreadyExecuted: the approval's one execution was already
	// claimed.
	ReasonApprovalAlreadyExecuted ReasonCode = "approval_already_executed"
	// ReasonDryRun: the decision was a dry run.
	ReasonDryRun ReasonCode = "dry_run"
	// ReasonAllowed: every guard passed and the action was taken.
	ReasonAllowed ReasonCode = "allowed"
	// ReasonAutomationAborted: the consumer stopped before acting because the
	// policy, its explicit authorization or the alert's lifecycle changed after
	// the decision was made. The preceding decision record carries the specific
	// reason; this is the coarse "stopped between decision and dispatch" code.
	ReasonAutomationAborted ReasonCode = "automation_aborted"
)

// ReasonCodes lists every reason code.
var ReasonCodes = []ReasonCode{
	ReasonPolicyMissing, ReasonPolicyDisabled, ReasonPolicyPaused, ReasonGlobalPaused,
	ReasonNoMatchRules, ReasonAlertNotMatched, ReasonAlertNotActionable, ReasonEventStale,
	ReasonEpisodeResolved, ReasonEpisodeAlreadyClaimed, ReasonOperationInFlight,
	ReasonCurrentIPUnverified, ReasonConfigNotReady, ReasonAutoAuthMissing,
	ReasonAutoAuthRevoked, ReasonAutoAuthExpired, ReasonAutoAuthRevisionMismatch,
	ReasonIPTrackerUnhealthy, ReasonApprovalPending, ReasonApprovalExpired,
	ReasonApprovalRejected, ReasonApprovalAlreadyExecuted, ReasonDryRun, ReasonAllowed,
	ReasonAutomationAborted,
}

// Valid reports whether c is a known reason code. The empty code is valid and
// means "no reason recorded".
func (c ReasonCode) Valid() bool {
	if c == "" {
		return true
	}
	for _, v := range ReasonCodes {
		if c == v {
			return true
		}
	}
	return false
}

// ApprovalStatus is the lifecycle of one approval request. Pending is the only
// non-terminal state.
type ApprovalStatus string

const (
	ApprovalPending   ApprovalStatus = "pending"
	ApprovalApproved  ApprovalStatus = "approved"
	ApprovalRejected  ApprovalStatus = "rejected"
	ApprovalExpired   ApprovalStatus = "expired"
	ApprovalCancelled ApprovalStatus = "cancelled"
)

// ApprovalStatuses lists every status.
var ApprovalStatuses = []ApprovalStatus{
	ApprovalPending, ApprovalApproved, ApprovalRejected, ApprovalExpired, ApprovalCancelled,
}

// Valid reports whether s is a known status.
func (s ApprovalStatus) Valid() bool {
	for _, v := range ApprovalStatuses {
		if s == v {
			return true
		}
	}
	return false
}

// Terminal reports whether the status is irreversible.
func (s ApprovalStatus) Terminal() bool {
	return s.Valid() && s != ApprovalPending
}

// approvalTransitions is the only legal state machine of an approval request.
// Pending is the sole source, and every target is terminal, so a decided
// request can never be decided twice or moved sideways.
var approvalTransitions = map[ApprovalStatus][]ApprovalStatus{
	ApprovalPending: {ApprovalApproved, ApprovalRejected, ApprovalExpired, ApprovalCancelled},
}

// CanTransitionApproval reports whether an approval may move between two
// statuses.
func CanTransitionApproval(from, to ApprovalStatus) bool {
	for _, t := range approvalTransitions[from] {
		if t == to {
			return true
		}
	}
	return false
}

// AutoAuthorizationState is why an auto-authorization does or does not permit
// execution right now. It is derived, never stored: a revocation, an expiry or
// a config-revision change takes effect on the next read.
type AutoAuthorizationState string

const (
	AutoAuthActive           AutoAuthorizationState = "active"
	AutoAuthMissing          AutoAuthorizationState = "missing"
	AutoAuthRevoked          AutoAuthorizationState = "revoked"
	AutoAuthExpired          AutoAuthorizationState = "expired"
	AutoAuthRevisionMismatch AutoAuthorizationState = "revision_mismatch"
)

// AutoAuthorizationStates lists every state.
var AutoAuthorizationStates = []AutoAuthorizationState{
	AutoAuthActive, AutoAuthMissing, AutoAuthRevoked, AutoAuthExpired, AutoAuthRevisionMismatch,
}

// Valid reports whether s is a known state.
func (s AutoAuthorizationState) Valid() bool {
	for _, v := range AutoAuthorizationStates {
		if s == v {
			return true
		}
	}
	return false
}

// ReasonCode maps a non-active state to the decision reason it implies, so the
// audit and the engine agree on one vocabulary.
func (s AutoAuthorizationState) ReasonCode() ReasonCode {
	switch s {
	case AutoAuthActive:
		return ReasonAllowed
	case AutoAuthMissing:
		return ReasonAutoAuthMissing
	case AutoAuthRevoked:
		return ReasonAutoAuthRevoked
	case AutoAuthExpired:
		return ReasonAutoAuthExpired
	case AutoAuthRevisionMismatch:
		return ReasonAutoAuthRevisionMismatch
	default:
		return ReasonAutoAuthMissing
	}
}
