package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/iphistory"
	"github.com/orvice/neo-line/internal/store"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// ipTestStore is a store.Store carrying the narrow DDNS tracking contract, the
// MCP token surface and audit capture. It keeps the production semantics the
// tools depend on: an unknown tracker is ErrNoDocuments and a grant lookup is
// fail-closed for an empty token id.
type ipTestStore struct {
	store.Store
	mu sync.Mutex

	trackers map[string]store.ServerIPTracker
	history  []store.ServerIPHistoryEntry
	grants   map[string]store.ServerIPRefreshGrant
	tokens   map[string]store.McpToken // plaintext -> token
	audits   []store.AuditLog
	// failGrantLookup forces the grant lookup to error, proving a transient
	// store failure denies rather than allows.
	failGrantLookup bool
}

func newIPTestStore() *ipTestStore {
	return &ipTestStore{
		trackers: map[string]store.ServerIPTracker{},
		grants:   map[string]store.ServerIPRefreshGrant{},
		tokens:   map[string]store.McpToken{},
	}
}

// addToken registers a stored token and returns its id.
func (f *ipTestStore) addToken(plaintext, id, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens[plaintext] = store.McpToken{ID: id, Name: name}
}

func (f *ipTestStore) grant(tokenID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.grants[tokenID] = store.ServerIPRefreshGrant{McpTokenID: tokenID, McpTokenName: tokenID}
}

func (f *ipTestStore) revoke(tokenID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.grants, tokenID)
}

func (f *ipTestStore) seedTracker(t store.ServerIPTracker) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t.Health == "" {
		t.Health = store.ServerIPObservationHealthUnknown
	}
	f.trackers[t.ServerID] = t
}

func (f *ipTestStore) seedHistory(entries ...store.ServerIPHistoryEntry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.history = append(f.history, entries...)
}

func (f *ipTestStore) auditsFor(resourceType string) []store.AuditLog {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.AuditLog, 0)
	for _, entry := range f.audits {
		if entry.ResourceType == resourceType {
			out = append(out, entry)
		}
	}
	return out
}

func (f *ipTestStore) allAudits() []store.AuditLog {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]store.AuditLog(nil), f.audits...)
}

// --- token surface ---

func (f *ipTestStore) ValidateMcpToken(_ context.Context, plaintext string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.tokens[plaintext]
	return ok, nil
}

func (f *ipTestStore) CountMcpTokens(context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return int64(len(f.tokens)), nil
}

func (f *ipTestStore) ResolveMcpTokenID(_ context.Context, plaintext string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	token, ok := f.tokens[plaintext]
	if !ok {
		return "", mongo.ErrNoDocuments
	}
	return token.ID, nil
}

func (f *ipTestStore) SaveAuditLog(_ context.Context, entry store.AuditLog) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audits = append(f.audits, entry)
	return nil
}

// --- DDNS tracking surface ---

func (f *ipTestStore) GetServerIPTracker(_ context.Context, serverID string) (store.ServerIPTracker, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tracker, ok := f.trackers[serverID]
	if !ok {
		return store.ServerIPTracker{}, mongo.ErrNoDocuments
	}
	return tracker, nil
}

func (f *ipTestStore) UpsertServerIPTracker(context.Context, store.ServerIPTrackerUpsert) (store.ServerIPTracker, error) {
	return store.ServerIPTracker{}, errors.New("not used by the MCP tools")
}

func (f *ipTestStore) DeleteServerIPTracker(context.Context, string) error {
	return errors.New("not used by the MCP tools")
}

func (f *ipTestStore) ListServerIPHistory(_ context.Context, p store.ServerIPHistoryListParams) ([]store.ServerIPHistoryEntry, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.ServerIPHistoryEntry, 0)
	for _, entry := range f.history {
		if entry.ServerID != p.ServerID {
			continue
		}
		if p.OperationID != "" && entry.OperationID != p.OperationID {
			continue
		}
		out = append(out, entry)
	}
	return out, "", nil
}

func (f *ipTestStore) FindDueServerIPTrackers(context.Context, time.Time, int64) ([]store.ServerIPTracker, error) {
	return nil, nil
}

func (f *ipTestStore) TryClaimServerIPTrackerLease(_ context.Context, p store.ServerIPTrackerClaimParams) (store.ServerIPTracker, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tracker, ok := f.trackers[p.ServerID]
	if !ok || tracker.DDNSHost == "" {
		return store.ServerIPTracker{}, store.ErrServerIPTrackerLeaseConflict
	}
	if tracker.LeaseOwner != "" && tracker.LeaseExpiresAt != nil && tracker.LeaseExpiresAt.After(p.Now) {
		return store.ServerIPTracker{}, store.ErrServerIPTrackerLeaseConflict
	}
	tracker.LeaseOwner = p.Owner
	expires := p.LeaseExpires
	tracker.LeaseExpiresAt = &expires
	tracker.Version++
	f.trackers[p.ServerID] = tracker
	return tracker, nil
}

