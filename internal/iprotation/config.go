package iprotation

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

const (
	DefaultTimeoutSeconds uint32 = 15
	MinTimeoutSeconds     uint32 = 1
	MaxTimeoutSeconds     uint32 = 60

	// Post-rotation verification window and attempt spacing.
	DefaultVerificationTimeoutSeconds  uint32 = 300
	MinVerificationTimeoutSeconds      uint32 = 30
	MaxVerificationTimeoutSeconds      uint32 = 3600
	DefaultVerificationIntervalSeconds uint32 = 10
	MinVerificationIntervalSeconds     uint32 = 5
	MaxVerificationIntervalSeconds     uint32 = 300
)

var (
	ErrInvalidEndpointURL = errors.New("endpoint_url must be an absolute http or https URL without userinfo")
	// ErrInsecureEndpoint is returned for a plain-http endpoint when production
	// transport policy requires https.
	ErrInsecureEndpoint = errors.New("endpoint must use https")
	// ErrEndpointNotPermitted is returned when a literal IP destination is in a
	// private/loopback/link-local/reserved range forbidden by transport policy.
	ErrEndpointNotPermitted   = errors.New("endpoint destination is not permitted")
	ErrInvalidTimeout         = errors.New("timeout_seconds must be between 1 and 60")
	ErrInvalidStatusCodes     = errors.New("success_status_codes must be HTTP status codes between 200 and 299")
	ErrInvalidResponseIPField = errors.New("response_ip_field must be 1-64 characters of [A-Za-z0-9_.-] or empty")
	ErrInvalidCredentialRef   = errors.New("credential_ref must be 1-64 characters of [A-Za-z0-9_.-]")
	ErrCredentialConflict     = errors.New("credential and credential_ref are mutually exclusive")
	ErrInvalidProviderKind    = errors.New("unsupported provider_kind")
	// ErrInlineSecretRejected is returned when a config write carries an inline
	// credential. Inline secrets are never stored; use credential_ref.
	ErrInlineSecretRejected = errors.New("inline credentials are not accepted: use credential_ref")
	// ErrEndpointCarriesSecret is returned for an endpoint URL that could carry
	// authorization (userinfo, query, fragment or a token-like path segment).
	// Authorization must go through credential_ref so that a stored endpoint
	// alone cannot trigger the provider.
	ErrEndpointCarriesSecret = errors.New("endpoint_url must not carry authorization (userinfo, query, fragment or token-like path); use credential_ref")
	// ErrInvalidHostname is returned for a DDNS hostname that is not a plain
	// DNS name.
	ErrInvalidHostname = errors.New("hostname must be a plain DNS name of 1-253 characters")
	// ErrInvalidVerificationURL is returned for a business HTTPS URL that is not
	// https, carries authorization, or is not a plain location.
	ErrInvalidVerificationURL = errors.New("verify_https_url must be an https URL without userinfo, query, fragment or token-like path")
	// ErrInvalidVerificationTimeout is returned for a verification window out of
	// range.
	ErrInvalidVerificationTimeout = errors.New("verification_timeout_seconds must be between 30 and 3600")
	// ErrInvalidVerificationInterval is returned for an attempt spacing out of
	// range.
	ErrInvalidVerificationInterval = errors.New("verification_interval_seconds must be between 5 and 300")
)

var (
	responseIPFieldRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	credentialRefRE   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	// hostnameRE accepts a plain DNS name: dot-separated labels of letters,
	// digits and hyphens, not starting or ending with a hyphen.
	hostnameRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
)

// ParseEndpointURL validates a provider endpoint and returns its host[:port]
// for display. Only the host is ever safe to show; the full URL may embed
// tokens in its path or query and is write-only.
func ParseEndpointURL(raw string) (host string, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return "", ErrInvalidEndpointURL
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", ErrInvalidEndpointURL
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return "", ErrInvalidEndpointURL
	}
	return u.Host, nil
}

// NormalizeTimeout applies the default and range check.
func NormalizeTimeout(seconds uint32) (uint32, error) {
	if seconds == 0 {
		return DefaultTimeoutSeconds, nil
	}
	if seconds < MinTimeoutSeconds || seconds > MaxTimeoutSeconds {
		return 0, ErrInvalidTimeout
	}
	return seconds, nil
}

