package cloudsigma

// This file defines the PH1 preflight report: the structured, serializable,
// sanitized result the evaluator produces. It is the contract Stage 3's Admin API
// and MCP tools expose, so every field here is deliberately safe to serialize.
//
// Nothing in this file may carry a credential, an Authorization header, a
// vnc_password, a meta value, or a raw upstream body. The report is built only
// from the sanitized projections in model.go and from fixed package strings.

// AssignmentMode is the cloud-side public IPv4 assignment mode, read from
// ip_v4_conf.conf. It is never inferred from inside a guest: a "static" address is
// also delivered to the guest over DHCP, so guest-side DHCP evidence cannot
// distinguish the modes.
type AssignmentMode string

const (
	// ModeDHCP means CloudSigma assigns the address at boot. It is the only mode
	// that can be a change candidate.
	ModeDHCP AssignmentMode = "dhcp"
	// ModeStatic means the address is pinned by the user. CloudSigma still
	// delivers it over DHCP, which is why the cloud field is authoritative.
	ModeStatic AssignmentMode = "static"
	// ModeManual means no address is configured on the NIC and the guest picks
	// one from the account's subscriptions. It cannot be rotated safely.
	ModeManual AssignmentMode = "manual"
	// ModeUnbound means the instance has no public IPv4 at all.
	ModeUnbound AssignmentMode = "unbound"
	// ModeUnknown means the mode could not be determined from the cloud data.
	ModeUnknown AssignmentMode = "unknown"
)

// Verdict is the overall preflight outcome. It is a coarser statement than
// ChangeAllowed: ChangeAllowed answers "may this proceed to a controlled change
// step", while Verdict names why it may or may not.
type Verdict string

const (
	// VerdictCandidate means every check passed and the mode is dhcp. It is a
	// candidate, not an authorization to change anything.
	VerdictCandidate Verdict = "candidate"
	// VerdictBlocked means a definite condition prevents a change: a non-dhcp
	// mode, a missing binding, an identity mismatch, an ephemeral drive, or an
	// ownership conflict.
	VerdictBlocked Verdict = "blocked"
	// VerdictUnauthorized means the credential or region was refused.
	VerdictUnauthorized Verdict = "unauthorized"
	// VerdictIncomplete means required data was missing or could not be
	// confirmed, so no conclusion may be drawn.
	VerdictIncomplete Verdict = "incomplete"
)

// ReasonCode is a stable, machine-readable explanation. Codes are additive: a
// consumer must tolerate an unknown code by treating it as blocking, which is why
// every code in this file is listed in BlockingReasonCodes or
// InformationalReasonCodes and nothing else is ever emitted.
type ReasonCode string

const (
	// Blocking reasons. Any one of them forces ChangeAllowed = false.

	// ReasonStaticAssignment blocks because a pinned address is not a rotation
	// candidate, even though CloudSigma delivers it over DHCP.
	ReasonStaticAssignment ReasonCode = "static_assignment"
	// ReasonManualAssignment blocks because the guest chooses its own address.
	ReasonManualAssignment ReasonCode = "manual_assignment"
	// ReasonUnbound blocks because the instance holds no public IPv4.
	ReasonUnbound ReasonCode = "unbound"
	// ReasonIdentityMismatch blocks because the cloud object does not match the
	// binding.
	ReasonIdentityMismatch ReasonCode = "identity_mismatch"
	// ReasonEphemeralDrive blocks because stopping the instance would destroy
	// local data.
	ReasonEphemeralDrive ReasonCode = "ephemeral_drive"
	// ReasonEphemeralUnknown blocks because the ephemeral property of a drive
	// could not be excluded.
	ReasonEphemeralUnknown ReasonCode = "ephemeral_unconfirmed"
	// ReasonUnauthorized blocks because CloudSigma refused the credential.
	ReasonUnauthorized ReasonCode = "unauthorized"
	// ReasonIncomplete blocks because required data was missing.
	ReasonIncomplete ReasonCode = "incomplete_data"
	// ReasonUnknownMode blocks because the assignment mode is not a known value.
	ReasonUnknownMode ReasonCode = "unknown_mode"
	// ReasonSubscriptionConflict blocks because the address carries a paid
	// subscription while the mode claims to be dynamic, or the subscription
	// state contradicts the mode.
	ReasonSubscriptionConflict ReasonCode = "subscription_conflict"
	// ReasonSubscriptionUnconfirmed blocks because the subscription state could
	// not be confirmed and a change would risk an owned address.
	ReasonSubscriptionUnconfirmed ReasonCode = "subscription_unconfirmed"
	// ReasonMultiplePublicIPv4 blocks because more than one public IPv4 makes the
	// target address ambiguous.
	ReasonMultiplePublicIPv4 ReasonCode = "multiple_public_ipv4"
	// ReasonUpstreamFailure blocks because the read failed for an operational
	// reason (timeout, 5xx, rate limit, network).
	ReasonUpstreamFailure ReasonCode = "upstream_failure"
	// ReasonMalformedResponse blocks because the upstream body could not be
	// decoded.
	ReasonMalformedResponse ReasonCode = "malformed_response"

	// Informational reasons. They explain the result without blocking it.

	// ReasonCandidate means the preflight passed. It always accompanies
	// ChangeAllowed = true.
	ReasonCandidate ReasonCode = "candidate"
	// ReasonCandidateNotAuthorization states that a candidate result is not an
	// execution authorization and does not guarantee a new address.
	ReasonCandidateNotAuthorization ReasonCode = "candidate_not_authorization"
	// ReasonNoEphemeralDrive records that no ephemeral drive was found.
	ReasonNoEphemeralDrive ReasonCode = "no_ephemeral_drive"
	// ReasonIdentityVerified records that the identity checks passed.
	ReasonIdentityVerified ReasonCode = "identity_verified"
	// ReasonSubscriptionAbsent records that the address has no subscription,
	// which is consistent with a transient dynamic address.
	ReasonSubscriptionAbsent ReasonCode = "subscription_absent"
)

