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

// testEnv is a client wired to a fresh mock with the default fixture installed.
type testEnv struct {
	client  *Client
	mock    *cloudsigmatest.Server
	fixture cloudsigmatest.Fixture
}

// newTestEnv starts a mock, installs the default fixture, and builds a client
// bound to it. The client goes through the real guard, so a test exercises the
// production request path; only the host is redirected to the loopback mock.
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	mock := cloudsigmatest.New()
	t.Cleanup(mock.Close)
	fixture := cloudsigmatest.DefaultFixture()
	fixture.Install(mock)

	credential, err := NewCredential(fixture.CredentialEmail, fixture.CredentialPassword)
	if err != nil {
		t.Fatalf("NewCredential: %v", err)
	}
	resolver := StaticCredentialResolver{Ref: "clark", Credential: credential}

	binding := InstanceBinding{
		ServerID:      "srv-1",
		CredentialRef: "clark",
		Region:        RegionClark,
		InstanceUUID:  fixture.ServerUUID,
		Enabled:       true,
	}
	client, err := NewClient(Config{
		Resolver:          resolver,
		BaseURL:           mock.APIBase,
		AllowLoopbackHTTP: true,
		Timeout:           5 * time.Second,
	}, binding)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return &testEnv{client: client, mock: mock, fixture: fixture}
}

// TestGetServerReturnsOnlyTheSanitizedProjection is the core D3 redaction
// assertion: the fixture carries vnc_password and a meta secret, and neither may
// survive decoding.
func TestGetServerReturnsOnlyTheSanitizedProjection(t *testing.T) {
	env := newTestEnv(t)
	server, err := env.client.GetServer(context.Background())
	if err != nil {
		t.Fatalf("GetServer: %v", err)
	}
	if server.UUID != env.fixture.ServerUUID {
		t.Fatalf("uuid = %q, want %q", server.UUID, env.fixture.ServerUUID)
	}
	if server.Status != "running" {
		t.Fatalf("status = %q, want running", server.Status)
	}

	encoded, err := json.Marshal(server)
	if err != nil {
		t.Fatalf("Marshal(server): %v", err)
	}
	assertNoSecrets(t, "serialized server", string(encoded), env.fixture)

	public := server.PublicAddresses()
	if len(public) != 1 || public[0].IPv4 != env.fixture.DynamicIP {
		t.Fatalf("PublicAddresses() = %+v, want the single dynamic address", public)
	}
	if public[0].InterfaceType != "public" {
		t.Fatalf("interface_type = %q, want public", public[0].InterfaceType)
	}

	nic := server.NICs[0]
	if nic.IPv4Conf == nil || nic.IPv4Conf.Conf != "dhcp" {
		t.Fatalf("ip_v4_conf = %+v, want conf=dhcp", nic.IPv4Conf)
	}
	if nic.IPv4Conf.IP != "" {
		t.Fatalf("dhcp conf must not carry an ip, got %q", nic.IPv4Conf.IP)
	}

	if got := server.DriveUUIDs(); len(got) != 2 || got[0] != env.fixture.SystemDriveUUID || got[1] != env.fixture.EphemeralDriveUUID {
		t.Fatalf("DriveUUIDs() = %v, want both attached drives in order", got)
	}
}

// TestReadOnlyRequestsReachOnlyAllowListedPaths asserts the client never sends a
// write and never strays from the three base endpoints during a full read.
func TestReadOnlyRequestsReachOnlyAllowListedPaths(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	if _, err := env.client.GetServer(ctx); err != nil {
		t.Fatalf("GetServer: %v", err)
	}
	if _, err := env.client.ListIPsDetail(ctx); err != nil {
		t.Fatalf("ListIPsDetail: %v", err)
	}
	if _, err := env.client.GetIP(ctx, env.fixture.DynamicIP); err != nil {
		t.Fatalf("GetIP: %v", err)
	}
	if _, err := env.client.LoadOwnedResources(ctx); err != nil {
		t.Fatalf("LoadOwnedResources: %v", err)
	}

	if writes := env.mock.WriteRequestCount(); writes != 0 {
		t.Fatalf("mock received %d non-GET requests, want 0", writes)
	}
	allowed := map[string]bool{
		"servers/" + env.fixture.ServerUUID + "/": true,
		"ips/detail/":                        true,
		"ips/" + env.fixture.DynamicIP + "/": true,
	}
	for _, req := range env.mock.Requests() {
		if !req.IsReadOnly() {
			t.Fatalf("non-GET request reached the mock: %s %s", req.Method, req.Path)
		}
		if !allowed[req.Path] {
			t.Fatalf("request reached a non-allow-listed path: %s", req.Path)
		}
		if !req.HasAuth {
			t.Fatalf("request to %s carried no Authorization header", req.Path)
		}
	}
}

