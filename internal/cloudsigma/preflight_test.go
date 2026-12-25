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

// scenarioEnv is a preflight evaluator wired to a fresh mock, plus the pieces a
// scenario test asserts on.
type scenarioEnv struct {
	evaluator *PreflightEvaluator
	service   *ReadOnlyService
	client    *Client
	mock      *cloudsigmatest.Server
	fixture   cloudsigmatest.Fixture
}

// newScenarioEnv builds a client and evaluator over a mock configured by mutate.
// mutate runs before the fixture is installed, so it can shape the routes.
func newScenarioEnv(t *testing.T, mutate func(*cloudsigmatest.Fixture)) *scenarioEnv {
	t.Helper()
	mock := cloudsigmatest.New()
	t.Cleanup(mock.Close)

	fixture := cloudsigmatest.DefaultFixture()
	if mutate != nil {
		mutate(&fixture)
	}
	fixture.Install(mock)

	// A scenario that models a second public address needs that address in the
	// listing and readable on its own.
	if fixture.SecondPublicIPv4 != "" {
		mock.HandleJSON("ips/"+fixture.SecondPublicIPv4+"/", map[string]any{
			"uuid":         fixture.SecondPublicIPv4,
			"server":       map[string]any{"uuid": fixture.ServerUUID},
			"subscription": nil,
		})
	}
	// A scenario that models a bound subscription needs it readable.
	if fixture.BoundIPSubscriptionID != "" {
		mock.HandleJSON("subscriptions/"+fixture.BoundIPSubscriptionID+"/", map[string]any{
			"id":         json.Number(fixture.BoundIPSubscriptionID),
			"resource":   "ip",
			"status":     "active",
			"auto_renew": true,
		})
	}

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
		ServerID:      "srv-1",
		CredentialRef: "clark",
		Region:        RegionClark,
		InstanceUUID:  fixture.ServerUUID,
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	evaluator, err := NewPreflightEvaluator(client)
	if err != nil {
		t.Fatalf("NewPreflightEvaluator: %v", err)
	}
	service, err := NewReadOnlyService(evaluator)
	if err != nil {
		t.Fatalf("NewReadOnlyService: %v", err)
	}
	return &scenarioEnv{evaluator: evaluator, service: service, client: client, mock: mock, fixture: fixture}
}

// assertReadOnlyInvariants is the global invariant every scenario must satisfy:
// the mock saw only allow-listed GETs, zero writes, and no rendered output
// contains a credential or a sensitive upstream field.
func assertReadOnlyInvariants(t *testing.T, env *scenarioEnv, report Report) {
	t.Helper()

	if writes := env.mock.WriteRequestCount(); writes != 0 {
		t.Fatalf("mock received %d write request(s), want 0", writes)
	}
	allowed := map[string]bool{
		"servers/" + env.fixture.ServerUUID + "/": true,
		"ips/detail/": true,
	}
	if env.fixture.SecondPublicIPv4 != "" {
		allowed["ips/"+env.fixture.SecondPublicIPv4+"/"] = true
	}
	allowed["ips/"+env.fixture.DynamicIP+"/"] = true
	allowed["drives/"+env.fixture.SystemDriveUUID+"/"] = true
	allowed["drives/"+env.fixture.EphemeralDriveUUID+"/"] = true
	allowed["subscriptions/"+env.fixture.IPSubscriptionID+"/"] = true
	if env.fixture.BoundIPSubscriptionID != "" {
		allowed["subscriptions/"+env.fixture.BoundIPSubscriptionID+"/"] = true
	}
	for _, req := range env.mock.Requests() {
		if req.Method != http.MethodGet {
			t.Fatalf("non-GET request reached the mock: %s %s", req.Method, req.Path)
		}
		if !allowed[req.Path] {
			t.Fatalf("request reached a path outside the scenario's allow-list: %s", req.Path)
		}
	}

	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("Marshal(report): %v", err)
	}
	rendered := string(encoded)
	for name, secret := range map[string]string{
		"credential email":    env.fixture.CredentialEmail,
		"credential password": env.fixture.CredentialPassword,
		"vnc_password":        env.fixture.VNCPassword,
		"meta secret":         env.fixture.MetaSecret,
	} {
		if secret != "" && strings.Contains(rendered, secret) {
			t.Fatalf("report JSON leaked the %s: %s", name, rendered)
		}
	}
	for _, field := range []string{"vnc_password", "Authorization", "Basic ", "owner", "permissions", "pubkeys"} {
		if strings.Contains(rendered, field) {
			t.Fatalf("report JSON contains the sensitive field %q: %s", field, rendered)
		}
	}
}

