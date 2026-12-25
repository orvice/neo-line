package cloudsigma

import (
	"errors"
	"strings"
	"testing"
)

const (
	fixtureServerUUID      = "4e31777b-92b5-4633-9f31-c28443a63cfd"
	fixtureSystemDriveUUID = "39e4c24b-980a-49ce-968c-1f32b124b23f"
	fixtureEphemeralUUID   = "5d73f866-654d-405e-9c0f-4e8f7b2d4001"
)

func validBinding() InstanceBinding {
	return InstanceBinding{
		ServerID:      "srv-1",
		CredentialRef: "clark",
		Region:        RegionClark,
		InstanceUUID:  fixtureServerUUID,
		Enabled:       true,
	}
}

// TestParseRegionAcceptsOnlyClark proves the whitelist is closed: Clark is
// accepted and every other region is refused, including the real CloudSigma
// locations, so a binding cannot be pointed at a different data centre.
func TestParseRegionAcceptsOnlyClark(t *testing.T) {
	region, err := ParseRegion("crk")
	if err != nil {
		t.Fatalf("ParseRegion(crk): %v", err)
	}
	if region != RegionClark {
		t.Fatalf("region = %q, want %q", region, RegionClark)
	}
	// Case and surrounding whitespace are normalized.
	if normalized, err := ParseRegion("  CRK "); err != nil || normalized != RegionClark {
		t.Fatalf("ParseRegion(\"  CRK \") = %q, %v", normalized, err)
	}

	rejected := []string{"", "   ", "zrh", "lvs", "mia", "crk2", "https://crk.cloudsigma.com/", "crk.evil.example", "crk\x00"}
	for _, raw := range rejected {
		if _, err := ParseRegion(raw); err == nil {
			t.Fatalf("ParseRegion(%q) = nil error, want rejection", raw)
		} else if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("ParseRegion(%q) error = %v, want ErrInvalidConfig", raw, err)
		}
	}
}

// TestClarkEndpointIsHTTPSAtTheDocumentedRoot pins the production endpoint.
func TestClarkEndpointIsHTTPSAtTheDocumentedRoot(t *testing.T) {
	root, err := newEndpoint(RegionClark)
	if err != nil {
		t.Fatalf("newEndpoint(crk): %v", err)
	}
	if got := root.root.String(); got != ClarkBaseURL {
		t.Fatalf("Clark root = %q, want %q", got, ClarkBaseURL)
	}
	if root.scheme() != "https" {
		t.Fatalf("scheme = %q, want https", root.scheme())
	}
	if root.host() != "crk.cloudsigma.com" {
		t.Fatalf("host = %q, want crk.cloudsigma.com", root.host())
	}
}

// TestEndpointResolveStaysInsideTheRoot proves a relative path cannot escape the
// API root through a traversal segment.
func TestEndpointResolveStaysInsideTheRoot(t *testing.T) {
	root, err := newEndpoint(RegionClark)
	if err != nil {
		t.Fatalf("newEndpoint: %v", err)
	}
	if _, err := root.resolve("servers/" + fixtureServerUUID + "/"); err != nil {
		t.Fatalf("resolve(server): %v", err)
	}
	escapes := []string{
		"../user/",
		"../../api/",
		"/user/",
		"//evil.example/api/2.0/servers/",
		"https://evil.example/api/2.0/servers/",
		"servers/../../user/",
	}
	for _, relative := range escapes {
		if _, err := root.resolve(relative); err == nil {
			t.Fatalf("resolve(%q) = nil error, want a policy violation", relative)
		}
	}
}

// TestInstanceBindingValidateAcceptsACompleteBinding covers the happy path.
func TestInstanceBindingValidateAcceptsACompleteBinding(t *testing.T) {
	if err := validBinding().Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// TestInstanceBindingValidateRejectsEachViolation walks the D2 boundary: no
// plaintext credential, no arbitrary URL, no non-Clark region, and no
// malformed identifier can be expressed by a binding.
func TestInstanceBindingValidateRejectsEachViolation(t *testing.T) {
	cases := map[string]func(*InstanceBinding){
		"empty server id":     func(b *InstanceBinding) { b.ServerID = "" },
		"empty credential":    func(b *InstanceBinding) { b.CredentialRef = "" },
		"plaintext cred ref":  func(b *InstanceBinding) { b.CredentialRef = "ops@example.com:password" },
		"url credential ref":  func(b *InstanceBinding) { b.CredentialRef = "https://crk.cloudsigma.com/" },
		"unknown region":      func(b *InstanceBinding) { b.Region = "zrh" },
		"empty region":        func(b *InstanceBinding) { b.Region = "" },
		"uuid with path":      func(b *InstanceBinding) { b.InstanceUUID = "../../user/" },
		"uuid with query":     func(b *InstanceBinding) { b.InstanceUUID = fixtureServerUUID + "?limit=0" },
		"short uuid":          func(b *InstanceBinding) { b.InstanceUUID = "4e31777b" },
		"bad expected ipv4":   func(b *InstanceBinding) { b.ExpectedPublicIPv4 = "not-an-ip" },
		"ipv6 expected value": func(b *InstanceBinding) { b.ExpectedPublicIPv4 = "2001:db8::1" },
	}
	for name, mutate := range cases {
		binding := validBinding()
		mutate(&binding)
		if err := binding.Validate(); err == nil {
			t.Fatalf("%s: Validate() = nil error, want rejection", name)
		} else if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("%s: error = %v, want ErrInvalidConfig", name, err)
		}
	}
}

