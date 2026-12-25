package connectapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/orvice/neo-line/internal/iphistory"
	"github.com/orvice/neo-line/internal/store"
	"github.com/orvice/neo-line/internal/store/storetest"
)

// ipHistoryEnv serves the real Connect handlers (auth + audit interceptors
// included) over HTTP, backed by the fake store and a scripted resolver.
type ipHistoryEnv struct {
	store    *ipHistoryTestStore
	resolver *scriptedResolver
	manager  *iphistory.Manager
	router   *gin.Engine
}

func newIPHistoryEnv(t *testing.T) *ipHistoryEnv {
	t.Helper()
	st := newIPHistoryTestStore()
	st.addServer("srv_1")
	st.addServer("srv_2")
	st.addSession("admin-token", store.RoleAdmin)
	st.addSession("viewer-token", "viewer")
	st.addSessionExpiring("expired-token", "viewer", time.Now().Add(-time.Minute))
	st.addToken("mcp_granted", "granted")
	st.addToken("mcp_readonly", "readonly")

	resolver := &scriptedResolver{obs: iphistory.DNSObservation{
		IPv4: []string{"192.0.2.10"}, IPv6: []string{"2001:db8::1"}, MinTTLSeconds: 120,
	}}
	mgr := iphistory.NewManager(st, resolver, iphistory.Config{})
	mgr.SetReplicaID("replica-connect-test")

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, st, nil, nil, mgr, nil)
	return &ipHistoryEnv{store: st, resolver: resolver, manager: mgr, router: r}
}

// call posts one Connect request with the given bearer token.
func (e *ipHistoryEnv) call(t *testing.T, procedure string, body any, token string) *httptest.ResponseRecorder {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, BasePath+procedure, strings.NewReader(string(payload)))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

// decode unmarshals a successful response body.
func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var out T
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v body=%s", err, w.Body.String())
	}
	return out
}

// everyProcedure is the full RPC surface, so the permission tests cannot miss a
// method added later without failing here.
func everyProcedure() []string {
	return []string{
		"/neoline.v1.ServerIPHistoryService/GetServerIPTracker",
		"/neoline.v1.ServerIPHistoryService/UpsertServerIPTracker",
		"/neoline.v1.ServerIPHistoryService/DeleteServerIPTracker",
		"/neoline.v1.ServerIPHistoryService/ListServerIPHistory",
		"/neoline.v1.ServerIPHistoryService/RefreshServerIP",
		"/neoline.v1.ServerIPHistoryService/ListServerIPRefreshGrants",
		"/neoline.v1.ServerIPHistoryService/GrantServerIPRefresh",
		"/neoline.v1.ServerIPHistoryService/RevokeServerIPRefresh",
	}
}

// TestIPHistoryServiceRequiresAuthAndAdmin covers the permission matrix: every
// procedure is 401 without a session and 403 for a non-admin session, and no
// rejected call reaches the observation engine.
func TestIPHistoryServiceRequiresAuthAndAdmin(t *testing.T) {
	env := newIPHistoryEnv(t)
	env.store.seedTracker(store.ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true,
		Health:        store.ServerIPObservationHealthHealthy,
		IPv4Addresses: []string{"192.0.2.10"},
		Version:       1,
	})

	t.Run("anonymous is unauthenticated", func(t *testing.T) {
		for _, procedure := range everyProcedure() {
			w := env.call(t, procedure, map[string]any{"serverId": "srv_1"}, "")
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("%s: status = %d, want 401", procedure, w.Code)
			}
		}
	})

	t.Run("expired session is unauthenticated", func(t *testing.T) {
		for _, procedure := range everyProcedure() {
			w := env.call(t, procedure, map[string]any{"serverId": "srv_1"}, "expired-token")
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("%s: status = %d, want 401", procedure, w.Code)
			}
		}
	})

	t.Run("non-admin session is forbidden", func(t *testing.T) {
		for _, procedure := range everyProcedure() {
			w := env.call(t, procedure, map[string]any{"serverId": "srv_1"}, "viewer-token")
			if w.Code != http.StatusForbidden {
				t.Fatalf("%s: status = %d, want 403", procedure, w.Code)
			}
		}
	})

	// A rejected refresh must never have run a lookup.
	if got := env.resolver.callCount(); got != 0 {
		t.Fatalf("rejected calls triggered %d DNS lookups, want 0", got)
	}

	// Every rejection is audited, including the 401 and 403 cases.
	var unauthorized, forbidden int
	for _, entry := range env.store.auditEntries() {
		switch entry.StatusCode {
		case http.StatusUnauthorized:
			unauthorized++
		case http.StatusForbidden:
			forbidden++
		}
	}
	// Both the anonymous and the expired-session pass produce a 401 per RPC.
	if want := 2 * len(everyProcedure()); unauthorized != want {
		t.Fatalf("401 audit entries = %d, want %d", unauthorized, want)
	}
	if forbidden != len(everyProcedure()) {
		t.Fatalf("403 audit entries = %d, want %d", forbidden, len(everyProcedure()))
	}
}