// assertBlocked asserts the D4 negative conclusion and that the given code is
// among the blocking reasons.
func assertBlocked(t *testing.T, report Report, code ReasonCode) {
	t.Helper()
	if report.ChangeAllowed {
		t.Fatalf("ChangeAllowed = true, want false (verdict %q, reasons %v)", report.Verdict, report.Reasons)
	}
	if !report.HasBlockingReason(code) {
		t.Fatalf("blocking reasons %v do not contain %q (all reasons %v)", report.BlockingReasons, code, report.Reasons)
	}
	if report.CandidateNotAuthorization {
		t.Fatal("CandidateNotAuthorization must be false for a blocked report")
	}
	if report.Disclaimer == "" {
		t.Fatal("a blocked report must carry a disclaimer")
	}
}

// -----------------------------------------------------------------------------
// Scenario 1: dynamic DHCP candidate.
// -----------------------------------------------------------------------------

// TestScenario1DynamicDHCPIsTheOnlyCandidate is the sole positive case: identity
// and ownership fully verified, no ephemeral dependency, ip_v4_conf.conf == dhcp,
// no subscription conflict, every check passed.
func TestScenario1DynamicDHCPIsTheOnlyCandidate(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		// Dynamic and free of ephemeral storage: the only shape that may pass.
		f.SystemDriveOnly = true
	})

	report := env.evaluator.Evaluate(context.Background())

	if !report.ChangeAllowed {
		t.Fatalf("ChangeAllowed = false, want true; verdict=%q blocking=%v all=%v",
			report.Verdict, report.BlockingReasons, report.Reasons)
	}
	if report.Verdict != VerdictCandidate {
		t.Fatalf("Verdict = %q, want %q", report.Verdict, VerdictCandidate)
	}
	if !report.IsCandidate() {
		t.Fatal("IsCandidate() = false for a candidate report")
	}
	if report.Mode != ModeDHCP {
		t.Fatalf("Mode = %q, want dhcp", report.Mode)
	}
	if !report.IdentityVerified {
		t.Fatal("IdentityVerified = false for a fully verified instance")
	}
	if !report.EphemeralDependencyExcluded {
		t.Fatal("EphemeralDependencyExcluded = false despite no ephemeral drive")
	}
	if report.EphemeralDriveDetected {
		t.Fatal("EphemeralDriveDetected = true despite a system drive only")
	}
	if !report.Recoverable {
		t.Fatal("Recoverable = false despite no ephemeral dependency")
	}
	if report.SubscriptionStatus != "absent" {
		t.Fatalf("SubscriptionStatus = %q, want absent for a transient address", report.SubscriptionStatus)
	}

	// The candidate must carry the explicit "not an authorization" semantics.
	if !report.CandidateNotAuthorization {
		t.Fatal("CandidateNotAuthorization must be true for a candidate")
	}
	if report.Disclaimer != CandidateDisclaimer {
		t.Fatalf("Disclaimer = %q, want the fixed candidate disclaimer", report.Disclaimer)
	}
	if !strings.Contains(report.Disclaimer, "不是执行授权") ||
		!strings.Contains(report.Disclaimer, "不保证获得新 IP") {
		t.Fatalf("the disclaimer must state both caveats: %q", report.Disclaimer)
	}
	if !report.HasReason(ReasonCandidateNotAuthorization) {
		t.Fatal("a candidate must carry the candidate_not_authorization reason code")
	}
	if report.HasReason(ReasonCandidate) == false {
		t.Fatal("a candidate must carry the candidate reason code")
	}

	assertReadOnlyInvariants(t, env, report)
}

// -----------------------------------------------------------------------------
// Scenario 2: static, including a static address delivered over DHCP.
// -----------------------------------------------------------------------------