// TestAuthorizationHeaderCarriesTheResolvedCredential proves the credential
// reaches the request from the resolver, and that it does so only in the header.
func TestAuthorizationHeaderCarriesTheResolvedCredential(t *testing.T) {
	env := newTestEnv(t)
	env.mock.RecordAuthorization(true)
	if _, err := env.client.GetServer(context.Background()); err != nil {
		t.Fatalf("GetServer: %v", err)
	}
	requests := env.mock.Requests()
	if len(requests) != 1 {
		t.Fatalf("mock saw %d requests, want 1", len(requests))
	}
	if !strings.HasPrefix(requests[0].Authorization, "Basic ") {
		t.Fatalf("Authorization scheme = %q, want Basic", requests[0].Authorization)
	}
	if strings.Contains(requests[0].RawQuery, "password") {
		t.Fatal("the credential must not appear in the query string")
	}
}

// TestOwnedResourcesProveAttachment checks the ownership derivation used to gate
// the conditional endpoints.
func TestOwnedResourcesProveAttachment(t *testing.T) {
	env := newTestEnv(t)
	owned, err := env.client.LoadOwnedResources(context.Background())
	if err != nil {
		t.Fatalf("LoadOwnedResources: %v", err)
	}
	if !owned.OwnsDrive(env.fixture.SystemDriveUUID) {
		t.Fatal("the attached system drive must be owned")
	}
	if !owned.OwnsDrive(env.fixture.EphemeralDriveUUID) {
		t.Fatal("the attached ephemeral drive must be owned")
	}
	if owned.OwnsDrive(env.fixture.ForeignDriveUUID) {
		t.Fatal("a drive attached to no instance must not be owned")
	}
	// The bound instance's dynamic address has no subscription.
	if owned.OwnsSubscription(env.fixture.IPSubscriptionID) {
		t.Fatal("a subscription on another instance's address must not be owned")
	}
	if owned.OwnsSubscription(env.fixture.ForeignSubscriptionID) {
		t.Fatal("an unreferenced subscription must not be owned")
	}
}

// TestConditionalEndpointsReadOnlyWhenOwned covers the allowed conditional reads.
func TestConditionalEndpointsReadOnlyWhenOwned(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	owned, err := env.client.LoadOwnedResources(ctx)
	if err != nil {
		t.Fatalf("LoadOwnedResources: %v", err)
	}

	system, err := env.client.GetDrive(ctx, owned, env.fixture.SystemDriveUUID)
	if err != nil {
		t.Fatalf("GetDrive(system): %v", err)
	}
	if system.UUID != env.fixture.SystemDriveUUID {
		t.Fatalf("drive uuid = %q", system.UUID)
	}
	if system.Runtime == nil || system.Runtime.IsEphemeral == nil || *system.Runtime.IsEphemeral {
		t.Fatal("the system drive must be reported as not ephemeral")
	}
	encoded, err := json.Marshal(system)
	if err != nil {
		t.Fatalf("Marshal(drive): %v", err)
	}
	assertNoSecrets(t, "serialized drive", string(encoded), env.fixture)

	ephemeral, err := env.client.GetDrive(ctx, owned, env.fixture.EphemeralDriveUUID)
	if err != nil {
		t.Fatalf("GetDrive(ephemeral): %v", err)
	}
	if ephemeral.Runtime == nil || ephemeral.Runtime.IsEphemeral == nil || !*ephemeral.Runtime.IsEphemeral {
		t.Fatal("the ephemeral drive must be reported as ephemeral")
	}

	if writes := env.mock.WriteRequestCount(); writes != 0 {
		t.Fatalf("mock received %d non-GET requests, want 0", writes)
	}
}

