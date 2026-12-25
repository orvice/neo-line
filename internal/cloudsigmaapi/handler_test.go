package cloudsigmaapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/orvice/neo-line/internal/cloudsigma"
	"github.com/orvice/neo-line/internal/cloudsigma/cloudsigmatest"
	"github.com/orvice/neo-line/internal/store"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// auditRecorder captures the audit entries a handler writes. It also satisfies the
// session getter, so one fake serves both roles the handler needs.
type auditRecorder struct {
	mu      sync.Mutex
	entries []store.AuditLog
	// sessionErr, when set, is returned by GetSession to simulate a store outage.
	sessionErr error
	// sessions is the token to session table.
	sessions map[string]store.Session
}

func newAuditRecorder() *auditRecorder {
	return &auditRecorder{sessions: make(map[string]store.Session)}
}

func (r *auditRecorder) GetSession(_ context.Context, token string) (store.Session, error) {
	if r.sessionErr != nil {
		return store.Session{}, r.sessionErr
	}
	session, ok := r.sessions[token]
	if !ok {
		return store.Session{}, mongo.ErrNoDocuments
	}
	if !session.ExpiresAt.IsZero() && session.ExpiresAt.Before(time.Now()) {
		return store.Session{}, mongo.ErrNoDocuments
	}
	return session, nil
}

func (r *auditRecorder) SaveAuditLog(_ context.Context, entry store.AuditLog) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, entry)
	return nil
}

func (r *auditRecorder) Entries() []store.AuditLog {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]store.AuditLog, len(r.entries))
	copy(out, r.entries)
	return out
}

// testEnv is a mounted admin surface over a mock CloudSigma and a fake session
// store.
type testEnv struct {
	router   *gin.Engine
	audits   *auditRecorder
	registry *cloudsigma.Registry
	mock     *cloudsigmatest.Server
	fixture  cloudsigmatest.Fixture
}

// newTestEnv mounts the admin routes with one enabled binding for the fixture
// instance, plus an admin session and a non-admin session.
func newTestEnv(t *testing.T, mutate func(*cloudsigmatest.Fixture)) *testEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)

	mock := cloudsigmatest.New()
	t.Cleanup(mock.Close)
	fixture := cloudsigmatest.DefaultFixture()
	if mutate != nil {
		mutate(&fixture)
	}
	fixture.Install(mock)

	// A resolver that answers for the declared reference.
	resolver, err := cloudsigma.NewEnvCredentialResolver("clark")
	if err != nil {
		t.Fatalf("NewEnvCredentialResolver: %v", err)
	}
	resolver.LookupEnv = func(key string) (string, bool) {
		switch {
		case strings.HasSuffix(key, "_EMAIL"):
			return fixture.CredentialEmail, true
		case strings.HasSuffix(key, "_PASSWORD"):
			return fixture.CredentialPassword, true
		default:
			return "", false
		}
	}

	bindings := `
bindings:
  - server_id: "srv-1"
    region: "crk"
    instance_uuid: "` + fixture.ServerUUID + `"
    credential_ref: "clark"
    enabled: true
`
	registry, err := cloudsigma.ParseRegistry([]byte(bindings), cloudsigma.RegistryOptions{
		Resolver:          resolver,
		BaseURL:           mock.APIBase,
		AllowLoopbackHTTP: true,
		Timeout:           5 * time.Second,
	})
	if err != nil {
		t.Fatalf("ParseRegistry: %v", err)
	}

	audits := newAuditRecorder()
	audits.sessions["admin-token"] = store.Session{
		Token: "admin-token", UserID: "u-admin", Email: "admin@example.com", Role: store.RoleAdmin,
		ExpiresAt: time.Now().Add(time.Hour),
	}
	audits.sessions["user-token"] = store.Session{
		Token: "user-token", UserID: "u-user", Email: "user@example.com", Role: "user",
		ExpiresAt: time.Now().Add(time.Hour),
	}
	audits.sessions["expired-token"] = store.Session{
		Token: "expired-token", UserID: "u-old", Email: "old@example.com", Role: store.RoleAdmin,
		ExpiresAt: time.Now().Add(-time.Hour),
	}

	router := gin.New()
	if err := Register(router, audits, registry); err != nil {
		t.Fatalf("Register: %v", err)
	}
	return &testEnv{router: router, audits: audits, registry: registry, mock: mock, fixture: fixture}
}

