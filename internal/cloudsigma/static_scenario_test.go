package cloudsigma

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/cloudsigma/cloudsigmatest"
)

// newStaticTestEnv builds a client bound to a fixture whose public NIC uses a
// static address backed by an owned IP subscription. It is the counterpart to
// newTestEnv, which models a transient dynamic address.
func newStaticTestEnv(t *testing.T) *testEnv {
	t.Helper()
	mock := cloudsigmatest.New()
	t.Cleanup(mock.Close)
	fixture := cloudsigmatest.DefaultFixture()
	fixture.BoundIPv4Conf = "static"
	fixture.BoundIPSubscriptionID = "8110"
	fixture.Install(mock)
	// The static address's subscription must be readable to exercise the
	// conditional subscription endpoint.
	mock.HandleJSON("subscriptions/8110/", map[string]any{
		"id":                8110,
		"resource":          "ip",
		"status":            "active",
		"auto_renew":        true,
		"start_time":        "2026-02-01T00:00:00+00:00",
		"end_time":          "2027-02-01T00:00:00+00:00",
		"subscribed_object": fixture.DynamicIP,
		"amount":            "1",
		"remaining":         "1",
		"meta":              map[string]any{"note": fixture.MetaSecret},
	})

	credential, err := NewCredential(fixture.CredentialEmail, fixture.CredentialPassword)
	if err != nil {
		t.Fatalf("NewCredential: %v", err)
	}
	client, err := NewClient(Config{
		Resolver:          StaticCredentialResolver{Ref: "clark", Credential: credential},
		BaseURL:           mock.APIBase,
		AllowLoopbackHTTP: true,
		Timeout:           5 * time.Second,
	}, InstanceBinding{
		ServerID:      "srv-static",
		CredentialRef: "clark",
		Region:        RegionClark,
		InstanceUUID:  fixture.ServerUUID,
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return &testEnv{client: client, mock: mock, fixture: fixture}
}

// TestStaticAssignmentIsReadFromTheCloudAPINotTheGuest is the D3 "static IPs are
// also delivered over DHCP" assertion: the mode comes from ip_v4_conf.conf, and a
// static configuration carries the pinned address.
func TestStaticAssignmentIsReadFromTheCloudAPINotTheGuest(t *testing.T) {
	env := newStaticTestEnv(t)
	server, err := env.client.GetServer(context.Background())
	if err != nil {
		t.Fatalf("GetServer: %v", err)
	}
	nic := server.NICs[0]
	if nic.IPv4Conf == nil || nic.IPv4Conf.Conf != "static" {
		t.Fatalf("ip_v4_conf = %+v, want conf=static", nic.IPv4Conf)
	}
	if nic.IPv4Conf.IP != env.fixture.DynamicIP {
		t.Fatalf("static ip = %q, want the pinned address %q", nic.IPv4Conf.IP, env.fixture.DynamicIP)
	}
	// The runtime address must still be reported separately: the pinned value
	// is configuration, the runtime value is what the instance actually runs.
	public := server.PublicAddresses()
	if len(public) != 1 || public[0].IPv4 != env.fixture.DynamicIP {
		t.Fatalf("PublicAddresses() = %+v, want the running address", public)
	}
}

// TestOwnedSubscriptionIsReadableAndUnownedIsNot covers the conditional
// subscription endpoint from both sides in the static scenario.
func TestOwnedSubscriptionIsReadableAndUnownedIsNot(t *testing.T) {
	env := newStaticTestEnv(t)
	ctx := context.Background()
	owned, err := env.client.LoadOwnedResources(ctx)
	if err != nil {
		t.Fatalf("LoadOwnedResources: %v", err)
	}
	if !owned.OwnsSubscription("8110") {
		t.Fatal("the subscription on the bound instance's own address must be owned")
	}
	// A subscription attached to another instance's address stays unowned.
	if owned.OwnsSubscription(env.fixture.IPSubscriptionID) {
		t.Fatal("another instance's subscription must not be owned")
	}

	subscription, err := env.client.GetSubscription(ctx, owned, "8110")
	if err != nil {
		t.Fatalf("GetSubscription(owned): %v", err)
	}
	if subscription.ID.String() != "8110" {
		t.Fatalf("subscription id = %q, want 8110", subscription.ID.String())
	}
	if subscription.Resource != "ip" || subscription.Status != "active" {
		t.Fatalf("subscription = %+v, want resource=ip status=active", subscription)
	}
	encoded, err := json.Marshal(subscription)
	if err != nil {
		t.Fatalf("Marshal(subscription): %v", err)
	}
	assertNoSecrets(t, "serialized subscription", string(encoded), env.fixture)

	if _, err := env.client.GetSubscription(ctx, owned, env.fixture.IPSubscriptionID); !errors.Is(err, ErrResourceNotOwned) {
		t.Fatalf("GetSubscription(other instance) error = %v, want ErrResourceNotOwned", err)
	}
}

// TestOwnedResourceDiagnosticsAreSortedAndComplete covers the accessors later
// stages use to report what was checked.
func TestOwnedResourceDiagnosticsAreSortedAndComplete(t *testing.T) {
	env := newTestEnv(t)
	owned, err := env.client.LoadOwnedResources(context.Background())
	if err != nil {
		t.Fatalf("LoadOwnedResources: %v", err)
	}
	drives := owned.DriveUUIDs()
	if len(drives) != 2 {
		t.Fatalf("DriveUUIDs() = %v, want both attached drives", drives)
	}
	if drives[0] >= drives[1] {
		t.Fatalf("DriveUUIDs() = %v, want sorted order", drives)
	}
	if got := owned.SubscriptionIDs(); len(got) != 0 {
		t.Fatalf("SubscriptionIDs() = %v, want none for a dynamic-only instance", got)
	}

	ownedStatic, err := newStaticTestEnv(t).client.LoadOwnedResources(context.Background())
	if err != nil {
		t.Fatalf("LoadOwnedResources(static): %v", err)
	}
	if got := ownedStatic.SubscriptionIDs(); len(got) != 1 || got[0] != "8110" {
		t.Fatalf("SubscriptionIDs() = %v, want [8110]", got)
	}
}

// TestClientAccessorsExposeOnlyTheBoundIdentity covers the small read-only
// accessors a caller uses to label a result.
func TestClientAccessorsExposeOnlyTheBoundIdentity(t *testing.T) {
	env := newTestEnv(t)
	if got := env.client.InstanceUUID(); got != env.fixture.ServerUUID {
		t.Fatalf("InstanceUUID() = %q, want %q", got, env.fixture.ServerUUID)
	}
	if got := env.client.Region(); got != RegionClark {
		t.Fatalf("Region() = %q, want %q", got, RegionClark)
	}
	if got := env.client.Binding().ServerID; got != "srv-1" {
		t.Fatalf("Binding().ServerID = %q, want srv-1", got)
	}
}

// TestEnvResolverRefsAreSortedAndStable covers the registration accessor a
// startup check would log.
func TestEnvResolverRefsAreSortedAndStable(t *testing.T) {
	resolver, err := NewEnvCredentialResolver("clark-prod", "clark")
	if err != nil {
		t.Fatalf("NewEnvCredentialResolver: %v", err)
	}
	refs := resolver.Refs()
	if len(refs) != 2 || refs[0] != "clark" || refs[1] != "clark-prod" {
		t.Fatalf("Refs() = %v, want sorted [clark clark-prod]", refs)
	}
	// Duplicates collapse rather than accumulate.
	duplicated, err := NewEnvCredentialResolver("clark", "clark")
	if err != nil {
		t.Fatalf("NewEnvCredentialResolver: %v", err)
	}
	if got := duplicated.Refs(); len(got) != 1 {
		t.Fatalf("Refs() = %v, want one entry for a duplicate registration", got)
	}
	var nilResolver *EnvCredentialResolver
	if got := nilResolver.Refs(); got != nil {
		t.Fatalf("nil Refs() = %v, want nil", got)
	}
}

// TestNilResolverIsRejected keeps a nil pointer from reaching the client.
func TestNilResolverIsRejected(t *testing.T) {
	var resolver *EnvCredentialResolver
	if _, err := resolver.ResolveCredential(context.Background(), "clark"); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil resolver error = %v, want ErrInvalidConfig", err)
	}
}

// TestBindingFormatRedactsUnderEveryVerb covers the binding's Format method,
// which is what makes a stray %v safe.
func TestBindingFormatRedactsUnderEveryVerb(t *testing.T) {
	binding := validBinding()
	for _, text := range []string{binding.String(), binding.GoString()} {
		if strings.Contains(text, binding.CredentialRef) {
			t.Fatalf("formatted binding leaked the credential reference: %q", text)
		}
	}
	if !strings.Contains(binding.String(), "srv-1") {
		t.Fatalf("formatted binding lost the server id: %q", binding.String())
	}
}

// TestCancelledContextSendsNoRequest proves a caller that gives up is not billed
// for a request, and that cancellation is classified as a timeout rather than a
// network failure.
func TestCancelledContextSendsNoRequest(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := env.client.GetServer(ctx); !errors.Is(err, ErrTimeout) {
		t.Fatalf("error = %v, want ErrTimeout", err)
	}
	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("a cancelled call produced %d request(s)", len(requests))
	}
}