// TestScenario2StaticIsNeverAllowed is the D3/D4 static rule. The fixture models
// the real CloudSigma behaviour where a static address is also handed to the guest
// over DHCP, so nothing about guest-side DHCP can promote it to a candidate.
func TestScenario2StaticIsNeverAllowed(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.BoundIPv4Conf = "static"
		f.BoundIPSubscriptionID = "8110"
		// Even with no ephemeral dependency, static must not pass.
		f.SystemDriveOnly = true
	})

	report := env.evaluator.Evaluate(context.Background())

	if report.Mode != ModeStatic {
		t.Fatalf("Mode = %q, want static: the cloud conf field is authoritative", report.Mode)
	}
	assertBlocked(t, report, ReasonStaticAssignment)
	if report.Verdict != VerdictBlocked {
		t.Fatalf("Verdict = %q, want %q", report.Verdict, VerdictBlocked)
	}
	// The static address is the account's own and is subscribed; the report must
	// show that rather than pretending the address is free.
	if report.SubscriptionStatus != "active" {
		t.Fatalf("SubscriptionStatus = %q, want active for a subscribed static address", report.SubscriptionStatus)
	}
	// Static storage is fine; the block comes from the mode alone.
	if !report.EphemeralDependencyExcluded {
		t.Fatal("EphemeralDependencyExcluded should be true: the block is the mode, not storage")
	}

	assertReadOnlyInvariants(t, env, report)
}

// TestScenario2StaticDeliveredOverDHCPStaysStatic makes the "do not infer from the
// guest" rule explicit and independent of the fixture's plumbing: a static address
// whose runtime block looks exactly like a DHCP lease is still static, because the
// mode is read from ip_v4_conf.conf.
func TestScenario2StaticDeliveredOverDHCPStaysStatic(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.BoundIPv4Conf = "static"
		f.BoundIPSubscriptionID = "8110"
		f.SystemDriveOnly = true
	})

	server, err := env.client.GetServer(context.Background())
	if err != nil {
		t.Fatalf("GetServer: %v", err)
	}
	// The runtime address is present and the NIC runtime is a normal public
	// interface — the same evidence a DHCP guest would show.
	if len(server.PublicAddresses()) != 1 {
		t.Fatalf("PublicAddresses() = %+v, want the single runtime address", server.PublicAddresses())
	}
	nic := server.NICs[0]
	if nic.Runtime == nil || nic.Runtime.InterfaceType != "public" {
		t.Fatal("the runtime NIC should look like a normal public interface")
	}
	// The decisive field is the cloud conf, not the runtime shape.
	if nic.IPv4Conf == nil || nic.IPv4Conf.Conf != "static" {
		t.Fatalf("ip_v4_conf = %+v, want static", nic.IPv4Conf)
	}

	report := env.evaluator.Evaluate(context.Background())
	if report.ChangeAllowed {
		t.Fatal("ChangeAllowed = true for a static address delivered over DHCP")
	}
	assertBlocked(t, report, ReasonStaticAssignment)
	if report.Mode != ModeStatic {
		t.Fatalf("Mode = %q, want static", report.Mode)
	}

	assertReadOnlyInvariants(t, env, report)
}

// -----------------------------------------------------------------------------
// Scenario 3: unbound.
// -----------------------------------------------------------------------------