// do issues a request and returns the recorder.
func (e *testEnv) do(method, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

// assertNoSecrets fails if any rendered output contains a planted secret.
func (e *testEnv) assertNoSecrets(t *testing.T, what, rendered string) {
	t.Helper()
	for name, secret := range map[string]string{
		"credential email":    e.fixture.CredentialEmail,
		"credential password": e.fixture.CredentialPassword,
		"vnc_password":        e.fixture.VNCPassword,
		"meta secret":         e.fixture.MetaSecret,
	} {
		if secret != "" && strings.Contains(rendered, secret) {
			t.Fatalf("%s leaked the %s: %s", what, name, rendered)
		}
	}
	for _, field := range []string{"vnc_password", "Authorization", "Basic "} {
		if strings.Contains(rendered, field) {
			t.Fatalf("%s contains %q: %s", what, field, rendered)
		}
	}
}

// -----------------------------------------------------------------------------
// Authentication and authorization matrix.
// -----------------------------------------------------------------------------

// TestAdminAPIRejectsMissingToken covers the 401 case.
func TestAdminAPIRejectsMissingToken(t *testing.T) {
	env := newTestEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })

	for _, path := range []string{
		BasePath + "/servers/srv-1",
		BasePath + "/servers/srv-1/ip",
		BasePath + "/servers/srv-1/precheck",
	} {
		w := env.do(http.MethodGet, path, "")
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s without a token = %d, want 401", path, w.Code)
		}
	}
	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("an unauthenticated request produced %d upstream request(s)", len(requests))
	}
	// The denial is audited.
	entries := env.audits.Entries()
	if len(entries) == 0 {
		t.Fatal("a denied request was not audited")
	}
	for _, entry := range entries {
		if entry.ResourceType != ResourceType {
			t.Fatalf("audit resource_type = %q, want %q", entry.ResourceType, ResourceType)
		}
		if entry.Success {
			t.Fatal("a denied request was audited as successful")
		}
	}
}

// TestAdminAPIRejectsInvalidAndExpiredTokens covers the other 401 shapes.
func TestAdminAPIRejectsInvalidAndExpiredTokens(t *testing.T) {
	env := newTestEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })

	for name, token := range map[string]string{
		"unknown": "no-such-token",
		"expired": "expired-token",
		"garbage": "!!!",
	} {
		w := env.do(http.MethodGet, BasePath+"/servers/srv-1", token)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s token = %d, want 401", name, w.Code)
		}
	}
	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("a rejected token produced %d upstream request(s)", len(requests))
	}
}

// TestAdminAPIRejectsNonAdminSession covers the 403 case.
func TestAdminAPIRejectsNonAdminSession(t *testing.T) {
	env := newTestEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })

	w := env.do(http.MethodGet, BasePath+"/servers/srv-1", "user-token")
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-admin request = %d, want 403", w.Code)
	}
	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("a non-admin request produced %d upstream request(s)", len(requests))
	}
	entries := env.audits.Entries()
	if len(entries) == 0 || entries[len(entries)-1].StatusCode != http.StatusForbidden {
		t.Fatal("the non-admin denial was not audited with 403")
	}
}

// TestAdminAPIRejectsNonGetMethods covers the method guard.
func TestAdminAPIRejectsNonGetMethods(t *testing.T) {
	env := newTestEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		// Even with a valid admin token, a write method is refused.
		w := env.do(method, BasePath+"/servers/srv-1", "admin-token")
		if w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s = %d, want 405", method, w.Code)
		}
		if allow := w.Header().Get("Allow"); allow != http.MethodGet {
			t.Fatalf("%s: Allow header = %q, want GET", method, allow)
		}
	}
	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("a write method produced %d upstream request(s)", len(requests))
	}
}