// TestIPHistoryAuditMapping covers the audit metadata: the resource type is its
// own value and a refresh/grant/revoke is never recorded as a plain read.
func TestIPHistoryAuditMapping(t *testing.T) {
	cases := map[string]string{
		"/neoline.v1.ServerIPHistoryService/GetServerIPTracker":        "read",
		"/neoline.v1.ServerIPHistoryService/UpsertServerIPTracker":     "update",
		"/neoline.v1.ServerIPHistoryService/DeleteServerIPTracker":     "delete",
		"/neoline.v1.ServerIPHistoryService/ListServerIPHistory":       "read",
		"/neoline.v1.ServerIPHistoryService/RefreshServerIP":           "refresh",
		"/neoline.v1.ServerIPHistoryService/ListServerIPRefreshGrants": "read",
		"/neoline.v1.ServerIPHistoryService/GrantServerIPRefresh":      "grant",
		"/neoline.v1.ServerIPHistoryService/RevokeServerIPRefresh":     "revoke",
	}
	for procedure, wantAction := range cases {
		if got := auditAction(procedure); got != wantAction {
			t.Fatalf("%s action = %q, want %q", procedure, got, wantAction)
		}
		if got := auditResourceType(procedure); got != "server_ip_history" {
			t.Fatalf("%s resource type = %q, want server_ip_history", procedure, got)
		}
		if !requiresAdmin(procedure) {
			t.Fatalf("%s must require the admin role", procedure)
		}
	}
}