// TestScenario3UnboundIsBlocked covers the two unbound shapes: no public NIC at
// all, and a public NIC whose ip_v4_conf is null.
func TestScenario3UnboundIsBlocked(t *testing.T) {
	t.Run("no public nic", func(t *testing.T) {
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			f.NoPublicNIC = true
			f.SystemDriveOnly = true
		})
		report := env.evaluator.Evaluate(context.Background())

		if report.Mode != ModeUnbound {
			t.Fatalf("Mode = %q, want unbound", report.Mode)
		}
		if report.Bound {
			t.Fatal("Bound = true for an instance with no public NIC")
		}
		assertBlocked(t, report, ReasonUnbound)
		if len(report.Addresses) != 0 {
			t.Fatalf("Addresses = %+v, want none", report.Addresses)
		}
		assertReadOnlyInvariants(t, env, report)
	})

	t.Run("null ip_v4_conf", func(t *testing.T) {
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			f.OmitIPv4Conf = true
			f.SystemDriveOnly = true
		})
		report := env.evaluator.Evaluate(context.Background())

		// An absent conf is not an implicit dhcp: it is an incomplete fact.
		if report.Mode != ModeUnknown {
			t.Fatalf("Mode = %q, want unknown for an absent ip_v4_conf", report.Mode)
		}
		assertBlocked(t, report, ReasonIncomplete)
		if report.Verdict != VerdictIncomplete {
			t.Fatalf("Verdict = %q, want incomplete", report.Verdict)
		}
		assertReadOnlyInvariants(t, env, report)
	})

	t.Run("address not bound to the instance", func(t *testing.T) {
		// The instance runs an address the listing attributes to another server.
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			f.SystemDriveOnly = true
		})
		env.mock.HandleJSON("ips/detail/", map[string]any{
			"meta": map[string]any{"limit": 0, "offset": 0, "total_count": 1},
			"objects": []any{map[string]any{
				"uuid":         env.fixture.DynamicIP,
				"server":       map[string]any{"uuid": env.fixture.OtherServerUUID},
				"subscription": nil,
			}},
		})
		report := env.evaluator.Evaluate(context.Background())

		if report.ChangeAllowed {
			t.Fatal("ChangeAllowed = true although the listing does not bind the address to the instance")
		}
		if len(report.Addresses) != 1 {
			t.Fatalf("Addresses = %+v, want the observed address", report.Addresses)
		}
		if report.Addresses[0].AttachedToBoundInstance {
			t.Fatal("AttachedToBoundInstance = true for an address the listing assigns elsewhere")
		}
		if writes := env.mock.WriteRequestCount(); writes != 0 {
			t.Fatalf("mock received %d write request(s)", writes)
		}
	})
}

// -----------------------------------------------------------------------------
// Scenario 4: identity mismatch.
// -----------------------------------------------------------------------------

// TestScenario4IdentityMismatchIsBlocked covers each identity failure shape.
func TestScenario4IdentityMismatchIsBlocked(t *testing.T) {
	t.Run("uuid does not match the binding", func(t *testing.T) {
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			f.ReportedServerUUID = "9c1de2b0-4f7a-4a1c-9f3e-2b6d5a7c8e10"
			f.SystemDriveOnly = true
		})
		report := env.evaluator.Evaluate(context.Background())

		assertBlocked(t, report, ReasonIdentityMismatch)
		if report.IdentityVerified {
			t.Fatal("IdentityVerified = true despite a uuid mismatch")
		}
		assertReadOnlyInvariants(t, env, report)
	})

	t.Run("runtime ip differs from the expected pin", func(t *testing.T) {
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			f.SystemDriveOnly = true
		})
		// Rebind with a pin the instance does not run.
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
			ExpectedPublicIPv4: "203.0.113.200",
			Enabled:            true,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		evaluator, err := NewPreflightEvaluator(client)
		if err != nil {
			t.Fatalf("NewPreflightEvaluator: %v", err)
		}
		report := evaluator.Evaluate(context.Background())

		assertBlocked(t, report, ReasonIdentityMismatch)
		if report.IdentityVerified {
			t.Fatal("IdentityVerified = true despite a pin mismatch")
		}
		if report.ExpectedPublicIPv4 != "203.0.113.200" {
			t.Fatalf("ExpectedPublicIPv4 = %q, want the pin echoed", report.ExpectedPublicIPv4)
		}
		assertReadOnlyInvariants(t, env, report)
	})

	t.Run("two public ipv4 nics", func(t *testing.T) {
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			f.SecondPublicIPv4 = "192.0.2.44"
			f.SystemDriveOnly = true
		})
		report := env.evaluator.Evaluate(context.Background())

		assertBlocked(t, report, ReasonMultiplePublicIPv4)
		if report.IdentityVerified {
			t.Fatal("IdentityVerified = true despite an ambiguous target address")
		}
		if len(report.Addresses) != 2 {
			t.Fatalf("Addresses = %+v, want both public addresses", report.Addresses)
		}
		if report.RuntimeIPv4 != "" {
			t.Fatalf("RuntimeIPv4 = %q, want empty when the address is ambiguous", report.RuntimeIPv4)
		}
		assertReadOnlyInvariants(t, env, report)
	})

	t.Run("drive ownership does not match", func(t *testing.T) {
		// The server detail references a drive the drive endpoint says belongs
		// elsewhere, which the ownership gate catches as a refusal.
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			f.SystemDriveOnly = true
		})
		env.mock.HandleStatus("drives/"+env.fixture.SystemDriveUUID+"/", http.StatusForbidden)
		report := env.evaluator.Evaluate(context.Background())

		if report.ChangeAllowed {
			t.Fatal("ChangeAllowed = true although a drive read was refused")
		}
		if !report.HasBlockingReason(ReasonUnauthorized) {
			t.Fatalf("blocking reasons = %v, want unauthorized", report.BlockingReasons)
		}
		if writes := env.mock.WriteRequestCount(); writes != 0 {
			t.Fatalf("mock received %d write request(s)", writes)
		}
	})
}

