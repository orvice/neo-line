package policy

import (
	neolinev1 "github.com/orvice/neo-line/pkg/proto/neoline/v1"
)

// The maps below are the single translation point between the persisted string
// values and the generated protobuf enums. Unknown values on either side map to
// the UNSPECIFIED enum / the empty string so callers can reject them, and the
// contract test asserts every non-zero enum value has a mapping.

var modeToProto = map[Mode]neolinev1.IPRotationPolicyMode{
	ModeDisabled:        neolinev1.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_DISABLED,
	ModeNotifyOnly:      neolinev1.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_NOTIFY_ONLY,
	ModeRequireApproval: neolinev1.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_REQUIRE_APPROVAL,
	ModeAutomatic:       neolinev1.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_AUTOMATIC,
}

var outcomeToProto = map[Outcome]neolinev1.IPRotationPolicyOutcome{
	OutcomeNoPolicy:         neolinev1.IPRotationPolicyOutcome_IP_ROTATION_POLICY_OUTCOME_NO_POLICY,
	OutcomeNotified:         neolinev1.IPRotationPolicyOutcome_IP_ROTATION_POLICY_OUTCOME_NOTIFIED,
	OutcomeApprovalPending:  neolinev1.IPRotationPolicyOutcome_IP_ROTATION_POLICY_OUTCOME_APPROVAL_PENDING,
	OutcomeApprovalExecuted: neolinev1.IPRotationPolicyOutcome_IP_ROTATION_POLICY_OUTCOME_APPROVAL_EXECUTED,
	OutcomeApprovalRejected: neolinev1.IPRotationPolicyOutcome_IP_ROTATION_POLICY_OUTCOME_APPROVAL_REJECTED,
	OutcomeExecuted:         neolinev1.IPRotationPolicyOutcome_IP_ROTATION_POLICY_OUTCOME_EXECUTED,
	OutcomeBlocked:          neolinev1.IPRotationPolicyOutcome_IP_ROTATION_POLICY_OUTCOME_BLOCKED,
	OutcomeDeduplicated:     neolinev1.IPRotationPolicyOutcome_IP_ROTATION_POLICY_OUTCOME_DEDUPLICATED,
	OutcomeDryRun:           neolinev1.IPRotationPolicyOutcome_IP_ROTATION_POLICY_OUTCOME_DRY_RUN,
}

var reasonCodeToProto = map[ReasonCode]neolinev1.IPRotationPolicyReasonCode{
	ReasonPolicyMissing:            neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_POLICY_MISSING,
	ReasonPolicyDisabled:           neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_POLICY_DISABLED,
	ReasonPolicyPaused:             neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_POLICY_PAUSED,
	ReasonGlobalPaused:             neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_GLOBAL_PAUSED,
	ReasonNoMatchRules:             neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_NO_MATCH_RULES,
	ReasonAlertNotMatched:          neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_ALERT_NOT_MATCHED,
	ReasonAlertNotActionable:       neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_ALERT_NOT_ACTIONABLE,
	ReasonEventStale:               neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_EVENT_STALE,
	ReasonEpisodeResolved:          neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_EPISODE_RESOLVED,
	ReasonEpisodeAlreadyClaimed:    neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_EPISODE_ALREADY_CLAIMED,
	ReasonOperationInFlight:        neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_OPERATION_IN_FLIGHT,
	ReasonCurrentIPUnverified:      neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_CURRENT_IP_UNVERIFIED,
	ReasonConfigNotReady:           neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_CONFIG_NOT_READY,
	ReasonAutoAuthMissing:          neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_AUTO_AUTH_MISSING,
	ReasonAutoAuthRevoked:          neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_AUTO_AUTH_REVOKED,
	ReasonAutoAuthExpired:          neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_AUTO_AUTH_EXPIRED,
	ReasonAutoAuthRevisionMismatch: neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_AUTO_AUTH_REVISION_MISMATCH,
	ReasonIPTrackerUnhealthy:       neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_IP_TRACKER_UNHEALTHY,
	ReasonApprovalPending:          neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_APPROVAL_PENDING,
	ReasonApprovalExpired:          neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_APPROVAL_EXPIRED,
	ReasonApprovalRejected:         neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_APPROVAL_REJECTED,
	ReasonApprovalAlreadyExecuted:  neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_APPROVAL_ALREADY_EXECUTED,
	ReasonDryRun:                   neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_DRY_RUN,
	ReasonAllowed:                  neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_ALLOWED,
	ReasonAutomationAborted:        neolinev1.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_AUTOMATION_ABORTED,
}

