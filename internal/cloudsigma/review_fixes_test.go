package cloudsigma

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/orvice/neo-line/internal/cloudsigma/cloudsigmatest"
)

// This file holds the regression tests for the five blocking findings of the
// round-1 review. Each test names the finding it pins, so a future change that
// reintroduces the defect fails with a message that points at the rule rather than
// at an incidental assertion.

// -----------------------------------------------------------------------------
// Finding 1: a public NIC with no running address must not pass.
// -----------------------------------------------------------------------------

// TestMissingRuntimeAddressIsIncomplete covers both shapes of "configured dhcp but
// no running public IPv4": a running instance whose response omitted the address,
// and a stopped instance that has no runtime at all.
//
// Before the fix, checkIdentity skipped the address comparison because no pin was
// configured, checkAddresses never blocked an empty running set, and
// summarizeSubscriptions reported "absent" for an empty address list. The result
// was a candidate verdict with no address evidence whatsoever.
func TestMissingRuntimeAddressIsIncomplete(t *testing.T) {
	cases := map[string]func(*cloudsigmatest.Fixture){
		"running but runtime address omitted": func(f *cloudsigmatest.Fixture) {
			f.SystemDriveOnly = true
			f.OmitRuntimeIP = true
		},
		"stopped, no runtime block": func(f *cloudsigmatest.Fixture) {
			f.SystemDriveOnly = true
			f.OmitServerRuntime = true
			f.OmitRuntimeIP = true
		},
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			env := newScenarioEnv(t, mutate)
			report := env.evaluator.Evaluate(context.Background())

			if report.ChangeAllowed {
				t.Fatalf("ChangeAllowed = true with no running public IPv4 (verdict %q, reasons %v)",
					report.Verdict, report.Reasons)
			}
			if report.Verdict != VerdictIncomplete {
				t.Fatalf("Verdict = %q, want %q", report.Verdict, VerdictIncomplete)
			}
			if !report.HasBlockingReason(ReasonIncomplete) {
				t.Fatalf("blocking reasons = %v, want incomplete_data", report.BlockingReasons)
			}
			if report.Bound {
				t.Fatal("Bound = true although no running public IPv4 was observed")
			}
			// "absent" would assert the instance holds no subscription, which an
			// empty address list cannot establish.
			if report.SubscriptionStatus != "unknown" {
				t.Fatalf("SubscriptionStatus = %q, want unknown", report.SubscriptionStatus)
			}
			if len(report.Addresses) != 0 {
				t.Fatalf("Addresses = %+v, want none", report.Addresses)
			}
			assertReadOnlyInvariants(t, env, report)
		})
	}
}

// TestMissingRuntimeAddressWithExpectedPinIsAlsoIncomplete proves the pin does not
// change the outcome: without a running address the pin cannot be checked either
// way.
func TestMissingRuntimeAddressWithExpectedPinIsAlsoIncomplete(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.SystemDriveOnly = true
		f.OmitRuntimeIP = true
	})
	// Rebind with a pin so the pin branch also runs.
	client := rebindWithPin(t, env, "198.51.100.24")
	evaluator, err := NewPreflightEvaluator(client)
	if err != nil {
		t.Fatalf("NewPreflightEvaluator: %v", err)
	}
	report := evaluator.Evaluate(context.Background())

	if report.ChangeAllowed {
		t.Fatal("ChangeAllowed = true with a pin but no running address")
	}
	if !report.HasBlockingReason(ReasonIncomplete) {
		t.Fatalf("blocking reasons = %v, want incomplete_data", report.BlockingReasons)
	}
	if report.SubscriptionStatus != "unknown" {
		t.Fatalf("SubscriptionStatus = %q, want unknown", report.SubscriptionStatus)
	}
}

// -----------------------------------------------------------------------------
// Finding 2: multiple public addresses must be detected from either source.
// -----------------------------------------------------------------------------

