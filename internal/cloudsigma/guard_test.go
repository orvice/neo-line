package cloudsigma

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/orvice/neo-line/internal/cloudsigma/cloudsigmatest"
)

// countingTransport records how many requests reached it, so a guard test can
// prove a refused request never got as far as the network.
type countingTransport struct {
	calls int
	base  http.RoundTripper
}

func (c *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.calls++
	base := c.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

// newGuard builds a guard over the Clark endpoint with a counting inner
// transport, so a test asserts both the error and the fact that nothing was
// sent.
func newGuard(t *testing.T) (*guardTransport, *countingTransport) {
	t.Helper()
	root, err := newEndpoint(RegionClark)
	if err != nil {
		t.Fatalf("newEndpoint: %v", err)
	}
	counter := &countingTransport{}
	return &guardTransport{root: root, base: counter}, counter
}

// mustRequest builds a request the guard will inspect. It does not send it.
func mustRequest(t *testing.T, method, rawURL string, body string) *http.Request {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, rawURL, reader)
	if err != nil {
		t.Fatalf("NewRequest(%s %s): %v", method, rawURL, err)
	}
	if body == "" {
		req.Body = http.NoBody
		req.ContentLength = 0
	}
	return req
}

// TestGuardTransportBlocksEveryWriteMethod is the transport-layer half of the
// double guard: even a hand-built write request cannot pass, so a future
// refactor that forgets the build-time check still cannot write.
func TestGuardTransportBlocksEveryWriteMethod(t *testing.T) {
	guard, counter := newGuard(t)
	target := ClarkBaseURL + "servers/" + fixtureServerUUID + "/"
	for _, method := range []string{
		http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete,
		http.MethodHead, http.MethodOptions, "TRACE", "CONNECT",
	} {
		req := mustRequest(t, method, target, "")
		_, err := guard.RoundTrip(req)
		if err == nil {
			t.Fatalf("%s passed the guard, want a policy violation", method)
		}
		if !errors.Is(err, ErrPolicyViolation) {
			t.Fatalf("%s error = %v, want ErrPolicyViolation", method, err)
		}
	}
	if counter.calls != 0 {
		t.Fatalf("a refused request reached the inner transport %d time(s)", counter.calls)
	}
}

// TestGuardTransportBlocksPathsOutsideTheAllowList walks the paths a mistaken
// caller might reach for, including every CloudSigma write endpoint.
func TestGuardTransportBlocksPathsOutsideTheAllowList(t *testing.T) {
	guard, counter := newGuard(t)
	paths := []string{
		"servers/",
		"servers/" + fixtureServerUUID + "/action/",
		"drives/",
		"drives/detail/",
		"subscriptions/",
		"vlans/detail/",
		"user/",
		"accounts/",
		"jobs/",
		"billing/",
		"ips/",
		"servers/" + fixtureServerUUID + "/../../user/",
		"servers/not-a-uuid/",
		"subscriptions/0/",
		"drives/not-a-uuid/",
	}
	for _, path := range paths {
		req := mustRequest(t, http.MethodGet, ClarkBaseURL+path, "")
		_, err := guard.RoundTrip(req)
		if err == nil {
			t.Fatalf("GET %s passed the guard, want a policy violation", path)
		}
		if !errors.Is(err, ErrPolicyViolation) {
			t.Fatalf("GET %s error = %v, want ErrPolicyViolation", path, err)
		}
	}
	if counter.calls != 0 {
		t.Fatalf("a refused request reached the inner transport %d time(s)", counter.calls)
	}
}

// TestGuardTransportBlocksForeignHostsAndSchemes proves the guard is not fooled
// by an absolute URL, a different host, or a downgrade to plain HTTP.
func TestGuardTransportBlocksForeignHostsAndSchemes(t *testing.T) {
	guard, counter := newGuard(t)
	targets := []string{
		"https://evil.example/api/2.0/servers/" + fixtureServerUUID + "/",
		"https://crk.cloudsigma.com.evil.example/api/2.0/servers/" + fixtureServerUUID + "/",
		"http://crk.cloudsigma.com/api/2.0/servers/" + fixtureServerUUID + "/",
		"https://user:pass@crk.cloudsigma.com/api/2.0/servers/" + fixtureServerUUID + "/",
		"https://crk.cloudsigma.com/api/2.0/servers/" + fixtureServerUUID + "/#fragment",
	}
	for _, target := range targets {
		req := mustRequest(t, http.MethodGet, target, "")
		_, err := guard.RoundTrip(req)
		if err == nil {
			t.Fatalf("GET %s passed the guard, want a policy violation", target)
		}
		if !errors.Is(err, ErrPolicyViolation) {
			t.Fatalf("GET %s error = %v, want ErrPolicyViolation", target, err)
		}
	}
	if counter.calls != 0 {
		t.Fatalf("a refused request reached the inner transport %d time(s)", counter.calls)
	}
}

