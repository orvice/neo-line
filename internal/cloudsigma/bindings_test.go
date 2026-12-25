package cloudsigma

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/orvice/neo-line/internal/cloudsigma/cloudsigmatest"
)

// newResolver builds an env resolver with the given references and a lookup that
// answers for every one of them, so a test can focus on the binding rules rather
// than credential plumbing.
func newResolver(t *testing.T, refs ...string) *EnvCredentialResolver {
	t.Helper()
	resolver, err := NewEnvCredentialResolver(refs...)
	if err != nil {
		t.Fatalf("NewEnvCredentialResolver: %v", err)
	}
	resolver.LookupEnv = func(key string) (string, bool) {
		switch {
		case strings.HasSuffix(key, "_EMAIL"):
			return "fictional@example.com", true
		case strings.HasSuffix(key, "_PASSWORD"):
			return "fictional-password", true
		default:
			return "", false
		}
	}
	return resolver
}

const validBindingsYAML = `
bindings:
  - server_id: "srv-1"
    region: "crk"
    instance_uuid: "4e31777b-92b5-4633-9f31-c28443a63cfd"
    credential_ref: "clark"
    expected_public_ipv4: "198.51.100.24"
    enabled: true
`

// TestRegistryLoadsAValidBinding covers the happy path.
func TestRegistryLoadsAValidBinding(t *testing.T) {
	registry, err := ParseRegistry([]byte(validBindingsYAML), RegistryOptions{Resolver: newResolver(t, "clark")})
	if err != nil {
		t.Fatalf("ParseRegistry: %v", err)
	}
	if !registry.Enabled() {
		t.Fatal("Enabled() = false for a registry with one binding")
	}
	if ids := registry.ServerIDs(); len(ids) != 1 || ids[0] != "srv-1" {
		t.Fatalf("ServerIDs() = %v, want [srv-1]", ids)
	}
	service, err := registry.Service("srv-1")
	if err != nil {
		t.Fatalf("Service(srv-1): %v", err)
	}
	if service == nil {
		t.Fatal("Service returned nil for a bound server")
	}
}

// TestEmptyPathDisablesTheFeature proves the default is off.
func TestEmptyPathDisablesTheFeature(t *testing.T) {
	registry, err := LoadRegistry("", RegistryOptions{})
	if err != nil {
		t.Fatalf("LoadRegistry(\"\"): %v", err)
	}
	if registry.Enabled() {
		t.Fatal("an empty path must leave the feature disabled")
	}
	if _, err := registry.Service("srv-1"); !errors.Is(err, ErrBindingsDisabled) {
		t.Fatalf("Service error = %v, want ErrBindingsDisabled", err)
	}
	if ids := registry.ServerIDs(); len(ids) != 0 {
		t.Fatalf("ServerIDs() = %v, want none", ids)
	}
}

// TestRegistryRejectsIllegalRegions proves only the whitelisted region loads.
func TestRegistryRejectsIllegalRegions(t *testing.T) {
	for _, region := range []string{"zrh", "lvs", "", "https://crk.cloudsigma.com/"} {
		yaml := strings.Replace(validBindingsYAML, `region: "crk"`, `region: "`+region+`"`, 1)
		_, err := ParseRegistry([]byte(yaml), RegistryOptions{Resolver: newResolver(t, "clark")})
		if err == nil {
			t.Fatalf("region %q was accepted", region)
		}
	}
}

// TestRegistryRejectsUnknownOrEmptyCredentialRef proves a reference must be
// registered with the resolver before a binding can load.
func TestRegistryRejectsUnknownOrEmptyCredentialRef(t *testing.T) {
	unknown := strings.Replace(validBindingsYAML, `credential_ref: "clark"`, `credential_ref: "other"`, 1)
	if _, err := ParseRegistry([]byte(unknown), RegistryOptions{Resolver: newResolver(t, "clark")}); err == nil {
		t.Fatal("an unregistered credential_ref was accepted")
	}

	empty := strings.Replace(validBindingsYAML, `credential_ref: "clark"`, `credential_ref: ""`, 1)
	if _, err := ParseRegistry([]byte(empty), RegistryOptions{Resolver: newResolver(t, "clark")}); err == nil {
		t.Fatal("an empty credential_ref was accepted")
	}
}

