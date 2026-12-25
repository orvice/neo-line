package cloudsigma

import (
	"errors"
	"fmt"
	"strings"
)

// Kind classifies why a read-only CloudSigma request failed. Callers map kinds
// to preflight conclusions, so classification never depends on parsing an error
// message.
type Kind string

const (
	// KindUnauthorized means CloudSigma rejected the credential (HTTP 401/403).
	KindUnauthorized Kind = "unauthorized"
	// KindNotFound means the requested object does not exist (HTTP 404).
	KindNotFound Kind = "not_found"
	// KindUnsupportedEndpoint means the region does not serve the optional
	// endpoint, or answered 405/501. Callers must treat the fact as
	// unconfirmed instead of widening the request.
	KindUnsupportedEndpoint Kind = "unsupported_endpoint"
	// KindUnconfirmed means an optional endpoint answered 404 for a resource
	// the instance provably owns, so the fact could not be confirmed.
	KindUnconfirmed Kind = "unconfirmed"
	// KindResourceNotOwned means the caller asked for a resource the bound
	// instance does not reference. The request was refused locally.
	KindResourceNotOwned Kind = "resource_not_owned"
	// KindPolicyViolation means the read-only guard refused the request: a
	// non-GET verb, a path outside the allow-list, a foreign host, a redirect,
	// or inline URL credentials.
	KindPolicyViolation Kind = "policy_violation"
	// KindMalformedResponse means the response could not be decoded into the
	// sanitized projection.
	KindMalformedResponse Kind = "malformed_response"
	// KindResponseTooLarge means the response exceeded the body cap.
	KindResponseTooLarge Kind = "response_too_large"
	// KindTimeout means the request did not finish inside the deadline.
	KindTimeout Kind = "timeout"
	// KindNetwork means the request failed before a usable response arrived.
	KindNetwork Kind = "network"
	// KindUpstreamError means CloudSigma answered with an unexpected status,
	// for example 429 or 5xx.
	KindUpstreamError Kind = "upstream_error"
	// KindInvalidConfig means the client, binding, region, or credential
	// configuration is invalid. The request was never sent.
	KindInvalidConfig Kind = "invalid_config"
)

// Sentinels are the stable targets for errors.Is. Each Kind maps to exactly one
// sentinel so callers can branch without string matching.
var (
	ErrUnauthorized        = errors.New("cloudsigma: unauthorized")
	ErrNotFound            = errors.New("cloudsigma: not found")
	ErrUnsupportedEndpoint = errors.New("cloudsigma: region does not serve this endpoint")
	ErrUnconfirmed         = errors.New("cloudsigma: fact could not be confirmed")
	ErrResourceNotOwned    = errors.New("cloudsigma: resource does not belong to the bound instance")
	ErrPolicyViolation     = errors.New("cloudsigma: read-only policy violation")
	ErrMalformedResponse   = errors.New("cloudsigma: malformed response")
	ErrResponseTooLarge    = errors.New("cloudsigma: response too large")
	ErrTimeout             = errors.New("cloudsigma: request timed out")
	ErrNetwork             = errors.New("cloudsigma: network failure")
	ErrUpstreamError       = errors.New("cloudsigma: unexpected upstream status")
	ErrInvalidConfig       = errors.New("cloudsigma: invalid configuration")
)

func (k Kind) sentinel() error {
	switch k {
	case KindUnauthorized:
		return ErrUnauthorized
	case KindNotFound:
		return ErrNotFound
	case KindUnsupportedEndpoint:
		return ErrUnsupportedEndpoint
	case KindUnconfirmed:
		return ErrUnconfirmed
	case KindResourceNotOwned:
		return ErrResourceNotOwned
	case KindPolicyViolation:
		return ErrPolicyViolation
	case KindMalformedResponse:
		return ErrMalformedResponse
	case KindResponseTooLarge:
		return ErrResponseTooLarge
	case KindTimeout:
		return ErrTimeout
	case KindNetwork:
		return ErrNetwork
	case KindUpstreamError:
		return ErrUpstreamError
	case KindInvalidConfig:
		return ErrInvalidConfig
	default:
		return nil
	}
}

// Error is a classified read-only failure. Its message is built only from
// package-controlled strings: an operation name, a kind, a status code, and a
// fixed reason. Upstream bodies, headers, and credentials never appear.
type Error struct {
	// Kind is the machine-readable classification.
	Kind Kind
	// Op names the logical operation, for example "get_server".
	Op string
	// StatusCode is the upstream HTTP status, or 0 when no response arrived.
	StatusCode int
	reason     string
}

func newError(kind Kind, op string, statusCode int, reason string) *Error {
	return &Error{Kind: kind, Op: op, StatusCode: statusCode, reason: reason}
}

// Error implements error with a sanitized message.
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("cloudsigma")
	if e.Op != "" {
		b.WriteString(": ")
		b.WriteString(e.Op)
	}
	b.WriteString(": ")
	b.WriteString(string(e.Kind))
	if e.StatusCode != 0 {
		fmt.Fprintf(&b, " (status %d)", e.StatusCode)
	}
	if e.reason != "" {
		b.WriteString(": ")
		b.WriteString(e.reason)
	}
	return b.String()
}

// Unwrap exposes the Kind sentinel so errors.Is works.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Kind.sentinel()
}

// statusOf extracts the upstream status from a classified error.
func statusOf(err error) int {
	var classified *Error
	if errors.As(err, &classified) {
		return classified.StatusCode
	}
	return 0
}

// IsUnconfirmable reports whether the failure means the requested fact could not
// be confirmed. Callers must mark such facts unknown rather than widening the
// read to another endpoint.
func IsUnconfirmable(err error) bool {
	return errors.Is(err, ErrUnsupportedEndpoint) || errors.Is(err, ErrUnconfirmed)
}
