package connectapi

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/gin-gonic/gin"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/executor"
	"github.com/orvice/neo-line/internal/store"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
	"github.com/orvice/neo-line/pkg/proto/neoline/v1/neolinev1connect"
)

// TestIPRotationIsAdminOnly proves the whole IP rotation surface needs the admin
// role: a viewer session is rejected before any handler runs, so viewing a
// Server's public status never grants the ability to configure or execute.
func TestIPRotationIsAdminOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st := &sessionOnlyStore{sessions: map[string]store.Session{
		"admin":  {Token: "admin", Role: store.RoleAdmin, Email: "admin@example.com", ExpiresAt: time.Now().Add(time.Hour)},
		"viewer": {Token: "viewer", Role: "viewer", Email: "viewer@example.com", ExpiresAt: time.Now().Add(time.Hour)},
	}}
	r := gin.New()
	Register(r, st, nil, nil, nil, nil)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	client := neolinev1connect.NewIPRotationServiceClient(srv.Client(), srv.URL+BasePath)

	calls := map[string]func(token string) error{
		"GetIPRotationConfig": func(token string) error {
			_, err := client.GetIPRotationConfig(context.Background(), withAuth(&pb.GetIPRotationConfigRequest{ServerId: "tw1"}, token))
			return err
		},
		"PreflightIPRotation": func(token string) error {
			_, err := client.PreflightIPRotation(context.Background(), withAuth(&pb.PreflightIPRotationRequest{ServerId: "tw1"}, token))
			return err
		},
		"SubmitIPRotation": func(token string) error {
			_, err := client.SubmitIPRotation(context.Background(), withAuth(&pb.SubmitIPRotationRequest{ServerId: "tw1"}, token))
			return err
		},
		"ListIPRotationOperations": func(token string) error {
			_, err := client.ListIPRotationOperations(context.Background(), withAuth(&pb.ListIPRotationOperationsRequest{ServerId: "tw1"}, token))
			return err
		},
		"ResolveIPRotationOperation": func(token string) error {
			_, err := client.ResolveIPRotationOperation(context.Background(), withAuth(&pb.ResolveIPRotationOperationRequest{ServerId: "tw1"}, token))
			return err
		},
	}
	for name, call := range calls {
		if err := call("viewer"); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("%s with viewer: %v, want permission denied", name, err)
		}
		if err := call(""); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Errorf("%s anonymously: %v, want unauthenticated", name, err)
		}
	}
}

// TestIPRotationFailsClosedWithoutExecutor proves the handlers refuse rather
// than silently doing nothing when the executor is not wired.
func TestIPRotationFailsClosedWithoutExecutor(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st := &sessionOnlyStore{sessions: map[string]store.Session{
		"admin": {Token: "admin", Role: store.RoleAdmin, Email: "admin@example.com", ExpiresAt: time.Now().Add(time.Hour)},
	}}
	r := gin.New()
	Register(r, st, nil, nil, nil, nil)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	client := neolinev1connect.NewIPRotationServiceClient(srv.Client(), srv.URL+BasePath)

	_, err := client.PreflightIPRotation(context.Background(), withAuth(&pb.PreflightIPRotationRequest{ServerId: "tw1"}, "admin"))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("preflight without executor: %v, want failed precondition", err)
	}
}

func withAuth[T any](msg *T, token string) *connect.Request[T] {
	req := connect.NewRequest(msg)
	if token != "" {
		req.Header().Set("Authorization", "Bearer "+token)
	}
	return req
}

// sessionOnlyStore answers only GetSession. Anything else panics through the
// embedded nil Store, which proves a rejected call never reached the handlers.
type sessionOnlyStore struct {
	store.Store
	sessions map[string]store.Session
}

func (s *sessionOnlyStore) GetSession(_ context.Context, token string) (store.Session, error) {
	sess, ok := s.sessions[token]
	if !ok || time.Now().After(sess.ExpiresAt) {
		return store.Session{}, store.ErrIPRotationOperationNotFound // any not-found error
	}
	return sess, nil
}

func (s *sessionOnlyStore) SaveAuditLog(context.Context, store.AuditLog) error { return nil }

