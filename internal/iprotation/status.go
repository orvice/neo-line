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
	// StatusChanged: the provider confirmed a different public IPv4.
	StatusChanged Status = "changed"
	// StatusUnchanged: the provider confirmed the address did not change.
	StatusUnchanged Status = "unchanged"
	// StatusOutcomeUnknown: the request may or may not have taken effect.
	StatusOutcomeUnknown Status = "outcome_unknown"
	// StatusRecoveryFailed: resolving an unknown outcome failed.
	StatusRecoveryFailed Status = "recovery_failed"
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
	case StatusAccepted, StatusChanged, StatusUnchanged, StatusOutcomeUnknown, StatusRecoveryFailed:
		return true
	}
	return false
}

var transitions = map[Status][]Status{
	StatusAccepted:       {StatusChanged, StatusUnchanged, StatusOutcomeUnknown},
	StatusOutcomeUnknown: {StatusChanged, StatusUnchanged, StatusRecoveryFailed},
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

// Trigger records what started an operation. Only manual exists in the first
// version; automatic triggering is intentionally not representable.
type Trigger string

const TriggerManual Trigger = "manual"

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
)

// Valid reports whether c is a known code. The empty code is valid and means
// "no error".
func (c ErrorCode) Valid() bool {
	switch c {
	case "", ErrCodeProviderRejected, ErrCodeProviderTimeout, ErrCodeProviderUnreachable,
		ErrCodeInvalidProviderResponse, ErrCodeIPNotChanged, ErrCodeResultUnverifiable, ErrCodeRecoveryExhausted:
		return true
	}
	return false
}