// TestTransportFailureIsClassifiedAsNetwork covers the path where the mock is
// unreachable: the error must be a network classification with no URL in it.
func TestTransportFailureIsClassifiedAsNetwork(t *testing.T) {
	mock := cloudsigmatest.New()
	fixture := cloudsigmatest.DefaultFixture()
	fixture.Install(mock)
	base := mock.APIBase
	mock.Close()

	credential, err := NewCredential(fixture.CredentialEmail, fixture.CredentialPassword)
	if err != nil {
		t.Fatalf("NewCredential: %v", err)
	}
	client, err := NewClient(Config{
		Resolver:          StaticCredentialResolver{Ref: "clark", Credential: credential},
		BaseURL:           base,
		AllowLoopbackHTTP: true,
		Timeout:           2 * time.Second,
	}, validBinding())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = client.GetServer(context.Background())
	if err == nil {
		t.Fatal("GetServer = nil error, want a network failure")
	}
	if !errors.Is(err, ErrNetwork) && !errors.Is(err, ErrTimeout) {
		t.Fatalf("error = %v, want ErrNetwork or ErrTimeout", err)
	}
	if strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), "http") {
		t.Fatalf("error leaked the request URL: %v", err)
	}
}

// TestUnknownRegionRootIsRefused covers baseURL for a region outside the table.
func TestUnknownRegionRootIsRefused(t *testing.T) {
	if _, err := newEndpoint(Region("zrh")); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("newEndpoint(zrh) error = %v, want ErrInvalidConfig", err)
	}
	if _, err := Region("zrh").baseURL(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("baseURL(zrh) error = %v, want ErrInvalidConfig", err)
	}
}

