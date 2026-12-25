package iprotation

import neolinev1 "github.com/orvice/neo-line/pkg/proto/neoline/v1"

// The maps below are the single translation point between the persisted
// string values and the generated protobuf enums. Unknown values on either side
// map to the UNSPECIFIED enum / the empty string so callers can reject them.

var statusToProto = map[Status]neolinev1.IPRotationOperationStatus{
	StatusAccepted:           neolinev1.IPRotationOperationStatus_IP_ROTATION_OPERATION_STATUS_ACCEPTED,
	StatusChanged:            neolinev1.IPRotationOperationStatus_IP_ROTATION_OPERATION_STATUS_CHANGED,
	StatusUnchanged:          neolinev1.IPRotationOperationStatus_IP_ROTATION_OPERATION_STATUS_UNCHANGED,
	StatusOutcomeUnknown:     neolinev1.IPRotationOperationStatus_IP_ROTATION_OPERATION_STATUS_OUTCOME_UNKNOWN,
	StatusRecoveryFailed:     neolinev1.IPRotationOperationStatus_IP_ROTATION_OPERATION_STATUS_RECOVERY_FAILED,
	StatusFailed:             neolinev1.IPRotationOperationStatus_IP_ROTATION_OPERATION_STATUS_FAILED,
	StatusServiceUnrecovered: neolinev1.IPRotationOperationStatus_IP_ROTATION_OPERATION_STATUS_SERVICE_UNRECOVERED,
}

var ipStateToProto = map[IPState]neolinev1.IPRotationIPState{
	IPStateUnset:      neolinev1.IPRotationIPState_IP_ROTATION_IP_STATE_UNSET,
	IPStateConfirmed:  neolinev1.IPRotationIPState_IP_ROTATION_IP_STATE_CONFIRMED,
	IPStateUnverified: neolinev1.IPRotationIPState_IP_ROTATION_IP_STATE_UNVERIFIED,
}

var triggerToProto = map[Trigger]neolinev1.IPRotationTrigger{
	TriggerManual:    neolinev1.IPRotationTrigger_IP_ROTATION_TRIGGER_MANUAL,
	TriggerAutomatic: neolinev1.IPRotationTrigger_IP_ROTATION_TRIGGER_AUTOMATIC,
	TriggerApproval:  neolinev1.IPRotationTrigger_IP_ROTATION_TRIGGER_APPROVAL,
}

var providerKindToProto = map[ProviderKind]neolinev1.IPRotationProviderKind{
	ProviderHTTPPost: neolinev1.IPRotationProviderKind_IP_ROTATION_PROVIDER_KIND_HTTP_POST,
}

var errorCodeToProto = map[ErrorCode]neolinev1.IPRotationErrorCode{
	ErrCodeProviderRejected:        neolinev1.IPRotationErrorCode_IP_ROTATION_ERROR_CODE_PROVIDER_REJECTED,
	ErrCodeProviderTimeout:         neolinev1.IPRotationErrorCode_IP_ROTATION_ERROR_CODE_PROVIDER_TIMEOUT,
	ErrCodeProviderUnreachable:     neolinev1.IPRotationErrorCode_IP_ROTATION_ERROR_CODE_PROVIDER_UNREACHABLE,
	ErrCodeInvalidProviderResponse: neolinev1.IPRotationErrorCode_IP_ROTATION_ERROR_CODE_INVALID_PROVIDER_RESPONSE,
	ErrCodeIPNotChanged:            neolinev1.IPRotationErrorCode_IP_ROTATION_ERROR_CODE_IP_NOT_CHANGED,
	ErrCodeResultUnverifiable:      neolinev1.IPRotationErrorCode_IP_ROTATION_ERROR_CODE_RESULT_UNVERIFIABLE,
	ErrCodeRecoveryExhausted:       neolinev1.IPRotationErrorCode_IP_ROTATION_ERROR_CODE_RECOVERY_EXHAUSTED,
	ErrCodeExecutionNotDispatched:  neolinev1.IPRotationErrorCode_IP_ROTATION_ERROR_CODE_EXECUTION_NOT_DISPATCHED,
	ErrCodeDDNSNotConverged:        neolinev1.IPRotationErrorCode_IP_ROTATION_ERROR_CODE_DDNS_NOT_CONVERGED,
	ErrCodeServiceUnhealthy:        neolinev1.IPRotationErrorCode_IP_ROTATION_ERROR_CODE_SERVICE_UNHEALTHY,
	ErrCodeConfigChanged:           neolinev1.IPRotationErrorCode_IP_ROTATION_ERROR_CODE_CONFIG_CHANGED,
	ErrCodeConfirmationExpired:     neolinev1.IPRotationErrorCode_IP_ROTATION_ERROR_CODE_CONFIRMATION_EXPIRED,
	ErrCodeConfirmationMismatch:    neolinev1.IPRotationErrorCode_IP_ROTATION_ERROR_CODE_CONFIRMATION_MISMATCH,
	ErrCodeCurrentIPChanged:        neolinev1.IPRotationErrorCode_IP_ROTATION_ERROR_CODE_CURRENT_IP_CHANGED,
	ErrCodeCredentialUnavailable:   neolinev1.IPRotationErrorCode_IP_ROTATION_ERROR_CODE_CREDENTIAL_UNAVAILABLE,
	ErrCodeAutomationBlocked:       neolinev1.IPRotationErrorCode_IP_ROTATION_ERROR_CODE_AUTOMATION_BLOCKED,
}