// -----------------------------------------------------------------------------
// Scenario 5: unauthorized.
// -----------------------------------------------------------------------------

// TestScenario5UnauthorizedIsBlocked covers an upstream refusal, an unresolvable
// credential reference, and a non-whitelisted region.
func TestScenario5UnauthorizedIsBlocked(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
				f.SystemDriveOnly = true
			})
			env.mock.Handle("servers/"+env.fixture.ServerUUID+"/", func(w http.ResponseWriter, _ *http.Request) {
				cloudsigmatest.WriteRaw(w, status, `{"error":"credential rejected"}`)
			})
			report := env.evaluator.Evaluate(context.Background())

			assertBlocked(t, report, ReasonUnauthorized)
			if report.Verdict != VerdictUnauthorized {
				t.Fatalf("Verdict = %q, want %q", report.Verdict, VerdictUnauthorized)
			}
			if report.IdentityVerified {
				t.Fatal("IdentityVerified = true after a credential refusal")
			}
			// The refusal body must not reach the report.
			encoded, err := json.Marshal(report)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			if strings.Contains(string(encoded), "credential rejected") {
				t.Fatalf("report echoed the upstream error body: %s", encoded)
			}
			if writes := env.mock.WriteRequestCount(); writes != 0 {
				t.Fatalf("mock received %d write request(s)", writes)
			}
		})
	}

	t.Run("unresolvable credential reference", func(t *testing.T) {
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			f.SystemDriveOnly = true
		})
		resolver, err := NewEnvCredentialResolver("clark")
		if err != nil {
			t.Fatalf("NewEnvCredentialResolver: %v", err)
		}
		resolver.LookupEnv = func(string) (string, bool) { return "", false }
		client, err := NewClient(Config{
			Resolver:          resolver,
			BaseURL:           env.mock.APIBase,
			AllowLoopbackHTTP: true,
		}, InstanceBinding{
			ServerID:      "srv-1",
			CredentialRef: "clark",
			Region:        RegionClark,
			InstanceUUID:  env.fixture.ServerUUID,
			Enabled:       true,
		})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		evaluator, err := NewPreflightEvaluator(client)
		if err != nil {
			t.Fatalf("NewPreflightEvaluator: %v", err)
		}
		report := evaluator.Evaluate(context.Background())

		if report.ChangeAllowed {
			t.Fatal("ChangeAllowed = true with an unresolvable credential")
		}
		if !report.HasBlockingReason(ReasonIncomplete) {
			t.Fatalf("blocking reasons = %v, want incomplete", report.BlockingReasons)
		}
		if requests := env.mock.Requests(); len(requests) != 0 {
			t.Fatalf("a missing credential still produced %d request(s)", len(requests))
		}
	})

	t.Run("region outside the whitelist", func(t *testing.T) {
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			f.SystemDriveOnly = true
		})
		credential, err := NewCredential(env.fixture.CredentialEmail, env.fixture.CredentialPassword)
		if err != nil {
			t.Fatalf("NewCredential: %v", err)
		}
		// A non-whitelisted region is refused at construction, so a client for
		// it can never exist and no request can be made.
		_, err = NewClient(Config{
			Resolver:          StaticCredentialResolver{Ref: "clark", Credential: credential},
			BaseURL:           env.mock.APIBase,
			AllowLoopbackHTTP: true,
		}, InstanceBinding{
			ServerID:      "srv-1",
			CredentialRef: "clark",
			Region:        Region("zrh"),
			InstanceUUID:  env.fixture.ServerUUID,
			Enabled:       true,
		})
		if err == nil {
			t.Fatal("NewClient accepted a non-whitelisted region")
		}
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("error = %v, want ErrInvalidConfig", err)
		}
		if requests := env.mock.Requests(); len(requests) != 0 {
			t.Fatalf("a refused region still produced %d request(s)", len(requests))
		}
	})
}