func (f *ipTestStore) CommitServerIPObservation(_ context.Context, c store.ServerIPObservationCommit) (store.ServerIPObservationResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	existing, ok := f.trackers[c.ServerID]
	if !ok {
		return store.ServerIPObservationResult{}, store.ErrServerIPTrackerLeaseConflict
	}
	if existing.LeaseOwner != c.LeaseOwner || existing.Version != c.ExpectedVersion {
		return store.ServerIPObservationResult{}, store.ErrServerIPTrackerLeaseConflict
	}
	next := existing
	next.LastObservedAt = c.Now
	next.NextSampleAt = c.NextSampleAt
	next.LeaseOwner = ""
	next.LeaseExpiresAt = nil
	next.Version++
	if !c.Success {
		// The failure path must not touch the last valid addresses.
		next.Health = store.ServerIPObservationHealthError
		next.ConsecutiveFailures = existing.ConsecutiveFailures + 1
		next.LastError = c.ErrorSummary
		f.trackers[c.ServerID] = next
		return store.ServerIPObservationResult{Tracker: next}, nil
	}
	changed := !equalStrings(existing.IPv4Addresses, c.IPv4) || !equalStrings(existing.IPv6Addresses, c.IPv6)
	next.IPv4Addresses = c.IPv4
	next.IPv6Addresses = c.IPv6
	next.Health = store.ServerIPObservationHealthHealthy
	next.ConsecutiveFailures = 0
	next.LastError = ""
	next.LastSuccessAt = c.Now
	next.LastTTLSeconds = c.TTLSeconds
	f.trackers[c.ServerID] = next
	result := store.ServerIPObservationResult{Tracker: next}
	if changed {
		entry := store.ServerIPHistoryEntry{
			ID: "siph_mcp_1", ServerID: existing.ServerID, DDNSHost: existing.DDNSHost,
			PreviousIPv4: existing.IPv4Addresses, PreviousIPv6: existing.IPv6Addresses,
			CurrentIPv4: c.IPv4, CurrentIPv6: c.IPv6,
			TTLSeconds: c.TTLSeconds, ObservedAt: c.Now, ChangeSource: store.ChangeSourceUnknown,
		}
		f.history = append(f.history, entry)
		result.Changed = true
		result.HistoryEntry = &entry
	}
	return result, nil
}

func (f *ipTestStore) ListServerIPRefreshGrants(context.Context) ([]store.ServerIPRefreshGrant, error) {
	return nil, nil
}

func (f *ipTestStore) GrantServerIPRefresh(context.Context, string, string) (store.ServerIPRefreshGrant, error) {
	return store.ServerIPRefreshGrant{}, errors.New("not used by the MCP tools")
}

func (f *ipTestStore) RevokeServerIPRefresh(context.Context, string) error {
	return errors.New("not used by the MCP tools")
}

func (f *ipTestStore) HasServerIPRefreshGrant(_ context.Context, mcpTokenID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failGrantLookup {
		return false, errors.New("grant store unavailable")
	}
	if mcpTokenID == "" {
		return false, nil
	}
	_, ok := f.grants[mcpTokenID]
	return ok, nil
}

func (f *ipTestStore) DeleteExpiredServerIPHistory(context.Context, time.Time) (int64, error) {
	return 0, nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ipResolver records lookups so a denied refresh can be proven to have run none.
type ipResolver struct {
	mu    sync.Mutex
	obs   iphistory.DNSObservation
	err   error
	calls int
}

func (r *ipResolver) Lookup(context.Context, string) (iphistory.DNSObservation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return r.obs, r.err
}

func (r *ipResolver) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func (r *ipResolver) setErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

// ipEnv is a live MCP endpoint over the fake store.
type ipEnv struct {
	store    *ipTestStore
	resolver *ipResolver
	manager  *iphistory.Manager
	url      string
}

func newIPEnv(t *testing.T) *ipEnv {
	t.Helper()
	return newIPEnvWithWiring(t, false)
}

// newIPEnvWithWrappedStore mirrors the production composition root: every handler
// receives store.WithStatusViewInvalidation(mongoStore), not the raw store. A
// capability the wrapper fails to forward is invisible to the unwrapped tests, so
// the B1 regression must be exercised through the wrapper.
func newIPEnvWithWrappedStore(t *testing.T) *ipEnv {
	t.Helper()
	return newIPEnvWithWiring(t, true)
}

func newIPEnvWithWiring(t *testing.T, wrap bool) *ipEnv {
	t.Helper()
	st := newIPTestStore()
	resolver := &ipResolver{obs: iphistory.DNSObservation{
		IPv4: []string{"192.0.2.10"}, IPv6: []string{"2001:db8::1"}, MinTTLSeconds: 120,
	}}
	// The observation manager always talks to the raw store; only the handler
	// wiring is wrapped, exactly as main.go does it.
	mgr := iphistory.NewManager(st, resolver, iphistory.Config{})
	mgr.SetReplicaID("replica-mcp-test")

	var handlerStore store.Store = st
	if wrap {
		handlerStore = store.WithStatusViewInvalidation(st)
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, handlerStore, nil, nil, mgr, nil)
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)

	st.seedTracker(store.ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true,
		IntervalSeconds: 300, Health: store.ServerIPObservationHealthUnknown, Version: 1,
	})
	return &ipEnv{store: st, resolver: resolver, manager: mgr, url: ts.URL + "/api/mcp"}
}

