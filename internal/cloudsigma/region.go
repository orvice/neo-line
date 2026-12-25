package cloudsigma

import (
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"
)

// Region is a CloudSigma region identifier. Only regions in the fixed table are
// accepted, and only Clark is enabled for the PH1 preflight, so a binding can
// never point the client at an arbitrary host.
type Region string

const (
	// RegionClark is the CloudSigma Clark data centre. It is the only region
	// the PH1 preflight targets.
	RegionClark Region = "crk"

	// ClarkBaseURL is the Clark API root. CloudSigma Clark serves API v2.0
	// under this path.
	ClarkBaseURL = "https://crk.cloudsigma.com/api/2.0/"
)

// regionEndpoints is the closed region table. A Region absent from this map is
// rejected before any request is built. Adding a region requires a code change
// and review, never a configuration value.
var regionEndpoints = map[Region]string{
	RegionClark: ClarkBaseURL,
}

// ParseRegion validates a region identifier against the whitelist. An unknown
// region is an invalid-configuration error, never a default.
func ParseRegion(raw string) (Region, error) {
	region := Region(strings.ToLower(strings.TrimSpace(raw)))
	if region == "" {
		return "", newError(KindInvalidConfig, "region", 0, "region is empty")
	}
	if _, ok := regionEndpoints[region]; !ok {
		return "", newError(KindInvalidConfig, "region", 0,
			fmt.Sprintf("region %q is not in the read-only whitelist (%s)", raw, strings.Join(SupportedRegions(), ", ")))
	}
	return region, nil
}

// SupportedRegions lists the whitelisted regions in sorted order.
func SupportedRegions() []string {
	out := make([]string, 0, len(regionEndpoints))
	for region := range regionEndpoints {
		out = append(out, string(region))
	}
	sort.Strings(out)
	return out
}

// baseURL returns the API root for the region.
func (r Region) baseURL() (string, error) {
	raw, ok := regionEndpoints[r]
	if !ok {
		return "", newError(KindInvalidConfig, "region", 0, fmt.Sprintf("region %q is not whitelisted", string(r)))
	}
	return raw, nil
}

// endpoint is a parsed region API root with the invariants the client relies on:
// absolute https, no credentials in the URL, no query, no fragment, and a
// trailing slash so relative resolution stays inside the API path.
type endpoint struct {
	root *url.URL
}

func newEndpoint(region Region) (endpoint, error) {
	raw, err := region.baseURL()
	if err != nil {
		return endpoint{}, err
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		// The URL comes from the compiled-in table, so a parse failure is a
		// programming error, not user input. Report it without echoing raw.
		return endpoint{}, newError(KindInvalidConfig, "region", 0,
			fmt.Sprintf("region %q has an unparsable API root", string(region)))
	}
	switch {
	case parsed.Scheme != "https":
		return endpoint{}, newError(KindInvalidConfig, "region", 0,
			fmt.Sprintf("region %q API root must use https", string(region)))
	case parsed.Host == "":
		return endpoint{}, newError(KindInvalidConfig, "region", 0,
			fmt.Sprintf("region %q API root has no host", string(region)))
	case parsed.User != nil:
		return endpoint{}, newError(KindInvalidConfig, "region", 0,
			fmt.Sprintf("region %q API root must not embed credentials", string(region)))
	case parsed.RawQuery != "" || parsed.Fragment != "":
		return endpoint{}, newError(KindInvalidConfig, "region", 0,
			fmt.Sprintf("region %q API root must not carry a query or fragment", string(region)))
	case !strings.HasSuffix(parsed.Path, "/"):
		parsed.Path += "/"
	}
	return endpoint{root: parsed}, nil
}

// resolve returns root joined with the given relative segments, and reports
// whether the result is still inside the API root path. The check runs after
// resolution so a segment such as "../user/" cannot escape.
func (e endpoint) resolve(relative string) (*url.URL, error) {
	if e.root == nil {
		return nil, newError(KindInvalidConfig, "endpoint", 0, "endpoint is not initialized")
	}
	ref, err := url.Parse(relative)
	if err != nil {
		return nil, newError(KindPolicyViolation, "endpoint", 0, "request path is not a valid relative reference")
	}
	if ref.IsAbs() || ref.Host != "" {
		return nil, newError(KindPolicyViolation, "endpoint", 0, "request path must be relative to the region API root")
	}
	resolved := e.root.ResolveReference(ref)
	if resolved.Scheme != e.root.Scheme || !strings.EqualFold(resolved.Host, e.root.Host) {
		return nil, newError(KindPolicyViolation, "endpoint", 0, "request path escapes the region API root")
	}
	if !strings.HasPrefix(resolved.Path, e.root.Path) {
		return nil, newError(KindPolicyViolation, "endpoint", 0, "request path escapes the region API path")
	}
	return resolved, nil
}

// host returns the region API host, used by the transport guard.
func (e endpoint) host() string {
	if e.root == nil {
		return ""
	}
	return e.root.Host
}

// scheme returns the region API scheme.
func (e endpoint) scheme() string {
	if e.root == nil {
		return ""
	}
	return e.root.Scheme
}

// resolveEndpoint picks the API root for the region, honoring the loopback test
// override only when it is both requested and safe.
//
// The override exists because the mock server used by the tests speaks plain
// HTTP on 127.0.0.1. It is refused unless the configured URL is http and its
// host is a loopback literal, so the production rule (https to the whitelisted
// Clark host) cannot be relaxed for a real supplier.
func resolveEndpoint(cfg Config, region Region) (endpoint, error) {
	if cfg.BaseURL == "" {
		return newEndpoint(region)
	}
	const op = "region"
	if !cfg.AllowLoopbackHTTP {
		return endpoint{}, newError(KindInvalidConfig, op, 0,
			"a custom API root requires the loopback test override")
	}
	parsed, err := url.Parse(cfg.BaseURL)
	if err != nil || parsed.Host == "" {
		return endpoint{}, newError(KindInvalidConfig, op, 0, "the loopback API root is not a valid URL")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return endpoint{}, newError(KindInvalidConfig, op, 0,
			"the loopback API root must not carry credentials, a query, or a fragment")
	}
	if parsed.Scheme != "http" {
		return endpoint{}, newError(KindInvalidConfig, op, 0,
			"the loopback API root must use http; the production root is always https")
	}
	host := parsed.Hostname()
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return endpoint{}, newError(KindInvalidConfig, op, 0,
			"the loopback API root must point at a loopback address")
	}
	// The region must still be whitelisted: the override moves the host, not
	// the region out of the closed table.
	if _, err := region.baseURL(); err != nil {
		return endpoint{}, err
	}
	if !strings.HasSuffix(parsed.Path, "/") {
		parsed.Path += "/"
	}
	return endpoint{root: parsed}, nil
}
