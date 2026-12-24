package iprotation

import neolinev1 "github.com/orvice/neo-line/pkg/proto/neoline/v1"

// The maps below are the single translation point between the persisted
// string values and the generated protobuf enums. Unknown values on either side
// map to the UNSPECIFIED enum / the empty string so callers can reject them.

var statusToProto = map[Status]neolinev1.IPRotationOperationStatus{
	StatusAccepted:       neolinev1.IPRotationOperationStatus_IP_ROTATION_OPERATION_STATUS_ACCEPTED,
	StatusChanged:        neolinev1.IPRotationOperationStatus_IP_ROTATION_OPERATION_STATUS_CHANGED,
	StatusUnchanged:      neolinev1.IPRotationOperationStatus_IP_ROTATION_OPERATION_STATUS_UNCHANGED,
	StatusOutcomeUnknown: neolinev1.IPRotationOperationStatus_IP_ROTATION_OPERATION_STATUS_OUTCOME_UNKNOWN,
	StatusRecoveryFailed: neolinev1.IPRotationOperationStatus_IP_ROTATION_OPERATION_STATUS_RECOVERY_FAILED,
}

var ipStateToProto = map[IPState]neolinev1.IPRotationIPState{
	IPStateUnset:      neolinev1.IPRotationIPState_IP_ROTATION_IP_STATE_UNSET,
	IPStateConfirmed:  neolinev1.IPRotationIPState_IP_ROTATION_IP_STATE_CONFIRMED,
	IPStateUnverified: neolinev1.IPRotationIPState_IP_ROTATION_IP_STATE_UNVERIFIED,
}

var triggerToProto = map[Trigger]neolinev1.IPRotationTrigger{
	TriggerManual: neolinev1.IPRotationTrigger_IP_ROTATION_TRIGGER_MANUAL,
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
}

func invert[K comparable, V comparable](m map[K]V) map[V]K {
	out := make(map[V]K, len(m))
	for k, v := range m {
		out[v] = k
	}
	return out
}

var (
	statusFromProto       = invert(statusToProto)
	ipStateFromProto      = invert(ipStateToProto)
	triggerFromProto      = invert(triggerToProto)
	providerKindFromProto = invert(providerKindToProto)
	errorCodeFromProto    = invert(errorCodeToProto)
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