// TestIPHistoryUpsertValidatesAndRejectsIPs covers configuration validation: a
// pure IP and an invalid hostname are InvalidArgument, an unknown Server is
// NotFound, and a valid host is stored normalized.
func TestIPHistoryUpsertValidatesAndRejectsIPs(t *testing.T) {
	env := newIPHistoryEnv(t)
	const procedure = "/neoline.v1.ServerIPHistoryService/UpsertServerIPTracker"

	t.Run("rejects a bare IPv4", func(t *testing.T) {
		w := env.call(t, procedure, map[string]any{
			"serverId": "srv_1", "ddnsHost": "192.0.2.10", "enabled": true,
		}, "admin-token")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("rejects a bare IPv6", func(t *testing.T) {
		w := env.call(t, procedure, map[string]any{
			"serverId": "srv_1", "ddnsHost": "2001:db8::1", "enabled": true,
		}, "admin-token")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("rejects an invalid hostname", func(t *testing.T) {
		for _, host := range []string{"", "localhost", "host_name.example.com", "http://example.com"} {
			w := env.call(t, procedure, map[string]any{
				"serverId": "srv_1", "ddnsHost": host, "enabled": true,
			}, "admin-token")
			if w.Code != http.StatusBadRequest {
				t.Fatalf("host %q: status = %d, want 400", host, w.Code)
			}
		}
	})

	t.Run("unknown server is not found", func(t *testing.T) {
		w := env.call(t, procedure, map[string]any{
			"serverId": "srv_missing", "ddnsHost": "ddns.example.com", "enabled": true,
		}, "admin-token")
		if w.Code != http.StatusNotFound && w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 404 (or 400 for invalid server ids)", w.Code)
		}
	})

	t.Run("missing server_id is invalid", func(t *testing.T) {
		w := env.call(t, procedure, map[string]any{"ddnsHost": "ddns.example.com"}, "admin-token")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", w.Code)
		}
	})

	t.Run("valid host is normalized and stored", func(t *testing.T) {
		out := decode[map[string]any](t, env.call(t, procedure, map[string]any{
			"serverId": "srv_1", "ddnsHost": "DDNS.Example.COM.", "enabled": true, "intervalSeconds": 120,
		}, "admin-token"))
		tracker := out["tracker"].(map[string]any)
		if got := tracker["ddnsHost"]; got != "ddns.example.com" {
			t.Fatalf("ddns_host = %v, want the normalized name", got)
		}
		if got := tracker["enabled"]; got != true {
			t.Fatalf("enabled = %v", got)
		}
		if got := tracker["intervalSeconds"]; got != float64(120) {
			t.Fatalf("interval_seconds = %v, want 120", got)
		}
	})
}

// TestIPHistoryGetAndDelete covers the read/delete lifecycle including NotFound
// for a Server that was never tracked.
func TestIPHistoryGetAndDelete(t *testing.T) {
	env := newIPHistoryEnv(t)

	t.Run("untracked server is not found", func(t *testing.T) {
		w := env.call(t, "/neoline.v1.ServerIPHistoryService/GetServerIPTracker",
			map[string]any{"serverId": "srv_1"}, "admin-token")
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 body=%s", w.Code, w.Body.String())
		}
	})

	env.store.seedTracker(store.ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true, IntervalSeconds: 300,
		IPv4Addresses:  []string{"192.0.2.10", "192.0.2.20"},
		IPv6Addresses:  []string{"2001:db8::1"},
		Health:         store.ServerIPObservationHealthHealthy,
		LastTTLSeconds: 120,
		LastObservedAt: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC),
		LastSuccessAt:  time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC),
		Version:        1,
	})

	t.Run("tracked server reports its observation", func(t *testing.T) {
		out := decode[map[string]any](t, env.call(t, "/neoline.v1.ServerIPHistoryService/GetServerIPTracker",
			map[string]any{"serverId": "srv_1"}, "admin-token"))
		tracker := out["tracker"].(map[string]any)
		if got := tracker["ddnsHost"]; got != "ddns.example.com" {
			t.Fatalf("ddns_host = %v", got)
		}
		ipv4 := tracker["ipv4Addresses"].([]any)
		if len(ipv4) != 2 || ipv4[0] != "192.0.2.10" || ipv4[1] != "192.0.2.20" {
			t.Fatalf("ipv4 = %v", ipv4)
		}
		if got := tracker["health"]; got != "SERVER_IP_OBSERVATION_HEALTH_HEALTHY" {
			t.Fatalf("health = %v", got)
		}
		if got := tracker["lastTtlSeconds"]; got != float64(120) {
			t.Fatalf("last_ttl_seconds = %v", got)
		}
	})

	t.Run("missing server_id is invalid", func(t *testing.T) {
		w := env.call(t, "/neoline.v1.ServerIPHistoryService/GetServerIPTracker", map[string]any{}, "admin-token")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", w.Code)
		}
	})

	t.Run("delete removes the tracker", func(t *testing.T) {
		w := env.call(t, "/neoline.v1.ServerIPHistoryService/DeleteServerIPTracker",
			map[string]any{"serverId": "srv_1"}, "admin-token")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
		}
		w = env.call(t, "/neoline.v1.ServerIPHistoryService/GetServerIPTracker",
			map[string]any{"serverId": "srv_1"}, "admin-token")
		if w.Code != http.StatusNotFound {
			t.Fatalf("status after delete = %d, want 404", w.Code)
		}
	})

	t.Run("delete of an untracked server is not found", func(t *testing.T) {
		w := env.call(t, "/neoline.v1.ServerIPHistoryService/DeleteServerIPTracker",
			map[string]any{"serverId": "srv_1"}, "admin-token")
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", w.Code)
		}
	})
}