// TestAdminAPIServesTheThreeEndpoints covers the 200 paths.
func TestAdminAPIServesTheThreeEndpoints(t *testing.T) {
	env := newTestEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })

	t.Run("server", func(t *testing.T) {
		w := env.do(http.MethodGet, BasePath+"/servers/srv-1", "admin-token")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
		}
		var payload cloudsigma.ServerSummary
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if payload.InstanceUUID != env.fixture.ServerUUID {
			t.Fatalf("InstanceUUID = %q", payload.InstanceUUID)
		}
		if payload.AssignmentMode != string(cloudsigma.ModeDHCP) {
			t.Fatalf("AssignmentMode = %q, want dhcp", payload.AssignmentMode)
		}
		env.assertNoSecrets(t, "server response", w.Body.String())
	})

	t.Run("ip", func(t *testing.T) {
		w := env.do(http.MethodGet, BasePath+"/servers/srv-1/ip", "admin-token")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
		}
		var payload cloudsigma.IPInfo
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if payload.PublicIPv4 != env.fixture.DynamicIP {
			t.Fatalf("PublicIPv4 = %q", payload.PublicIPv4)
		}
		env.assertNoSecrets(t, "ip response", w.Body.String())
	})

	t.Run("precheck", func(t *testing.T) {
		w := env.do(http.MethodGet, BasePath+"/servers/srv-1/precheck", "admin-token")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
		}
		var report cloudsigma.Report
		if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if !report.ChangeAllowed || report.Verdict != cloudsigma.VerdictCandidate {
			t.Fatalf("report = %+v, want a candidate", report)
		}
		if !report.CandidateNotAuthorization {
			t.Fatal("the report must state that a candidate is not an authorization")
		}
		env.assertNoSecrets(t, "precheck response", w.Body.String())
	})

	if writes := env.mock.WriteRequestCount(); writes != 0 {
		t.Fatalf("mock received %d write request(s)", writes)
	}
}

// TestAdminAPIReturnsABlockedPrecheckAsASuccessfulCall proves a negative verdict is
// the payload, not an error.
func TestAdminAPIReturnsABlockedPrecheckAsASuccessfulCall(t *testing.T) {
	// The default fixture attaches an ephemeral drive, so the verdict is blocked.
	env := newTestEnv(t, nil)

	w := env.do(http.MethodGet, BasePath+"/servers/srv-1/precheck", "admin-token")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 even for a blocked verdict: %s", w.Code, w.Body.String())
	}
	var report cloudsigma.Report
	if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if report.ChangeAllowed {
		t.Fatal("ChangeAllowed = true despite an ephemeral drive")
	}
	if !report.HasBlockingReason(cloudsigma.ReasonEphemeralDrive) {
		t.Fatalf("blocking reasons = %v, want ephemeral_drive", report.BlockingReasons)
	}
	if report.Disclaimer == "" {
		t.Fatal("a blocked report must carry a disclaimer")
	}
}

// -----------------------------------------------------------------------------
// Cross-instance and unbound guards.
// -----------------------------------------------------------------------------

// TestAdminAPIRejectsUnboundServerIDsWithoutAnUpstreamRequest is the越权 test: a
// server id that is not bound is refused locally.
func TestAdminAPIRejectsUnboundServerIDsWithoutAnUpstreamRequest(t *testing.T) {
	env := newTestEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })

	for _, serverID := range []string{"srv-2", "srv-other", "srv-1-extra"} {
		w := env.do(http.MethodGet, BasePath+"/servers/"+serverID, "admin-token")
		if w.Code != http.StatusNotFound {
			t.Fatalf("unbound server %q = %d, want 404", serverID, w.Code)
		}
		// The message must not reveal whether a binding exists.
		if !strings.Contains(w.Body.String(), "no enabled CloudSigma binding") {
			t.Fatalf("body = %s, want a generic unbound message", w.Body.String())
		}
	}
	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("an unbound server id produced %d upstream request(s)", len(requests))
	}
}