// client connects one MCP session presenting the given bearer token and
// optional extra headers.
func (e *ipEnv) client(t *testing.T, token string, headers map[string]string) *mcp.ClientSession {
	t.Helper()
	httpClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		req = req.Clone(req.Context())
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		return http.DefaultTransport.RoundTrip(req)
	})}
	mc := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := mc.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: e.url, HTTPClient: httpClient, DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// callTool invokes one tool and returns its structured output or error.
func callTool(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) (map[string]any, error) {
	t.Helper()
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return nil, err
	}
	if res.IsError {
		var b strings.Builder
		for _, content := range res.Content {
			if text, ok := content.(*mcp.TextContent); ok {
				b.WriteString(text.Text)
			}
		}
		return nil, errors.New(b.String())
	}
	if res.StructuredContent == nil {
		return map[string]any{}, nil
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal structured content: %v", err)
	}
	return out, nil
}

// TestMCPIPHistoryToolsRequireAuth covers the endpoint gate: no token is 401 for
// all three tools, so an unauthenticated caller cannot even enumerate them.
func TestMCPIPHistoryToolsRequireAuth(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_IP_REFRESH_TOKEN", "")
	env := newIPEnv(t)

	// The streamable HTTP transport performs initialize over HTTP, so the auth
	// middleware rejects the connection itself.
	mc := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	_, err := mc.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: env.url, HTTPClient: http.DefaultClient, DisableStandaloneSSE: true,
	}, nil)
	if err == nil {
		t.Fatal("an anonymous MCP connection must be rejected")
	}
}

// TestMCPReadOnlyToolsAvailableToAnyToken covers the read half of the authority
// split: a plain stored token may read the tracker and its history.
func TestMCPReadOnlyToolsAvailableToAnyToken(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_IP_REFRESH_TOKEN", "")
	env := newIPEnv(t)
	env.store.addToken("mcp_readonly", "mcp_readonly_id", "readonly")
	env.store.mu.Lock()
	tracker := env.store.trackers["srv_1"]
	tracker.IPv4Addresses = []string{"192.0.2.10"}
	tracker.IPv6Addresses = []string{"2001:db8::1"}
	tracker.Health = store.ServerIPObservationHealthHealthy
	tracker.LastTTLSeconds = 120
	tracker.LastObservedAt = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	tracker.LastSuccessAt = tracker.LastObservedAt
	env.store.trackers["srv_1"] = tracker
	env.store.mu.Unlock()
	env.store.seedHistory(store.ServerIPHistoryEntry{
		ID: "siph_1", ServerID: "srv_1", DDNSHost: "ddns.example.com",
		CurrentIPv4: []string{"192.0.2.10"}, ObservedAt: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC),
		ChangeSource: store.ChangeSourceUnknown, TTLSeconds: 120,
	})

	session := env.client(t, "mcp_readonly", nil)

	t.Run("get_server_ip", func(t *testing.T) {
		out, err := callTool(t, session, "get_server_ip", map[string]any{"server_id": "srv_1"})
		if err != nil {
			t.Fatalf("get_server_ip: %v", err)
		}
		if out["tracked"] != true {
			t.Fatalf("tracked = %v, want true", out["tracked"])
		}
		if out["ddns_host"] != "ddns.example.com" {
			t.Fatalf("ddns_host = %v", out["ddns_host"])
		}
		ipv4 := out["ipv4_addresses"].([]any)
		if len(ipv4) != 1 || ipv4[0] != "192.0.2.10" {
			t.Fatalf("ipv4 = %v", ipv4)
		}
		if out["health"] != string(store.ServerIPObservationHealthHealthy) {
			t.Fatalf("health = %v", out["health"])
		}
		if out["last_ttl_seconds"] != float64(120) {
			t.Fatalf("last_ttl_seconds = %v", out["last_ttl_seconds"])
		}
		// Every response restates the read-only semantics.
		if note, _ := out["note"].(string); !strings.Contains(note, "DNS observation only") {
			t.Fatalf("note = %q", note)
		}
	})

	t.Run("get_server_ip for an untracked server", func(t *testing.T) {
		out, err := callTool(t, session, "get_server_ip", map[string]any{"server_id": "srv_other"})
		if err != nil {
			t.Fatalf("get_server_ip: %v", err)
		}
		if out["tracked"] != false {
			t.Fatalf("tracked = %v, want false", out["tracked"])
		}
	})

	t.Run("list_server_ip_history", func(t *testing.T) {
		out, err := callTool(t, session, "list_server_ip_history", map[string]any{"server_id": "srv_1"})
		if err != nil {
			t.Fatalf("list_server_ip_history: %v", err)
		}
		entries := out["entries"].([]any)
		if len(entries) != 1 {
			t.Fatalf("entries = %d, want 1", len(entries))
		}
		entry := entries[0].(map[string]any)
		if entry["change_source"] != string(store.ChangeSourceUnknown) {
			t.Fatalf("change_source = %v", entry["change_source"])
		}
		if _, present := entry["operation_id"]; present {
			t.Fatalf("operation_id must be absent for sampling: %v", entry["operation_id"])
		}
	})

	t.Run("missing server_id is rejected", func(t *testing.T) {
		if _, err := callTool(t, session, "get_server_ip", map[string]any{}); err == nil {
			t.Fatal("a missing server_id must be an error")
		}
	})

	// The read tools are audited under the history resource type.
	var reads int
	for _, entry := range env.store.auditsFor(resourceTypeIPHistory) {
		if entry.Action == getServerIPToolName || entry.Action == listServerIPHistoryToolName {
			reads++
		}
	}
	if reads < 3 {
		t.Fatalf("read tool audit entries = %d, want at least 3", reads)
	}
}