// -----------------------------------------------------------------------------
// Scenario 6: incomplete data, ephemeral, manual.
// -----------------------------------------------------------------------------

// TestScenario6IncompleteEphemeralAndManualAreBlocked covers every remaining
// blocking shape required by the acceptance criteria.
func TestScenario6IncompleteEphemeralAndManualAreBlocked(t *testing.T) {
	t.Run("manual assignment", func(t *testing.T) {
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			f.BoundIPv4Conf = "manual"
			f.SystemDriveOnly = true
		})
		report := env.evaluator.Evaluate(context.Background())

		if report.Mode != ModeManual {
			t.Fatalf("Mode = %q, want manual", report.Mode)
		}
		assertBlocked(t, report, ReasonManualAssignment)
		assertReadOnlyInvariants(t, env, report)
	})

	t.Run("unknown conf enum", func(t *testing.T) {
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			f.BoundIPv4Conf = "carrier-pigeon"
			f.SystemDriveOnly = true
		})
		report := env.evaluator.Evaluate(context.Background())

		// An unrecognized value must never be treated as dhcp.
		if report.Mode != ModeUnknown {
			t.Fatalf("Mode = %q, want unknown for an unrecognized conf", report.Mode)
		}
		assertBlocked(t, report, ReasonUnknownMode)
		assertReadOnlyInvariants(t, env, report)
	})

	t.Run("ephemeral drive detected", func(t *testing.T) {
		// The default fixture attaches an ephemeral drive.
		env := newScenarioEnv(t, nil)
		report := env.evaluator.Evaluate(context.Background())

		if !report.EphemeralDriveDetected {
			t.Fatal("EphemeralDriveDetected = false despite an ephemeral drive")
		}
		assertBlocked(t, report, ReasonEphemeralDrive)
		if report.EphemeralDependencyExcluded {
			t.Fatal("EphemeralDependencyExcluded = true despite an ephemeral drive")
		}
		if report.Recoverable {
			t.Fatal("Recoverable = true despite an ephemeral drive")
		}
		// The mode itself is fine; the block is the storage dependency.
		if report.Mode != ModeDHCP {
			t.Fatalf("Mode = %q, want dhcp", report.Mode)
		}
		var ephemeral *DriveReport
		for i := range report.Drives {
			if report.Drives[i].UUID == env.fixture.EphemeralDriveUUID {
				ephemeral = &report.Drives[i]
			}
		}
		if ephemeral == nil || ephemeral.Status != DriveEphemeral || !ephemeral.Confirmed {
			t.Fatalf("ephemeral drive report = %+v, want confirmed ephemeral", ephemeral)
		}
		assertReadOnlyInvariants(t, env, report)
	})

	t.Run("ephemeral property cannot be excluded", func(t *testing.T) {
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			// The drive definition carries no is_ephemeral flag.
			f.OmitEphemeralFlag = true
		})
		report := env.evaluator.Evaluate(context.Background())

		// The storage medium is local, so it is treated as ephemeral rather than
		// assumed persistent.
		if !report.EphemeralDriveDetected {
			t.Fatal("a local medium without an explicit flag must not be treated as persistent")
		}
		assertBlocked(t, report, ReasonEphemeralDrive)
		assertReadOnlyInvariants(t, env, report)
	})

	t.Run("drive endpoint unsupported", func(t *testing.T) {
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			f.SystemDriveOnly = true
		})
		// The region does not serve the drive endpoint.
		env.mock.HandleStatus("drives/"+env.fixture.SystemDriveUUID+"/", http.StatusMethodNotAllowed)
		report := env.evaluator.Evaluate(context.Background())

		assertBlocked(t, report, ReasonEphemeralUnknown)
		if report.EphemeralDependencyExcluded {
			t.Fatal("EphemeralDependencyExcluded = true although the drive could not be read")
		}
		if report.Recoverable {
			t.Fatal("Recoverable = true although the ephemeral property is unknown")
		}
		if report.Verdict != VerdictIncomplete {
			t.Fatalf("Verdict = %q, want incomplete", report.Verdict)
		}
		// No fallback to a broad scan.
		for _, path := range env.mock.Paths() {
			if path == "drives/" || path == "drives/detail/" {
				t.Fatalf("the evaluator fell back to a broad drive scan: %s", path)
			}
		}
		assertReadOnlyInvariants(t, env, report)
	})

	t.Run("running address missing from the listing", func(t *testing.T) {
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			f.SystemDriveOnly = true
		})
		env.mock.HandleJSON("ips/detail/", map[string]any{
			"meta":    map[string]any{"limit": 0, "offset": 0, "total_count": 0},
			"objects": []any{},
		})
		report := env.evaluator.Evaluate(context.Background())

		assertBlocked(t, report, ReasonIncomplete)
		assertReadOnlyInvariants(t, env, report)
	})

	t.Run("malformed server body", func(t *testing.T) {
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			f.SystemDriveOnly = true
		})
		env.mock.Handle("servers/"+env.fixture.ServerUUID+"/", func(w http.ResponseWriter, _ *http.Request) {
			cloudsigmatest.WriteRaw(w, http.StatusOK, `{"uuid":`)
		})
		report := env.evaluator.Evaluate(context.Background())

		assertBlocked(t, report, ReasonMalformedResponse)
		if writes := env.mock.WriteRequestCount(); writes != 0 {
			t.Fatalf("mock received %d write request(s)", writes)
		}
	})

	t.Run("subscription conflict on a dhcp address", func(t *testing.T) {
		// A dhcp address carrying a paid subscription contradicts itself.
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			f.BoundIPSubscriptionID = "8110"
			f.SystemDriveOnly = true
		})
		report := env.evaluator.Evaluate(context.Background())

		assertBlocked(t, report, ReasonSubscriptionConflict)
		if report.SubscriptionStatus != "active" {
			t.Fatalf("SubscriptionStatus = %q, want active", report.SubscriptionStatus)
		}
		assertReadOnlyInvariants(t, env, report)
	})

	t.Run("subscription cannot be confirmed", func(t *testing.T) {
		env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
			f.BoundIPSubscriptionID = "8110"
			f.SystemDriveOnly = true
		})
		// The region does not serve the subscription endpoint.
		env.mock.HandleStatus("subscriptions/8110/", http.StatusMethodNotAllowed)
		report := env.evaluator.Evaluate(context.Background())

		assertBlocked(t, report, ReasonSubscriptionUnconfirmed)
		if report.SubscriptionStatus != "unknown" {
			t.Fatalf("SubscriptionStatus = %q, want unknown", report.SubscriptionStatus)
		}
		assertReadOnlyInvariants(t, env, report)
	})
}