// TestRegistryRejectsDuplicateServerID proves two entries cannot claim one server.
func TestRegistryRejectsDuplicateServerID(t *testing.T) {
	duplicated := validBindingsYAML + `
  - server_id: "srv-1"
    region: "crk"
    instance_uuid: "9c1de2b0-4f7a-4a1c-9f3e-2b6d5a7c8e10"
    credential_ref: "clark"
    enabled: true
`
	_, err := ParseRegistry([]byte(duplicated), RegistryOptions{Resolver: newResolver(t, "clark")})
	if err == nil {
		t.Fatal("a duplicate server_id was accepted")
	}
	if !strings.Contains(err.Error(), "duplicate server_id") {
		t.Fatalf("error = %v, want a duplicate server_id message", err)
	}
}

// TestRegistryRejectsAPlaintextCredentialField is the core config-safety test: a
// hand-written file that tries to supply a credential must fail to load rather than
// have the value silently ignored.
func TestRegistryRejectsAPlaintextCredentialField(t *testing.T) {
	cases := map[string]string{
		"password": `password: "hunter2"`,
		"api key":  `api_key: "secret-key"`,
		"username": `username: "ops@example.com"`,
	}
	for name, extra := range cases {
		// Insert the illegal key into the binding entry.
		yaml := strings.Replace(validBindingsYAML,
			`    enabled: true`,
			"    "+extra+"\n    enabled: true", 1)
		_, err := ParseRegistry([]byte(yaml), RegistryOptions{Resolver: newResolver(t, "clark")})
		if err == nil {
			t.Fatalf("%s: a binding carrying %s was accepted", name, extra)
		}
		// The value must never be echoed in the error.
		if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "secret-key") ||
			strings.Contains(err.Error(), "ops@example.com") {
			t.Fatalf("%s: the error echoed the illegal value: %v", name, err)
		}
	}
}

// TestRegistryRejectsACustomAPIURL proves a binding cannot point the client at
// another host.
func TestRegistryRejectsACustomAPIURL(t *testing.T) {
	cases := map[string]string{
		"api_url":  `api_url: "https://evil.example/api/2.0/"`,
		"base_url": `base_url: "http://127.0.0.1:9999/"`,
		"endpoint": `endpoint: "https://crk.cloudsigma.com.evil.example/"`,
	}
	for name, extra := range cases {
		yaml := strings.Replace(validBindingsYAML,
			`    enabled: true`,
			"    "+extra+"\n    enabled: true", 1)
		_, err := ParseRegistry([]byte(yaml), RegistryOptions{Resolver: newResolver(t, "clark")})
		if err == nil {
			t.Fatalf("%s: a binding carrying %s was accepted", name, extra)
		}
		if strings.Contains(err.Error(), "evil.example") {
			t.Fatalf("%s: the error echoed the URL: %v", name, err)
		}
	}
}

// TestRegistryRejectsATopLevelCredentialsBlock proves the strict decoder also
// guards the document root.
func TestRegistryRejectsATopLevelCredentialsBlock(t *testing.T) {
	yaml := validBindingsYAML + `
credentials:
  clark:
    email: "ops@example.com"
    password: "hunter2"
`
	_, err := ParseRegistry([]byte(yaml), RegistryOptions{Resolver: newResolver(t, "clark")})
	if err == nil {
		t.Fatal("a top-level credentials block was accepted")
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("the error echoed the credential: %v", err)
	}
}