// TestIPHistoryListPagingAndOperationFilter covers pagination and the reserved
// operation_id filter.
func TestIPHistoryListPagingAndOperationFilter(t *testing.T) {
	env := newIPHistoryEnv(t)
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	entries := make([]store.ServerIPHistoryEntry, 0, 5)
	for i := 0; i < 5; i++ {
		entries = append(entries, store.ServerIPHistoryEntry{
			ID:           "siph_" + string(rune('a'+i)),
			ServerID:     "srv_1",
			DDNSHost:     "ddns.example.com",
			CurrentIPv4:  []string{"192.0.2." + string(rune('1'+i))},
			ObservedAt:   base.Add(time.Duration(i) * time.Minute),
			ChangeSource: store.ChangeSourceUnknown,
		})
	}
	env.store.seedHistory(entries...)

	t.Run("newest first with a page size", func(t *testing.T) {
		out := decode[map[string]any](t, env.call(t, "/neoline.v1.ServerIPHistoryService/ListServerIPHistory",
			map[string]any{"serverId": "srv_1", "pageSize": 2}, "admin-token"))
		got := out["entries"].([]any)
		if len(got) != 2 {
			t.Fatalf("entries = %d, want 2", len(got))
		}
		first := got[0].(map[string]any)
		if first["id"] != "siph_e" {
			t.Fatalf("first entry = %v, want the newest", first["id"])
		}
		if out["nextPageToken"] == "" {
			t.Fatal("next_page_token must be set when more rows exist")
		}
		// The reserved correlation field is exposed and empty for sampling.
		if got := first["operationId"]; got != "" && got != nil {
			t.Fatalf("operation_id = %v, want empty", got)
		}
		if got := first["changeSource"]; got != "CHANGE_SOURCE_UNKNOWN" {
			t.Fatalf("change_source = %v", got)
		}
	})

	t.Run("next page follows the token", func(t *testing.T) {
		first := decode[map[string]any](t, env.call(t, "/neoline.v1.ServerIPHistoryService/ListServerIPHistory",
			map[string]any{"serverId": "srv_1", "pageSize": 2}, "admin-token"))
		token, _ := first["nextPageToken"].(string)
		second := decode[map[string]any](t, env.call(t, "/neoline.v1.ServerIPHistoryService/ListServerIPHistory",
			map[string]any{"serverId": "srv_1", "pageSize": 2, "pageToken": token}, "admin-token"))
		got := second["entries"].([]any)
		if len(got) != 2 {
			t.Fatalf("second page entries = %d, want 2", len(got))
		}
		if got[0].(map[string]any)["id"] != "siph_c" {
			t.Fatalf("second page starts at %v, want siph_c", got[0].(map[string]any)["id"])
		}
	})

	t.Run("operation filter narrows the page", func(t *testing.T) {
		env.store.seedHistory(store.ServerIPHistoryEntry{
			ID: "siph_correlated", ServerID: "srv_1", DDNSHost: "ddns.example.com",
			ObservedAt: base.Add(time.Hour), ChangeSource: store.ChangeSourceUnknown,
			OperationID: "op_42",
		})
		out := decode[map[string]any](t, env.call(t, "/neoline.v1.ServerIPHistoryService/ListServerIPHistory",
			map[string]any{"serverId": "srv_1", "operationId": "op_42"}, "admin-token"))
		got := entriesOf(out)
		if len(got) != 1 {
			t.Fatalf("entries = %d, want only the correlated row", len(got))
		}
		if got[0].(map[string]any)["operationId"] != "op_42" {
			t.Fatalf("operation_id = %v", got[0].(map[string]any)["operationId"])
		}
	})

	t.Run("missing server_id is invalid", func(t *testing.T) {
		w := env.call(t, "/neoline.v1.ServerIPHistoryService/ListServerIPHistory", map[string]any{}, "admin-token")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", w.Code)
		}
	})
}

// TestIPHistoryRefreshSuccessAndFailure covers the admin manual refresh: a
// successful sample records a change, and a failed sample keeps the last valid
// addresses while reporting health=ERROR.
func TestIPHistoryRefreshSuccessAndFailure(t *testing.T) {
	env := newIPHistoryEnv(t)
	const procedure = "/neoline.v1.ServerIPHistoryService/RefreshServerIP"

	env.store.seedTracker(store.ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true,
		Health: store.ServerIPObservationHealthUnknown, Version: 1,
	})

	t.Run("first refresh records a change", func(t *testing.T) {
		out := decode[map[string]any](t, env.call(t, procedure, map[string]any{"serverId": "srv_1"}, "admin-token"))
		if got := out["changed"]; got != true {
			t.Fatalf("changed = %v, want true", got)
		}
		tracker := out["tracker"].(map[string]any)
		ipv4 := tracker["ipv4Addresses"].([]any)
		if len(ipv4) != 1 || ipv4[0] != "192.0.2.10" {
			t.Fatalf("ipv4 = %v", ipv4)
		}
		entry := out["historyEntry"].(map[string]any)
		if entry["changeSource"] != "CHANGE_SOURCE_UNKNOWN" {
			t.Fatalf("change_source = %v", entry["changeSource"])
		}
	})

	t.Run("identical refresh is not a change", func(t *testing.T) {
		out := decode[map[string]any](t, env.call(t, procedure, map[string]any{"serverId": "srv_1"}, "admin-token"))
		// protojson omits a false boolean, so absence is the negative result.
		if got := out["changed"]; got != nil && got != false {
			t.Fatalf("changed = %v, want false/absent", got)
		}
		if _, present := out["historyEntry"]; present {
			t.Fatal("an unchanged refresh must not return a history entry")
		}
	})

	t.Run("failed refresh keeps the last valid value", func(t *testing.T) {
		env.resolver.mu.Lock()
		env.resolver.err = errors.New("SERVFAIL")
		env.resolver.mu.Unlock()

		out := decode[map[string]any](t, env.call(t, procedure, map[string]any{"serverId": "srv_1"}, "admin-token"))
		if got := out["changed"]; got != nil && got != false {
			t.Fatalf("changed = %v, want false/absent on failure", got)
		}
		tracker := out["tracker"].(map[string]any)
		if got := tracker["health"]; got != "SERVER_IP_OBSERVATION_HEALTH_ERROR" {
			t.Fatalf("health = %v, want ERROR", got)
		}
		ipv4 := tracker["ipv4Addresses"].([]any)
		if len(ipv4) != 1 || ipv4[0] != "192.0.2.10" {
			t.Fatalf("ipv4 = %v, want the last valid address preserved", ipv4)
		}
		if got := tracker["consecutiveFailures"]; got != float64(1) {
			t.Fatalf("consecutive_failures = %v, want 1", got)
		}
		if got := tracker["lastError"]; got == "" || got == nil {
			t.Fatal("last_error must carry the failure summary")
		}
	})

	t.Run("untracked server is not found", func(t *testing.T) {
		w := env.call(t, procedure, map[string]any{"serverId": "srv_2"}, "admin-token")
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", w.Code)
		}
	})

	t.Run("missing server_id is invalid", func(t *testing.T) {
		w := env.call(t, procedure, map[string]any{}, "admin-token")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", w.Code)
		}
	})

	// The refresh attempts are audited with the dedicated refresh action.
	var refreshes int
	for _, entry := range env.store.auditEntriesFor("server_ip_history") {
		if entry.Action == "refresh" {
			refreshes++
		}
	}
	if refreshes < 4 {
		t.Fatalf("refresh audit entries = %d, want at least the 4 admin attempts", refreshes)
	}
}

