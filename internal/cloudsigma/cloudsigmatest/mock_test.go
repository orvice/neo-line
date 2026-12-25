package cloudsigmatest

import (
	"net/http"
	"strings"
	"testing"
)

// TestNewStartsALoopbackServer proves the mock binds a loopback address and
// exposes both the base URL and the API root in the documented shape.
func TestNewStartsALoopbackServer(t *testing.T) {
	server := New()
	defer server.Close()

	if !strings.HasPrefix(server.URL, "http://127.0.0.1:") {
		t.Fatalf("URL = %q, want a loopback origin", server.URL)
	}
	if server.APIBase != server.URL+"/api/2.0/" {
		t.Fatalf("APIBase = %q, want the API root under URL", server.APIBase)
	}
}

// TestRecorderCapturesEveryRequestInOrder proves the audit trail a zero-write
// assertion depends on actually records what arrived.
func TestRecorderCapturesEveryRequestInOrder(t *testing.T) {
	server := New()
	defer server.Close()
	server.HandleStatus("servers/x/", http.StatusOK)

	for _, path := range []string{"servers/x/", "ips/detail/"} {
		resp, err := http.Get(server.APIBase + path)
		if err != nil {
			t.Fatalf("Get(%s): %v", path, err)
		}
		_ = resp.Body.Close()
	}

	requests := server.Requests()
	if len(requests) != 2 {
		t.Fatalf("recorded %d requests, want 2", len(requests))
	}
	if requests[0].Path != "servers/x/" || requests[1].Path != "ips/detail/" {
		t.Fatalf("recorded paths out of order: %v", server.Paths())
	}
	if requests[1].Method != http.MethodGet {
		t.Fatalf("recorded method = %q, want GET", requests[1].Method)
	}
}

// TestRecorderHidesAuthorizationByDefault proves a failing assertion cannot
// print a credential through the recorder.
func TestRecorderHidesAuthorizationByDefault(t *testing.T) {
	server := New()
	defer server.Close()

	req, err := http.NewRequest(http.MethodGet, server.APIBase+"ips/detail/", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.SetBasicAuth("user@example.com", "super-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	_ = resp.Body.Close()

	requests := server.Requests()
	if len(requests) != 1 {
		t.Fatalf("recorded %d requests, want 1", len(requests))
	}
	if !requests[0].HasAuth {
		t.Fatal("HasAuth should be true")
	}
	if requests[0].Authorization != "" {
		t.Fatalf("the recorder kept the raw header by default: %q", requests[0].Authorization)
	}

	server.Reset()
	server.RecordAuthorization(true)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	_ = resp.Body.Close()
	if got := server.Requests()[0].Authorization; !strings.HasPrefix(got, "Basic ") {
		t.Fatalf("opt-in recording did not keep the header: %q", got)
	}
}

// TestRecorderCountsWritesAndResetClearsThem keeps the zero-write helper honest.
func TestRecorderCountsWritesAndResetClearsThem(t *testing.T) {
	server := New()
	defer server.Close()

	resp, err := http.Post(server.APIBase+"servers/x/action/", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	_ = resp.Body.Close()
	if got := server.WriteRequestCount(); got != 1 {
		t.Fatalf("WriteRequestCount() = %d, want 1", got)
	}

	server.Reset()
	if got := server.WriteRequestCount(); got != 0 {
		t.Fatalf("WriteRequestCount() after Reset = %d, want 0", got)
	}
	if len(server.Requests()) != 0 {
		t.Fatal("Reset left recorded requests behind")
	}
}

// TestUnregisteredPathUsesTheDefaultStatus proves a scenario can simulate a
// region that does not serve an endpoint.
func TestUnregisteredPathUsesTheDefaultStatus(t *testing.T) {
	server := New()
	defer server.Close()

	resp, err := http.Get(server.APIBase + "drives/detail/")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 by default", resp.StatusCode)
	}

	server.SetDefaultStatus(http.StatusMethodNotAllowed)
	resp, err = http.Get(server.APIBase + "drives/detail/")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want the configured default", resp.StatusCode)
	}
}

// TestDefaultFixtureIsSelfConsistent keeps the shared fixture usable by later
// stages: the server references both drives, the listing contains the dynamic
// address, and the static address belongs to another instance.
func TestDefaultFixtureIsSelfConsistent(t *testing.T) {
	fixture := DefaultFixture()
	if fixture.ServerUUID == fixture.OtherServerUUID {
		t.Fatal("the bound instance and the other instance must differ")
	}
	if fixture.SystemDriveUUID == fixture.EphemeralDriveUUID {
		t.Fatal("the two drives must differ")
	}
	if fixture.VNCPassword == "" || fixture.MetaSecret == "" {
		t.Fatal("the fixture must plant sensitive values so redaction is testable")
	}

	server := fixture.ServerDetail()
	if server["uuid"] != fixture.ServerUUID {
		t.Fatal("the server detail uuid does not match the fixture")
	}
	if server["vnc_password"] != fixture.VNCPassword {
		t.Fatal("the server detail lost the planted vnc_password")
	}

	detail := fixture.IPDetail(fixture.DynamicIP)
	if detail == nil {
		t.Fatal("the dynamic address is missing from the listing")
	}
	if detail["server"] == nil {
		t.Fatal("the dynamic address should be attached to the bound instance")
	}
	if fixture.IPDetail(fixture.StaticIP) == nil {
		t.Fatal("the static address is missing from the listing")
	}
	if fixture.IPDetail("192.0.2.250") != nil {
		t.Fatal("IPDetail returned an object for an address not in the fixture")
	}
}

// TestInstallRegistersEveryFixtureRoute proves a client bound to the fixture can
// read every unconditional endpoint and the two conditional ones it owns.
func TestInstallRegistersEveryFixtureRoute(t *testing.T) {
	server := New()
	defer server.Close()
	fixture := DefaultFixture()
	fixture.Install(server)

	paths := []string{
		"servers/" + fixture.ServerUUID + "/",
		"ips/detail/",
		"ips/" + fixture.DynamicIP + "/",
		"drives/" + fixture.SystemDriveUUID + "/",
		"drives/" + fixture.EphemeralDriveUUID + "/",
		"subscriptions/" + fixture.IPSubscriptionID + "/",
	}
	for _, path := range paths {
		resp, err := http.Get(server.APIBase + path)
		if err != nil {
			t.Fatalf("Get(%s): %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, resp.StatusCode)
		}
	}
}