// TestConditionalEndpointsRefuseUnownedResources is the D3 no-widening
// assertion: a resource the instance does not reference is refused locally,
// before any request, so the client cannot be used to probe the account.
func TestConditionalEndpointsRefuseUnownedResources(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	owned, err := env.client.LoadOwnedResources(ctx)
	if err != nil {
		t.Fatalf("LoadOwnedResources: %v", err)
	}
	env.mock.Reset()

	if _, err := env.client.GetDrive(ctx, owned, env.fixture.ForeignDriveUUID); err == nil {
		t.Fatal("GetDrive(foreign) = nil error, want a refusal")
	} else if !errors.Is(err, ErrResourceNotOwned) {
		t.Fatalf("GetDrive(foreign) error = %v, want ErrResourceNotOwned", err)
	}
	if _, err := env.client.GetSubscription(ctx, owned, env.fixture.ForeignSubscriptionID); err == nil {
		t.Fatal("GetSubscription(foreign) = nil error, want a refusal")
	} else if !errors.Is(err, ErrResourceNotOwned) {
		t.Fatalf("GetSubscription(foreign) error = %v, want ErrResourceNotOwned", err)
	}
	if _, err := env.client.GetDrive(ctx, owned, "../../user/"); err == nil {
		t.Fatal("GetDrive(traversal) = nil error, want a refusal")
	}
	if _, err := env.client.GetSubscription(ctx, owned, "1/../../user"); err == nil {
		t.Fatal("GetSubscription(traversal) = nil error, want a refusal")
	}

	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("a refused resource still produced %d request(s): %v", len(requests), env.mock.Paths())
	}
}

// TestUnsupportedConditionalEndpointIsUnconfirmable covers the "region does not
// serve it" path: the client reports an unconfirmable fact and does not widen
// the read to a broader listing.
func TestUnsupportedConditionalEndpointIsUnconfirmable(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	owned, err := env.client.LoadOwnedResources(ctx)
	if err != nil {
		t.Fatalf("LoadOwnedResources: %v", err)
	}
	// Clark does not serve the drive endpoint in this scenario.
	env.mock.HandleStatus("drives/"+env.fixture.SystemDriveUUID+"/", http.StatusMethodNotAllowed)
	env.mock.Reset()

	_, err = env.client.GetDrive(ctx, owned, env.fixture.SystemDriveUUID)
	if err == nil {
		t.Fatal("GetDrive = nil error, want an unsupported-endpoint error")
	}
	if !errors.Is(err, ErrUnsupportedEndpoint) {
		t.Fatalf("error = %v, want ErrUnsupportedEndpoint", err)
	}
	if !IsUnconfirmable(err) {
		t.Fatal("IsUnconfirmable should report true")
	}
	for _, path := range env.mock.Paths() {
		if path == "drives/" || path == "drives/detail/" {
			t.Fatalf("the client fell back to a broad drive scan: %s", path)
		}
	}
	if writes := env.mock.WriteRequestCount(); writes != 0 {
		t.Fatalf("mock received %d non-GET requests, want 0", writes)
	}
}

// TestNotFoundOnOwnedResourceIsUnconfirmable covers the "resource vanished"
// path: a 404 for a resource the instance provably owns means the region did not
// expose it, so the fact is unconfirmable rather than a claim that the drive does
// not exist.
func TestNotFoundOnOwnedResourceIsUnconfirmable(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	owned, err := env.client.LoadOwnedResources(ctx)
	if err != nil {
		t.Fatalf("LoadOwnedResources: %v", err)
	}
	env.mock.HandleStatus("drives/"+env.fixture.SystemDriveUUID+"/", http.StatusNotFound)
	env.mock.Reset()

	_, err = env.client.GetDrive(ctx, owned, env.fixture.SystemDriveUUID)
	if err == nil {
		t.Fatal("GetDrive = nil error, want an unconfirmable error")
	}
	if !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("error = %v, want ErrUnconfirmed", err)
	}
	if errors.Is(err, ErrNotFound) {
		t.Fatal("a 404 on an owned conditional resource must not be reported as a plain not-found")
	}
	if !IsUnconfirmable(err) {
		t.Fatal("IsUnconfirmable should report true")
	}
	if len(env.mock.Paths()) != 1 {
		t.Fatalf("a single 404 produced %d requests: %v", len(env.mock.Paths()), env.mock.Paths())
	}
}

// TestUnauthorizedIsClassified proves 401 and 403 both classify as unauthorized
// and that the error body is never echoed.
func TestUnauthorizedIsClassified(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		env := newTestEnv(t)
		env.mock.Handle("servers/"+env.fixture.ServerUUID+"/", func(w http.ResponseWriter, _ *http.Request) {
			cloudsigmatest.WriteRaw(w, status,
				`{"error":"bad credential for `+env.fixture.CredentialEmail+` with password `+env.fixture.CredentialPassword+`"}`)
		})

		_, err := env.client.GetServer(context.Background())
		if err == nil {
			t.Fatalf("status %d: GetServer = nil error", status)
		}
		if !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("status %d: error = %v, want ErrUnauthorized", status, err)
		}
		if got := statusOf(err); got != status {
			t.Fatalf("statusOf(err) = %d, want %d", got, status)
		}
		// The upstream body named the credential; the classified error must not.
		if strings.Contains(err.Error(), env.fixture.CredentialPassword) ||
			strings.Contains(err.Error(), env.fixture.CredentialEmail) {
			t.Fatalf("status %d: error leaked the credential: %v", status, err)
		}
		if strings.Contains(err.Error(), "bad credential") {
			t.Fatalf("status %d: error echoed the upstream body: %v", status, err)
		}
	}
}

