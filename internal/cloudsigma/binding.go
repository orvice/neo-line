package cloudsigma

import (
	"fmt"
	"net"
	"regexp"
	"strings"
)

// uuidPattern matches a canonical 8-4-4-4-12 UUID. Server and drive identifiers
// are UUIDs; the check keeps a caller-supplied identifier from carrying path
// separators or query syntax into a request.
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// subscriptionIDPattern matches a CloudSigma subscription identifier, which is a
// positive decimal integer.
var subscriptionIDPattern = regexp.MustCompile(`^[1-9][0-9]{0,17}$`)

// InstanceBinding names one CloudSigma instance and where its credential comes
// from. It is the only configuration the read-only client accepts.
//
// The type intentionally has no field for a plaintext credential and no field
// for an API URL: the endpoint is derived from Region, and the credential from
// CredentialRef. There is no way to express either inline.
type InstanceBinding struct {
	// ServerID is the NeoLine server identifier this binding belongs to.
	ServerID string
	// CredentialRef names a protected credential. It is resolved at request
	// time and is the only place a credential is referenced.
	CredentialRef string
	// Region selects the API root from the region whitelist.
	Region Region
	// InstanceUUID is the CloudSigma server UUID inside that region.
	InstanceUUID string
	// ExpectedPublicIPv4 optionally pins the public IPv4 the instance is
	// expected to run. When set, a mismatch is an identity mismatch for the
	// preflight; the client does not enforce it on reads.
	ExpectedPublicIPv4 string
	// Enabled gates all reads for this binding.
	Enabled bool
}

// Validate checks the binding against the read-only invariants. It runs before
// any request, so a bad binding never reaches the network.
func (b InstanceBinding) Validate() error {
	const op = "validate_binding"
	if strings.TrimSpace(b.ServerID) == "" {
		return newError(KindInvalidConfig, op, 0, "server_id is required")
	}
	if err := ValidateCredentialRef(b.CredentialRef); err != nil {
		return err
	}
	if _, err := ParseRegion(string(b.Region)); err != nil {
		return err
	}
	if !uuidPattern.MatchString(b.InstanceUUID) {
		return newError(KindInvalidConfig, op, 0, "instance_uuid must be a canonical UUID")
	}
	if b.ExpectedPublicIPv4 != "" {
		ip := net.ParseIP(b.ExpectedPublicIPv4)
		if ip == nil || ip.To4() == nil {
			return newError(KindInvalidConfig, op, 0, "expected_public_ipv4 must be a valid IPv4 address")
		}
	}
	return nil
}

// BindingSummary is the redacted, serializable view of a binding. It omits
// CredentialRef entirely so a serialized summary cannot be used to guess at or
// enumerate protected references, and it exists so callers never marshal
// InstanceBinding directly into an API response.
type BindingSummary struct {
	ServerID           string `json:"server_id"`
	Region             string `json:"region"`
	InstanceUUID       string `json:"instance_uuid"`
	ExpectedPublicIPv4 string `json:"expected_public_ipv4,omitempty"`
	Enabled            bool   `json:"enabled"`
	// CredentialConfigured reports only whether a reference is set.
	CredentialConfigured bool `json:"credential_configured"`
}

// Summary returns the redacted view of the binding.
func (b InstanceBinding) Summary() BindingSummary {
	return BindingSummary{
		ServerID:             b.ServerID,
		Region:               string(b.Region),
		InstanceUUID:         b.InstanceUUID,
		ExpectedPublicIPv4:   b.ExpectedPublicIPv4,
		Enabled:              b.Enabled,
		CredentialConfigured: b.CredentialRef != "",
	}
}

// String redacts the binding so a stray log line cannot print the credential
// reference.
func (b InstanceBinding) String() string {
	return fmt.Sprintf("cloudsigma.InstanceBinding(server_id=%q region=%q enabled=%t)", b.ServerID, string(b.Region), b.Enabled)
}

// GoString redacts the binding under %#v.
func (b InstanceBinding) GoString() string { return b.String() }

// Format redacts the binding for every fmt verb.
func (b InstanceBinding) Format(state fmt.State, _ rune) {
	_, _ = state.Write([]byte(b.String()))
}