// TestAdminAPIIgnoresCrossInstanceQueryParameters proves a caller cannot redirect a
// read by attaching instance parameters.
func TestAdminAPIIgnoresCrossInstanceQueryParameters(t *testing.T) {
	env := newTestEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })

	// Attach every parameter a caller might use to reach another instance.
	w := env.do(http.MethodGet, BasePath+"/servers/srv-1"+
		"?instance_uuid="+env.fixture.OtherServerUUID+
		"&region=zrh&credential_ref=other&url=https://evil.example/", "admin-token")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	// The response must still describe the bound instance.
	var payload cloudsigma.ServerSummary
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if payload.InstanceUUID != env.fixture.ServerUUID {
		t.Fatalf("InstanceUUID = %q, want the bound instance despite the query", payload.InstanceUUID)
	}
	// Only the bound instance's own path was read.
	for _, path := range env.mock.Paths() {
		if !strings.HasPrefix(path, "servers/"+env.fixture.ServerUUID+"/") {
			t.Fatalf("the handler read an unexpected path: %s", path)
		}
	}
	if writes := env.mock.WriteRequestCount(); writes != 0 {
		t.Fatalf("mock received %d write request(s)", writes)
	}
}

// TestAdminAPIReturnsNoRouteWhenDisabled proves the routes are not mounted at all
// when the feature is unconfigured, so a disabled deployment cannot be probed.
func TestAdminAPIReturnsNoRouteWhenDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	disabled, err := cloudsigma.LoadRegistry("", cloudsigma.RegistryOptions{})
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	router := gin.New()
	audits := newAuditRecorder()
	audits.sessions["admin-token"] = store.Session{Token: "admin-token", Role: store.RoleAdmin}
	if err := Register(router, audits, disabled); err != nil {
		t.Fatalf("Register: %v", err)
	}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, BasePath+"/servers/srv-1", nil)
	req.Header.Set("Authorization", "Bearer admin-token")
	router.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 when the surface is not mounted", w.Code)
	}
}

// TestAdminAPIRejectsMissingDependencies covers the constructor guards.
func TestAdminAPIRejectsMissingDependencies(t *testing.T) {
	if _, err := NewHandler(nil, nil); err == nil {
		t.Fatal("NewHandler accepted a nil session store")
	}
	audits := newAuditRecorder()
	if _, err := NewHandler(audits, nil); err == nil {
		t.Fatal("NewHandler accepted a nil registry")
	}
}

// -----------------------------------------------------------------------------
// Upstream failure mapping and audit content.
// -----------------------------------------------------------------------------

// TestAdminAPIMapsUpstreamFailures covers the error translation: a supplier failure
// must not leak the upstream body or the URL.
func TestAdminAPIMapsUpstreamFailures(t *testing.T) {
	cases := map[string]struct {
		status int
		want   int
	}{
		"unauthorized": {status: http.StatusUnauthorized, want: http.StatusBadGateway},
		"forbidden":    {status: http.StatusForbidden, want: http.StatusBadGateway},
		"server error": {status: http.StatusInternalServerError, want: http.StatusBadGateway},
		"not found":    {status: http.StatusNotFound, want: http.StatusNotFound},
		"rate limited": {status: http.StatusTooManyRequests, want: http.StatusBadGateway},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := newTestEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
			env.mock.Handle("servers/"+env.fixture.ServerUUID+"/", func(w http.ResponseWriter, _ *http.Request) {
				cloudsigmatest.WriteRaw(w, tc.status,
					`{"error":"upstream said `+env.fixture.CredentialPassword+` for `+env.fixture.VNCPassword+`"}`)
			})

			w := env.do(http.MethodGet, BasePath+"/servers/srv-1", "admin-token")
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d", w.Code, tc.want)
			}
			// The upstream body must not reach the caller.
			env.assertNoSecrets(t, "error response", w.Body.String())
			if strings.Contains(w.Body.String(), "upstream said") {
				t.Fatalf("the error response echoed the upstream body: %s", w.Body.String())
			}
		})
	}
}