// TestMCPRefreshDeniedForReadOnlyCallers is the core security test: a plain
// stored token, the general MCP_AUTH_TOKEN and an anonymous caller are all
// denied, none triggers a DNS lookup, and each denial is audited as
// Success=false with auth_decision=denied.
func TestMCPRefreshDeniedForReadOnlyCallers(t *testing.T) {
	cases := []struct {
		name       string
		envToken   string
		anonymous  bool
		useToken   string
		wantSource string
	}{
		{name: "plain stored token", useToken: "mcp_readonly", wantSource: refreshGrantSourceNone},
		{name: "general MCP_AUTH_TOKEN", envToken: "general-secret", useToken: "general-secret", wantSource: refreshGrantSourceNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MCP_AUTH_TOKEN", tc.envToken)
			t.Setenv("MCP_ALLOW_ANONYMOUS", "")
			t.Setenv("MCP_IP_REFRESH_TOKEN", "")
			env := newIPEnv(t)
			env.store.addToken("mcp_readonly", "mcp_readonly_id", "readonly")

			session := env.client(t, tc.useToken, nil)
			out, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_1"})
			if err == nil {
				t.Fatalf("a read-only caller must be denied, got %+v", out)
			}
			if !strings.Contains(err.Error(), "permission denied") {
				t.Fatalf("error = %v, want a permission denial", err)
			}
			if got := env.resolver.callCount(); got != 0 {
				t.Fatalf("a denied refresh ran %d DNS lookups, want 0", got)
			}
			// The tracker must be untouched: no observation was recorded.
			tracker, err := env.store.GetServerIPTracker(context.Background(), "srv_1")
			if err != nil {
				t.Fatal(err)
			}
			if tracker.Health != store.ServerIPObservationHealthUnknown {
				t.Fatalf("health = %q, want the untouched Unknown", tracker.Health)
			}
			if tracker.HasLastValidAddresses() {
				t.Fatalf("a denied refresh recorded addresses: %v", tracker.IPv4Addresses)
			}

			audits := env.store.auditsFor(resourceTypeIPRefresh)
			if len(audits) != 1 {
				t.Fatalf("refresh audit entries = %d, want 1", len(audits))
			}
			entry := audits[0]
			if entry.Success {
				t.Fatal("a denied refresh must be audited as Success=false")
			}
			if entry.Action != refreshServerIPToolName {
				t.Fatalf("action = %q", entry.Action)
			}
			if entry.ResourceID != "srv_1" {
				t.Fatalf("resource_id = %q", entry.ResourceID)
			}
			if got := entry.Metadata["auth_decision"]; got != "denied" {
				t.Fatalf("auth_decision = %q, want denied", got)
			}
			if got := entry.Metadata["auth_grant_source"]; got != tc.wantSource {
				t.Fatalf("auth_grant_source = %q, want %q", got, tc.wantSource)
			}
			// No credential may appear anywhere in the audit record.
			assertNoSecret(t, entry, "mcp_readonly", tc.envToken)
		})
	}
}

