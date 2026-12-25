package cloudsigma

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// The read-only policy is enforced in two independent layers:
//
//  1. Build time. The client only constructs requests through the typed methods
//     in client.go, each of which names one allow-listed path. No caller can
//     supply a method or a free-form path.
//  2. Transport time. guardTransport re-checks every request that reaches it,
//     so a future refactor, a hand-built request, or a redirect cannot slip a
//     write through. The two layers do not share state: the transport trusts
//     nothing it did not itself verify.
//
// A request that violates either layer never reaches the network.

// allowRule is one allow-listed endpoint shape. pattern is anchored and matched
// against the API-relative path with no leading slash, for example
// "servers/4e31.../".
type allowRule struct {
	// name is the operation name reported in errors.
	name string
	// pattern matches the API-relative path.
	pattern *regexp.Regexp
	// conditional marks endpoints that are only read on demand for a resource
	// the bound instance provably owns. The ownership check itself lives in
	// client.go, because it needs data from earlier reads; the transport
	// enforces the path shape and the caller enforces ownership.
	conditional bool
}

// allowRules is the closed set of readable paths under the Clark API root. Every
// rule is GET-only by construction: the transport rejects other verbs before it
// consults a rule.
var allowRules = []allowRule{
	{
		name:    "get_server",
		pattern: regexp.MustCompile(`^servers/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}/$`),
	},
	{
		name:    "list_ips_detail",
		pattern: regexp.MustCompile(`^ips/detail/$`),
	},
	{
		name:    "get_ip",
		pattern: regexp.MustCompile(`^ips/[0-9]{1,3}(\.[0-9]{1,3}){3}/$`),
	},
	{
		name:        "get_drive",
		pattern:     regexp.MustCompile(`^drives/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}/$`),
		conditional: true,
	},
	{
		name:        "get_subscription",
		pattern:     regexp.MustCompile(`^subscriptions/[1-9][0-9]{0,17}/$`),
		conditional: true,
	},
}

// allowedQueryKeys are the only query parameters the client may send. CloudSigma
// list endpoints accept limit and offset; anything else is refused, so a request
// cannot widen a read with a filter the client did not intend.
var allowedQueryKeys = map[string]struct{}{
	"limit":  {},
	"offset": {},
}

// conditionalEndpoints lists the allow-listed paths that are only read on demand
// for a resource the bound instance provably owns. It is derived from the rule
// table so the classification has exactly one source, and it exists so a test can
// assert that every conditional endpoint is paired with an ownership check in
// client.go. A rule that were marked conditional without such a check would let
// the client probe an arbitrary resource, so the pairing is verified rather than
// assumed.
func conditionalEndpoints() []string {
	out := make([]string, 0, len(allowRules))
	for _, rule := range allowRules {
		if rule.conditional {
			out = append(out, rule.name)
		}
	}
	return out
}

// policyError builds a policy violation that names the rule, never the URL.
func policyError(op, reason string) *Error {
	return newError(KindPolicyViolation, op, 0, reason)
}

// checkMethod rejects any verb other than GET.
func checkMethod(op, method string) error {
	if method != http.MethodGet {
		return policyError(op, fmt.Sprintf("only GET is permitted, got %q", method))
	}
	return nil
}

// checkURL validates a fully-resolved request URL against the endpoint root and
// the allow-list. It returns the matched rule name.
func checkURL(op string, root endpoint, target *url.URL) (string, error) {
	if target == nil {
		return "", policyError(op, "request URL is empty")
	}
	// The scheme must match the root: https in production, and http only for
	// the loopback test override that resolveEndpoint already vetted.
	if !strings.EqualFold(target.Scheme, root.scheme()) {
		return "", policyError(op, fmt.Sprintf("only %s is permitted", root.scheme()))
	}
	if target.User != nil {
		return "", policyError(op, "inline URL credentials are not permitted")
	}
	if !strings.EqualFold(target.Host, root.host()) {
		return "", policyError(op, "request host is not the region API host")
	}
	if target.Fragment != "" {
		return "", policyError(op, "request URL must not carry a fragment")
	}
	// A non-empty RawPath means the URL carried percent-encoded path segments that
	// differ from the decoded Path. The allow-list patterns match against the
	// decoded form, so an encoded segment could present one path to the patterns
	// and another to the server. The client never constructs such a URL, so the
	// only way to see one is a hand-built request; refuse it rather than reason
	// about the encoding.
	if target.RawPath != "" {
		return "", policyError(op, "request URL must not carry an encoded path")
	}
	if !strings.HasPrefix(target.Path, root.root.Path) {
		return "", policyError(op, "request path is outside the region API root")
	}
	relative := strings.TrimPrefix(target.Path, root.root.Path)
	if relative == target.Path {
		return "", policyError(op, "request path is outside the region API root")
	}
	for key := range target.Query() {
		if _, ok := allowedQueryKeys[key]; !ok {
			return "", policyError(op, "request carries a query parameter that is not permitted")
		}
	}
	for _, rule := range allowRules {
		if rule.pattern.MatchString(relative) {
			return rule.name, nil
		}
	}
	return "", policyError(op, "request path is not in the read-only allow-list")
}

// guardTransport is the second layer of the read-only guard. It rejects a
// request before the network is touched and refuses to follow redirects.
type guardTransport struct {
	// root is the region endpoint every request must stay inside.
	root endpoint
	// base is the transport that performs the request once it is allowed.
	base http.RoundTripper
}

// RoundTrip implements http.RoundTripper.
func (t *guardTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	const op = "guard_transport"
	if req == nil {
		return nil, policyError(op, "request is nil")
	}
	if err := checkMethod(op, req.Method); err != nil {
		return nil, err
	}
	if req.Body != nil && req.Body != http.NoBody {
		return nil, policyError(op, "request must not carry a body")
	}
	if req.ContentLength > 0 {
		return nil, policyError(op, "request must not carry a body")
	}
	if _, err := checkURL(op, t.root, req.URL); err != nil {
		return nil, err
	}
	// A redirect is refused at the transport as well as in the client's
	// CheckRedirect, so neither path can be forgotten.
	if req.Response != nil {
		return nil, policyError(op, "redirects are not permitted")
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

// noRedirect is the http.Client CheckRedirect hook: any redirect is an error, so
// a 301/302 from the upstream cannot move the client off the allow-listed path
// or replay the Authorization header to another host.
func noRedirect(req *http.Request, _ []*http.Request) error {
	return policyError("http_client", fmt.Sprintf("redirect to %q is not permitted", req.URL.Host))
}

var _ http.RoundTripper = (*guardTransport)(nil)
