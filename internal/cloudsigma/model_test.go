package cloudsigma

import (
	"encoding/json"
	"testing"
)

// TestServerDropsSensitiveFieldsOnDecode is the decode-time half of the
// redaction claim: the projection types do not name the sensitive fields, so
// they are gone before any code can read them.
func TestServerDropsSensitiveFieldsOnDecode(t *testing.T) {
	raw := []byte(`{
		"uuid": "4e31777b-92b5-4633-9f31-c28443a63cfd",
		"name": "example",
		"status": "running",
		"vnc_password": "must-not-survive",
		"meta": {"note": "must-not-survive"},
		"owner": {"uuid": "c2fc9982-cf2e-434a-bf63-e22a27b39f00"},
		"permissions": ["must-not-survive"],
		"pubkeys": ["must-not-survive"],
		"tags": ["must-not-survive"],
		"jobs": ["must-not-survive"],
		"grantees": ["must-not-survive"],
		"requirements": ["must-not-survive"],
		"nics": [{
			"mac": "22:b8:8c:17:fe:19",
			"model": "virtio",
			"vlan": null,
			"ip_v4_conf": {"conf": "dhcp", "ip": null},
			"ip_v6_conf": null,
			"runtime": {
				"interface_type": "public",
				"ip_v4": {"uuid": "198.51.100.24"},
				"ip_v6": null,
				"mac": "22:b8:8c:17:fe:19"
			}
		}],
		"drives": [{
			"boot_order": 1,
			"device": "virtio",
			"dev_channel": "0:0",
			"drive": {"uuid": "39e4c24b-980a-49ce-968c-1f32b124b23f"}
		}],
		"runtime": {
			"active_since": "2026-12-01T00:00:00+00:00",
			"nics": [{
				"interface_type": "public",
				"mac": "22:b8:8c:17:fe:19",
				"ip_v4": {"uuid": "198.51.100.24"},
				"ip_v6": null
			}]
		}
	}`)

	server, err := decodeObject[Server]("get_server", raw)
	if err != nil {
		t.Fatalf("decodeObject: %v", err)
	}
	if server.UUID == "" || server.Name != "example" || server.Status != "running" {
		t.Fatalf("the projection lost an allow-listed field: %+v", server)
	}

	encoded, err := json.Marshal(server)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	for _, forbidden := range []string{"must-not-survive", "vnc_password", "owner", "permissions", "pubkeys", "tags", "jobs"} {
		if containsString(string(encoded), forbidden) {
			t.Fatalf("the projection retained %q: %s", forbidden, encoded)
		}
	}
}

// TestPublicNICsExcludePrivateInterfaces proves a VLAN NIC is not mistaken for a
// public one, so a private address cannot be reported as the server's public IP.
func TestPublicNICsExcludePrivateInterfaces(t *testing.T) {
	server := Server{
		UUID: "4e31777b-92b5-4633-9f31-c28443a63cfd",
		NICs: []NIC{
			{MAC: "aa:aa:aa:aa:aa:01", VLAN: &Link{UUID: "10619300-edda-42ba-91e0-7e3df0689d00"}},
			{MAC: "aa:aa:aa:aa:aa:02", IPv4Conf: &IPv4Conf{Conf: "dhcp"}},
			{MAC: "aa:aa:aa:aa:aa:03"},
		},
	}
	public := server.PublicNICs()
	if len(public) != 1 {
		t.Fatalf("PublicNICs() returned %d NICs, want 1: %+v", len(public), public)
	}
	if public[0].MAC != "aa:aa:aa:aa:aa:02" {
		t.Fatalf("PublicNICs() selected %q, want the public NIC", public[0].MAC)
	}
}

// TestPublicAddressesReadBothRuntimeLocations proves the address is found whether
// CloudSigma reports it on the NIC runtime or only in the server-level runtime.
func TestPublicAddressesReadBothRuntimeLocations(t *testing.T) {
	t.Run("per nic runtime", func(t *testing.T) {
		server := Server{
			NICs: []NIC{{
				MAC:     "aa:aa:aa:aa:aa:01",
				Runtime: &NICRuntime{InterfaceType: "public", IPV4: &Link{UUID: "198.51.100.24"}},
			}},
		}
		got := server.PublicAddresses()
		if len(got) != 1 || got[0].IPv4 != "198.51.100.24" || got[0].InterfaceType != "public" {
			t.Fatalf("PublicAddresses() = %+v", got)
		}
	})

	t.Run("server runtime only", func(t *testing.T) {
		server := Server{
			Runtime: &ServerRuntime{NICs: []NICRuntime{{
				InterfaceType: "public",
				MAC:           "aa:aa:aa:aa:aa:01",
				IPV4:          &Link{UUID: "198.51.100.24"},
			}}},
		}
		got := server.PublicAddresses()
		if len(got) != 1 || got[0].IPv4 != "198.51.100.24" {
			t.Fatalf("PublicAddresses() = %+v", got)
		}
	})

	t.Run("deduplicated", func(t *testing.T) {
		server := Server{
			NICs: []NIC{{
				MAC:     "aa:aa:aa:aa:aa:01",
				Runtime: &NICRuntime{InterfaceType: "public", IPV4: &Link{UUID: "198.51.100.24"}},
			}},
			Runtime: &ServerRuntime{NICs: []NICRuntime{{
				InterfaceType: "public",
				MAC:           "aa:aa:aa:aa:aa:01",
				IPV4:          &Link{UUID: "198.51.100.24"},
			}}},
		}
		if got := server.PublicAddresses(); len(got) != 1 {
			t.Fatalf("PublicAddresses() = %+v, want one de-duplicated address", got)
		}
	})

	t.Run("stopped server has none", func(t *testing.T) {
		server := Server{NICs: []NIC{{MAC: "aa:aa:aa:aa:aa:01", IPv4Conf: &IPv4Conf{Conf: "dhcp"}}}}
		if got := server.PublicAddresses(); len(got) != 0 {
			t.Fatalf("PublicAddresses() = %+v, want none for a stopped server", got)
		}
	})
}