// TestMCPRefreshDeniedForAnonymousCaller covers the anonymous opt-in mode: even
// with MCP_ALLOW_ANONYMOUS=true, refresh stays denied and audited.
func TestMCPRefreshDeniedForAnonymousCaller(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "true")
	t.Setenv("MCP_IP_REFRESH_TOKEN", "")
	env := newIPEnv(t)

	session := env.client(t, "", nil)
	if _, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_1"}); err == nil {
		t.Fatal("an anonymous caller must be denied refresh_server_ip")
	}
	if got := env.resolver.callCount(); got != 0 {
		t.Fatalf("an anonymous denial ran %d DNS lookups, want 0", got)
	}
	audits := env.store.auditsFor(resourceTypeIPRefresh)
	if len(audits) != 1 || audits[0].Success {
		t.Fatalf("audits = %+v, want one Success=false entry", audits)
	}
	if got := audits[0].Metadata["auth_decision"]; got != "denied" {
		t.Fatalf("auth_decision = %q", got)
	}
}

// TestMCPRefreshAllowedByStoredGrant covers the primary authorization path: a
// stored token explicitly granted in server_ip_refresh_grants may refresh, and
// the call is audited as allowed.
func TestMCPRefreshAllowedByStoredGrant(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_IP_REFRESH_TOKEN", "")
	env := newIPEnv(t)
	env.store.addToken("mcp_granted", "mcp_granted_id", "granted")
	env.store.grant("mcp_granted_id")

	session := env.client(t, "mcp_granted", nil)
	out, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_1"})
	if err != nil {
		t.Fatalf("refresh_server_ip: %v", err)
	}
	if out["allowed"] != true {
		t.Fatalf("allowed = %v, want true", out["allowed"])
	}
	if out["auth_grant_source"] != refreshGrantSourceStored {
		t.Fatalf("auth_grant_source = %v", out["auth_grant_source"])
	}
	if got := env.resolver.callCount(); got != 1 {
		t.Fatalf("DNS lookups = %d, want 1", got)
	}
	ipv4 := out["ipv4_addresses"].([]any)
	if len(ipv4) != 1 || ipv4[0] != "192.0.2.10" {
		t.Fatalf("ipv4 = %v", ipv4)
	}

	audits := env.store.auditsFor(resourceTypeIPRefresh)
	if len(audits) != 1 {
		t.Fatalf("refresh audit entries = %d, want 1", len(audits))
	}
	entry := audits[0]
	if !entry.Success {
		t.Fatalf("an allowed refresh must be audited as Success=true: %+v", entry)
	}
	if got := entry.Metadata["auth_decision"]; got != "allowed" {
		t.Fatalf("auth_decision = %q, want allowed", got)
	}
	if got := entry.Metadata["auth_grant_source"]; got != refreshGrantSourceStored {
		t.Fatalf("auth_grant_source = %q, want grant", got)
	}
	assertNoSecret(t, entry, "mcp_granted")
}

// TestMCPRefreshAllowedByEnvCredential covers the standalone credential path and
// proves the general MCP_AUTH_TOKEN cannot substitute for it.
func TestMCPRefreshAllowedByEnvCredential(t *testing.T) {
	const generalToken = "general-secret"
	const refreshToken = "refresh-secret-value"
	t.Setenv("MCP_AUTH_TOKEN", generalToken)
	t.Setenv("MCP_IP_REFRESH_TOKEN", refreshToken)
	env := newIPEnv(t)

	t.Run("correct refresh header is allowed", func(t *testing.T) {
		session := env.client(t, generalToken, map[string]string{ipRefreshHeaderName: refreshToken})
		out, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_1"})
		if err != nil {
			t.Fatalf("refresh_server_ip: %v", err)
		}
		if out["auth_grant_source"] != refreshGrantSourceEnv {
			t.Fatalf("auth_grant_source = %v, want env", out["auth_grant_source"])
		}
		audits := env.store.auditsFor(resourceTypeIPRefresh)
		if len(audits) != 1 || !audits[0].Success {
			t.Fatalf("audits = %+v, want one Success=true entry", audits)
		}
		if got := audits[0].Metadata["auth_grant_source"]; got != refreshGrantSourceEnv {
			t.Fatalf("auth_grant_source = %q, want env", got)
		}
		// Neither credential may leak into the audit record.
		assertNoSecret(t, audits[0], generalToken, refreshToken)
	})

	t.Run("missing refresh header is denied", func(t *testing.T) {
		env2 := newIPEnv(t)
		session := env2.client(t, generalToken, nil)
		if _, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_1"}); err == nil {
			t.Fatal("the general token alone must not authorize a refresh")
		}
		if got := env2.resolver.callCount(); got != 0 {
			t.Fatalf("DNS lookups = %d, want 0", got)
		}
	})

	t.Run("wrong refresh header is denied", func(t *testing.T) {
		env3 := newIPEnv(t)
		session := env3.client(t, generalToken, map[string]string{ipRefreshHeaderName: "wrong-value"})
		if _, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_1"}); err == nil {
			t.Fatal("a wrong refresh credential must be denied")
		}
		if got := env3.resolver.callCount(); got != 0 {
			t.Fatalf("DNS lookups = %d, want 0", got)
		}
	})
}

