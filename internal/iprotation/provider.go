package iprotation

import (
	"context"
	"net/netip"
)

// Outcome is the provider-level verdict for a submit or query call.
type Outcome string

const (
	// OutcomeChanged: the provider confirmed the public IPv4 changed to NewIP.
	OutcomeChanged Outcome = "changed"
	// OutcomeUnchanged: the provider confirmed the address did not change.
	OutcomeUnchanged Outcome = "unchanged"
	// OutcomeUnknown: no trustworthy answer (timeout, lost or unparsable
	// response after the request may have been delivered).
	OutcomeUnknown Outcome = "unknown"
)

// Valid reports whether o is a known outcome.
func (o Outcome) Valid() bool {
	return o == OutcomeChanged || o == OutcomeUnchanged || o == OutcomeUnknown
}

// SubmitRequest is the provider-neutral rotation request. It deliberately
// carries no endpoint or credential: a Provider is constructed from one
// Server's stored config, so each Server keeps independent settings and
// secrets never travel through operation records.
type SubmitRequest struct {
	OperationID string
	ServerID    string
	// IdempotencyKey is stable across retries of the same operation so a
	// provider that supports it can de-duplicate.
	IdempotencyKey string
	PreviousIP     netip.Addr
}

// QueryRequest asks the provider what happened to an earlier submit.
type QueryRequest struct {
	OperationID string
	ServerID    string
	PreviousIP  netip.Addr
}

// Result is what a Provider reports. Providers translate transport failures
// into OutcomeUnknown or a definite outcome themselves rather than returning
// raw errors; Summary must already be safe (see RedactSummary).
type Result struct {
	Outcome Outcome
	// NewIP is set only for OutcomeChanged.
	NewIP netip.Addr
	// HTTPStatus is the provider's HTTP status, or 0 when none was received.
	HTTPStatus uint32
	// ErrorCode explains OutcomeUnchanged / OutcomeUnknown when applicable.
	ErrorCode ErrorCode
	Summary   string
}

// Provider changes and inspects one Server's public IPv4. Implementations are
// built per Server from its own config. The error return is reserved for
// programming or configuration faults (for example a nil config); expected
// provider failures are reported through Result.
type Provider interface {
	// Submit asks the provider to rotate the Server's public IPv4.
	Submit(ctx context.Context, req SubmitRequest) (Result, error)
	// Query asks the provider for the outcome of an earlier Submit, used to
	// resolve OutcomeUnknown operations.
	Query(ctx context.Context, req QueryRequest) (Result, error)
}

// ValidateResult checks that a Result is internally consistent and that the
// verdict is allowed for the operation's previous IP.
func ValidateResult(r Result, previous netip.Addr) error {
	if !r.Outcome.Valid() {
		return ErrInvalidResult
	}
	if !r.ErrorCode.Valid() {
		return ErrInvalidResult
	}
	switch r.Outcome {
	case OutcomeChanged:
		if !r.NewIP.IsValid() || r.NewIP == previous {
			return ErrInvalidResult
		}
		if _, err := ParsePublicIPv4(r.NewIP.String()); err != nil {
			return ErrInvalidResult
		}
	default:
		if r.NewIP.IsValid() {
			return ErrInvalidResult
		}
	}
	return nil
}