var approvalStatusToProto = map[ApprovalStatus]neolinev1.IPRotationApprovalStatus{
	ApprovalPending:   neolinev1.IPRotationApprovalStatus_IP_ROTATION_APPROVAL_STATUS_PENDING,
	ApprovalApproved:  neolinev1.IPRotationApprovalStatus_IP_ROTATION_APPROVAL_STATUS_APPROVED,
	ApprovalRejected:  neolinev1.IPRotationApprovalStatus_IP_ROTATION_APPROVAL_STATUS_REJECTED,
	ApprovalExpired:   neolinev1.IPRotationApprovalStatus_IP_ROTATION_APPROVAL_STATUS_EXPIRED,
	ApprovalCancelled: neolinev1.IPRotationApprovalStatus_IP_ROTATION_APPROVAL_STATUS_CANCELLED,
}

var autoAuthStateToProto = map[AutoAuthorizationState]neolinev1.IPRotationAutoAuthorizationState{
	AutoAuthActive:           neolinev1.IPRotationAutoAuthorizationState_IP_ROTATION_AUTO_AUTHORIZATION_STATE_ACTIVE,
	AutoAuthMissing:          neolinev1.IPRotationAutoAuthorizationState_IP_ROTATION_AUTO_AUTHORIZATION_STATE_MISSING,
	AutoAuthRevoked:          neolinev1.IPRotationAutoAuthorizationState_IP_ROTATION_AUTO_AUTHORIZATION_STATE_REVOKED,
	AutoAuthExpired:          neolinev1.IPRotationAutoAuthorizationState_IP_ROTATION_AUTO_AUTHORIZATION_STATE_EXPIRED,
	AutoAuthRevisionMismatch: neolinev1.IPRotationAutoAuthorizationState_IP_ROTATION_AUTO_AUTHORIZATION_STATE_REVISION_MISMATCH,
}

func invert[K comparable, V comparable](m map[K]V) map[V]K {
	out := make(map[V]K, len(m))
	for k, v := range m {
		out[v] = k
	}
	return out
}

var (
	modeFromProto           = invert(modeToProto)
	outcomeFromProto        = invert(outcomeToProto)
	reasonCodeFromProto     = invert(reasonCodeToProto)
	approvalStatusFromProto = invert(approvalStatusToProto)
	autoAuthStateFromProto  = invert(autoAuthStateToProto)
)

// Proto returns the protobuf enum for the mode; unknown modes yield
// UNSPECIFIED.
func (m Mode) Proto() neolinev1.IPRotationPolicyMode { return modeToProto[m] }

// Proto returns the protobuf enum for the outcome.
func (o Outcome) Proto() neolinev1.IPRotationPolicyOutcome { return outcomeToProto[o] }

// Proto returns the protobuf enum for the reason code. The empty code yields
// UNSPECIFIED, which is the "no reason recorded" value.
func (c ReasonCode) Proto() neolinev1.IPRotationPolicyReasonCode { return reasonCodeToProto[c] }

// Proto returns the protobuf enum for the approval status.
func (s ApprovalStatus) Proto() neolinev1.IPRotationApprovalStatus { return approvalStatusToProto[s] }

// Proto returns the protobuf enum for the auto-authorization state.
func (s AutoAuthorizationState) Proto() neolinev1.IPRotationAutoAuthorizationState {
	return autoAuthStateToProto[s]
}

// ModeFromProto converts a protobuf mode; unknown values yield "".
func ModeFromProto(m neolinev1.IPRotationPolicyMode) Mode { return modeFromProto[m] }

// OutcomeFromProto converts a protobuf outcome; unknown values yield "".
func OutcomeFromProto(o neolinev1.IPRotationPolicyOutcome) Outcome { return outcomeFromProto[o] }

// ReasonCodeFromProto converts a protobuf reason code; UNSPECIFIED yields "".
func ReasonCodeFromProto(c neolinev1.IPRotationPolicyReasonCode) ReasonCode {
	return reasonCodeFromProto[c]
}

// ApprovalStatusFromProto converts a protobuf status; unknown values yield "".
func ApprovalStatusFromProto(s neolinev1.IPRotationApprovalStatus) ApprovalStatus {
	return approvalStatusFromProto[s]
}

// AutoAuthorizationStateFromProto converts a protobuf state; unknown values
// yield "".
func AutoAuthorizationStateFromProto(s neolinev1.IPRotationAutoAuthorizationState) AutoAuthorizationState {
	return autoAuthStateFromProto[s]
}