// TestIPRotationProtoNeverCarriesEndpoint proves the read messages expose only
// display hosts, never the write-only URLs.
func TestIPRotationProtoNeverCarriesEndpoint(t *testing.T) {
	cfg := store.IPRotationConfig{
		ServerID:           "tw1",
		EndpointURL:        "https://provider.example.test/rotate",
		EndpointHost:       "provider.example.test",
		VerifyHTTPSURL:     "https://tw1.example.test/health",
		VerifyHTTPSHost:    "tw1.example.test",
		ProviderKind:       "http_post",
		SuccessStatusCodes: []uint32{200},
	}
	got := ipRotationConfigToProto(cfg)
	if got.GetEndpointHost() != "provider.example.test" {
		t.Fatalf("endpoint host = %q", got.GetEndpointHost())
	}
	if !got.GetEndpointConfigured() {
		t.Error("endpoint_configured not set")
	}
	if !got.GetVerifyHttpsConfigured() {
		t.Error("verify_https_configured not set")
	}
	// There is no field to carry the URL, so a serialized message cannot leak it.
	if strings.Contains(got.String(), "/rotate") || strings.Contains(got.String(), "/health") {
		t.Fatalf("config message leaks a write-only URL: %s", got.String())
	}
}

// TestIPRotationConfigWriteIgnoresReadOnlyFields proves an upsert cannot smuggle
// in a revision or a host through the read-only fields.
func TestIPRotationConfigWriteIgnoresReadOnlyFields(t *testing.T) {
	cfg, err := ipRotationConfigFromProto(&pb.IPRotationConfig{
		ServerId:           "tw1",
		Enabled:            true,
		Revision:           99,
		EndpointHost:       "evil.example.test",
		EndpointConfigured: true,
	}, &pb.IPRotationConfigSecrets{
		EndpointUrl: "https://provider.example.test/rotate",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Revision != 0 {
		t.Fatalf("revision was taken from the request: %d", cfg.Revision)
	}
	if cfg.EndpointHost != "" {
		t.Fatalf("endpoint host was taken from the request: %q", cfg.EndpointHost)
	}
	if cfg.EndpointURL != "https://provider.example.test/rotate" {
		t.Fatalf("endpoint url = %q", cfg.EndpointURL)
	}
}

// TestIPRotationConfigWriteRejectsInlineSecrets proves an inline credential has
// no field to arrive in, and the endpoint rule still refuses authorization.
func TestIPRotationConfigWriteRejectsInlineSecrets(t *testing.T) {
	_, err := ipRotationConfigFromProto(&pb.IPRotationConfig{
		ServerId: "tw1",
		Enabled:  true,
	}, &pb.IPRotationConfigSecrets{
		EndpointUrl: "https://provider.example.test/rotate?token=abcdef123456",
	})
	if err != nil {
		t.Fatal(err)
	}
	// The query-carrying URL is refused by the store's endpoint rule, which the
	// service relies on; assert that rule holds for this value.
	if _, verr := validateEndpointForTest("https://provider.example.test/rotate?token=abcdef123456"); verr == nil {
		t.Fatal("an endpoint carrying authorization was accepted")
	}
}

func TestToConnectErrorMapsConfirmationFailure(t *testing.T) {
	err := toConnectError(store.ErrIPRotationConfirmationInvalid)
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("confirmation failure maps to %v", connect.CodeOf(err))
	}
	if err := toConnectError(store.ErrIPRotationConfigNotFound); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("missing config maps to %v", connect.CodeOf(err))
	}
	if err := toConnectError(store.ErrIPRotationInFlight); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("in-flight maps to %v", connect.CodeOf(err))
	}
	if err := toConnectError(store.ErrIPRotationIdempotencyConflict); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("idempotency conflict maps to %v", connect.CodeOf(err))
	}
	_ = errors.Is(err, store.ErrIPRotationConfirmationInvalid)
}

// validateEndpointForTest exposes the store's endpoint rule to this test without
// importing the domain package under a second name.
func validateEndpointForTest(raw string) (string, error) {
	return iprotation.ValidateStoredEndpoint(raw)
}