// TestMultiplePublicAddressesInServerRuntimeOnly pins the shape the old per-NIC
// count missed: two dhcp NICs with no per-NIC runtime, both addresses reported only
// under server.Runtime.NICs.
func TestMultiplePublicAddressesInServerRuntimeOnly(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.SystemDriveOnly = true
		f.RuntimeOnlySecondIPv4 = "192.0.2.44"
	})

	// Confirm the fixture really produces the shape the bug depended on.
	server, err := env.client.GetServer(context.Background())
	if err != nil {
		t.Fatalf("GetServer: %v", err)
	}
	if len(server.PublicNICs()) != 2 {
		t.Fatalf("PublicNICs() = %d, want 2", len(server.PublicNICs()))
	}
	perNICRuntime := 0
	for _, nic := range server.PublicNICs() {
		if nic.Runtime != nil {
			perNICRuntime++
		}
	}
	if perNICRuntime != 0 {
		t.Fatalf("per-NIC runtimes = %d, want 0 so only the server-level runtime carries the addresses", perNICRuntime)
	}
	if got := len(server.PublicAddresses()); got != 2 {
		t.Fatalf("PublicAddresses() = %d, want 2 from the server-level runtime", got)
	}

	report := env.evaluator.Evaluate(context.Background())
	if report.ChangeAllowed {
		t.Fatalf("ChangeAllowed = true with two public addresses (reasons %v)", report.Reasons)
	}
	if report.IdentityVerified {
		t.Fatal("IdentityVerified = true although the target address is ambiguous")
	}
	if !report.HasBlockingReason(ReasonMultiplePublicIPv4) {
		t.Fatalf("blocking reasons = %v, want multiple_public_ipv4", report.BlockingReasons)
	}
	if report.RuntimeIPv4 != "" {
		t.Fatalf("RuntimeIPv4 = %q, want empty when ambiguous", report.RuntimeIPv4)
	}
	assertReadOnlyInvariants(t, env, report)
}

// TestTwoConfiguredPublicNICsAreAmbiguousEvenWithoutRuntime proves the configured
// NIC count alone is enough to block, even when neither address is running.
func TestTwoConfiguredPublicNICsAreAmbiguousEvenWithoutRuntime(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.SystemDriveOnly = true
		f.SecondPublicIPv4 = "192.0.2.44"
		f.OmitRuntimeIP = true
	})
	report := env.evaluator.Evaluate(context.Background())

	if report.ChangeAllowed {
		t.Fatal("ChangeAllowed = true with two configured public NICs")
	}
	if !report.HasBlockingReason(ReasonMultiplePublicIPv4) {
		t.Fatalf("blocking reasons = %v, want multiple_public_ipv4", report.BlockingReasons)
	}
}

// -----------------------------------------------------------------------------
// Finding 3: GetIPInfo must keep the address and never misreport the aggregate.
// -----------------------------------------------------------------------------

// TestGetIPInfoKeepsTheAddressWhenTheSubscriptionIsUnconfirmable pins the defect
// where an unreadable subscription caused the address to be dropped and the
// aggregate to be reported as inactive.
func TestGetIPInfoKeepsTheAddressWhenTheSubscriptionIsUnconfirmable(t *testing.T) {
	for _, status := range []int{http.StatusMethodNotAllowed, http.StatusNotFound, http.StatusNotImplemented} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			env := newStaticScenarioEnv(t, nil)
			// The bound address carries subscription 8110; make it unreadable.
			env.mock.HandleStatus("subscriptions/8110/", status)

			info, err := env.service.GetIPInfo(context.Background())
			if err != nil {
				t.Fatalf("GetIPInfo: %v", err)
			}
			if len(info.Addresses) != 1 {
				t.Fatalf("Addresses = %+v, want the bound address retained", info.Addresses)
			}
			if info.Addresses[0].IPv4 != env.fixture.DynamicIP {
				t.Fatalf("address = %q, want %q", info.Addresses[0].IPv4, env.fixture.DynamicIP)
			}
			if info.PublicIPv4 != env.fixture.DynamicIP {
				t.Fatalf("PublicIPv4 = %q, want the running address", info.PublicIPv4)
			}
			// Unconfirmable is not inactive.
			if info.SubscriptionStatus != "unknown" {
				t.Fatalf("SubscriptionStatus = %q, want unknown", info.SubscriptionStatus)
			}
		})
	}
}