// TestIPHistoryRefreshRejectsBusyLease covers concurrency: a live lease held by
// another replica surfaces as FailedPrecondition rather than a silent no-op.
func TestIPHistoryRefreshRejectsBusyLease(t *testing.T) {
	env := newIPHistoryEnv(t)
	expires := time.Now().Add(time.Minute)
	env.store.seedTracker(store.ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true,
		Health: store.ServerIPObservationHealthHealthy, Version: 1,
		LeaseOwner: "replica-other", LeaseExpiresAt: &expires,
	})

	w := env.call(t, "/neoline.v1.ServerIPHistoryService/RefreshServerIP",
		map[string]any{"serverId": "srv_1"}, "admin-token")
	// The Connect protocol carries failed_precondition in the body; the HTTP
	// status stays 400.
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "failed_precondition") {
		t.Fatalf("status = %d body=%s, want 400 failed_precondition", w.Code, w.Body.String())
	}
	if got := env.resolver.callCount(); got != 0 {
		t.Fatalf("a busy lease triggered %d DNS lookups, want 0", got)
	}
}

// TestIPHistoryRefreshGrantLifecycle covers the admin management of MCP refresh
// authorization: grant, list, revoke, plus the error cases.
func TestIPHistoryRefreshGrantLifecycle(t *testing.T) {
	env := newIPHistoryEnv(t)

	t.Run("grant an existing token", func(t *testing.T) {
		out := decode[map[string]any](t, env.call(t, "/neoline.v1.ServerIPHistoryService/GrantServerIPRefresh",
			map[string]any{"mcpTokenId": "mcp_readonly"}, "admin-token"))
		grant := out["grant"].(map[string]any)
		if grant["mcpTokenId"] != "mcp_readonly" {
			t.Fatalf("grant = %v", grant)
		}
		if grant["mcpTokenName"] != "readonly" {
			t.Fatalf("token name = %v", grant["mcpTokenName"])
		}
		// Attribution is the admin's email, never a credential.
		if got, _ := grant["grantedBy"].(string); !strings.Contains(got, "@") {
			t.Fatalf("granted_by = %q, want the admin email", got)
		}
	})

	t.Run("grant is idempotent", func(t *testing.T) {
		decode[map[string]any](t, env.call(t, "/neoline.v1.ServerIPHistoryService/GrantServerIPRefresh",
			map[string]any{"mcpTokenId": "mcp_readonly"}, "admin-token"))
		out := decode[map[string]any](t, env.call(t, "/neoline.v1.ServerIPHistoryService/ListServerIPRefreshGrants",
			map[string]any{}, "admin-token"))
		if got := grantCount(out); got != 1 {
			t.Fatalf("grants = %d, want 1 after granting twice", got)
		}
	})

	t.Run("unknown token is not found", func(t *testing.T) {
		w := env.call(t, "/neoline.v1.ServerIPHistoryService/GrantServerIPRefresh",
			map[string]any{"mcpTokenId": "mcp_missing"}, "admin-token")
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("missing token id is invalid", func(t *testing.T) {
		w := env.call(t, "/neoline.v1.ServerIPHistoryService/GrantServerIPRefresh", map[string]any{}, "admin-token")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", w.Code)
		}
	})

	t.Run("revoke removes the grant", func(t *testing.T) {
		w := env.call(t, "/neoline.v1.ServerIPHistoryService/RevokeServerIPRefresh",
			map[string]any{"mcpTokenId": "mcp_readonly"}, "admin-token")
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
		}
		out := decode[map[string]any](t, env.call(t, "/neoline.v1.ServerIPHistoryService/ListServerIPRefreshGrants",
			map[string]any{}, "admin-token"))
		// An empty repeated field is omitted from the JSON response.
		if got := grantCount(out); got != 0 {
			t.Fatalf("grants = %d, want 0 after revoke", got)
		}
	})

	t.Run("revoking a missing grant is not found", func(t *testing.T) {
		w := env.call(t, "/neoline.v1.ServerIPHistoryService/RevokeServerIPRefresh",
			map[string]any{"mcpTokenId": "mcp_readonly"}, "admin-token")
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", w.Code)
		}
	})
}