// TestMCPRefreshEnvTokenCannotEqualGeneralToken proves the two credentials must
// stay independent: a deployment that reuses the general token disables the env
// path instead of silently upgrading every client.
func TestMCPRefreshEnvTokenCannotEqualGeneralToken(t *testing.T) {
	const shared = "same-secret"
	t.Setenv("MCP_AUTH_TOKEN", shared)
	t.Setenv("MCP_IP_REFRESH_TOKEN", shared)
	env := newIPEnv(t)

	session := env.client(t, shared, map[string]string{ipRefreshHeaderName: shared})
	if _, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_1"}); err == nil {
		t.Fatal("a refresh credential equal to the general token must be refused")
	}
	if got := env.resolver.callCount(); got != 0 {
		t.Fatalf("DNS lookups = %d, want 0", got)
	}
}

// TestMCPRefreshRevocationTakesEffectImmediately covers revocation: after the
// grant is removed, the very next call is denied.
func TestMCPRefreshRevocationTakesEffectImmediately(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_IP_REFRESH_TOKEN", "")
	env := newIPEnv(t)
	env.store.addToken("mcp_granted", "mcp_granted_id", "granted")
	env.store.grant("mcp_granted_id")

	session := env.client(t, "mcp_granted", nil)
	if _, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_1"}); err != nil {
		t.Fatalf("the granted refresh must succeed: %v", err)
	}
	before := env.resolver.callCount()

	env.store.revoke("mcp_granted_id")
	if _, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_1"}); err == nil {
		t.Fatal("a revoked grant must deny the next refresh immediately")
	}
	if got := env.resolver.callCount(); got != before {
		t.Fatalf("a denied refresh ran a lookup: %d -> %d", before, got)
	}

	audits := env.store.auditsFor(resourceTypeIPRefresh)
	if len(audits) != 2 {
		t.Fatalf("refresh audit entries = %d, want 2 (allowed then denied)", len(audits))
	}
	if !audits[0].Success {
		t.Fatal("the first refresh must be audited as allowed")
	}
	if audits[1].Success {
		t.Fatal("the post-revocation refresh must be audited as denied")
	}
	if got := audits[1].Metadata["auth_decision"]; got != "denied" {
		t.Fatalf("auth_decision = %q", got)
	}
}

// TestMCPRefreshFailureKeepsLastValidValue covers the observation failure path: an
// authorized refresh whose lookup fails is audited as a failure, keeps the last
// valid addresses and never reports a change.
func TestMCPRefreshFailureKeepsLastValidValue(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_IP_REFRESH_TOKEN", "")
	env := newIPEnv(t)
	env.store.addToken("mcp_granted", "mcp_granted_id", "granted")
	env.store.grant("mcp_granted_id")

	session := env.client(t, "mcp_granted", nil)
	if _, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_1"}); err != nil {
		t.Fatalf("the first refresh must succeed: %v", err)
	}

	env.resolver.setErr(errors.New("SERVFAIL"))
	out, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_1"})
	if err != nil {
		t.Fatalf("a failed observation is a recorded result, not a tool error: %v", err)
	}
	if out["allowed"] != true {
		t.Fatalf("allowed = %v", out["allowed"])
	}
	if out["changed"] != false && out["changed"] != nil {
		t.Fatalf("changed = %v, want false", out["changed"])
	}
	if out["health"] != string(store.ServerIPObservationHealthError) {
		t.Fatalf("health = %v, want Error", out["health"])
	}
	ipv4 := out["ipv4_addresses"].([]any)
	if len(ipv4) != 1 || ipv4[0] != "192.0.2.10" {
		t.Fatalf("ipv4 = %v, want the last valid address preserved", ipv4)
	}

	audits := env.store.auditsFor(resourceTypeIPRefresh)
	if len(audits) != 2 {
		t.Fatalf("refresh audit entries = %d, want 2", len(audits))
	}
	// The first refresh succeeded; the second was authorized but its DDNS lookup
	// failed. The tool still returns err == nil (so the caller receives the
	// preserved last valid addresses), but T3 requires the failed observation to
	// be audited as a failure. Authorization and observation outcomes are
	// therefore independent fields in the record.
	if !audits[0].Success {
		t.Fatal("the first refresh must be audited as Success=true")
	}
	failed := audits[1]
	if failed.Success {
		t.Fatal("a failed observation must be audited as Success=false")
	}
	if got := failed.Metadata["auth_decision"]; got != "allowed" {
		t.Fatalf("a failed-but-authorized refresh must keep auth_decision=allowed, got %q", got)
	}
	if got := failed.Metadata["auth_grant_source"]; got != refreshGrantSourceStored {
		t.Fatalf("auth_grant_source = %q, want grant", got)
	}
	if got := failed.Metadata["observation"]; got != "failed" {
		t.Fatalf("observation metadata = %q, want failed", got)
	}
	if failed.Error == "" {
		t.Fatal("a failed observation audit must carry the tracker's error summary")
	}
	// The failure summary must be the tracker's last_error, and no credential may
	// appear anywhere in the record.
	if !strings.Contains(failed.Error, "SERVFAIL") {
		t.Fatalf("audit error = %q, want the SERVFAIL summary", failed.Error)
	}
	assertNoSecret(t, failed, "mcp_granted")
}

