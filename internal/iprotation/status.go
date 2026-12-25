// Package iprotation holds the provider-independent domain rules for manual
// public-IPv4 rotation: operation states and transitions, IP validation,
// request fingerprints, redaction and the Provider contract. It has no
// persistence or transport dependencies.
package iprotation

// Status is the lifecycle state of one rotation operation. Values are the
// strings persisted in MongoDB.
type Status string

const (
	// StatusAccepted: validated and recorded, provider has not answered finally.
	StatusAccepted Status = "accepted"
	// StatusChanged: success. The provider confirmed a different public IPv4
	// and every configured verification passed.
	StatusChanged Status = "changed"
	// StatusUnchanged: the provider confirmed the address did not change.
	StatusUnchanged Status = "unchanged"
	// StatusOutcomeUnknown: the request may or may not have taken effect.
	StatusOutcomeUnknown Status = "outcome_unknown"
	// StatusRecoveryFailed: resolving an unknown outcome failed.
	StatusRecoveryFailed Status = "recovery_failed"
	// StatusFailed: a definite failure; the address is known and unchanged.
	StatusFailed Status = "failed"
	// StatusServiceUnrecovered: the address changed but a required
	// verification did not pass before the deadline.
	StatusServiceUnrecovered Status = "service_unrecovered"
)

// InFlightStatuses are the states that hold a Server's single rotation slot.
// The storage layer's partial unique index is built from this list.
var InFlightStatuses = []Status{StatusAccepted, StatusOutcomeUnknown}

// IsInFlight reports whether the status holds the Server's rotation slot.
func (s Status) IsInFlight() bool {
	for _, f := range InFlightStatuses {
		if s == f {
			return true
		}
	}
	return false
}

// IsTerminal reports whether no further transition is allowed.
func (s Status) IsTerminal() bool {
	return s.Valid() && !s.IsInFlight()
}

// Valid reports whether s is a known status.
func (s Status) Valid() bool {
	switch s {
	case StatusAccepted, StatusChanged, StatusUnchanged, StatusOutcomeUnknown, StatusRecoveryFailed,
		StatusFailed, StatusServiceUnrecovered:
		return true
	}
	return false
}

var transitions = map[Status][]Status{
	StatusAccepted: {
		StatusChanged, StatusUnchanged, StatusFailed, StatusServiceUnrecovered, StatusOutcomeUnknown,
	},
	StatusOutcomeUnknown: {
		StatusChanged, StatusUnchanged, StatusFailed, StatusServiceUnrecovered, StatusRecoveryFailed,
	},
}

// CanTransition reports whether an operation may move from one status to
// another. Terminal states never move.
func CanTransition(from, to Status) bool {
	for _, t := range transitions[from] {
		if t == to {
			return true
		}
	}
	return false
}

// IPState says how far a Server's recorded current IP can be trusted.
type IPState string

const (
	IPStateUnset      IPState = "unset"
	IPStateConfirmed  IPState = "confirmed"
	IPStateUnverified IPState = "unverified"
)

// Trigger records what started an operation.
//
// TriggerManual is the only value a human-driven preflight/submit path can
// produce. TriggerAutomatic and TriggerApproval are produced exclusively by the
// automation policy engine (internal/iprotation/policy): TriggerAutomatic needs
// a live explicit auto-authorization bound to the current config revision, and
// TriggerApproval needs a consumed approval request. Neither value relaxes any
// manual invariant — the slot, idempotency, current-IP and confirmation checks
// are identical for every trigger.
type Trigger string

const (
	TriggerManual Trigger = "manual"
	// TriggerAutomatic is a policy-engine submit under a live explicit
	// auto-authorization.
	TriggerAutomatic Trigger = "automatic"
	// TriggerApproval is a policy-engine submit after a human approved the
	// approval request.
	TriggerApproval Trigger = "approval"
)

// IsAutomated reports whether the trigger came from the policy engine. The
// storage layer uses it to require the automation provenance (policy revision
// and alert identity) that a manual operation never carries.
func (t Trigger) IsAutomated() bool {
	return t == TriggerAutomatic || t == TriggerApproval
}