// P0-4: ClearVerifyHttpsUrl is propagated to store.IPRotationConfig so
// normalization actually clears VerifyHTTPSURL and VerifyHTTPSHost.
func TestIPRotationConfigFromProtoPropagatesClearVerifyHTTPSURL(t *testing.T) {
	cfg, err := ipRotationConfigFromProto(&pb.IPRotationConfig{
		ServerId: "tw1",
		Enabled:  true,
	}, &pb.IPRotationConfigSecrets{
		ClearVerifyHttpsUrl: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.ClearVerifyHTTPSURL || cfg.VerifyHTTPSURL != "" {
		t.Fatalf("ClearVerifyHTTPSURL=%v VerifyHTTPSURL=%q, want true and empty", cfg.ClearVerifyHTTPSURL, cfg.VerifyHTTPSURL)
	}
}

// P1-7: production policy rejects http:// endpoints and private literal IP
// verification URLs at UpsertIPRotationConfig write time.
func TestUpsertIPRotationConfigRejectsInsecureAndPrivateTargets(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st := &sessionOnlyStore{sessions: map[string]store.Session{
		"admin": {Token: "admin", Role: store.RoleAdmin, Email: "admin@example.com", ExpiresAt: time.Now().Add(time.Hour)},
	}}
	exec := executor.New(nil, nil, nil, nil, nil, executor.Config{})
	r := gin.New()
	Register(r, st, nil, nil, nil, exec)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	client := neolinev1connect.NewIPRotationServiceClient(srv.Client(), srv.URL+BasePath)

	for name, secrets := range map[string]*pb.IPRotationConfigSecrets{
		"plain http endpoint": {EndpointUrl: "http://provider.example.test/rotate"},
		"loopback endpoint":   {EndpointUrl: "https://127.0.0.1:8443/rotate"},
		"metadata verify url": {EndpointUrl: "https://provider.example.test/rotate", VerifyHttpsUrl: "https://169.254.169.254/latest/meta-data"},
		"private verify url":  {EndpointUrl: "https://provider.example.test/rotate", VerifyHttpsUrl: "https://10.0.0.1/health"},
		"loopback verify url": {EndpointUrl: "https://provider.example.test/rotate", VerifyHttpsUrl: "https://127.0.0.1/health"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := client.UpsertIPRotationConfig(context.Background(), withAuth(&pb.UpsertIPRotationConfigRequest{
				Config:  &pb.IPRotationConfig{ServerId: "tw1", Enabled: true},
				Secrets: secrets,
			}, "admin"))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("got err=%v (code=%v), want InvalidArgument", err, connect.CodeOf(err))
			}
		})
	}
}