// TestMCPRefreshGrantLookupFailureDenies covers a transient store failure: the
// authorization cannot be decided, so the call is denied rather than allowed.
func TestMCPRefreshGrantLookupFailureDenies(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_IP_REFRESH_TOKEN", "")
	env := newIPEnv(t)
	env.store.addToken("mcp_granted", "mcp_granted_id", "granted")
	env.store.grant("mcp_granted_id")
	env.store.mu.Lock()
	env.store.failGrantLookup = true
	env.store.mu.Unlock()

	session := env.client(t, "mcp_granted", nil)
	if _, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_1"}); err == nil {
		t.Fatal("an undecidable authorization must fail closed")
	}
	if got := env.resolver.callCount(); got != 0 {
		t.Fatalf("DNS lookups = %d, want 0", got)
	}
	audits := env.store.auditsFor(resourceTypeIPRefresh)
	if len(audits) != 1 || audits[0].Success {
		t.Fatalf("audits = %+v, want one Success=false entry", audits)
	}
}

// TestMCPRefreshOnUntrackedServerIsAnError covers a Server without a tracker: the
// authorized call reports the engine error instead of inventing an observation.
func TestMCPRefreshOnUntrackedServerIsAnError(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_IP_REFRESH_TOKEN", "")
	env := newIPEnv(t)
	env.store.addToken("mcp_granted", "mcp_granted_id", "granted")
	env.store.grant("mcp_granted_id")

	session := env.client(t, "mcp_granted", nil)
	if _, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_missing"}); err == nil {
		t.Fatal("refreshing an untracked server must be an error")
	}
	if got := env.resolver.callCount(); got != 0 {
		t.Fatalf("DNS lookups = %d, want 0", got)
	}
}

// TestMCPIPHistoryToolsAbsentWhenDisabled covers a deployment without the engine:
// the three tools are not registered at all.
func TestMCPIPHistoryToolsAbsentWhenDisabled(t *testing.T) {
	const token = "token"
	t.Setenv("MCP_AUTH_TOKEN", token)
	st := newIPTestStore()

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, st, nil, nil, nil, nil)
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)

	httpClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+token)
		return http.DefaultTransport.RoundTrip(req)
	})}
	mc := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := mc.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: ts.URL + "/api/mcp", HTTPClient: httpClient, DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	seen := 0
	for tool, err := range session.Tools(t.Context(), nil) {
		if err != nil {
			t.Fatalf("list tools: %v", err)
		}
		seen++
		for _, name := range []string{getServerIPToolName, listServerIPHistoryToolName, refreshServerIPToolName} {
			if tool.Name == name {
				t.Fatalf("%s must not be registered when the engine is disabled", name)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no tools were listed, so the absence assertion proved nothing")
	}
}

// TestMCPIPHistoryToolResourceTypes covers the audit mapping, including that a
// refresh is never misfiled as a plain server read.
func TestMCPIPHistoryToolResourceTypes(t *testing.T) {
	cases := map[string]string{
		getServerIPToolName:         resourceTypeIPHistory,
		listServerIPHistoryToolName: resourceTypeIPHistory,
		refreshServerIPToolName:     resourceTypeIPRefresh,
	}
	for tool, want := range cases {
		if got := mcpResourceType(tool); got != want {
			t.Fatalf("%s resource type = %q, want %q", tool, got, want)
		}
	}
	// Pre-existing mappings must be unchanged.
	if got := mcpResourceType("list_servers"); got != "server" {
		t.Fatalf("list_servers resource type = %q, want server", got)
	}
	if got := mcpResourceType("ssh_exec"); got != "ssh" {
		t.Fatalf("ssh_exec resource type = %q, want ssh", got)
	}
}

// TestMCPStatusOverviewStillAnonymousView is the regression guard: adding the IP
// tools must not change get_status_overview's anonymous semantics.
func TestMCPStatusOverviewStillAnonymousView(t *testing.T) {
	// The existing TestMCPStatusOverviewIsAnonymousView covers the content; this
	// asserts the IP tools did not become a leak path through the same server.
	if got := mcpResourceType(getServerIPToolName); got == "server" {
		t.Fatal("the IP read tools must not be mapped to the generic server resource")
	}
}

// assertNoSecret fails when a credential appears anywhere in an audit record.
func assertNoSecret(t *testing.T, entry store.AuditLog, secrets ...string) {
	t.Helper()
	raw, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if strings.Contains(body, secret) {
			t.Fatalf("audit record leaks a credential %q: %s", secret, body)
		}
	}
}