// TestIPHistoryNotOnPublicStatusPage proves the public overview never exposes
// tracking data, anonymously or with a session. It uses the real in-memory store
// (which implements the status-page cache) wrapped so it also carries the DDNS
// tracking capability, exactly as MongoStore does in production.
func TestIPHistoryNotOnPublicStatusPage(t *testing.T) {
	mem := storetest.NewMemory()
	mem.Seed(
		[]store.Server{{ID: "srv_1", Name: "srv_1", Enabled: true, Visibility: store.VisibilityPublic}},
		[]store.Monitor{{ID: "m1", Name: "m1", ServerID: "srv_1", Enabled: true, GroupIDs: []string{"g1"}}},
		[]store.MonitorGroup{{ID: "g1", Name: "g1"}},
	)
	mem.AddSession("admin-token", store.RoleAdmin, time.Now().Add(time.Hour))
	mem.AddSession("viewer-token", "viewer", time.Now().Add(time.Hour))

	st := newMemoryWithIPHistory(mem, newIPHistoryTestStore())
	st.ip.addServer("srv_1")
	st.ip.seedTracker(store.ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "secret-ddns.example.com", Enabled: true,
		IPv4Addresses: []string{"203.0.113.77"}, Health: store.ServerIPObservationHealthHealthy,
		Version: 1,
	})

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, st, nil, nil, nil, nil)

	post := func(token string) *httptest.ResponseRecorder {
		payload, err := json.Marshal(map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost,
			BasePath+"/neoline.v1.StatusService/GetStatusOverview", strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	for _, token := range []string{"", "admin-token", "viewer-token"} {
		w := post(token)
		if w.Code != http.StatusOK {
			t.Fatalf("token %q: status = %d body=%s", token, w.Code, w.Body.String())
		}
		body := w.Body.String()
		for _, secret := range []string{"secret-ddns", "203.0.113.77", "ipv4Addresses", "ddnsHost", "lastTtlSeconds"} {
			if strings.Contains(body, secret) {
				t.Fatalf("token %q: public overview leaks %q: %s", token, secret, body)
			}
		}
		// The overview must still serve its real content.
		if !strings.Contains(body, "srv_1") {
			t.Fatalf("token %q: overview lost its normal content: %s", token, body)
		}
	}
}

// memoryWithIPHistory composes the real in-memory status store with the DDNS
// tracking capability, mirroring how MongoStore implements both.
//
// Only one embedded type carries store.Store, so its large surface is promoted
// unchanged; the DDNS methods are named explicitly to beat the promoted nil
// methods from storetest.Memory's embedded interface.
type memoryWithIPHistory struct {
	*storetest.Memory
	ip *ipHistoryTestStore
}

func newMemoryWithIPHistory(mem *storetest.Memory, ip *ipHistoryTestStore) *memoryWithIPHistory {
	return &memoryWithIPHistory{Memory: mem, ip: ip}
}

func (m *memoryWithIPHistory) SaveAuditLog(ctx context.Context, entry store.AuditLog) error {
	return m.ip.SaveAuditLog(ctx, entry)
}

func (m *memoryWithIPHistory) GetServerIPTracker(ctx context.Context, serverID string) (store.ServerIPTracker, error) {
	return m.ip.GetServerIPTracker(ctx, serverID)
}

func (m *memoryWithIPHistory) UpsertServerIPTracker(ctx context.Context, p store.ServerIPTrackerUpsert) (store.ServerIPTracker, error) {
	return m.ip.UpsertServerIPTracker(ctx, p)
}

func (m *memoryWithIPHistory) DeleteServerIPTracker(ctx context.Context, serverID string) error {
	return m.ip.DeleteServerIPTracker(ctx, serverID)
}

func (m *memoryWithIPHistory) ListServerIPHistory(ctx context.Context, p store.ServerIPHistoryListParams) ([]store.ServerIPHistoryEntry, string, error) {
	return m.ip.ListServerIPHistory(ctx, p)
}

func (m *memoryWithIPHistory) FindDueServerIPTrackers(ctx context.Context, now time.Time, limit int64) ([]store.ServerIPTracker, error) {
	return m.ip.FindDueServerIPTrackers(ctx, now, limit)
}

func (m *memoryWithIPHistory) TryClaimServerIPTrackerLease(ctx context.Context, p store.ServerIPTrackerClaimParams) (store.ServerIPTracker, error) {
	return m.ip.TryClaimServerIPTrackerLease(ctx, p)
}

func (m *memoryWithIPHistory) CommitServerIPObservation(ctx context.Context, c store.ServerIPObservationCommit) (store.ServerIPObservationResult, error) {
	return m.ip.CommitServerIPObservation(ctx, c)
}

func (m *memoryWithIPHistory) ListServerIPRefreshGrants(ctx context.Context) ([]store.ServerIPRefreshGrant, error) {
	return m.ip.ListServerIPRefreshGrants(ctx)
}

func (m *memoryWithIPHistory) GrantServerIPRefresh(ctx context.Context, tokenID, by string) (store.ServerIPRefreshGrant, error) {
	return m.ip.GrantServerIPRefresh(ctx, tokenID, by)
}

func (m *memoryWithIPHistory) RevokeServerIPRefresh(ctx context.Context, tokenID string) error {
	return m.ip.RevokeServerIPRefresh(ctx, tokenID)
}

func (m *memoryWithIPHistory) HasServerIPRefreshGrant(ctx context.Context, tokenID string) (bool, error) {
	return m.ip.HasServerIPRefreshGrant(ctx, tokenID)
}

func (m *memoryWithIPHistory) DeleteExpiredServerIPHistory(ctx context.Context, cutoff time.Time) (int64, error) {
	return m.ip.DeleteExpiredServerIPHistory(ctx, cutoff)
}

var _ store.ServerIPHistoryStore = (*memoryWithIPHistory)(nil)

// TestIPHistoryServiceIsIndependentOfServerState proves the tracking API is
// read-only with respect to a Server: no call mutates the Server document.
func TestIPHistoryServiceIsIndependentOfServerState(t *testing.T) {
	env := newIPHistoryEnv(t)
	env.store.mu.Lock()
	env.store.servers["srv_1"] = store.Server{
		ID: "srv_1", Name: "srv_1", Host: "srv1.example.com", Enabled: true,
		HealthStatus: store.StatusHealthy,
	}
	before := env.store.servers["srv_1"]
	env.store.mu.Unlock()

	env.store.seedTracker(store.ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true,
		Health: store.ServerIPObservationHealthUnknown, Version: 1,
	})
	decode[map[string]any](t, env.call(t, "/neoline.v1.ServerIPHistoryService/RefreshServerIP",
		map[string]any{"serverId": "srv_1"}, "admin-token"))

	env.store.mu.Lock()
	after := env.store.servers["srv_1"]
	env.store.mu.Unlock()
	if after.Host != before.Host || after.HealthStatus != before.HealthStatus || after.Name != before.Name {
		t.Fatalf("server document changed: %+v -> %+v", before, after)
	}
}