// blockingReasonCodes is the closed set of codes that force ChangeAllowed false.
var blockingReasonCodes = map[ReasonCode]struct{}{
	ReasonStaticAssignment:        {},
	ReasonManualAssignment:        {},
	ReasonUnbound:                 {},
	ReasonIdentityMismatch:        {},
	ReasonEphemeralDrive:          {},
	ReasonEphemeralUnknown:        {},
	ReasonUnauthorized:            {},
	ReasonIncomplete:              {},
	ReasonUnknownMode:             {},
	ReasonSubscriptionConflict:    {},
	ReasonSubscriptionUnconfirmed: {},
	ReasonMultiplePublicIPv4:      {},
	ReasonUpstreamFailure:         {},
	ReasonMalformedResponse:       {},
}

// informationalReasonCodes is the closed set of codes that do not block.
var informationalReasonCodes = map[ReasonCode]struct{}{
	ReasonCandidate:                 {},
	ReasonCandidateNotAuthorization: {},
	ReasonNoEphemeralDrive:          {},
	ReasonIdentityVerified:          {},
	ReasonSubscriptionAbsent:        {},
}

// IsBlocking reports whether the code forces ChangeAllowed false. An unknown code
// is treated as blocking, so a future code cannot silently allow a change.
func (c ReasonCode) IsBlocking() bool {
	if _, ok := informationalReasonCodes[c]; ok {
		return false
	}
	return true
}

// CandidateDisclaimer is the fixed sentence every candidate report carries. It is
// a constant rather than caller text so the semantic cannot drift.
const CandidateDisclaimer = "候选仅表示只读预检通过，不是执行授权，也不保证获得新 IP；" +
	"本模块不执行任何变更，实际换 IP 仍需人工按受控流程审批。"

// DriveStatus is the per-drive ephemeral assessment.
type DriveStatus string

const (
	// DrivePersistent means the drive is confirmed not ephemeral.
	DrivePersistent DriveStatus = "persistent"
	// DriveEphemeral means the drive is confirmed ephemeral.
	DriveEphemeral DriveStatus = "ephemeral"
	// DriveUnknown means the ephemeral property could not be confirmed.
	DriveUnknown DriveStatus = "unknown"
)

// DriveReport is the sanitized per-drive assessment. It carries identifiers and
// the ephemeral classification only; the drive's storage details beyond that are
// not needed by the decision and are therefore not copied here.
type DriveReport struct {
	UUID   string      `json:"uuid"`
	Status DriveStatus `json:"status"`
	// StorageType is the backing medium when the region reported it, for
	// example "dssd" or "local_nvme".
	StorageType string `json:"storage_type,omitempty"`
	// Confirmed reports whether the ephemeral property was established from the
	// cloud data rather than assumed.
	Confirmed bool `json:"confirmed"`
}

// SubscriptionReport is the sanitized subscription assessment for one
// subscription the instance references.
type SubscriptionReport struct {
	ID string `json:"id"`
	// Status is the CloudSigma subscription status, for example "active".
	Status string `json:"status,omitempty"`
	// Resource is the subscribed resource type, for example "ip".
	Resource string `json:"resource,omitempty"`
	// AutoRenew reports whether the subscription renews automatically.
	AutoRenew bool `json:"auto_renew,omitempty"`
	// Confirmed reports whether the subscription was read successfully. A false
	// value means the fact is unknown and must not be treated as absent.
	Confirmed bool `json:"confirmed"`
}