// NormalizeSuccessStatusCodes applies the default ([200]), validates the 2xx
// range, de-duplicates and sorts.
func NormalizeSuccessStatusCodes(codes []uint32) ([]uint32, error) {
	if len(codes) == 0 {
		return []uint32{200}, nil
	}
	seen := make(map[uint32]struct{}, len(codes))
	out := make([]uint32, 0, len(codes))
	for _, c := range codes {
		if c < 200 || c > 299 {
			return nil, ErrInvalidStatusCodes
		}
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// ValidateResponseIPField checks the optional response field name.
func ValidateResponseIPField(name string) error {
	if name != "" && !responseIPFieldRE.MatchString(name) {
		return ErrInvalidResponseIPField
	}
	return nil
}

// ValidateCredentialRef checks the optional credential reference name.
func ValidateCredentialRef(ref string) error {
	if ref != "" && !credentialRefRE.MatchString(ref) {
		return ErrInvalidCredentialRef
	}
	return nil
}

// ValidateStoredEndpoint is ParseEndpointURL plus the rule for what may be
// persisted: the endpoint must hold no authorization capability. Userinfo,
// query, fragment, path parameters and token-like path segments are refused,
// so the stored value is a plain location and a leaked document, export, log or
// query result cannot be replayed against the provider. It returns the
// display-safe host[:port].
//
// The path check is a heuristic (a segment of 16+ characters mixing letters and
// digits, or any opaque segment of 32+ characters, is treated as a token); the
// actual guarantee comes from the operator keeping authorization in the
// credential_ref, which is documented in docs/server-ip-rotation.md.
func ValidateStoredEndpoint(raw string) (host string, err error) {
	host, err = ParseEndpointURL(raw)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", ErrInvalidEndpointURL
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(raw, "?#") {
		return "", ErrEndpointCarriesSecret
	}
	path := u.EscapedPath()
	if strings.Contains(path, ";") {
		return "", ErrEndpointCarriesSecret
	}
	for _, seg := range strings.Split(path, "/") {
		if looksLikeTokenSegment(seg) {
			return "", ErrEndpointCarriesSecret
		}
	}
	return host, nil
}

func looksLikeTokenSegment(seg string) bool {
	if len(seg) < 16 {
		return false
	}
	var letters, digits bool
	for _, r := range seg {
		switch {
		case r >= '0' && r <= '9':
			digits = true
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			letters = true
		}
	}
	return (letters && digits) || len(seg) >= 32
}

// ValidateHostname checks an optional plain DNS name (used for DDNS
// convergence verification). The empty string is valid and means "not
// verified".
func ValidateHostname(name string) error {
	if name == "" {
		return nil
	}
	if len(name) > 253 || !hostnameRE.MatchString(name) {
		return ErrInvalidHostname
	}
	return nil
}

// NormalizeVerificationTimeout applies the default and range check.
func NormalizeVerificationTimeout(seconds uint32) (uint32, error) {
	if seconds == 0 {
		return DefaultVerificationTimeoutSeconds, nil
	}
	if seconds < MinVerificationTimeoutSeconds || seconds > MaxVerificationTimeoutSeconds {
		return 0, ErrInvalidVerificationTimeout
	}
	return seconds, nil
}

// NormalizeVerificationInterval applies the default and range check.
func NormalizeVerificationInterval(seconds uint32) (uint32, error) {
	if seconds == 0 {
		return DefaultVerificationIntervalSeconds, nil
	}
	if seconds < MinVerificationIntervalSeconds || seconds > MaxVerificationIntervalSeconds {
		return 0, ErrInvalidVerificationInterval
	}
	return seconds, nil
}

// ValidateVerificationURL validates a business HTTPS URL checked after a
// rotation and returns its display-safe host[:port]. It must be https, must not
// carry authorization, and is stored write-only like the provider endpoint.
func ValidateVerificationURL(raw string) (host string, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return "", ErrInvalidVerificationURL
	}
	if u.Scheme != "https" {
		return "", ErrInvalidVerificationURL
	}
	if strings.ContainsAny(raw, " \t\r\n?#") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", ErrInvalidVerificationURL
	}
	if strings.Contains(u.EscapedPath(), ";") {
		return "", ErrInvalidVerificationURL
	}
	for _, seg := range strings.Split(u.EscapedPath(), "/") {
		if looksLikeTokenSegment(seg) {
			return "", ErrInvalidVerificationURL
		}
	}
	return u.Host, nil
}

// ValidateEndpointPolicy checks ValidateStoredEndpoint plus the active
// transport policy: production policy requires https and forbids literal
// private/loopback/link-local/reserved destinations.
func ValidateEndpointPolicy(raw string, allowInsecureHTTP, allowPrivateDestinations bool) (string, error) {
	host, err := ValidateStoredEndpoint(raw)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", ErrInvalidEndpointURL
	}
	if u.Scheme != "https" && !allowInsecureHTTP {
		return "", ErrInsecureEndpoint
	}
	if ip, perr := netip.ParseAddr(u.Hostname()); perr == nil && !allowPrivateDestinations && !DestinationAllowed(ip) {
		return "", ErrEndpointNotPermitted
	}
	return host, nil
}

// ValidateVerificationURLPolicy checks ValidateVerificationURL plus the active
// destination policy: literal private/loopback/link-local/reserved destinations
// are rejected unless allowPrivateDestinations is set.
func ValidateVerificationURLPolicy(raw string, allowPrivateDestinations bool) (string, error) {
	host, err := ValidateVerificationURL(raw)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", ErrInvalidVerificationURL
	}
	if ip, perr := netip.ParseAddr(u.Hostname()); perr == nil && !allowPrivateDestinations && !DestinationAllowed(ip) {
		return "", ErrEndpointNotPermitted
	}
	return host, nil
}