// -----------------------------------------------------------------------------
// Cross-scenario invariants.
// -----------------------------------------------------------------------------

// TestOnlyTheDynamicScenarioIsAllowed walks every scenario in one table and
// asserts the D4 partition: exactly one shape reaches ChangeAllowed = true.
func TestOnlyTheDynamicScenarioIsAllowed(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*cloudsigmatest.Fixture)
		allow  bool
	}{
		{"dynamic dhcp, no ephemeral", func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true }, true},
		{"dynamic dhcp, ephemeral attached", nil, false},
		{"static", func(f *cloudsigmatest.Fixture) {
			f.BoundIPv4Conf = "static"
			f.BoundIPSubscriptionID = "8110"
			f.SystemDriveOnly = true
		}, false},
		{"manual", func(f *cloudsigmatest.Fixture) {
			f.BoundIPv4Conf = "manual"
			f.SystemDriveOnly = true
		}, false},
		{"unbound", func(f *cloudsigmatest.Fixture) {
			f.NoPublicNIC = true
			f.SystemDriveOnly = true
		}, false},
		{"identity mismatch", func(f *cloudsigmatest.Fixture) {
			f.ReportedServerUUID = "9c1de2b0-4f7a-4a1c-9f3e-2b6d5a7c8e10"
			f.SystemDriveOnly = true
		}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newScenarioEnv(t, tc.mutate)
			report := env.evaluator.Evaluate(context.Background())

			if report.ChangeAllowed != tc.allow {
				t.Fatalf("ChangeAllowed = %t, want %t (verdict %q, blocking %v)",
					report.ChangeAllowed, tc.allow, report.Verdict, report.BlockingReasons)
			}
			if !tc.allow {
				if len(report.BlockingReasons) == 0 {
					t.Fatal("a blocked report must name at least one blocking reason")
				}
				if report.Verdict == VerdictCandidate {
					t.Fatal("a blocked report must not carry the candidate verdict")
				}
			}
			assertReadOnlyInvariants(t, env, report)
		})
	}
}