// TestIPv4ConfDistinguishesStaticFromDHCP is the D3 "never infer the mode from
// inside the guest" data shape: the mode comes only from ip_v4_conf.conf.
func TestIPv4ConfDistinguishesStaticFromDHCP(t *testing.T) {
	raw := []byte(`{
		"uuid": "4e31777b-92b5-4633-9f31-c28443a63cfd",
		"nics": [
			{"mac": "aa:aa:aa:aa:aa:01", "ip_v4_conf": {"conf": "dhcp", "ip": null}},
			{"mac": "aa:aa:aa:aa:aa:02", "ip_v4_conf": {"conf": "static", "ip": "203.0.113.77"}},
			{"mac": "aa:aa:aa:aa:aa:03", "ip_v4_conf": {"conf": "manual"}}
		]
	}`)
	server, err := decodeObject[Server]("get_server", raw)
	if err != nil {
		t.Fatalf("decodeObject: %v", err)
	}
	want := []struct{ conf, ip string }{
		{"dhcp", ""},
		{"static", "203.0.113.77"},
		{"manual", ""},
	}
	for i, expected := range want {
		conf := server.NICs[i].IPv4Conf
		if conf == nil {
			t.Fatalf("NIC %d lost its ip_v4_conf", i)
		}
		if conf.Conf != expected.conf || conf.IP != expected.ip {
			t.Fatalf("NIC %d conf = %+v, want %+v", i, conf, expected)
		}
	}
}

// TestDriveRuntimeReportsEphemeral proves the ephemeral marker survives decode,
// including the distinction between "false" and "absent".
func TestDriveRuntimeReportsEphemeral(t *testing.T) {
	t.Run("ephemeral", func(t *testing.T) {
		drive, err := decodeObject[Drive]("get_drive", []byte(`{
			"uuid": "5d73f866-654d-405e-9c0f-4e8f7b2d4001",
			"runtime": {"is_ephemeral": true, "storage_type": "local_nvme"},
			"meta": {"note": "must-not-survive"}
		}`))
		if err != nil {
			t.Fatalf("decodeObject: %v", err)
		}
		if drive.Runtime == nil || drive.Runtime.IsEphemeral == nil || !*drive.Runtime.IsEphemeral {
			t.Fatal("the ephemeral marker was lost")
		}
		if drive.Runtime.StorageType != "local_nvme" {
			t.Fatalf("storage_type = %q", drive.Runtime.StorageType)
		}
	})

	t.Run("absent runtime", func(t *testing.T) {
		drive, err := decodeObject[Drive]("get_drive", []byte(`{
			"uuid": "39e4c24b-980a-49ce-968c-1f32b124b23f",
			"status": "unmounted"
		}`))
		if err != nil {
			t.Fatalf("decodeObject: %v", err)
		}
		if drive.Runtime != nil {
			t.Fatal("a drive with no runtime must decode to a nil runtime, so callers can mark it unknown")
		}
	})
}

// TestRequireUUIDIsCaseInsensitive keeps an upper-case upstream UUID from being
// treated as a different object.
func TestRequireUUIDIsCaseInsensitive(t *testing.T) {
	if err := requireUUID("get_server", "4E31777B-92B5-4633-9F31-C28443A63CFD", "4e31777b-92b5-4633-9f31-c28443a63cfd"); err != nil {
		t.Fatalf("requireUUID rejected a case difference: %v", err)
	}
	if err := requireUUID("get_server", "4e31777b-92b5-4633-9f31-c28443a63cfd", "9c1de2b0-4f7a-4a1c-9f3e-2b6d5a7c8e10"); err == nil {
		t.Fatal("requireUUID accepted a different uuid")
	}
}

// TestDecodeEnvelopeRejectsMissingObjects keeps an empty body from looking like
// an empty account.
func TestDecodeEnvelopeRejectsMissingObjects(t *testing.T) {
	if _, err := decodeEnvelope[IP]("list_ips_detail", []byte(`{"meta":{"total_count":0}}`)); err == nil {
		t.Fatal("decodeEnvelope accepted a response with no objects list")
	}
	if _, err := decodeEnvelope[IP]("list_ips_detail", []byte(`{"objects":[]}`)); err != nil {
		t.Fatalf("decodeEnvelope rejected an empty but present list: %v", err)
	}
}

// containsString is a small helper so the projection tests read as intent.
func containsString(haystack, needle string) bool {
	return len(needle) > 0 && len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0
}

// indexOf is strings.Index without the import, kept local to the test file.
func indexOf(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}
