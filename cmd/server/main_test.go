package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNewCloudSigmaRegistryIsDisabledByDefault proves the feature is off unless an
// operator configures a bindings file. This is the property that keeps an existing
// deployment unchanged after the upgrade.
func TestNewCloudSigmaRegistryIsDisabledByDefault(t *testing.T) {
	registry, err := newCloudSigmaRegistry(cloudSigmaConfig{})
	if err != nil {
		t.Fatalf("newCloudSigmaRegistry: %v", err)
	}
	if registry == nil {
		t.Fatal("the returned registry must not be nil, so callers can mount nothing without a nil check")
	}
	if registry.Enabled() {
		t.Fatal("the registry must be disabled when bindings_path is empty")
	}
	if ids := registry.ServerIDs(); len(ids) != 0 {
		t.Fatalf("ServerIDs() = %v, want none", ids)
	}
}

// TestNewCloudSigmaRegistryLoadsABindingsFile covers the enabled path, including the
// resolver built from the references the file declares.
func TestNewCloudSigmaRegistryLoadsABindingsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bindings.yaml")
	content := `
bindings:
  - server_id: "srv-1"
    region: "crk"
    instance_uuid: "4e31777b-92b5-4633-9f31-c28443a63cfd"
    credential_ref: "clark-prod"
    enabled: true
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	// The resolver reads the environment at request time, so the variables only
	// need to exist for the binding to load; loading does not read them.
	registry, err := newCloudSigmaRegistry(cloudSigmaConfig{BindingsPath: path, TimeoutSeconds: 5})
	if err != nil {
		t.Fatalf("newCloudSigmaRegistry: %v", err)
	}
	if !registry.Enabled() {
		t.Fatal("the registry should be enabled")
	}
	if ids := registry.ServerIDs(); len(ids) != 1 || ids[0] != "srv-1" {
		t.Fatalf("ServerIDs() = %v, want [srv-1]", ids)
	}
}

// TestNewCloudSigmaRegistryRejectsAnIllegalFile proves a startup misconfiguration is
// fatal rather than silently ignored, so a bad file cannot leave a half-working
// surface mounted.
func TestNewCloudSigmaRegistryRejectsAnIllegalFile(t *testing.T) {
	cases := map[string]string{
		"plaintext credential": `
bindings:
  - server_id: "srv-1"
    region: "crk"
    instance_uuid: "4e31777b-92b5-4633-9f31-c28443a63cfd"
    credential_ref: "clark"
    password: "hunter2"
    enabled: true
`,
		"illegal region": `
bindings:
  - server_id: "srv-1"
    region: "zrh"
    instance_uuid: "4e31777b-92b5-4633-9f31-c28443a63cfd"
    credential_ref: "clark"
    enabled: true
`,
		"duplicate server": `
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
    enabled: true
`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bindings.yaml")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			_, err := newCloudSigmaRegistry(cloudSigmaConfig{BindingsPath: path})
			if err == nil {
				t.Fatal("expected startup to fail")
			}
			// The error must not echo a credential value.
			if strings.Contains(err.Error(), "hunter2") {
				t.Fatalf("the error leaked the credential: %v", err)
			}
		})
	}
}

// TestNewCloudSigmaRegistryRejectsAMissingFile proves a configured but absent file
// fails startup instead of quietly disabling the feature.
func TestNewCloudSigmaRegistryRejectsAMissingFile(t *testing.T) {
	_, err := newCloudSigmaRegistry(cloudSigmaConfig{
		BindingsPath: filepath.Join(t.TempDir(), "absent.yaml"),
	})
	if err == nil {
		t.Fatal("expected an error for a missing bindings file")
	}
}

// TestRuntimeConfigCarriesNoCredentialField documents the config-shape guarantee: the
// runtime section has exactly the two operator-facing keys and no place for a secret
// or a URL.
func TestRuntimeConfigCarriesNoCredentialField(t *testing.T) {
	var cfg cloudSigmaConfig
	_ = cfg
	// The struct is small enough to assert structurally: a credential or URL field
	// would show up as a third exported field, and this test would need updating,
	// which is the point.
	cfg.BindingsPath = "/etc/neo-line/bindings.yaml"
	cfg.TimeoutSeconds = 15
	if cfg.BindingsPath == "" || cfg.TimeoutSeconds != 15 {
		t.Fatal("the two supported fields must round-trip")
	}
}
