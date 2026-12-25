package cloudsigma

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/orvice/neo-line/internal/cloudsigma/cloudsigmatest"
)

// TestServiceGetServerReturnsASanitizedSummary covers the read method Stage 3's
// Admin API and MCP tool reuse.
func TestServiceGetServerReturnsASanitizedSummary(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })

	summary, err := env.service.GetServer(context.Background())
	if err != nil {
		t.Fatalf("GetServer: %v", err)
	}
	if summary.ServerID != "srv-1" || summary.Region != string(RegionClark) {
		t.Fatalf("summary lost the binding identity: %+v", summary)
	}
	if summary.InstanceUUID != env.fixture.ServerUUID {
		t.Fatalf("InstanceUUID = %q", summary.InstanceUUID)
	}
	if summary.AssignmentMode != string(ModeDHCP) {
		t.Fatalf("AssignmentMode = %q, want dhcp", summary.AssignmentMode)
	}
	if summary.PublicIPv4 != env.fixture.DynamicIP {
		t.Fatalf("PublicIPv4 = %q, want the running address", summary.PublicIPv4)
	}
	if len(summary.AttachedDriveUUIDs) != 1 || summary.AttachedDriveUUIDs[0] != env.fixture.SystemDriveUUID {
		t.Fatalf("AttachedDriveUUIDs = %v, want the system drive", summary.AttachedDriveUUIDs)
	}

	encoded, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	assertNoSecrets(t, "serialized server summary", string(encoded), env.fixture)
	if writes := env.mock.WriteRequestCount(); writes != 0 {
		t.Fatalf("mock received %d write request(s)", writes)
	}
}

// TestServiceGetIPInfoReturnsASanitizedView covers the IP read method.
func TestServiceGetIPInfoReturnsASanitizedView(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })

	info, err := env.service.GetIPInfo(context.Background())
	if err != nil {
		t.Fatalf("GetIPInfo: %v", err)
	}
	if info.PublicIPv4 != env.fixture.DynamicIP {
		t.Fatalf("PublicIPv4 = %q", info.PublicIPv4)
	}
	if info.AssignmentMode != string(ModeDHCP) {
		t.Fatalf("AssignmentMode = %q, want dhcp", info.AssignmentMode)
	}
	if info.SubscriptionStatus != "absent" {
		t.Fatalf("SubscriptionStatus = %q, want absent", info.SubscriptionStatus)
	}
	if len(info.Addresses) != 1 {
		t.Fatalf("Addresses = %+v, want the one running address", info.Addresses)
	}
	if !info.Addresses[0].AttachedToBoundInstance {
		t.Fatal("the running address should be attached to the bound instance")
	}

	encoded, err := json.Marshal(info)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	assertNoSecrets(t, "serialized ip info", string(encoded), env.fixture)
}

// TestServiceGetIPInfoReportsAnActiveSubscription covers the static shape, where
// the bound address is subscribed.
func TestServiceGetIPInfoReportsAnActiveSubscription(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.BoundIPv4Conf = "static"
		f.BoundIPSubscriptionID = "8110"
		f.SystemDriveOnly = true
	})

	info, err := env.service.GetIPInfo(context.Background())
	if err != nil {
		t.Fatalf("GetIPInfo: %v", err)
	}
	if info.AssignmentMode != string(ModeStatic) {
		t.Fatalf("AssignmentMode = %q, want static", info.AssignmentMode)
	}
	if info.SubscriptionStatus != "active" {
		t.Fatalf("SubscriptionStatus = %q, want active", info.SubscriptionStatus)
	}
	if len(info.Addresses) != 1 || !info.Addresses[0].HasSubscription {
		t.Fatalf("Addresses = %+v, want a subscribed address", info.Addresses)
	}
	if info.Addresses[0].SubscriptionID != "8110" {
		t.Fatalf("SubscriptionID = %q, want 8110", info.Addresses[0].SubscriptionID)
	}
}

// TestServicePreflightMatchesTheEvaluator proves the service method and the
// evaluator cannot disagree, which is what lets Stage 3 expose either.
func TestServicePreflightMatchesTheEvaluator(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })

	fromService := env.service.Preflight(context.Background())
	fromEvaluator := env.evaluator.Evaluate(context.Background())

	if fromService.ChangeAllowed != fromEvaluator.ChangeAllowed ||
		fromService.Verdict != fromEvaluator.Verdict ||
		fromService.Mode != fromEvaluator.Mode {
		t.Fatalf("service and evaluator disagree: service=%+v evaluator=%+v", fromService, fromEvaluator)
	}
	if !fromService.ChangeAllowed {
		t.Fatal("the dynamic scenario should be a candidate through both paths")
	}
}