// TestGetIPInfoReportsInactiveOnlyWhenConfirmed proves "inactive" still works when
// every declared subscription was read and none is active.
func TestGetIPInfoReportsInactiveOnlyWhenConfirmed(t *testing.T) {
	env := newStaticScenarioEnv(t, nil)
	env.mock.HandleJSON("subscriptions/8110/", map[string]any{
		"id":                8110,
		"resource":          "ip",
		"status":            "expired",
		"subscribed_object": env.fixture.DynamicIP,
	})

	info, err := env.service.GetIPInfo(context.Background())
	if err != nil {
		t.Fatalf("GetIPInfo: %v", err)
	}
	if info.SubscriptionStatus != "inactive" {
		t.Fatalf("SubscriptionStatus = %q, want inactive for a confirmed non-active subscription", info.SubscriptionStatus)
	}
	if len(info.Addresses) != 1 || !info.Addresses[0].HasSubscription {
		t.Fatalf("Addresses = %+v, want the subscribed address retained", info.Addresses)
	}
}

// TestGetIPInfoReportsUnknownWhenTheAddressIsMissingFromTheListing pins the second
// half of the defect: a running address absent from the listing is not "absent".
func TestGetIPInfoReportsUnknownWhenTheAddressIsMissingFromTheListing(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	// An empty listing: the instance's running address is not in it.
	env.mock.HandleJSON("ips/detail/", map[string]any{
		"meta":    map[string]any{"limit": 0, "offset": 0, "total_count": 0},
		"objects": []any{},
	})

	info, err := env.service.GetIPInfo(context.Background())
	if err != nil {
		t.Fatalf("GetIPInfo: %v", err)
	}
	if info.SubscriptionStatus != "unknown" {
		t.Fatalf("SubscriptionStatus = %q, want unknown when the address is missing from the listing", info.SubscriptionStatus)
	}
	if len(info.Addresses) != 1 || info.Addresses[0].IPv4 != env.fixture.DynamicIP {
		t.Fatalf("Addresses = %+v, want the running address retained", info.Addresses)
	}
	if info.Addresses[0].AttachedToBoundInstance {
		t.Fatal("AttachedToBoundInstance = true for an address the listing did not return")
	}
}

// TestGetIPInfoReportsUnknownWithoutARunningAddress proves a stopped instance does
// not produce "absent".
func TestGetIPInfoReportsUnknownWithoutARunningAddress(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.SystemDriveOnly = true
		f.OmitRuntimeIP = true
	})

	info, err := env.service.GetIPInfo(context.Background())
	if err != nil {
		t.Fatalf("GetIPInfo: %v", err)
	}
	if len(info.Addresses) != 0 {
		t.Fatalf("Addresses = %+v, want none", info.Addresses)
	}
	if info.SubscriptionStatus != "unknown" {
		t.Fatalf("SubscriptionStatus = %q, want unknown with no running address", info.SubscriptionStatus)
	}
}

// TestGetIPInfoReportsAbsentWhenPositivelyEstablished keeps the "absent" case
// working: every running address is in the listing and none is subscribed.
func TestGetIPInfoReportsAbsentWhenPositivelyEstablished(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	info, err := env.service.GetIPInfo(context.Background())
	if err != nil {
		t.Fatalf("GetIPInfo: %v", err)
	}
	if info.SubscriptionStatus != "absent" {
		t.Fatalf("SubscriptionStatus = %q, want absent", info.SubscriptionStatus)
	}
}

// -----------------------------------------------------------------------------
// Finding 4: drive medium, mount ownership, subscription subject, cross-client proof.
// -----------------------------------------------------------------------------