var verificationKindToProto = map[VerificationKind]neolinev1.IPRotationVerificationKind{
	VerificationProviderAccepted: neolinev1.IPRotationVerificationKind_IP_ROTATION_VERIFICATION_KIND_PROVIDER_ACCEPTED,
	VerificationPublicIPChanged:  neolinev1.IPRotationVerificationKind_IP_ROTATION_VERIFICATION_KIND_PUBLIC_IP_CHANGED,
	VerificationDDNSConverged:    neolinev1.IPRotationVerificationKind_IP_ROTATION_VERIFICATION_KIND_DDNS_CONVERGED,
	VerificationServiceRecovered: neolinev1.IPRotationVerificationKind_IP_ROTATION_VERIFICATION_KIND_SERVICE_RECOVERED,
}

var verificationStateToProto = map[VerificationState]neolinev1.IPRotationVerificationState{
	VerificationPending:      neolinev1.IPRotationVerificationState_IP_ROTATION_VERIFICATION_STATE_PENDING,
	VerificationPassed:       neolinev1.IPRotationVerificationState_IP_ROTATION_VERIFICATION_STATE_PASSED,
	VerificationFailed:       neolinev1.IPRotationVerificationState_IP_ROTATION_VERIFICATION_STATE_FAILED,
	VerificationSkipped:      neolinev1.IPRotationVerificationState_IP_ROTATION_VERIFICATION_STATE_SKIPPED,
	VerificationInconclusive: neolinev1.IPRotationVerificationState_IP_ROTATION_VERIFICATION_STATE_INCONCLUSIVE,
}

var executionStateToProto = map[ExecutionState]neolinev1.IPRotationExecutionState{
	ExecutionPendingDispatch: neolinev1.IPRotationExecutionState_IP_ROTATION_EXECUTION_STATE_PENDING_DISPATCH,
	ExecutionDispatching:     neolinev1.IPRotationExecutionState_IP_ROTATION_EXECUTION_STATE_DISPATCHING,
	ExecutionVerifying:       neolinev1.IPRotationExecutionState_IP_ROTATION_EXECUTION_STATE_VERIFYING,
	ExecutionFinished:        neolinev1.IPRotationExecutionState_IP_ROTATION_EXECUTION_STATE_FINISHED,
}

func invert[K comparable, V comparable](m map[K]V) map[V]K {
	out := make(map[V]K, len(m))
	for k, v := range m {
		out[v] = k
	}
	return out
}

var (
	statusFromProto            = invert(statusToProto)
	ipStateFromProto           = invert(ipStateToProto)
	triggerFromProto           = invert(triggerToProto)
	providerKindFromProto      = invert(providerKindToProto)
	errorCodeFromProto         = invert(errorCodeToProto)
	verificationKindFromProto  = invert(verificationKindToProto)
	verificationStateFromProto = invert(verificationStateToProto)
	executionStateFromProto    = invert(executionStateToProto)
)

func (s Status) Proto() neolinev1.IPRotationOperationStatus { return statusToProto[s] }
func (s IPState) Proto() neolinev1.IPRotationIPState        { return ipStateToProto[s] }
func (t Trigger) Proto() neolinev1.IPRotationTrigger        { return triggerToProto[t] }
func (k ProviderKind) Proto() neolinev1.IPRotationProviderKind {
	return providerKindToProto[k]
}
func (c ErrorCode) Proto() neolinev1.IPRotationErrorCode { return errorCodeToProto[c] }

// StatusFromProto converts a protobuf status; unknown values yield "".
func StatusFromProto(s neolinev1.IPRotationOperationStatus) Status { return statusFromProto[s] }

// IPStateFromProto converts a protobuf IP state; unknown values yield "".
func IPStateFromProto(s neolinev1.IPRotationIPState) IPState { return ipStateFromProto[s] }

// TriggerFromProto converts a protobuf trigger; unknown values yield "".
func TriggerFromProto(t neolinev1.IPRotationTrigger) Trigger { return triggerFromProto[t] }

// ProviderKindFromProto converts a protobuf provider kind; unknown values yield "".
func ProviderKindFromProto(k neolinev1.IPRotationProviderKind) ProviderKind {
	return providerKindFromProto[k]
}

// ErrorCodeFromProto converts a protobuf error code; unknown values yield "".
func ErrorCodeFromProto(c neolinev1.IPRotationErrorCode) ErrorCode { return errorCodeFromProto[c] }

func (k VerificationKind) Proto() neolinev1.IPRotationVerificationKind {
	return verificationKindToProto[k]
}

func (s VerificationState) Proto() neolinev1.IPRotationVerificationState {
	return verificationStateToProto[s]
}

func (e ExecutionState) Proto() neolinev1.IPRotationExecutionState { return executionStateToProto[e] }

// VerificationKindFromProto converts a protobuf kind; unknown values yield "".
func VerificationKindFromProto(k neolinev1.IPRotationVerificationKind) VerificationKind {
	return verificationKindFromProto[k]
}

// VerificationStateFromProto converts a protobuf state; unknown values yield "".
func VerificationStateFromProto(s neolinev1.IPRotationVerificationState) VerificationState {
	return verificationStateFromProto[s]
}

// ExecutionStateFromProto converts a protobuf execution state; unknown values
// yield "".
func ExecutionStateFromProto(e neolinev1.IPRotationExecutionState) ExecutionState {
	return executionStateFromProto[e]
}