// TestServiceBindingOmitsTheCredentialReference keeps the exposed binding safe.
func TestServiceBindingOmitsTheCredentialReference(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	summary := env.service.Binding()
	if !summary.CredentialConfigured {
		t.Fatal("the binding summary should report a configured credential")
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(encoded), "clark") {
		t.Fatalf("the serialized binding summary leaked the credential reference: %s", encoded)
	}
}

// TestServiceRejectsNilDependencies keeps a nil from reaching a method.
func TestServiceRejectsNilDependencies(t *testing.T) {
	if _, err := NewPreflightEvaluator(nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewPreflightEvaluator(nil) error = %v, want ErrInvalidConfig", err)
	}
	if _, err := NewReadOnlyService(nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewReadOnlyService(nil) error = %v, want ErrInvalidConfig", err)
	}
	if _, err := NewReadOnlyServiceFromClient(nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewReadOnlyServiceFromClient(nil) error = %v, want ErrInvalidConfig", err)
	}
}

// TestServiceFromClientBuildsAUsableService covers the convenience constructor.
func TestServiceFromClientBuildsAUsableService(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	service, err := NewReadOnlyServiceFromClient(env.client)
	if err != nil {
		t.Fatalf("NewReadOnlyServiceFromClient: %v", err)
	}
	if _, err := service.GetServer(context.Background()); err != nil {
		t.Fatalf("GetServer: %v", err)
	}
}

// TestModeFromServerNeverInfersFromTheGuest pins the shared mode derivation.
func TestModeFromServerNeverInfersFromTheGuest(t *testing.T) {
	cases := map[string]struct {
		server Server
		want   AssignmentMode
	}{
		"no nic": {
			server: Server{},
			want:   ModeUnbound,
		},
		"private only": {
			server: Server{NICs: []NIC{{VLAN: &Link{UUID: "10619300-edda-42ba-91e0-7e3df0689d00"}}}},
			want:   ModeUnbound,
		},
		"dhcp": {
			server: Server{NICs: []NIC{{IPv4Conf: &IPv4Conf{Conf: "dhcp"}}}},
			want:   ModeDHCP,
		},
		"static with ip": {
			server: Server{NICs: []NIC{{IPv4Conf: &IPv4Conf{Conf: "static", IP: "203.0.113.77"}}}},
			want:   ModeStatic,
		},
		"manual": {
			server: Server{NICs: []NIC{{IPv4Conf: &IPv4Conf{Conf: "manual"}}}},
			want:   ModeManual,
		},
		"absent conf": {
			server: Server{NICs: []NIC{{MAC: "aa:aa:aa:aa:aa:01"}}},
			want:   ModeUnknown,
		},
		"unrecognized conf": {
			server: Server{NICs: []NIC{{IPv4Conf: &IPv4Conf{Conf: "bridge"}}}},
			want:   ModeUnknown,
		},
		"disagreeing nics": {
			server: Server{NICs: []NIC{
				{IPv4Conf: &IPv4Conf{Conf: "dhcp"}},
				{IPv4Conf: &IPv4Conf{Conf: "static", IP: "203.0.113.77"}},
			}},
			want: ModeUnknown,
		},
	}
	for name, tc := range cases {
		if got := modeFromServer(tc.server); got != tc.want {
			t.Fatalf("%s: modeFromServer = %q, want %q", name, got, tc.want)
		}
	}
}

// TestPreflightReportIsSafeToLog proves a structured logger cannot render a
// credential or a sensitive upstream field from the report.
func TestPreflightReportIsSafeToLog(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	report := env.evaluator.Evaluate(context.Background())

	var sink strings.Builder
	logger := slog.New(slog.NewTextHandler(&sink, &slog.HandlerOptions{Level: slog.LevelDebug}))
	logger.Info("preflight result",
		"server_id", report.ServerID,
		"verdict", report.Verdict,
		"change_allowed", report.ChangeAllowed,
		"reasons", report.Reasons,
	)

	logged := sink.String()
	for name, secret := range map[string]string{
		"credential email":    env.fixture.CredentialEmail,
		"credential password": env.fixture.CredentialPassword,
		"vnc_password":        env.fixture.VNCPassword,
		"meta secret":         env.fixture.MetaSecret,
	} {
		if strings.Contains(logged, secret) {
			t.Fatalf("the log line leaked the %s: %s", name, logged)
		}
	}
	if strings.Contains(logged, "Basic ") || strings.Contains(logged, "Authorization") {
		t.Fatalf("the log line leaked an auth header: %s", logged)
	}
	if !strings.Contains(logged, "candidate") {
		t.Fatalf("the log line lost the verdict: %s", logged)
	}
}