// TestTopLevelDriveStorageTypeIsHonoured pins the medium check reading only
// runtime.storage_type. A local medium reported at top level must still be
// ephemeral, because the runtime block may omit it.
func TestTopLevelDriveStorageTypeIsHonoured(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.SystemDriveOnly = true
		f.DriveStorageTypeTopLevel = "local_nvme"
	})

	report := env.evaluator.Evaluate(context.Background())
	if !report.EphemeralDriveDetected {
		t.Fatal("a top-level local_nvme medium must be treated as ephemeral")
	}
	assertBlocked(t, report, ReasonEphemeralDrive)
	if report.Recoverable {
		t.Fatal("Recoverable = true for a host-local drive")
	}
	var system *DriveReport
	for i := range report.Drives {
		if report.Drives[i].UUID == env.fixture.SystemDriveUUID {
			system = &report.Drives[i]
		}
	}
	if system == nil || system.Status != DriveEphemeral {
		t.Fatalf("system drive = %+v, want ephemeral", system)
	}
	if system.StorageType != "local_nvme" {
		t.Fatalf("StorageType = %q, want the top-level medium", system.StorageType)
	}
}

// TestCrossClientOwnershipProofIsRefused proves an OwnedResources derived for one
// instance cannot be used with another instance's client, and that the refusal
// costs no request.
func TestCrossClientOwnershipProofIsRefused(t *testing.T) {
	envA := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	// A second client bound to a different instance uuid but the same mock.
	credential, err := NewCredential(envA.fixture.CredentialEmail, envA.fixture.CredentialPassword)
	if err != nil {
		t.Fatalf("NewCredential: %v", err)
	}
	otherUUID := envA.fixture.OtherServerUUID
	clientB, err := NewClient(Config{
		Resolver:          StaticCredentialResolver{Ref: "clark", Credential: credential},
		BaseURL:           envA.mock.APIBase,
		AllowLoopbackHTTP: true,
	}, InstanceBinding{
		ServerID:      "srv-b",
		CredentialRef: "clark",
		Region:        RegionClark,
		InstanceUUID:  otherUUID,
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// A's proof, used against B's client.
	ownedA, err := envA.client.LoadOwnedResources(context.Background())
	if err != nil {
		t.Fatalf("LoadOwnedResources: %v", err)
	}
	envA.mock.Reset()

	if _, err := clientB.GetDrive(context.Background(), ownedA, envA.fixture.SystemDriveUUID); !errors.Is(err, ErrResourceNotOwned) {
		t.Fatalf("GetDrive with a foreign proof error = %v, want ErrResourceNotOwned", err)
	}
	if _, err := clientB.GetSubscription(context.Background(), ownedA, envA.fixture.IPSubscriptionID); !errors.Is(err, ErrResourceNotOwned) {
		t.Fatalf("GetSubscription with a foreign proof error = %v, want ErrResourceNotOwned", err)
	}
	if requests := envA.mock.Requests(); len(requests) != 0 {
		t.Fatalf("a foreign proof produced %d request(s)", len(requests))
	}
}

// TestDriveMountedOnAnotherInstanceIsIdentityMismatch proves a drive endpoint that
// says the drive belongs to another instance contradicts the server detail.
func TestDriveMountedOnAnotherInstanceIsIdentityMismatch(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.SystemDriveOnly = true
		f.DriveMountedOnOther = f.OtherServerUUID
	})

	report := env.evaluator.Evaluate(context.Background())
	if report.ChangeAllowed {
		t.Fatal("ChangeAllowed = true although the drive is mounted elsewhere")
	}
	if !report.HasBlockingReason(ReasonIdentityMismatch) {
		t.Fatalf("blocking reasons = %v, want identity_mismatch", report.BlockingReasons)
	}
	if report.IdentityVerified {
		t.Fatal("IdentityVerified = true after a mount contradiction")
	}
	assertReadOnlyInvariants(t, env, report)
}

// TestSubscriptionSubscribedObjectMismatchIsIdentityMismatch proves a subscription
// naming another address contradicts the listing.
func TestSubscriptionSubscribedObjectMismatchIsIdentityMismatch(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.BoundIPv4Conf = "static"
		f.BoundIPSubscriptionID = "8110"
		f.SystemDriveOnly = true
		// The subscription claims to cover a different address.
		f.SubscriptionSubscribedObject = "203.0.113.250"
	})
	env.mock.HandleJSON("subscriptions/8110/", map[string]any{
		"id":                8110,
		"resource":          "ip",
		"status":            "active",
		"subscribed_object": "203.0.113.250",
	})

	report := env.evaluator.Evaluate(context.Background())
	if report.ChangeAllowed {
		t.Fatal("ChangeAllowed = true although the subscription names another address")
	}
	if !report.HasBlockingReason(ReasonIdentityMismatch) {
		t.Fatalf("blocking reasons = %v, want identity_mismatch", report.BlockingReasons)
	}
	assertReadOnlyInvariants(t, env, report)
}

