package iprotation

import (
	"errors"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

const (
	DefaultTimeoutSeconds uint32 = 15
	MinTimeoutSeconds     uint32 = 1
	MaxTimeoutSeconds     uint32 = 60
)

var (
	ErrInvalidEndpointURL     = errors.New("endpoint_url must be an absolute http or https URL without userinfo")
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
)

var (
	responseIPFieldRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	credentialRefRE   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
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