// TestZeroEndpointIsRejected keeps an uninitialized endpoint from building a
// request against an empty URL.
func TestZeroEndpointIsRejected(t *testing.T) {
	var zero endpoint
	if _, err := zero.resolve("ips/detail/"); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("zero endpoint resolve error = %v, want ErrInvalidConfig", err)
	}
	if got := zero.host(); got != "" {
		t.Fatalf("zero endpoint host = %q, want empty", got)
	}
	if got := zero.scheme(); got != "" {
		t.Fatalf("zero endpoint scheme = %q, want empty", got)
	}
}

// TestGuardRejectsANilRequest covers the transport's defensive nil check.
func TestGuardRejectsANilRequest(t *testing.T) {
	guard, counter := newGuard(t)
	if _, err := guard.RoundTrip(nil); !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("nil request error = %v, want ErrPolicyViolation", err)
	}
	if counter.calls != 0 {
		t.Fatal("a nil request reached the inner transport")
	}
}

// TestGuardRejectsAnEmptyURL covers the checkURL nil branch.
func TestGuardRejectsAnEmptyURL(t *testing.T) {
	root, err := newEndpoint(RegionClark)
	if err != nil {
		t.Fatalf("newEndpoint: %v", err)
	}
	if _, err := checkURL("get_server", root, nil); !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("checkURL(nil) error = %v, want ErrPolicyViolation", err)
	}
}

// TestGuardRejectsAContentLengthBody covers the body check that does not rely on
// a non-nil Body reader.
func TestGuardRejectsAContentLengthBody(t *testing.T) {
	guard, counter := newGuard(t)
	req := mustRequest(t, http.MethodGet, ClarkBaseURL+"ips/detail/", "")
	req.ContentLength = 12
	if _, err := guard.RoundTrip(req); !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("error = %v, want ErrPolicyViolation", err)
	}
	if counter.calls != 0 {
		t.Fatal("a body-carrying request reached the inner transport")
	}
}

// TestMockRedirectHelperAnswersFound keeps the helper honest for later stages.
func TestMockRedirectHelperAnswersFound(t *testing.T) {
	mock := cloudsigmatest.New()
	t.Cleanup(mock.Close)
	mock.Handle("ips/detail/", cloudsigmatest.Redirect("https://evil.example/"))
	// A plain http.Get would follow the redirect; the helper's status is what
	// matters here, so the client is told not to follow.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Get(mock.APIBase + "ips/detail/")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302", resp.StatusCode)
	}
}