// TestRedirectIsRefused proves a 302 cannot move the client off the allow-listed
// path or replay the Authorization header to another host.
func TestRedirectIsRefused(t *testing.T) {
	env := newTestEnv(t)
	env.mock.Handle("servers/"+env.fixture.ServerUUID+"/", cloudsigmatest.Redirect("https://evil.example/steal"))
	env.mock.Reset()

	_, err := env.client.GetServer(context.Background())
	if err == nil {
		t.Fatal("GetServer = nil error, want the redirect to be refused")
	}
	if !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("error = %v, want ErrPolicyViolation", err)
	}
	for _, req := range env.mock.Requests() {
		if strings.Contains(req.Path, "steal") {
			t.Fatal("the client followed the redirect")
		}
	}
}

// TestMalformedResponseIsRejected covers a body that does not decode and a body
// that decodes to the wrong object.
func TestMalformedResponseIsRejected(t *testing.T) {
	t.Run("not json", func(t *testing.T) {
		env := newTestEnv(t)
		env.mock.Handle("servers/"+env.fixture.ServerUUID+"/", func(w http.ResponseWriter, _ *http.Request) {
			cloudsigmatest.WriteRaw(w, http.StatusOK, "<html>not json</html>")
		})
		_, err := env.client.GetServer(context.Background())
		if !errors.Is(err, ErrMalformedResponse) {
			t.Fatalf("error = %v, want ErrMalformedResponse", err)
		}
	})

	t.Run("empty body", func(t *testing.T) {
		env := newTestEnv(t)
		env.mock.Handle("servers/"+env.fixture.ServerUUID+"/", func(w http.ResponseWriter, _ *http.Request) {
			cloudsigmatest.WriteRaw(w, http.StatusOK, "")
		})
		_, err := env.client.GetServer(context.Background())
		if !errors.Is(err, ErrMalformedResponse) {
			t.Fatalf("error = %v, want ErrMalformedResponse", err)
		}
	})

	t.Run("wrong uuid", func(t *testing.T) {
		env := newTestEnv(t)
		env.mock.HandleJSON("servers/"+env.fixture.ServerUUID+"/", map[string]any{
			"uuid": env.fixture.OtherServerUUID,
			"name": "someone-else",
		})
		_, err := env.client.GetServer(context.Background())
		if !errors.Is(err, ErrMalformedResponse) {
			t.Fatalf("error = %v, want ErrMalformedResponse", err)
		}
	})

	t.Run("listing without objects", func(t *testing.T) {
		env := newTestEnv(t)
		env.mock.HandleJSON("ips/detail/", map[string]any{"meta": map[string]any{"total_count": 0}})
		_, err := env.client.ListIPsDetail(context.Background())
		if !errors.Is(err, ErrMalformedResponse) {
			t.Fatalf("error = %v, want ErrMalformedResponse", err)
		}
	})
}

// TestOversizedResponseIsRejected proves the body cap is enforced rather than
// silently truncating into a decode.
func TestOversizedResponseIsRejected(t *testing.T) {
	mock := cloudsigmatest.New()
	t.Cleanup(mock.Close)
	fixture := cloudsigmatest.DefaultFixture()
	// A body larger than the configured cap.
	mock.Handle("servers/"+fixture.ServerUUID+"/", func(w http.ResponseWriter, _ *http.Request) {
		cloudsigmatest.WriteRaw(w, http.StatusOK, `{"uuid":"`+fixture.ServerUUID+`","name":"`+strings.Repeat("x", 4096)+`"}`)
	})

	credential, err := NewCredential(fixture.CredentialEmail, fixture.CredentialPassword)
	if err != nil {
		t.Fatalf("NewCredential: %v", err)
	}
	client, err := NewClient(Config{
		Resolver:          StaticCredentialResolver{Ref: "clark", Credential: credential},
		BaseURL:           mock.APIBase,
		AllowLoopbackHTTP: true,
		MaxResponseBytes:  256,
	}, validBinding())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = client.GetServer(context.Background())
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("error = %v, want ErrResponseTooLarge", err)
	}
}