// TestGuardTransportBlocksUnapprovedQueryAndBody closes the remaining widening
// vectors: an unapproved filter parameter and any request body.
func TestGuardTransportBlocksUnapprovedQueryAndBody(t *testing.T) {
	guard, counter := newGuard(t)

	filtered := mustRequest(t, http.MethodGet,
		ClarkBaseURL+"servers/"+fixtureServerUUID+"/?name__contains=prod", "")
	if _, err := guard.RoundTrip(filtered); !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("a filter query passed the guard: %v", err)
	}

	withBody := mustRequest(t, http.MethodGet,
		ClarkBaseURL+"servers/"+fixtureServerUUID+"/", `{"status":"stopped"}`)
	if _, err := guard.RoundTrip(withBody); !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("a GET with a body passed the guard: %v", err)
	}

	if counter.calls != 0 {
		t.Fatalf("a refused request reached the inner transport %d time(s)", counter.calls)
	}
}

// TestGuardTransportAllowsThePaginationParameters proves the allow-list is not
// so tight that a legitimate listing breaks.
func TestGuardTransportAllowsThePaginationParameters(t *testing.T) {
	root, err := newEndpoint(RegionClark)
	if err != nil {
		t.Fatalf("newEndpoint: %v", err)
	}
	target, err := root.resolve("ips/detail/")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	target.RawQuery = url.Values{"limit": {"0"}, "offset": {"0"}}.Encode()
	if _, err := checkURL("list_ips_detail", root, target); err != nil {
		t.Fatalf("checkURL rejected the pagination parameters: %v", err)
	}
}

// TestGuardTransportAcceptsEachAllowListedPath proves every rule in the table is
// reachable, so the allow-list cannot rot into a set of patterns that never
// match.
func TestGuardTransportAcceptsEachAllowListedPath(t *testing.T) {
	root, err := newEndpoint(RegionClark)
	if err != nil {
		t.Fatalf("newEndpoint: %v", err)
	}
	cases := map[string]string{
		"get_server":       "servers/" + fixtureServerUUID + "/",
		"list_ips_detail":  "ips/detail/",
		"get_ip":           "ips/198.51.100.24/",
		"get_drive":        "drives/" + fixtureSystemDriveUUID + "/",
		"get_subscription": "subscriptions/7273/",
	}
	for want, relative := range cases {
		target, err := root.resolve(relative)
		if err != nil {
			t.Fatalf("resolve(%s): %v", relative, err)
		}
		got, err := checkURL(want, root, target)
		if err != nil {
			t.Fatalf("checkURL(%s) = %v, want nil", relative, err)
		}
		if got != want {
			t.Fatalf("checkURL(%s) matched rule %q, want %q", relative, got, want)
		}
	}
}

// TestRedirectHookRefusesEveryRedirect covers the CheckRedirect hook directly,
// including a redirect to the same host, so a loop or a replay is impossible.
func TestRedirectHookRefusesEveryRedirect(t *testing.T) {
	for _, target := range []string{
		"https://crk.cloudsigma.com/api/2.0/ips/detail/",
		"https://evil.example/steal",
		"http://crk.cloudsigma.com/api/2.0/servers/" + fixtureServerUUID + "/",
	} {
		req, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if err := noRedirect(req, nil); err == nil {
			t.Fatalf("noRedirect(%s) = nil, want a refusal", target)
		} else if !errors.Is(err, ErrPolicyViolation) {
			t.Fatalf("noRedirect(%s) error = %v, want ErrPolicyViolation", target, err)
		}
	}
}