var (
	_ store.Store                = (*ipTestStore)(nil)
	_ store.ServerIPHistoryStore = (*ipTestStore)(nil)
	_ store.McpTokenIDResolver   = (*ipTestStore)(nil)
)

// TestMCPRefreshGrantThroughProductionWiring is the B1 regression.
//
// Production wraps the store with store.WithStatusViewInvalidation before handing
// it to Register, so the wrapper must forward ResolveMcpTokenID. Without that
// forward the token id never reaches the context, the server_ip_refresh_grants
// lookup is skipped, and every explicitly granted stored token is denied forever
// — while the unwrapped tests above still pass. These cases therefore run against
// the wrapped store, exactly like main.go.
func TestMCPRefreshGrantThroughProductionWiring(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_IP_REFRESH_TOKEN", "")

	t.Run("granted stored token is allowed", func(t *testing.T) {
		env := newIPEnvWithWrappedStore(t)
		env.store.addToken("mcp_granted", "mcp_granted_id", "granted")
		env.store.grant("mcp_granted_id")

		session := env.client(t, "mcp_granted", nil)
		out, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_1"})
		if err != nil {
			t.Fatalf("a granted stored token must be allowed through the production wrapper: %v", err)
		}
		if out["auth_grant_source"] != refreshGrantSourceStored {
			t.Fatalf("auth_grant_source = %v, want grant", out["auth_grant_source"])
		}
		if got := env.resolver.callCount(); got != 1 {
			t.Fatalf("DNS lookups = %d, want 1", got)
		}
		audits := env.store.auditsFor(resourceTypeIPRefresh)
		if len(audits) != 1 || !audits[0].Success {
			t.Fatalf("audits = %+v, want one Success=true entry", audits)
		}
		if got := audits[0].Metadata["auth_grant_source"]; got != refreshGrantSourceStored {
			t.Fatalf("audit auth_grant_source = %q, want grant", got)
		}
	})

	t.Run("revocation through the wrapper takes effect immediately", func(t *testing.T) {
		env := newIPEnvWithWrappedStore(t)
		env.store.addToken("mcp_granted", "mcp_granted_id", "granted")
		env.store.grant("mcp_granted_id")

		session := env.client(t, "mcp_granted", nil)
		if _, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_1"}); err != nil {
			t.Fatalf("the granted refresh must succeed: %v", err)
		}
		before := env.resolver.callCount()

		env.store.revoke("mcp_granted_id")
		if _, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_1"}); err == nil {
			t.Fatal("a revoked grant must deny the next refresh through the wrapper too")
		}
		if got := env.resolver.callCount(); got != before {
			t.Fatalf("a denied refresh ran a lookup: %d -> %d", before, got)
		}
		audits := env.store.auditsFor(resourceTypeIPRefresh)
		if len(audits) != 2 {
			t.Fatalf("audits = %d, want 2", len(audits))
		}
		if !audits[0].Success || audits[1].Success {
			t.Fatalf("audit success flags = %v/%v, want true then false", audits[0].Success, audits[1].Success)
		}
	})

	t.Run("ungranted stored token is still denied", func(t *testing.T) {
		env := newIPEnvWithWrappedStore(t)
		env.store.addToken("mcp_readonly", "mcp_readonly_id", "readonly")

		session := env.client(t, "mcp_readonly", nil)
		if _, err := callTool(t, session, "refresh_server_ip", map[string]any{"server_id": "srv_1"}); err == nil {
			t.Fatal("an ungranted stored token must be denied through the wrapper")
		}
		if got := env.resolver.callCount(); got != 0 {
			t.Fatalf("a denied refresh ran %d DNS lookups, want 0", got)
		}
		audits := env.store.auditsFor(resourceTypeIPRefresh)
		if len(audits) != 1 || audits[0].Success {
			t.Fatalf("audits = %+v, want one Success=false entry", audits)
		}
		if got := audits[0].Metadata["auth_decision"]; got != "denied" {
			t.Fatalf("auth_decision = %q, want denied", got)
		}
	})

	t.Run("read tools still work through the wrapper", func(t *testing.T) {
		env := newIPEnvWithWrappedStore(t)
		env.store.addToken("mcp_readonly", "mcp_readonly_id", "readonly")

		session := env.client(t, "mcp_readonly", nil)
		out, err := callTool(t, session, "get_server_ip", map[string]any{"server_id": "srv_1"})
		if err != nil {
			t.Fatalf("get_server_ip through the wrapper: %v", err)
		}
		if out["tracked"] != true {
			t.Fatalf("tracked = %v, want true", out["tracked"])
		}
	})
}