// TestRegistryKeepsDisabledBindingsInert proves the enabled: false semantics:
// the entry is still fully validated, but it never becomes reachable, and a file
// with only disabled entries leaves the whole feature off.
func TestRegistryKeepsDisabledBindingsInert(t *testing.T) {
	yaml := strings.Replace(validBindingsYAML, `enabled: true`, `enabled: false`, 1)
	registry, err := ParseRegistry([]byte(yaml), RegistryOptions{Resolver: newResolver(t, "clark")})
	if err != nil {
		t.Fatalf("a disabled binding must load, not fail: %v", err)
	}
	// The parked entry is recorded for diagnostics but is not served. With no
	// enabled binding left, the registry reports the feature as unconfigured, which
	// the transport layers turn into "no route / tool not registered" — the same
	// refusal a fully absent configuration produces.
	if _, err := registry.Service("srv-1"); !errors.Is(err, ErrBindingsDisabled) && !errors.Is(err, ErrUnboundInstance) {
		t.Fatalf("Service(disabled) error = %v, want a refusal", err)
	}
	if ids := registry.ServerIDs(); len(ids) != 0 {
		t.Fatalf("ServerIDs() = %v, want none: a disabled binding must not be served", ids)
	}
	if registry.Enabled() {
		t.Fatal("a registry with only disabled bindings must report disabled")
	}
	summaries := registry.Summaries()
	if len(summaries) != 1 || summaries[0].Enabled {
		t.Fatalf("Summaries() = %+v, want the parked entry with Enabled=false", summaries)
	}

	// An omitted flag is also disabled, and also loads.
	omitted := strings.Replace(validBindingsYAML, "    enabled: true\n", "", 1)
	registry, err = ParseRegistry([]byte(omitted), RegistryOptions{Resolver: newResolver(t, "clark")})
	if err != nil {
		t.Fatalf("a binding without enabled must load as disabled: %v", err)
	}
	if registry.Enabled() {
		t.Fatal("a binding without enabled: true must not be served")
	}
}

// TestDisabledBindingStillFailsStaticValidation proves a parked entry is not a
// place to hide a defect: every static check still runs.
func TestDisabledBindingStillFailsStaticValidation(t *testing.T) {
	disabled := strings.Replace(validBindingsYAML, `enabled: true`, `enabled: false`, 1)

	cases := map[string]string{
		"illegal region":   strings.Replace(disabled, `region: "crk"`, `region: "zrh"`, 1),
		"empty credential": strings.Replace(disabled, `credential_ref: "clark"`, `credential_ref: ""`, 1),
		"unknown credential": strings.Replace(disabled, `credential_ref: "clark"`,
			`credential_ref: "other"`, 1),
		"malformed uuid": strings.Replace(disabled,
			`instance_uuid: "4e31777b-92b5-4633-9f31-c28443a63cfd"`,
			`instance_uuid: "not-a-uuid"`, 1),
		"malformed expected address": strings.Replace(disabled,
			`expected_public_ipv4: "198.51.100.24"`,
			`expected_public_ipv4: "nope"`, 1),
		"plaintext credential": strings.Replace(disabled, `    enabled: false`,
			"    password: \"hunter2\"\n    enabled: false", 1),
		"custom url": strings.Replace(disabled, `    enabled: false`,
			"    api_url: \"https://evil.example/\"\n    enabled: false", 1),
	}
	for name, yaml := range cases {
		_, err := ParseRegistry([]byte(yaml), RegistryOptions{Resolver: newResolver(t, "clark")})
		if err == nil {
			t.Fatalf("%s: a disabled binding skipped static validation", name)
		}
		if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "evil.example") {
			t.Fatalf("%s: the error echoed the illegal value: %v", name, err)
		}
	}
}

// TestDuplicateServerIDIsDetectedAcrossDisabledEntries proves duplicate detection
// covers parked entries too, so a file cannot declare the same server twice.
func TestDuplicateServerIDIsDetectedAcrossDisabledEntries(t *testing.T) {
	content := `
bindings:
  - server_id: "srv-1"
    region: "crk"
    instance_uuid: "4e31777b-92b5-4633-9f31-c28443a63cfd"
    credential_ref: "clark"
    enabled: true
  - server_id: "srv-1"
    region: "crk"
    instance_uuid: "9c1de2b0-4f7a-4a1c-9f3e-2b6d5a7c8e10"
    credential_ref: "clark"
    enabled: false
`
	if _, err := ParseRegistry([]byte(content), RegistryOptions{Resolver: newResolver(t, "clark")}); err == nil {
		t.Fatal("a duplicate server_id across enabled and disabled entries was accepted")
	}
}