// AddressReport is one public IPv4 observed on the instance.
type AddressReport struct {
	IPv4 string `json:"ipv4"`
	MAC  string `json:"mac,omitempty"`
	// HasSubscription reports whether the address carries a paid subscription.
	HasSubscription bool `json:"has_subscription"`
	// SubscriptionID is the subscription identifier when present.
	SubscriptionID string `json:"subscription_id,omitempty"`
	// AttachedToBoundInstance reports whether the IP listing shows this address
	// attached to the bound instance.
	AttachedToBoundInstance bool `json:"attached_to_bound_instance"`
}

// Report is the PH1 preflight result. It is safe to serialize, log, and return
// from an API: every field is either an identifier, an enum, a count, or a fixed
// package string.
type Report struct {
	// ServerID is the FishOps server the binding belongs to.
	ServerID string `json:"server_id"`
	// Region is the CloudSigma region identifier.
	Region string `json:"region"`
	// InstanceUUID is the CloudSigma instance UUID from the binding.
	InstanceUUID string `json:"instance_uuid"`
	// CredentialRef names the protected credential reference. It is an
	// identifier, not a secret; it is included because an operator needs to know
	// which reference was used, and it cannot be used to obtain the credential.
	CredentialRef string `json:"credential_ref"`

	// Mode is the cloud-side assignment mode.
	Mode AssignmentMode `json:"assignment_mode"`
	// Bound reports whether the instance has a public IPv4 bound to it.
	Bound bool `json:"bound"`
	// IdentityVerified reports whether every identity check passed.
	IdentityVerified bool `json:"identity_verified"`

	// Addresses are the public IPv4 addresses observed on the instance.
	Addresses []AddressReport `json:"addresses,omitempty"`
	// RuntimeIPv4 is the address the instance currently runs, when unambiguous.
	RuntimeIPv4 string `json:"runtime_ipv4,omitempty"`
	// ExpectedPublicIPv4 echoes the binding's optional pin.
	ExpectedPublicIPv4 string `json:"expected_public_ipv4,omitempty"`

	// SubscriptionStatus is the aggregate subscription state for the bound
	// address: "absent", "active", "inactive", or "unknown".
	SubscriptionStatus string `json:"subscription_status"`
	// Subscriptions are the per-subscription assessments the instance
	// references.
	Subscriptions []SubscriptionReport `json:"subscriptions,omitempty"`

	// Drives are the per-drive ephemeral assessments for attached drives.
	Drives []DriveReport `json:"drives,omitempty"`
	// EphemeralDriveDetected reports whether any attached drive is confirmed
	// ephemeral.
	EphemeralDriveDetected bool `json:"ephemeral_drive_detected"`
	// EphemeralDependencyExcluded reports whether the absence of an ephemeral
	// drive was positively established. A false value with no detected drive
	// means the property could not be excluded.
	EphemeralDependencyExcluded bool `json:"ephemeral_dependency_excluded"`

	// Recoverable reports whether the instance's data is expected to survive a
	// stop, as far as the read-only evidence shows.
	Recoverable bool `json:"recoverable"`
	// RecoverabilitySummary is a fixed, sanitized sentence describing why.
	RecoverabilitySummary string `json:"recoverability_summary"`

	// Verdict is the overall outcome.
	Verdict Verdict `json:"verdict"`
	// ChangeAllowed is the D4 conclusion. It is true only for a fully verified
	// dhcp candidate with no ephemeral dependency.
	ChangeAllowed bool `json:"change_allowed"`
	// Reasons are the machine-readable explanations, blocking ones first.
	Reasons []ReasonCode `json:"reasons,omitempty"`
	// BlockingReasons is the subset of Reasons that force ChangeAllowed false.
	BlockingReasons []ReasonCode `json:"blocking_reasons,omitempty"`

	// CandidateNotAuthorization is always true when ChangeAllowed is true and
	// always false otherwise. It is a redundant, explicit signal so a consumer
	// cannot mistake a candidate for permission.
	CandidateNotAuthorization bool `json:"candidate_not_authorization"`
	// Disclaimer carries CandidateDisclaimer for a candidate and a fixed
	// statement of the blocker otherwise.
	Disclaimer string `json:"disclaimer"`
}

// HasReason reports whether the report contains the code in either reason list.
func (r Report) HasReason(code ReasonCode) bool {
	for _, candidate := range r.Reasons {
		if candidate == code {
			return true
		}
	}
	return false
}

// HasBlockingReason reports whether the code is among the blocking reasons.
func (r Report) HasBlockingReason(code ReasonCode) bool {
	for _, candidate := range r.BlockingReasons {
		if candidate == code {
			return true
		}
	}
	return false
}

// IsCandidate reports whether the report is a positive preflight result.
func (r Report) IsCandidate() bool {
	return r.ChangeAllowed && r.Verdict == VerdictCandidate
}