// TestSubscriptionSubjectMatchingTheBoundAddressIsAccepted keeps the happy path.
func TestSubscriptionSubjectMatchingTheBoundAddressIsAccepted(t *testing.T) {
	env := newStaticScenarioEnv(t, nil)
	report := env.evaluator.Evaluate(context.Background())
	// A static address is blocked by its mode, but the subscription itself must not
	// add an identity mismatch.
	if report.HasBlockingReason(ReasonIdentityMismatch) {
		t.Fatalf("blocking reasons = %v, want no identity_mismatch for a matching subject", report.BlockingReasons)
	}
}

// -----------------------------------------------------------------------------
// Finding 5: a disabled binding loads but stays unreachable.
// -----------------------------------------------------------------------------

// TestDisabledBindingLoadsAndStaysUnreachable is the runtime half of finding 5: a
// mixed file with one enabled and one disabled entry loads, serves only the
// enabled one, and refuses the disabled one without a request.
func TestDisabledBindingLoadsAndStaysUnreachable(t *testing.T) {
	mock := cloudsigmatest.New()
	t.Cleanup(mock.Close)
	fixture := cloudsigmatest.DefaultFixture()
	fixture.SystemDriveOnly = true
	fixture.Install(mock)

	content := `
bindings:
  - server_id: "srv-enabled"
    region: "crk"
    instance_uuid: "` + fixture.ServerUUID + `"
    credential_ref: "clark"
    enabled: true
  - server_id: "srv-parked"
    region: "crk"
    instance_uuid: "` + fixture.OtherServerUUID + `"
    credential_ref: "clark"
    enabled: false
`
	registry, err := ParseRegistry([]byte(content), RegistryOptions{
		Resolver:          newResolver(t, "clark"),
		BaseURL:           mock.APIBase,
		AllowLoopbackHTTP: true,
	})
	if err != nil {
		t.Fatalf("a file with a parked entry must load: %v", err)
	}
	if !registry.Enabled() {
		t.Fatal("the registry should be enabled because one entry is enabled")
	}
	if ids := registry.ServerIDs(); len(ids) != 1 || ids[0] != "srv-enabled" {
		t.Fatalf("ServerIDs() = %v, want only the enabled entry", ids)
	}
	if _, err := registry.Service("srv-parked"); !errors.Is(err, ErrUnboundInstance) {
		t.Fatalf("Service(parked) error = %v, want ErrUnboundInstance", err)
	}
	if requests := mock.Requests(); len(requests) != 0 {
		t.Fatalf("loading the registry produced %d request(s)", len(requests))
	}

	// The enabled entry still works.
	service, err := registry.Service("srv-enabled")
	if err != nil {
		t.Fatalf("Service(enabled): %v", err)
	}
	if _, err := service.GetServer(context.Background()); err != nil {
		t.Fatalf("GetServer: %v", err)
	}
}

// -----------------------------------------------------------------------------
// Non-blocking improvements.
// -----------------------------------------------------------------------------

// TestEncodedPathIsRefused covers the RawPath guard: the allow-list patterns match
// the decoded path, so an encoded segment could present two different paths.
func TestEncodedPathIsRefused(t *testing.T) {
	guard, counter := newGuard(t)
	// A request whose RawPath carries percent-encoded segments.
	req := mustRequest(t, http.MethodGet, ClarkBaseURL+"ips/detail/", "")
	req.URL.RawPath = "/api/2.0/%69ps/detail/"
	req.URL.Path = "/api/2.0/ips/detail/"

	if _, err := guard.RoundTrip(req); !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("error = %v, want ErrPolicyViolation for an encoded path", err)
	}
	if counter.calls != 0 {
		t.Fatal("an encoded-path request reached the inner transport")
	}
}