// TestClientRefusesToFollowARedirectAtTheTransportLayer proves the two layers
// agree: a redirect that somehow reached the guard is also refused there.
func TestClientRefusesToFollowARedirectAtTheTransportLayer(t *testing.T) {
	root, err := newEndpoint(RegionClark)
	if err != nil {
		t.Fatalf("newEndpoint: %v", err)
	}
	guard := &guardTransport{root: root}
	req := mustRequest(t, http.MethodGet, ClarkBaseURL+"ips/detail/", "")
	// Simulate the request the client would issue after a redirect: it carries
	// the previous response.
	req.Response = &http.Response{StatusCode: http.StatusFound}
	if _, err := guard.RoundTrip(req); !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("guard allowed a post-redirect request: %v", err)
	}
}

// TestGuardErrorMessagesNeverCarryTheRequestURL keeps a refusal from turning
// into a leak of the path or a query that might carry data.
func TestGuardErrorMessagesNeverCarryTheRequestURL(t *testing.T) {
	guard, _ := newGuard(t)
	req := mustRequest(t, http.MethodPost, ClarkBaseURL+"user/?password=hunter2", "")
	_, err := guard.RoundTrip(req)
	if err == nil {
		t.Fatal("expected a refusal")
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("the refusal echoed the request query: %v", err)
	}
	if strings.Contains(err.Error(), fixtureServerUUID) {
		t.Fatalf("the refusal echoed a request path: %v", err)
	}
}

// TestWriteRequestsNeverReachTheMock is the end-to-end form of the write
// assertion: the mock's own recorder proves zero writes were received while a
// full read scenario ran through the real client.
func TestWriteRequestsNeverReachTheMock(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	owned, err := env.client.LoadOwnedResources(ctx)
	if err != nil {
		t.Fatalf("LoadOwnedResources: %v", err)
	}
	if _, err := env.client.GetDrive(ctx, owned, env.fixture.SystemDriveUUID); err != nil {
		t.Fatalf("GetDrive: %v", err)
	}
	if _, err := env.client.GetServer(ctx); err != nil {
		t.Fatalf("GetServer: %v", err)
	}
	if _, err := env.client.GetIP(ctx, env.fixture.StaticIP); err != nil {
		t.Fatalf("GetIP: %v", err)
	}
	if writes := env.mock.WriteRequestCount(); writes != 0 {
		t.Fatalf("the mock received %d write request(s), want 0", writes)
	}
	for _, req := range env.mock.Requests() {
		if req.Method != http.MethodGet {
			t.Fatalf("non-GET request reached the mock: %s %s", req.Method, req.Path)
		}
	}
}

// TestMockRecorderCountsWrites guards the recorder itself: without this, a
// zero-write assertion would be vacuous if the recorder never counted.
func TestMockRecorderCountsWrites(t *testing.T) {
	mock := cloudsigmatest.New()
	t.Cleanup(mock.Close)
	if mock.WriteRequestCount() != 0 {
		t.Fatal("a fresh mock should have no writes")
	}
	resp, err := http.Post(mock.APIBase+"servers/"+fixtureServerUUID+"/action/?do=stop", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	_ = resp.Body.Close()
	if got := mock.WriteRequestCount(); got != 1 {
		t.Fatalf("WriteRequestCount() = %d, want 1", got)
	}
}

// TestConditionalEndpointsAreTheOnlyOwnershipGatedRules keeps the rule table and
// the ownership checks in client.go paired: the two conditional rules must be
// exactly the drive and subscription endpoints, because those are the only ones
// whose arguments are caller-supplied resource identifiers.
func TestConditionalEndpointsAreTheOnlyOwnershipGatedRules(t *testing.T) {
	got := conditionalEndpoints()
	want := []string{"get_drive", "get_subscription"}
	if len(got) != len(want) {
		t.Fatalf("conditionalEndpoints() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("conditionalEndpoints() = %v, want %v", got, want)
		}
	}
	// Every unconditional rule takes a fixed path or the bound instance's own
	// uuid, so none of them can be pointed at another resource.
	for _, rule := range allowRules {
		if rule.conditional {
			continue
		}
		switch rule.name {
		case "get_server", "list_ips_detail", "get_ip":
		default:
			t.Fatalf("rule %q is unconditional but is not a fixed or bound-instance path", rule.name)
		}
	}
}