// TestIPHistoryDisabledManagerReportsUnimplemented covers a deployment without
// the observation worker: refresh reports Unimplemented instead of pretending.
func TestIPHistoryDisabledManagerReportsUnimplemented(t *testing.T) {
	st := newIPHistoryTestStore()
	st.addServer("srv_1")
	st.addSession("admin-token", store.RoleAdmin)
	st.seedTracker(store.ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true, Version: 1,
	})
	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, st, nil, nil, nil, nil)

	payload, err := json.Marshal(map[string]any{"serverId": "srv_1"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost,
		BasePath+"/neoline.v1.ServerIPHistoryService/RefreshServerIP", strings.NewReader(string(payload)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer admin-token")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501 body=%s", w.Code, w.Body.String())
	}
}

// TestIPHistoryStoreWithoutHistoryCapability covers a backend that does not
// implement the narrow contract: the API reports Unimplemented rather than
// panicking or returning an empty success.
func TestIPHistoryStoreWithoutHistoryCapability(t *testing.T) {
	st := &plainSessionStore{}
	st.sessions = map[string]store.Session{
		"admin-token": {Token: "admin-token", Role: store.RoleAdmin, Email: "a@example.com"},
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, st, nil, nil, nil, nil)

	payload, _ := json.Marshal(map[string]any{"serverId": "srv_1"})
	req := httptest.NewRequest(http.MethodPost,
		BasePath+"/neoline.v1.ServerIPHistoryService/GetServerIPTracker", strings.NewReader(string(payload)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer admin-token")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501 body=%s", w.Code, w.Body.String())
	}
}