// TestScenarioLogsContainNoSecrets runs every blocking scenario and asserts the
// classified errors and reports stay clean in a log sink. It is the aggregate form
// of the leak assertion the acceptance criteria require across all scenarios.
func TestScenarioLogsContainNoSecrets(t *testing.T) {
	scenarios := map[string]func(*cloudsigmatest.Fixture){
		"dynamic":   func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true },
		"ephemeral": nil,
		"static": func(f *cloudsigmatest.Fixture) {
			f.BoundIPv4Conf = "static"
			f.BoundIPSubscriptionID = "8110"
			f.SystemDriveOnly = true
		},
		"manual":    func(f *cloudsigmatest.Fixture) { f.BoundIPv4Conf = "manual"; f.SystemDriveOnly = true },
		"unbound":   func(f *cloudsigmatest.Fixture) { f.NoPublicNIC = true; f.SystemDriveOnly = true },
		"null conf": func(f *cloudsigmatest.Fixture) { f.OmitIPv4Conf = true; f.SystemDriveOnly = true },
		"identity": func(f *cloudsigmatest.Fixture) {
			f.ReportedServerUUID = "9c1de2b0-4f7a-4a1c-9f3e-2b6d5a7c8e10"
			f.SystemDriveOnly = true
		},
		"multi ipv4":        func(f *cloudsigmatest.Fixture) { f.SecondPublicIPv4 = "192.0.2.44"; f.SystemDriveOnly = true },
		"unknown conf":      func(f *cloudsigmatest.Fixture) { f.BoundIPv4Conf = "bridge"; f.SystemDriveOnly = true },
		"ephemeral unknown": func(f *cloudsigmatest.Fixture) { f.OmitEphemeralFlag = true },
	}

	for name, mutate := range scenarios {
		t.Run(name, func(t *testing.T) {
			env := newScenarioEnv(t, mutate)
			report := env.evaluator.Evaluate(context.Background())

			var sink strings.Builder
			logger := slog.New(slog.NewTextHandler(&sink, &slog.HandlerOptions{Level: slog.LevelDebug}))
			logger.Info("preflight", "verdict", report.Verdict, "reasons", report.Reasons,
				"blocking", report.BlockingReasons, "mode", report.Mode)

			encoded, err := json.Marshal(report)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			for _, rendered := range []string{sink.String(), string(encoded), report.Disclaimer} {
				for label, secret := range map[string]string{
					"credential email":    env.fixture.CredentialEmail,
					"credential password": env.fixture.CredentialPassword,
					"vnc_password":        env.fixture.VNCPassword,
					"meta secret":         env.fixture.MetaSecret,
				} {
					if secret != "" && strings.Contains(rendered, secret) {
						t.Fatalf("output leaked the %s: %s", label, rendered)
					}
				}
			}
			if writes := env.mock.WriteRequestCount(); writes != 0 {
				t.Fatalf("mock received %d write request(s)", writes)
			}
		})
	}
}

// TestEveryScenarioSendsOnlyWhitelistedGETs is the aggregate read-only assertion
// across all six scenario families.
func TestEveryScenarioSendsOnlyWhitelistedGETs(t *testing.T) {
	scenarios := map[string]func(*cloudsigmatest.Fixture){
		"dynamic":   func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true },
		"ephemeral": nil,
		"static": func(f *cloudsigmatest.Fixture) {
			f.BoundIPv4Conf = "static"
			f.BoundIPSubscriptionID = "8110"
			f.SystemDriveOnly = true
		},
		"unbound": func(f *cloudsigmatest.Fixture) { f.NoPublicNIC = true; f.SystemDriveOnly = true },
		"identity": func(f *cloudsigmatest.Fixture) {
			f.ReportedServerUUID = "9c1de2b0-4f7a-4a1c-9f3e-2b6d5a7c8e10"
			f.SystemDriveOnly = true
		},
		"manual": func(f *cloudsigmatest.Fixture) { f.BoundIPv4Conf = "manual"; f.SystemDriveOnly = true },
	}

	for name, mutate := range scenarios {
		t.Run(name, func(t *testing.T) {
			env := newScenarioEnv(t, mutate)
			report := env.evaluator.Evaluate(context.Background())
			assertReadOnlyInvariants(t, env, report)
			for _, req := range env.mock.Requests() {
				if req.Method != http.MethodGet {
					t.Fatalf("%s: non-GET request %s %s", name, req.Method, req.Path)
				}
			}
		})
	}
}
