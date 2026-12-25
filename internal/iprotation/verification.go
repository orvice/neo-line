package iprotation

// VerificationKind is one independently recorded check of a rotation. Each kind
// settles on its own; an operation only reports success when every required
// kind passed.
type VerificationKind string

const (
	// VerificationProviderAccepted: the provider acknowledged the request.
	VerificationProviderAccepted VerificationKind = "provider_accepted"
	// VerificationPublicIPChanged: the Server's public IPv4 is observed to
	// differ from the previous address.
	VerificationPublicIPChanged VerificationKind = "public_ip_changed"
	// VerificationDDNSConverged: the configured DDNS name resolves to the new
	// address.
	VerificationDDNSConverged VerificationKind = "ddns_converged"
	// VerificationServiceRecovered: the configured business HTTPS endpoint
	// completes a verified TLS handshake.
	VerificationServiceRecovered VerificationKind = "service_recovered"
)

// VerificationKinds lists every kind in the order they are reported. The order
// follows the causal chain: accepted, address changed, DDNS, business service.
var VerificationKinds = []VerificationKind{
	VerificationProviderAccepted,
	VerificationPublicIPChanged,
	VerificationDDNSConverged,
	VerificationServiceRecovered,
}

// Valid reports whether k is a known kind.
func (k VerificationKind) Valid() bool {
	for _, v := range VerificationKinds {
		if v == k {
			return true
		}
	}
	return false
}

// VerificationState is the state of one verification kind.
type VerificationState string

const (
	VerificationPending      VerificationState = "pending"
	VerificationPassed       VerificationState = "passed"
	VerificationFailed       VerificationState = "failed"
	VerificationSkipped      VerificationState = "skipped"
	VerificationInconclusive VerificationState = "inconclusive"
)

// Valid reports whether s is a known state.
func (s VerificationState) Valid() bool {
	switch s {
	case VerificationPending, VerificationPassed, VerificationFailed, VerificationSkipped, VerificationInconclusive:
		return true
	}
	return false
}

// Settled reports whether the state is final for this kind and needs no further
// attempt. Inconclusive and Failed both mean "not settled": the verification
// pass keeps retrying until the deadline, and only then decides the operation's
// terminal outcome. Keeping Failed out of this set is what makes "observation
// and verification may retry, the POST may not" hold for a check that fails
// transiently (DNS not propagated yet, TLS not yet serving the new address).
func (s VerificationState) Settled() bool {
	return s == VerificationPassed || s == VerificationSkipped
}

// Verification is one recorded check.
type Verification struct {
	Kind     VerificationKind
	State    VerificationState
	Attempts uint32
	Detail   string
}

// ExecutionState is the executor's progress through the single POST. It is
// separate from Status because the dispatch marker is what guarantees
// at-most-once delivery.
type ExecutionState string

const (
	// ExecutionPendingDispatch: the intent is durable and no POST was sent.
	ExecutionPendingDispatch ExecutionState = "pending_dispatch"
	// ExecutionDispatching: a POST was started. It must never be sent again.
	ExecutionDispatching ExecutionState = "dispatching"
	// ExecutionVerifying: the provider answered; verification is running.
	ExecutionVerifying ExecutionState = "verifying"
	// ExecutionFinished: no further work.
	ExecutionFinished ExecutionState = "finished"
)

// Valid reports whether e is a known state.
func (e ExecutionState) Valid() bool {
	switch e {
	case ExecutionPendingDispatch, ExecutionDispatching, ExecutionVerifying, ExecutionFinished:
		return true
	}
	return false
}