// TestTruncatedIPListingIsIncomplete covers the pagination check: a listing whose
// total_count exceeds the returned objects cannot establish that an address is
// absent.
func TestTruncatedIPListingIsIncomplete(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.SystemDriveOnly = true
		// Claim more objects than are returned.
		f.IPListingTotalCount = 99
	})
	report := env.evaluator.Evaluate(context.Background())

	if report.ChangeAllowed {
		t.Fatal("ChangeAllowed = true from a truncated listing")
	}
	if !report.HasBlockingReason(ReasonIncomplete) {
		t.Fatalf("blocking reasons = %v, want incomplete_data", report.BlockingReasons)
	}
	// The read is not widened into a second request.
	for _, path := range env.mock.Paths() {
		if path == "ips/" {
			t.Fatalf("the client fell back to a broad IP scan: %s", path)
		}
	}
}

// TestTruncatedListingMakesIPInfoUnknown covers the same signal in the service.
func TestTruncatedListingMakesIPInfoUnknown(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.SystemDriveOnly = true
		f.IPListingTotalCount = 99
	})
	info, err := env.service.GetIPInfo(context.Background())
	if err != nil {
		t.Fatalf("GetIPInfo: %v", err)
	}
	if info.SubscriptionStatus != "unknown" {
		t.Fatalf("SubscriptionStatus = %q, want unknown from a truncated listing", info.SubscriptionStatus)
	}
}

// TestListIPsDetailPageReportsTruncation covers the client method directly.
func TestListIPsDetailPageReportsTruncation(t *testing.T) {
	t.Run("truncated", func(t *testing.T) {
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.IPListingTotalCount = 50 })
		ips, truncated, err := env.client.ListIPsDetailPage(context.Background())
		if err != nil {
			t.Fatalf("ListIPsDetailPage: %v", err)
		}
		if !truncated {
			t.Fatal("truncated = false although total_count exceeds the objects")
		}
		if len(ips) == 0 {
			t.Fatal("the observed objects should still be returned")
		}
	})

	t.Run("complete", func(t *testing.T) {
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
		_, truncated, err := env.client.ListIPsDetailPage(context.Background())
		if err != nil {
			t.Fatalf("ListIPsDetailPage: %v", err)
		}
		if truncated {
			t.Fatal("truncated = true for a complete listing")
		}
	})
}

// TestReportSerializesForANewlyBlockedShape keeps the report contract intact for
// the new incomplete path.
func TestReportSerializesForANewlyBlockedShape(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.SystemDriveOnly = true
		f.OmitRuntimeIP = true
	})
	report := env.evaluator.Evaluate(context.Background())
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	for _, field := range []string{"verdict", "change_allowed", "subscription_status", "disclaimer"} {
		if !strings.Contains(string(encoded), `"`+field+`"`) {
			t.Fatalf("serialized report is missing %q: %s", field, encoded)
		}
	}
	if strings.Contains(string(encoded), `"change_allowed":true`) {
		t.Fatalf("a blocked report serialized change_allowed as true: %s", encoded)
	}
}

// rebindWithPin builds a second client for the same mock with an expected pin.
func rebindWithPin(t *testing.T, env *scenarioEnv, pin string) *Client {
	t.Helper()
	credential, err := NewCredential(env.fixture.CredentialEmail, env.fixture.CredentialPassword)
	if err != nil {
		t.Fatalf("NewCredential: %v", err)
	}
	client, err := NewClient(Config{
		Resolver:          StaticCredentialResolver{Ref: "clark", Credential: credential},
		BaseURL:           env.mock.APIBase,
		AllowLoopbackHTTP: true,
	}, InstanceBinding{
		ServerID:           "srv-1",
		CredentialRef:      "clark",
		Region:             RegionClark,
		InstanceUUID:       env.fixture.ServerUUID,
		ExpectedPublicIPv4: pin,
		Enabled:            true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client
}

// newStaticScenarioEnv builds a scenarioEnv whose bound address is static and
// backed by subscription 8110, so the conditional subscription endpoint is
// exercised. Unlike newStaticTestEnv it exposes the service and evaluator, which
// the GetIPInfo regressions need.
func newStaticScenarioEnv(t *testing.T, mutate func(*cloudsigmatest.Fixture)) *scenarioEnv {
	t.Helper()
	return newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.BoundIPv4Conf = "static"
		f.BoundIPSubscriptionID = "8110"
		f.SystemDriveOnly = true
		if mutate != nil {
			mutate(f)
		}
	})
}