// SubmitSource records which entry point produced an operation. SourceAPI is a
// human admin Connect session, SourceMCP is the MCP endpoint, and SourcePolicy
// is the automation policy engine. The policy source is the only one that may
// carry an automated trigger.
type SubmitSource string

const (
	SourceAPI    SubmitSource = "api"
	SourceMCP    SubmitSource = "mcp"
	SourcePolicy SubmitSource = "policy"
)

// ProviderKind selects the provider implementation.
type ProviderKind string

const ProviderHTTPPost ProviderKind = "http_post"

// Valid reports whether k is a supported provider kind.
func (k ProviderKind) Valid() bool { return k == ProviderHTTPPost }

// ErrorCode is a stable, redacted failure reason. Codes never embed
// provider-controlled text.
type ErrorCode string

const (
	ErrCodeProviderRejected        ErrorCode = "provider_rejected"
	ErrCodeProviderTimeout         ErrorCode = "provider_timeout"
	ErrCodeProviderUnreachable     ErrorCode = "provider_unreachable"
	ErrCodeInvalidProviderResponse ErrorCode = "invalid_provider_response"
	ErrCodeIPNotChanged            ErrorCode = "ip_not_changed"
	ErrCodeResultUnverifiable      ErrorCode = "result_unverifiable"
	ErrCodeRecoveryExhausted       ErrorCode = "recovery_exhausted"
	// ErrCodeExecutionNotDispatched: the process died after recording the
	// intent but before the POST, so nothing was sent.
	ErrCodeExecutionNotDispatched ErrorCode = "execution_not_dispatched"
	// ErrCodeDDNSNotConverged: the address changed but DDNS did not converge.
	ErrCodeDDNSNotConverged ErrorCode = "ddns_not_converged"
	// ErrCodeServiceUnhealthy: the address changed but the business HTTPS check
	// failed.
	ErrCodeServiceUnhealthy ErrorCode = "service_unhealthy"
	// ErrCodeConfigChanged: the config revision changed after confirmation.
	ErrCodeConfigChanged ErrorCode = "config_changed"
	// ErrCodeConfirmationExpired: the confirmation expired before submission.
	ErrCodeConfirmationExpired ErrorCode = "confirmation_expired"
	// ErrCodeConfirmationMismatch: the confirmation does not match the Server,
	// address or revision.
	ErrCodeConfirmationMismatch ErrorCode = "confirmation_mismatch"
	// ErrCodeCurrentIPChanged: the recorded current IPv4 changed after
	// confirmation.
	ErrCodeCurrentIPChanged ErrorCode = "current_ip_changed"
	// ErrCodeCredentialUnavailable: the credential reference could not be
	// resolved, so the request was never sent.
	ErrCodeCredentialUnavailable ErrorCode = "credential_unavailable"
	// ErrCodeAutomationBlocked: an automation precondition stopped holding
	// between authorization and dispatch (policy disabled/paused/changed,
	// auto-authorization revoked or expired, alert episode resolved, event
	// stale). The request was never sent.
	ErrCodeAutomationBlocked ErrorCode = "automation_blocked"
)

// Valid reports whether c is a known code. The empty code is valid and means
// "no error".
func (c ErrorCode) Valid() bool {
	switch c {
	case "", ErrCodeProviderRejected, ErrCodeProviderTimeout, ErrCodeProviderUnreachable,
		ErrCodeInvalidProviderResponse, ErrCodeIPNotChanged, ErrCodeResultUnverifiable,
		ErrCodeRecoveryExhausted, ErrCodeExecutionNotDispatched, ErrCodeDDNSNotConverged,
		ErrCodeServiceUnhealthy, ErrCodeConfigChanged, ErrCodeConfirmationExpired,
		ErrCodeConfirmationMismatch, ErrCodeCurrentIPChanged, ErrCodeCredentialUnavailable,
		ErrCodeAutomationBlocked:
		return true
	}
	return false
}