// TestTimeoutIsClassified proves a slow upstream yields a timeout rather than a
// hang or a generic network error.
func TestTimeoutIsClassified(t *testing.T) {
	mock := cloudsigmatest.New()
	t.Cleanup(mock.Close)
	fixture := cloudsigmatest.DefaultFixture()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	mock.Handle("servers/"+fixture.ServerUUID+"/", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusGatewayTimeout)
	})

	credential, err := NewCredential(fixture.CredentialEmail, fixture.CredentialPassword)
	if err != nil {
		t.Fatalf("NewCredential: %v", err)
	}
	client, err := NewClient(Config{
		Resolver:          StaticCredentialResolver{Ref: "clark", Credential: credential},
		BaseURL:           mock.APIBase,
		AllowLoopbackHTTP: true,
		Timeout:           50 * time.Millisecond,
	}, validBinding())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = client.GetServer(context.Background())
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("error = %v, want ErrTimeout", err)
	}
}

// TestUpstreamServerErrorIsClassified covers 5xx and rate limiting.
func TestUpstreamServerErrorIsClassified(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusTooManyRequests} {
		env := newTestEnv(t)
		env.mock.HandleStatus("servers/"+env.fixture.ServerUUID+"/", status)
		_, err := env.client.GetServer(context.Background())
		if !errors.Is(err, ErrUpstreamError) {
			t.Fatalf("status %d: error = %v, want ErrUpstreamError", status, err)
		}
	}
}

// TestUnresolvableCredentialSendsNoRequest proves the credential is resolved
// before the request is built, so a missing credential never reaches the network.
func TestUnresolvableCredentialSendsNoRequest(t *testing.T) {
	mock := cloudsigmatest.New()
	t.Cleanup(mock.Close)
	fixture := cloudsigmatest.DefaultFixture()
	fixture.Install(mock)

	resolver, err := NewEnvCredentialResolver("clark")
	if err != nil {
		t.Fatalf("NewEnvCredentialResolver: %v", err)
	}
	resolver.LookupEnv = func(string) (string, bool) { return "", false }

	client, err := NewClient(Config{
		Resolver:          resolver,
		BaseURL:           mock.APIBase,
		AllowLoopbackHTTP: true,
	}, validBinding())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := client.GetServer(context.Background()); err == nil {
		t.Fatal("GetServer = nil error, want a credential error")
	}
	if requests := mock.Requests(); len(requests) != 0 {
		t.Fatalf("an unresolvable credential still produced %d request(s)", len(requests))
	}
}

// TestGetIPValidatesTheAddress keeps a caller-supplied address from becoming a
// path segment.
func TestGetIPValidatesTheAddress(t *testing.T) {
	env := newTestEnv(t)
	for _, bad := range []string{"", "not-an-ip", "198.51.100.24/../../user/", "2001:db8::1", "198.51.100.0242"} {
		if _, err := env.client.GetIP(context.Background(), bad); err == nil {
			t.Fatalf("GetIP(%q) = nil error, want rejection", bad)
		}
	}
	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("a rejected address still produced %d request(s)", len(requests))
	}
}

// TestBindingSummaryIsExposedWithoutTheReference checks the client's own
// accessor.
func TestBindingSummaryIsExposedWithoutTheReference(t *testing.T) {
	env := newTestEnv(t)
	summary := env.client.Binding()
	if !summary.CredentialConfigured {
		t.Fatal("summary should report a configured credential")
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("Marshal(summary): %v", err)
	}
	if strings.Contains(string(encoded), "clark") {
		t.Fatalf("serialized summary leaked the credential reference: %s", encoded)
	}
}

// assertNoSecrets fails if any planted sensitive value appears in rendered text.
func assertNoSecrets(t *testing.T, what, rendered string, fixture cloudsigmatest.Fixture) {
	t.Helper()
	for name, secret := range map[string]string{
		"vnc_password":        fixture.VNCPassword,
		"meta secret":         fixture.MetaSecret,
		"credential email":    fixture.CredentialEmail,
		"credential password": fixture.CredentialPassword,
	} {
		if secret != "" && strings.Contains(rendered, secret) {
			t.Fatalf("%s leaked the %s: %s", what, name, rendered)
		}
	}
	for _, field := range []string{"vnc_password", "\"meta\"", "Authorization", "owner", "permissions", "pubkeys"} {
		if strings.Contains(rendered, field) {
			t.Fatalf("%s contains the dropped field %q: %s", what, field, rendered)
		}
	}
}