// TestContradictoryStorageMediumFailsClosed pins the union rule for the
// storage-medium check. A drive object that reports runtime "dssd" while its
// top-level field says "local_nvme" contradicts itself. Resolving to the runtime
// value alone would read that contradiction as "persistent" and let a host-local
// drive pass; taking the union means the local reading wins, which is what the
// documentation promises.
func TestContradictoryStorageMediumFailsClosed(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.SystemDriveOnly = true
		// DriveStorageType sets runtime; DriveStorageTypeTopLevel sets the
		// top-level field and clears runtime. To model both disagreeing at once,
		// serve a body with a local top-level medium and a dssd runtime.
		f.DriveStorageType = "local_nvme"
	})
	// Overwrite the system drive body with the contradictory shape: top-level
	// local_nvme, runtime dssd, and an explicit is_ephemeral false.
	env.mock.HandleJSON("drives/"+env.fixture.SystemDriveUUID+"/", map[string]any{
		"uuid":         env.fixture.SystemDriveUUID,
		"name":         "fixture-contradictory-drive",
		"status":       "mounted",
		"media":        "disk",
		"storage_type": "local_nvme",
		"runtime": map[string]any{
			"is_ephemeral":    false,
			"is_snapshotable": true,
			"storage_type":    "dssd",
		},
		"mounted_on": []any{
			map[string]any{"uuid": env.fixture.ServerUUID},
		},
	})

	report := env.evaluator.Evaluate(context.Background())

	if !report.EphemeralDriveDetected {
		t.Fatal("a top-level local_nvme medium must be treated as ephemeral even when runtime says dssd")
	}
	assertBlocked(t, report, ReasonEphemeralDrive)
	if report.Recoverable {
		t.Fatal("Recoverable = true for a drive whose top-level medium is host-local")
	}
	if report.EphemeralDependencyExcluded {
		t.Fatal("EphemeralDependencyExcluded = true despite a local medium")
	}
	var system *DriveReport
	for i := range report.Drives {
		if report.Drives[i].UUID == env.fixture.SystemDriveUUID {
			system = &report.Drives[i]
		}
	}
	if system == nil || system.Status != DriveEphemeral || !system.Confirmed {
		t.Fatalf("system drive = %+v, want confirmed ephemeral", system)
	}
}

// TestDriveIsLocalMediumIsAUnion covers the helper directly, both directions.
func TestDriveIsLocalMediumIsAUnion(t *testing.T) {
	cases := map[string]struct {
		drive Drive
		want  bool
	}{
		"top-level local only": {
			drive: Drive{StorageType: "local_nvme"},
			want:  true,
		},
		"runtime local only": {
			drive: Drive{Runtime: &DriveRuntime{StorageType: "local_nvme"}},
			want:  true,
		},
		"both local": {
			drive: Drive{StorageType: "local_nvme", Runtime: &DriveRuntime{StorageType: "local_ssd"}},
			want:  true,
		},
		"contradictory: top local, runtime dssd": {
			drive: Drive{StorageType: "local_nvme", Runtime: &DriveRuntime{StorageType: "dssd"}},
			want:  true,
		},
		"contradictory: top dssd, runtime local": {
			drive: Drive{StorageType: "dssd", Runtime: &DriveRuntime{StorageType: "local_nvme"}},
			want:  true,
		},
		"both persistent": {
			drive: Drive{StorageType: "dssd", Runtime: &DriveRuntime{StorageType: "dssd"}},
			want:  false,
		},
		"no runtime, persistent top": {
			drive: Drive{StorageType: "dssd"},
			want:  false,
		},
		"empty": {
			drive: Drive{},
			want:  false,
		},
	}
	for name, tc := range cases {
		if got := driveIsLocalMedium(tc.drive); got != tc.want {
			t.Fatalf("%s: driveIsLocalMedium = %t, want %t", name, got, tc.want)
		}
	}
}