// P2-8: server-side separation of view, configure, and execute permissions.
// Generic viewers remain blocked on all procedures, while scoped IP rotation
// roles get exactly their tier (reaching handler -> FailedPrecondition because
// no executor is wired, whereas denied calls stop in authInterceptor with
// PermissionDenied).
func TestIPRotationRolePermissionSeparation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st := &sessionOnlyStore{sessions: map[string]store.Session{
		"admin":  {Token: "admin", Role: store.RoleAdmin, Email: "admin@example.com", ExpiresAt: time.Now().Add(time.Hour)},
		"view":   {Token: "view", Role: store.RoleIPRotationViewer, Email: "view@example.com", ExpiresAt: time.Now().Add(time.Hour)},
		"config": {Token: "config", Role: store.RoleIPRotationConfigurator, Email: "cfg@example.com", ExpiresAt: time.Now().Add(time.Hour)},
		"exec":   {Token: "exec", Role: store.RoleIPRotationOperator, Email: "ops@example.com", ExpiresAt: time.Now().Add(time.Hour)},
		"viewer": {Token: "viewer", Role: "viewer", Email: "viewer@example.com", ExpiresAt: time.Now().Add(time.Hour)},
	}}
	r := gin.New()
	Register(r, st, nil, nil, nil, nil)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	client := neolinev1connect.NewIPRotationServiceClient(srv.Client(), srv.URL+BasePath)

	calls := map[string]struct {
		tier string
		call func(token string) error
	}{
		"GetIPRotationConfig": {tier: "view", call: func(tok string) error {
			_, err := client.GetIPRotationConfig(context.Background(), withAuth(&pb.GetIPRotationConfigRequest{ServerId: "tw1"}, tok))
			return err
		}},
		"GetIPRotationOperation": {tier: "view", call: func(tok string) error {
			_, err := client.GetIPRotationOperation(context.Background(), withAuth(&pb.GetIPRotationOperationRequest{ServerId: "tw1", OperationId: "op1"}, tok))
			return err
		}},
		"ListIPRotationOperations": {tier: "view", call: func(tok string) error {
			_, err := client.ListIPRotationOperations(context.Background(), withAuth(&pb.ListIPRotationOperationsRequest{ServerId: "tw1"}, tok))
			return err
		}},
		"UpsertIPRotationConfig": {tier: "configure", call: func(tok string) error {
			_, err := client.UpsertIPRotationConfig(context.Background(), withAuth(&pb.UpsertIPRotationConfigRequest{Config: &pb.IPRotationConfig{ServerId: "tw1"}}, tok))
			return err
		}},
		"DeleteIPRotationConfig": {tier: "configure", call: func(tok string) error {
			_, err := client.DeleteIPRotationConfig(context.Background(), withAuth(&pb.DeleteIPRotationConfigRequest{ServerId: "tw1"}, tok))
			return err
		}},
		"SetIPRotationCurrentIP": {tier: "configure", call: func(tok string) error {
			_, err := client.SetIPRotationCurrentIP(context.Background(), withAuth(&pb.SetIPRotationCurrentIPRequest{ServerId: "tw1", Address: "203.0.113.10"}, tok))
			return err
		}},
		"PreflightIPRotation": {tier: "execute", call: func(tok string) error {
			_, err := client.PreflightIPRotation(context.Background(), withAuth(&pb.PreflightIPRotationRequest{ServerId: "tw1"}, tok))
			return err
		}},
		"SubmitIPRotation": {tier: "execute", call: func(tok string) error {
			_, err := client.SubmitIPRotation(context.Background(), withAuth(&pb.SubmitIPRotationRequest{ServerId: "tw1"}, tok))
			return err
		}},
		"ResolveIPRotationOperation": {tier: "execute", call: func(tok string) error {
			_, err := client.ResolveIPRotationOperation(context.Background(), withAuth(&pb.ResolveIPRotationOperationRequest{ServerId: "tw1", OperationId: "op1"}, tok))
			return err
		}},
	}

	allowed := map[string]map[string]bool{
		"admin":  {"view": true, "configure": true, "execute": true},
		"view":   {"view": true},
		"config": {"view": true, "configure": true},
		"exec":   {"view": true, "execute": true},
		"viewer": {},
	}
	for role, perms := range allowed {
		for proc, info := range calls {
			err := info.call(role)
			got := connect.CodeOf(err)
			if perms[info.tier] {
				// Allowed past authInterceptor; handler fails closed with FailedPrecondition because executor is nil.
				if got != connect.CodeFailedPrecondition {
					t.Errorf("role=%s proc=%s: got %v, want FailedPrecondition (allowed past auth)", role, proc, got)
				}
			} else {
				if got != connect.CodePermissionDenied {
					t.Errorf("role=%s proc=%s: got %v, want PermissionDenied", role, proc, got)
				}
			}
		}
	}
}

// P2-8: ResolveIPRotationOperation rejects setting both observed_ip and
// mark_recovery_failed.
func TestResolveIPRotationRejectsObservedIPWithMarkRecoveryFailed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st := &sessionOnlyStore{sessions: map[string]store.Session{
		"admin": {Token: "admin", Role: store.RoleAdmin, Email: "admin@example.com", ExpiresAt: time.Now().Add(time.Hour)},
	}}
	exec := executor.New(nil, nil, nil, nil, nil, executor.Config{})
	r := gin.New()
	Register(r, st, nil, nil, nil, exec)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	client := neolinev1connect.NewIPRotationServiceClient(srv.Client(), srv.URL+BasePath)

	_, err := client.ResolveIPRotationOperation(context.Background(), withAuth(&pb.ResolveIPRotationOperationRequest{
		ServerId:           "tw1",
		OperationId:        "iprop_1",
		ObservedIp:         "203.0.113.11",
		MarkRecoveryFailed: true,
	}, "admin"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("got err=%v, want InvalidArgument", err)
	}
}