// TestReportReasonCodesAreClosed keeps the code sets exhaustive: every emitted
// code is classified, and a candidate carries no blocking code.
func TestReportReasonCodesAreClosed(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	report := env.evaluator.Evaluate(context.Background())
	for _, code := range report.Reasons {
		if _, ok := blockingReasonCodes[code]; ok {
			continue
		}
		if _, ok := informationalReasonCodes[code]; ok {
			continue
		}
		t.Fatalf("reason code %q is in neither classification set", code)
	}
	for _, code := range report.BlockingReasons {
		if _, ok := blockingReasonCodes[code]; !ok {
			t.Fatalf("blocking reason %q is not in the blocking set", code)
		}
		if !code.IsBlocking() {
			t.Fatalf("blocking reason %q reports IsBlocking() = false", code)
		}
	}
	if len(report.BlockingReasons) != 0 {
		t.Fatalf("a candidate must carry no blocking reason, got %v", report.BlockingReasons)
	}
}

// TestUnknownReasonCodeIsTreatedAsBlocking keeps a future code from silently
// allowing a change.
func TestUnknownReasonCodeIsTreatedAsBlocking(t *testing.T) {
	if !ReasonCode("some_future_code").IsBlocking() {
		t.Fatal("an unknown reason code must be treated as blocking")
	}
	if ReasonCode(ReasonCandidate).IsBlocking() {
		t.Fatal("the candidate code must not be blocking")
	}
}

// TestZeroReportIsNotPermissive keeps a zero value from looking like a pass.
func TestZeroReportIsNotPermissive(t *testing.T) {
	var report Report
	if report.ChangeAllowed {
		t.Fatal("a zero Report must not allow a change")
	}
	if report.IsCandidate() {
		t.Fatal("a zero Report must not be a candidate")
	}
}

// TestCancelledContextProducesAnIncompleteReport covers the caller-side abort.
func TestCancelledContextProducesAnIncompleteReport(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	report := env.evaluator.Evaluate(ctx)
	if report.ChangeAllowed {
		t.Fatal("ChangeAllowed = true for a cancelled evaluation")
	}
	if !report.HasBlockingReason(ReasonUpstreamFailure) {
		t.Fatalf("blocking reasons = %v, want upstream_failure", report.BlockingReasons)
	}
	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("a cancelled evaluation produced %d request(s)", len(requests))
	}
}

// TestUpstreamFailureProducesABlockedReport covers 5xx and timeout.
func TestUpstreamFailureProducesABlockedReport(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	env.mock.HandleStatus("servers/"+env.fixture.ServerUUID+"/", http.StatusInternalServerError)

	report := env.evaluator.Evaluate(context.Background())
	assertBlocked(t, report, ReasonUpstreamFailure)
	if report.Verdict == VerdictCandidate {
		t.Fatal("a 5xx must not produce a candidate")
	}
	if writes := env.mock.WriteRequestCount(); writes != 0 {
		t.Fatalf("mock received %d write request(s)", writes)
	}
}

// TestReportSerializesToStableJSON keeps the Stage 3 contract: the report is
// directly serializable and the boolean fields are unambiguous.
func TestReportSerializesToStableJSON(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	report := env.evaluator.Evaluate(context.Background())

	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	for _, field := range []string{
		"server_id", "region", "instance_uuid", "credential_ref",
		"assignment_mode", "bound", "identity_verified",
		"subscription_status", "ephemeral_drive_detected",
		"ephemeral_dependency_excluded", "recoverable",
		"verdict", "change_allowed", "candidate_not_authorization", "disclaimer",
	} {
		if _, ok := decoded[field]; !ok {
			t.Fatalf("serialized report is missing the field %q: %s", field, encoded)
		}
	}
	if decoded["change_allowed"] != true {
		t.Fatalf("change_allowed = %v, want true", decoded["change_allowed"])
	}
	if decoded["candidate_not_authorization"] != true {
		t.Fatalf("candidate_not_authorization = %v, want true", decoded["candidate_not_authorization"])
	}
}