// TestRegistryRejectsAnEmptyOrMissingBindingsList covers the empty-document cases.
func TestRegistryRejectsAnEmptyOrMissingBindingsList(t *testing.T) {
	for name, yaml := range map[string]string{
		"empty document": "",
		"no bindings":    "bindings: []",
		"blank":          "   \n",
	} {
		if _, err := ParseRegistry([]byte(yaml), RegistryOptions{Resolver: newResolver(t, "clark")}); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
}

// TestRegistryRequiresAResolver proves a binding file cannot be loaded without a
// way to resolve its references.
func TestRegistryRequiresAResolver(t *testing.T) {
	if _, err := ParseRegistry([]byte(validBindingsYAML), RegistryOptions{}); err == nil {
		t.Fatal("expected an error when no resolver is supplied")
	}
}

// TestRegistryRejectsAMalformedInstanceUUID proves the uuid is validated.
func TestRegistryRejectsAMalformedInstanceUUID(t *testing.T) {
	for _, uuid := range []string{"", "not-a-uuid", "../../user/"} {
		yaml := strings.Replace(validBindingsYAML,
			`instance_uuid: "4e31777b-92b5-4633-9f31-c28443a63cfd"`,
			`instance_uuid: "`+uuid+`"`, 1)
		if _, err := ParseRegistry([]byte(yaml), RegistryOptions{Resolver: newResolver(t, "clark")}); err == nil {
			t.Fatalf("instance_uuid %q was accepted", uuid)
		}
	}
}

// TestRegistryRejectsAMalformedExpectedAddress proves the optional pin is validated.
func TestRegistryRejectsAMalformedExpectedAddress(t *testing.T) {
	yaml := strings.Replace(validBindingsYAML,
		`expected_public_ipv4: "198.51.100.24"`,
		`expected_public_ipv4: "not-an-address"`, 1)
	if _, err := ParseRegistry([]byte(yaml), RegistryOptions{Resolver: newResolver(t, "clark")}); err == nil {
		t.Fatal("a malformed expected_public_ipv4 was accepted")
	}
}

// TestRegistryRefusesUnknownServerIDsWithoutAnUpstreamRequest is the cross-instance
// guard: only a declared server id resolves, and a miss costs no request.
func TestRegistryRefusesUnknownServerIDsWithoutAnUpstreamRequest(t *testing.T) {
	mock := cloudsigmatest.New()
	t.Cleanup(mock.Close)
	fixture := cloudsigmatest.DefaultFixture()
	fixture.Install(mock)

	registry, err := ParseRegistry([]byte(validBindingsYAML), RegistryOptions{
		Resolver:          newResolver(t, "clark"),
		BaseURL:           mock.APIBase,
		AllowLoopbackHTTP: true,
	})
	if err != nil {
		t.Fatalf("ParseRegistry: %v", err)
	}

	for _, serverID := range []string{"srv-2", "", "  ", "../srv-1", "srv-1-other"} {
		if _, err := registry.Service(serverID); !errors.Is(err, ErrUnboundInstance) {
			t.Fatalf("Service(%q) error = %v, want ErrUnboundInstance", serverID, err)
		}
	}
	if requests := mock.Requests(); len(requests) != 0 {
		t.Fatalf("a refused server id produced %d upstream request(s)", len(requests))
	}
}

// TestRegistryServiceReadsOnlyItsOwnBinding proves the service a registry hands out
// is bound to the declared instance and cannot be redirected.
func TestRegistryServiceReadsOnlyItsOwnBinding(t *testing.T) {
	mock := cloudsigmatest.New()
	t.Cleanup(mock.Close)
	fixture := cloudsigmatest.DefaultFixture()
	fixture.Install(mock)

	registry, err := ParseRegistry([]byte(validBindingsYAML), RegistryOptions{
		Resolver:          newResolver(t, "clark"),
		BaseURL:           mock.APIBase,
		AllowLoopbackHTTP: true,
	})
	if err != nil {
		t.Fatalf("ParseRegistry: %v", err)
	}
	service, err := registry.Service("srv-1")
	if err != nil {
		t.Fatalf("Service: %v", err)
	}
	summary, err := service.GetServer(context.Background())
	if err != nil {
		t.Fatalf("GetServer: %v", err)
	}
	if summary.InstanceUUID != fixture.ServerUUID {
		t.Fatalf("InstanceUUID = %q, want the bound instance", summary.InstanceUUID)
	}
	// The only upstream path touched is the bound instance's own detail.
	for _, path := range mock.Paths() {
		if !strings.HasPrefix(path, "servers/"+fixture.ServerUUID+"/") {
			t.Fatalf("the service read an unexpected path: %s", path)
		}
	}
	if writes := mock.WriteRequestCount(); writes != 0 {
		t.Fatalf("mock received %d write request(s)", writes)
	}
}

// TestRegistrySummariesOmitTheCredentialReference proves the diagnostics view is
// safe to expose.
func TestRegistrySummariesOmitTheCredentialReference(t *testing.T) {
	registry, err := ParseRegistry([]byte(validBindingsYAML), RegistryOptions{Resolver: newResolver(t, "clark")})
	if err != nil {
		t.Fatalf("ParseRegistry: %v", err)
	}
	summaries := registry.Summaries()
	if len(summaries) != 1 {
		t.Fatalf("Summaries() = %v, want one entry", summaries)
	}
	summary := summaries[0]
	if summary.ServerID != "srv-1" || summary.Region != string(RegionClark) {
		t.Fatalf("summary lost its identifiers: %+v", summary)
	}
	if !summary.CredentialConfigured {
		t.Fatal("summary should report that a credential is configured")
	}
	// BindingSummary has no field that can carry the reference.
	if strings.Contains(summary.ServerID+summary.Region+summary.InstanceUUID, "clark") {
		t.Fatal("the summary leaked the credential reference")
	}
}

// TestDeclaredCredentialRefsReadsTheFile proves startup can build a resolver from
// the file alone.
func TestDeclaredCredentialRefsReadsTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bindings.yaml")
	content := `
bindings:
  - server_id: "srv-1"
    region: "crk"
    instance_uuid: "4e31777b-92b5-4633-9f31-c28443a63cfd"
    credential_ref: "clark-prod"
    enabled: true
  - server_id: "srv-2"
    region: "crk"
    instance_uuid: "9c1de2b0-4f7a-4a1c-9f3e-2b6d5a7c8e10"
    credential_ref: "clark-prod"
    enabled: true
  - server_id: "srv-3"
    region: "crk"
    instance_uuid: "5d73f866-654d-405e-9c0f-4e8f7b2d4001"
    credential_ref: "clark-staging"
    enabled: true
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	refs, err := DeclaredCredentialRefs(path)
	if err != nil {
		t.Fatalf("DeclaredCredentialRefs: %v", err)
	}
	if len(refs) != 2 || refs[0] != "clark-prod" || refs[1] != "clark-staging" {
		t.Fatalf("refs = %v, want the two distinct references in sorted order", refs)
	}

	// An empty path declares nothing.
	if refs, err := DeclaredCredentialRefs(""); err != nil || refs != nil {
		t.Fatalf("DeclaredCredentialRefs(\"\") = %v, %v", refs, err)
	}
	// A missing file is an error, not a silent empty set.
	if _, err := DeclaredCredentialRefs(filepath.Join(t.TempDir(), "absent.yaml")); err == nil {
		t.Fatal("expected an error for a missing file")
	}
}

// TestDeclaredCredentialRefsRejectsAnIllegalField proves the reader shares the
// strict decoder, so startup rejects an illegal file before the registry does.
func TestDeclaredCredentialRefsRejectsAnIllegalField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bindings.yaml")
	content := strings.Replace(validBindingsYAML, "    enabled: true", "    password: \"hunter2\"\n    enabled: true", 1)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	_, err := DeclaredCredentialRefs(path)
	if err == nil {
		t.Fatal("expected the illegal field to be rejected")
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("the error echoed the credential: %v", err)
	}
}

// TestRegistryLoadFromDisk covers the file-backed entry point.
func TestRegistryLoadFromDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bindings.yaml")
	if err := os.WriteFile(path, []byte(validBindingsYAML), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	registry, err := LoadRegistry(path, RegistryOptions{Resolver: newResolver(t, "clark")})
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	if !registry.Enabled() {
		t.Fatal("the registry should be enabled")
	}
}

// TestRegistryNilReceiverIsSafe keeps a nil registry from panicking in a handler.
func TestRegistryNilReceiverIsSafe(t *testing.T) {
	var registry *Registry
	if registry.Enabled() {
		t.Fatal("a nil registry must report disabled")
	}
	if _, err := registry.Service("srv-1"); !errors.Is(err, ErrBindingsDisabled) {
		t.Fatalf("nil Service error = %v, want ErrBindingsDisabled", err)
	}
	if summaries := registry.Summaries(); summaries != nil {
		t.Fatalf("nil Summaries() = %v, want nil", summaries)
	}
	if ids := registry.ServerIDs(); ids != nil {
		t.Fatalf("nil ServerIDs() = %v, want nil", ids)
	}
}