// TestAdminAPIAuditsEveryCallWithoutSecrets proves the audit trail is complete and
// clean.
func TestAdminAPIAuditsEveryCallWithoutSecrets(t *testing.T) {
	env := newTestEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })

	// A success, a denial, and an unbound miss.
	env.do(http.MethodGet, BasePath+"/servers/srv-1/precheck", "admin-token")
	env.do(http.MethodGet, BasePath+"/servers/srv-1", "user-token")
	env.do(http.MethodGet, BasePath+"/servers/srv-2", "admin-token")

	entries := env.audits.Entries()
	if len(entries) != 3 {
		t.Fatalf("audited %d entries, want 3", len(entries))
	}

	success := entries[0]
	if !success.Success || success.StatusCode != http.StatusOK {
		t.Fatalf("the successful call was not audited as such: %+v", success)
	}
	if success.Action != ActionPrecheck {
		t.Fatalf("action = %q, want %q", success.Action, ActionPrecheck)
	}
	if success.ResourceType != ResourceType {
		t.Fatalf("resource_type = %q, want %q", success.ResourceType, ResourceType)
	}
	if success.ResourceID != "srv-1" {
		t.Fatalf("resource_id = %q, want srv-1", success.ResourceID)
	}
	if success.ActorEmail != "admin@example.com" {
		t.Fatalf("actor_email = %q, want the admin", success.ActorEmail)
	}
	if success.ActorID != "u-admin" {
		t.Fatalf("actor_id = %q, want the admin id", success.ActorID)
	}

	denied := entries[1]
	if denied.Success || denied.StatusCode != http.StatusForbidden {
		t.Fatalf("the non-admin call was not audited as denied: %+v", denied)
	}
	unbound := entries[2]
	if unbound.Success || unbound.StatusCode != http.StatusNotFound {
		t.Fatalf("the unbound call was not audited as a miss: %+v", unbound)
	}

	// No audit field may carry a secret.
	for _, entry := range entries {
		rendered, err := json.Marshal(entry)
		if err != nil {
			t.Fatalf("Marshal(audit): %v", err)
		}
		env.assertNoSecrets(t, "audit entry", string(rendered))
	}
}

// TestAdminAPIAuditSurvivesAStoreFailure proves a failing audit save does not turn a
// successful read into an error.
func TestAdminAPIAuditSurvivesAStoreFailure(t *testing.T) {
	env := newTestEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	// Replace the recorder with one whose save fails.
	failing := &failingAuditStore{
		sessions: env.audits.sessions,
	}
	router := gin.New()
	if err := Register(router, failing, env.registry); err != nil {
		t.Fatalf("Register: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, BasePath+"/servers/srv-1", nil)
	req.Header.Set("Authorization", "Bearer admin-token")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 despite an audit save failure", w.Code)
	}
}

// failingAuditStore answers sessions but fails every audit save.
type failingAuditStore struct {
	sessions map[string]store.Session
}

func (f *failingAuditStore) GetSession(_ context.Context, token string) (store.Session, error) {
	session, ok := f.sessions[token]
	if !ok {
		return store.Session{}, mongo.ErrNoDocuments
	}
	return session, nil
}

func (f *failingAuditStore) SaveAuditLog(context.Context, store.AuditLog) error {
	return context.DeadlineExceeded
}

// TestAdminAPIReturnsInternalErrorOnSessionStoreOutage proves an outage is not
// mistaken for an unauthenticated caller.
func TestAdminAPIReturnsInternalErrorOnSessionStoreOutage(t *testing.T) {
	env := newTestEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	env.audits.sessionErr = context.DeadlineExceeded

	w := env.do(http.MethodGet, BasePath+"/servers/srv-1", "admin-token")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 on a session store outage", w.Code)
	}
	if requests := env.mock.Requests(); len(requests) != 0 {
		t.Fatalf("a store outage produced %d upstream request(s)", len(requests))
	}
}

// TestBearerTokenParsing covers the header parser.
func TestBearerTokenParsing(t *testing.T) {
	cases := map[string]string{
		"Bearer abc":    "abc",
		"bearer abc":    "abc",
		"BEARER abc":    "abc",
		"Bearer  abc  ": "abc",
		"":              "",
		"abc":           "",
		"Basic abc":     "",
		"Bearer ":       "",
	}
	for header, want := range cases {
		if got := bearerToken(header); got != want {
			t.Fatalf("bearerToken(%q) = %q, want %q", header, got, want)
		}
	}
}