// TestBindingSummaryOmitsTheCredentialReference proves the serializable view
// cannot be used to enumerate or guess protected references.
func TestBindingSummaryOmitsTheCredentialReference(t *testing.T) {
	binding := validBinding()
	binding.ExpectedPublicIPv4 = "198.51.100.24"
	summary := binding.Summary()
	if summary.CredentialConfigured != true {
		t.Fatal("summary should report that a credential is configured")
	}
	if summary.ServerID != binding.ServerID || summary.Region != string(RegionClark) {
		t.Fatalf("summary lost identifying fields: %+v", summary)
	}
	if strings.Contains(binding.String(), binding.CredentialRef) {
		t.Fatal("binding String() leaked the credential reference")
	}
	if strings.Contains(binding.GoString(), binding.CredentialRef) {
		t.Fatal("binding GoString() leaked the credential reference")
	}
}

// TestNewClientRejectsUnsafeConfiguration covers the constructor guards: a
// disabled binding, a missing resolver, and a non-whitelisted region never
// produce a usable client.
func TestNewClientRejectsUnsafeConfiguration(t *testing.T) {
	resolver := StaticCredentialResolver{}
	credential, err := NewCredential("ops@example.com", "secret")
	if err != nil {
		t.Fatalf("NewCredential: %v", err)
	}
	resolver = StaticCredentialResolver{Ref: "clark", Credential: credential}

	cases := map[string]struct {
		cfg    Config
		mutate func(*InstanceBinding)
	}{
		"no resolver":        {cfg: Config{}, mutate: func(*InstanceBinding) {}},
		"disabled binding":   {cfg: Config{Resolver: resolver}, mutate: func(b *InstanceBinding) { b.Enabled = false }},
		"invalid region":     {cfg: Config{Resolver: resolver}, mutate: func(b *InstanceBinding) { b.Region = "zrh" }},
		"invalid credential": {cfg: Config{Resolver: resolver}, mutate: func(b *InstanceBinding) { b.CredentialRef = "ENV:prod" }},
	}
	for name, tc := range cases {
		binding := validBinding()
		tc.mutate(&binding)
		if _, err := NewClient(tc.cfg, binding); err == nil {
			t.Fatalf("%s: NewClient = nil error, want rejection", name)
		}
	}
}

// TestLoopbackOverrideIsRefusedForNonLoopbackHosts proves the test-only escape
// hatch cannot be turned into a way to reach a real supplier over plain HTTP.
func TestLoopbackOverrideIsRefusedForNonLoopbackHosts(t *testing.T) {
	credential, err := NewCredential("ops@example.com", "secret")
	if err != nil {
		t.Fatalf("NewCredential: %v", err)
	}
	resolver := StaticCredentialResolver{Ref: "clark", Credential: credential}

	rejected := []Config{
		// Override without opting in.
		{Resolver: resolver, BaseURL: "http://127.0.0.1:1234/api/2.0/"},
		// Opted in, but the host is not loopback.
		{Resolver: resolver, BaseURL: "http://crk.cloudsigma.com/api/2.0/", AllowLoopbackHTTP: true},
		// Opted in, but plain HTTP to the real supplier.
		{Resolver: resolver, BaseURL: "http://198.51.100.7/api/2.0/", AllowLoopbackHTTP: true},
		// Opted in and loopback, but https: the mock override is http-only.
		{Resolver: resolver, BaseURL: "https://127.0.0.1:1234/api/2.0/", AllowLoopbackHTTP: true},
		// Opted in and loopback, but carrying inline credentials.
		{Resolver: resolver, BaseURL: "http://user:pass@127.0.0.1:1234/api/2.0/", AllowLoopbackHTTP: true},
		// Opted in and loopback, but carrying a query.
		{Resolver: resolver, BaseURL: "http://127.0.0.1:1234/api/2.0/?debug=1", AllowLoopbackHTTP: true},
		// Opted in and loopback, but the region is still not whitelisted.
		{Resolver: resolver, BaseURL: "http://127.0.0.1:1234/api/2.0/", AllowLoopbackHTTP: true},
	}
	for i, cfg := range rejected {
		binding := validBinding()
		if i == len(rejected)-1 {
			binding.Region = "zrh"
		}
		if _, err := NewClient(cfg, binding); err == nil {
			t.Fatalf("case %d: NewClient = nil error, want rejection for %q", i, cfg.BaseURL)
		}
	}
}

// TestSupportedRegionsIsClarkOnly keeps the exported list aligned with the table.
func TestSupportedRegionsIsClarkOnly(t *testing.T) {
	regions := SupportedRegions()
	if len(regions) != 1 || regions[0] != string(RegionClark) {
		t.Fatalf("SupportedRegions() = %v, want [crk]", regions)
	}
}