// plainSessionStore satisfies only the session surface, so it has no DDNS
// tracking capability at all.
type plainSessionStore struct {
	store.Store
	sessions map[string]store.Session
}

func (s *plainSessionStore) GetSession(_ context.Context, token string) (store.Session, error) {
	session, ok := s.sessions[token]
	if !ok {
		return store.Session{}, errors.New("no session")
	}
	return session, nil
}

// grantCount reads the grants list, tolerating protojson omitting an empty
// repeated field.
func grantCount(out map[string]any) int {
	raw, ok := out["grants"].([]any)
	if !ok {
		return 0
	}
	return len(raw)
}

// entriesOf reads the history entries list, tolerating the same omission.
func entriesOf(out map[string]any) []any {
	raw, ok := out["entries"].([]any)
	if !ok {
		return nil
	}
	return raw
}

// TestIPHistoryGrantAuditCarriesResourceID is the N2 regression: the grant and
// revoke RPCs identify their subject with mcp_token_id, so the audit row must
// carry it as resource_id instead of leaving it empty.
func TestIPHistoryGrantAuditCarriesResourceID(t *testing.T) {
	env := newIPHistoryEnv(t)

	decode[map[string]any](t, env.call(t, "/neoline.v1.ServerIPHistoryService/GrantServerIPRefresh",
		map[string]any{"mcpTokenId": "mcp_readonly"}, "admin-token"))
	decode[map[string]any](t, env.call(t, "/neoline.v1.ServerIPHistoryService/RevokeServerIPRefresh",
		map[string]any{"mcpTokenId": "mcp_readonly"}, "admin-token"))

	var grants, revokes int
	for _, entry := range env.store.auditEntriesFor("server_ip_history") {
		switch entry.Action {
		case "grant":
			grants++
			if entry.ResourceID != "mcp_readonly" {
				t.Fatalf("grant audit resource_id = %q, want the granted token id", entry.ResourceID)
			}
		case "revoke":
			revokes++
			if entry.ResourceID != "mcp_readonly" {
				t.Fatalf("revoke audit resource_id = %q, want the revoked token id", entry.ResourceID)
			}
		}
	}
	if grants != 1 || revokes != 1 {
		t.Fatalf("grant/revoke audit entries = %d/%d, want 1/1", grants, revokes)
	}
}

// TestAuditResourceIDMatchesMcpTokenID covers the mapping directly, including
// that a message with both fields prefers server_id so server-scoped RPCs keep
// their existing resource_id.
func TestAuditResourceIDMatchesMcpTokenID(t *testing.T) {
	grant := &pbGrantRequest{McpTokenId: "mcp_42"}
	if got := auditResourceID(grant); got != "mcp_42" {
		t.Fatalf("auditResourceID(grant) = %q, want mcp_42", got)
	}
	// A request carrying both fields stays server-scoped.
	both := &pbBothRequest{ServerId: "srv_1", McpTokenId: "mcp_42"}
	if got := auditResourceID(both); got != "srv_1" {
		t.Fatalf("auditResourceID(both) = %q, want srv_1 (server_id wins)", got)
	}
}

// pbGrantRequest stands in for a real request message that only carries
// mcp_token_id, without importing the generated type just for a getter.
type pbGrantRequest struct{ McpTokenId string }

func (r *pbGrantRequest) GetMcpTokenId() string { return r.McpTokenId }

type pbBothRequest struct {
	ServerId   string
	McpTokenId string
}

func (r *pbBothRequest) GetServerId() string   { return r.ServerId }
func (r *pbBothRequest) GetMcpTokenId() string { return r.McpTokenId }