// TestActionFromPath covers the denied-request action attribution.
func TestActionFromPath(t *testing.T) {
	cases := map[string]string{
		BasePath + "/servers/srv-1":          ActionGetServer,
		BasePath + "/servers/srv-1/ip":       ActionGetIPInfo,
		BasePath + "/servers/srv-1/precheck": ActionPrecheck,
	}
	for path, want := range cases {
		if got := actionFromPath(path); got != want {
			t.Fatalf("actionFromPath(%q) = %q, want %q", path, got, want)
		}
	}
}

// TestAdminAPIRejectsADisabledBindingWithoutAnUpstreamRequest pins finding 5 on the
// Admin surface: a server id whose binding is present in the file but parked with
// enabled: false must be refused locally, exactly like an absent id, and must cost
// no upstream request.
func TestAdminAPIRejectsADisabledBindingWithoutAnUpstreamRequest(t *testing.T) {
	env := newTestEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })

	// Rebuild the router over a registry that parks srv-1 and enables a second id.
	gin.SetMode(gin.TestMode)
	mock := env.mock
	fixture := env.fixture
	resolver, err := cloudsigma.NewEnvCredentialResolver("clark")
	if err != nil {
		t.Fatalf("NewEnvCredentialResolver: %v", err)
	}
	resolver.LookupEnv = func(key string) (string, bool) {
		switch {
		case strings.HasSuffix(key, "_EMAIL"):
			return fixture.CredentialEmail, true
		case strings.HasSuffix(key, "_PASSWORD"):
			return fixture.CredentialPassword, true
		default:
			return "", false
		}
	}
	bindings := `
bindings:
  - server_id: "srv-parked"
    region: "crk"
    instance_uuid: "` + fixture.ServerUUID + `"
    credential_ref: "clark"
    enabled: false
  - server_id: "srv-enabled"
    region: "crk"
    instance_uuid: "` + fixture.OtherServerUUID + `"
    credential_ref: "clark"
    enabled: true
`
	registry, err := cloudsigma.ParseRegistry([]byte(bindings), cloudsigma.RegistryOptions{
		Resolver:          resolver,
		BaseURL:           mock.APIBase,
		AllowLoopbackHTTP: true,
	})
	if err != nil {
		t.Fatalf("ParseRegistry: %v", err)
	}

	audits := newAuditRecorder()
	audits.sessions["admin-token"] = store.Session{
		Token: "admin-token", UserID: "u-admin", Email: "admin@example.com", Role: store.RoleAdmin,
		ExpiresAt: time.Now().Add(time.Hour),
	}
	router := gin.New()
	if err := Register(router, audits, registry); err != nil {
		t.Fatalf("Register: %v", err)
	}
	mock.Reset()

	for _, path := range []string{
		BasePath + "/servers/srv-parked",
		BasePath + "/servers/srv-parked/ip",
		BasePath + "/servers/srv-parked/precheck",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer admin-token")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("GET %s on a parked binding = %d, want 404", path, w.Code)
		}
	}
	if requests := mock.Requests(); len(requests) != 0 {
		t.Fatalf("a parked binding produced %d upstream request(s)", len(requests))
	}
}

// TestAdminAPIRecordsActorIDOnForbidden proves the 403 audit entry carries the
// session's user id, so a denial can be joined to the account by id and not only
// by email.
func TestAdminAPIRecordsActorIDOnForbidden(t *testing.T) {
	env := newTestEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })

	w := env.do(http.MethodGet, BasePath+"/servers/srv-1", "user-token")
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", w.Code)
	}
	entries := env.audits.Entries()
	if len(entries) == 0 {
		t.Fatal("the denial was not audited")
	}
	entry := entries[len(entries)-1]
	if entry.StatusCode != http.StatusForbidden {
		t.Fatalf("status_code = %d, want 403", entry.StatusCode)
	}
	if entry.ActorID != "u-user" {
		t.Fatalf("actor_id = %q, want u-user", entry.ActorID)
	}
	if entry.ActorEmail != "user@example.com" {
		t.Fatalf("actor_email = %q, want user@example.com", entry.ActorEmail)
	}
}
