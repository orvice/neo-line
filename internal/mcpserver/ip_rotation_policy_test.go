package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/executor"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/iprotation/policy/automation"
	"github.com/orvice/neo-line/internal/store"
)

// This file pins the MCP half of the automation boundary:
//
//   - the policy tools are read-only, and there is no tool that writes a policy,
//     grants or revokes an auto-authorization, sets the global pause or decides
//     an approval;
//   - the policy tools are absent when the surface is not wired;
//   - the audit row of every policy tool is filed under the policy resource;
//   - and, most importantly, an enabled automatic policy with a live
//     auto-authorization still does not let the pre-existing submit_ip_rotation
//     bypass a human confirmation. That last assertion is the one that matters:
//     it proves automation cannot be used as a laundering route for the old
//     write path.

// memPolicyStore is the in-memory read-only policy projection the tools need.
type memPolicyStore struct {
	policies  map[string]policy.Policy
	pauses    map[string]policy.GlobalPause
	grants    map[string]policy.AutoAuthorization
	approval  []policy.Approval
	decisions []policy.Decision
	configs   map[string]store.IPRotationConfig
}

func newMemPolicyStore() *memPolicyStore {
	return &memPolicyStore{
		policies: map[string]policy.Policy{},
		pauses:   map[string]policy.GlobalPause{},
		grants:   map[string]policy.AutoAuthorization{},
		configs: map[string]store.IPRotationConfig{
			"tw1": {ServerID: "tw1", Enabled: true, ProviderKind: "http_post", Revision: 1},
		},
	}
}

func (m *memPolicyStore) GetIPRotationPolicy(_ context.Context, serverID string) (policy.Policy, error) {
	p, ok := m.policies[serverID]
	if !ok {
		return policy.Policy{}, store.ErrIPRotationPolicyNotFound
	}
	return p, nil
}

func (m *memPolicyStore) GetIPRotationGlobalPause(context.Context) (policy.GlobalPause, error) {
	return m.pauses["global"], nil
}

func (m *memPolicyStore) GetIPRotationAutoAuthorization(_ context.Context, serverID string) (policy.AutoAuthorization, error) {
	g, ok := m.grants[serverID]
	if !ok {
		return policy.AutoAuthorization{}, store.ErrIPRotationAutoAuthNotFound
	}
	return g, nil
}

func (m *memPolicyStore) ListIPRotationApprovals(_ context.Context, filter store.IPRotationApprovalFilter, _ int64, _ string) ([]policy.Approval, string, error) {
	var out []policy.Approval
	for _, a := range m.approval {
		if filter.ServerID != "" && a.ServerID != filter.ServerID {
			continue
		}
		if filter.Status != "" && a.Status != filter.Status {
			continue
		}
		out = append(out, a)
	}
	return out, "", nil
}

func (m *memPolicyStore) GetIPRotationApproval(_ context.Context, id string) (policy.Approval, error) {
	for _, a := range m.approval {
		if a.ID == id {
			return a, nil
		}
	}
	return policy.Approval{}, store.ErrIPRotationApprovalNotFound
}

func (m *memPolicyStore) ListIPRotationPolicyDecisions(_ context.Context, serverID, episodeID string, _ int64, _ string) ([]policy.Decision, string, error) {
	var out []policy.Decision
	for _, d := range m.decisions {
		if serverID != "" && d.ServerID != serverID {
			continue
		}
		if episodeID != "" && d.EpisodeID != episodeID {
			continue
		}
		out = append(out, d)
	}
	return out, "", nil
}

func (m *memPolicyStore) ListIPRotationPolicyEpisodes(_ context.Context, serverID string, _ int64, _ string) ([]policy.EpisodeClaim, string, error) {
	return nil, "", nil
}

func (m *memPolicyStore) GetIPRotationConfig(_ context.Context, serverID string) (store.IPRotationConfig, error) {
	cfg, ok := m.configs[serverID]
	if !ok {
		return store.IPRotationConfig{}, store.ErrIPRotationConfigNotFound
	}
	return cfg, nil
}

// The remaining methods complete automation.PolicyStore so the preview runs the
// real pipeline. The read-only tools never reach them, and the preview writes
// nothing, so they exist to satisfy the type rather than to be exercised.

func (m *memPolicyStore) GetIPRotationPolicyEngineState(_ context.Context, serverID string, now time.Time) (policy.EngineState, error) {
	state := policy.EngineState{Now: now}
	if p, ok := m.policies[serverID]; ok {
		state.Policy, state.HasPolicy = p, true
	} else {
		state.Policy = policy.Policy{ServerID: serverID, Mode: policy.ModeDisabled}
	}
	state.GlobalPause = m.pauses["global"]
	if cfg, ok := m.configs[serverID]; ok {
		state.ConfigRevision = cfg.Revision
	}
	if g, ok := m.grants[serverID]; ok {
		state.AutoAuth = g
	}
	return state, nil
}

func (m *memPolicyStore) ClaimIPRotationPolicyEpisode(_ context.Context, c policy.EpisodeClaim) (policy.EpisodeClaim, error) {
	return policy.EpisodeClaim{}, store.ErrIPRotationEpisodeClaimed
}

func (m *memPolicyStore) GetIPRotationPolicyEpisode(context.Context, string, string) (policy.EpisodeClaim, error) {
	return policy.EpisodeClaim{}, store.ErrIPRotationPolicyNotFound
}

func (m *memPolicyStore) CreateIPRotationApproval(_ context.Context, a policy.Approval) (policy.Approval, error) {
	return a, nil
}

func (m *memPolicyStore) FindIPRotationApprovalByEpisode(context.Context, string, string) (policy.Approval, error) {
	return policy.Approval{}, store.ErrIPRotationApprovalNotFound
}

func (m *memPolicyStore) CancelPendingIPRotationApprovalForEpisode(context.Context, string, string, string) (policy.Approval, bool, error) {
	return policy.Approval{}, false, nil
}

func (m *memPolicyStore) ReleaseIPRotationPolicyEpisodeClaim(context.Context, string) error {
	return nil
}

func (m *memPolicyStore) AppendIPRotationPolicyDecision(_ context.Context, d policy.Decision) (policy.Decision, error) {
	if d.ID == "" {
		d.ID = "iprpd_mcp"
	}
	normalized, err := policy.NormalizeDecisionRecord(d, time.Now().UTC())
	if err != nil {
		return policy.Decision{}, err
	}
	m.decisions = append(m.decisions, normalized)
	return normalized, nil
}

func (m *memPolicyStore) GetNotifyGroup(_ context.Context, id string) (store.NotifyGroup, error) {
	return store.NotifyGroup{ID: id}, nil
}

var _ automation.PolicyStore = (*memPolicyStore)(nil)

// memAutomationAlerts is the alert reader a preview needs.
type memAutomationAlerts struct {
	events   map[string]grafanawebhook.NormalizedAlertEvent
	episodes map[string]grafanawebhook.AlertEpisode
}

func newMemAutomationAlerts() *memAutomationAlerts {
	return &memAutomationAlerts{
		events:   map[string]grafanawebhook.NormalizedAlertEvent{},
		episodes: map[string]grafanawebhook.AlertEpisode{},
	}
}

func (m *memAutomationAlerts) GetAlertEvent(_ context.Context, eventID string) (grafanawebhook.NormalizedAlertEvent, error) {
	e, ok := m.events[eventID]
	if !ok {
		return grafanawebhook.NormalizedAlertEvent{}, grafanawebhook.ErrEventNotFound
	}
	return e, nil
}

func (m *memAutomationAlerts) GetEpisode(_ context.Context, episodeID string) (grafanawebhook.AlertEpisode, error) {
	e, ok := m.episodes[episodeID]
	if !ok {
		return grafanawebhook.AlertEpisode{}, grafanawebhook.ErrEpisodeNotFound
	}
	return e, nil
}

func (m *memAutomationAlerts) ListActiveAlerts(context.Context, grafanawebhook.ActiveAlertFilter, int32, string) ([]grafanawebhook.AlertEpisode, string, error) {
	return nil, "", nil
}

func (m *memAutomationAlerts) ListAlertEvents(context.Context, grafanawebhook.AlertEventFilter, int32, string) ([]grafanawebhook.NormalizedAlertEvent, string, error) {
	return nil, "", nil
}

func (m *memAutomationAlerts) addFiring(serverID, episodeID, eventID string, at time.Time) {
	m.events[eventID] = grafanawebhook.NormalizedAlertEvent{
		EventID: eventID, EpisodeID: episodeID, ServerID: serverID,
		AlertName: "PublicIPUnreachable", SignalKind: grafanawebhook.SignalMetricAlert,
		State: grafanawebhook.StateFiring, MappingStatus: grafanawebhook.MappingResolved,
		StartsAt: at, ReceivedAt: at,
	}
	m.episodes[episodeID] = grafanawebhook.AlertEpisode{
		EpisodeID: episodeID, ServerID: serverID, AlertName: "PublicIPUnreachable",
		SignalKind: grafanawebhook.SignalMetricAlert, State: grafanawebhook.StateFiring,
		MappingStatus: grafanawebhook.MappingResolved,
		StartsAt:      at, FirstSeenAt: at, LastSeenAt: at,
	}
}

// automationEngineFor builds the engine the preview tool delegates to.
//
// The rotation reads come from memIPRotationStore (the same fake the existing
// rotation tests use), so the preview runs the real pipeline against the same
// config the submit path would see.
func automationEngineFor(policies *memPolicyStore, alerts *memAutomationAlerts) *automation.Engine {
	return automation.New(alerts, newMemIPRotationStore(), policies, nil)
}

// connectPolicyServer wires an MCP server with the read-only policy tools.
func connectPolicyServer(t *testing.T, policies store.IPRotationPolicyReadStore, engine *automation.Engine) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	srv := NewServer(nil, nil, nil, nil, nil, WithIPRotationPolicy(policies, engine))
	t1, t2 := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, t1, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v1"}, nil)
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// TestPolicyToolsAreAbsentWithoutWiring proves an unwired deployment advertises
// no policy tool at all.
func TestPolicyToolsAreAbsentWithoutWiring(t *testing.T) {
	ctx := context.Background()
	srv := NewServer(nil, nil, nil, nil, nil)
	t1, t2 := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, t1, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v1"}, nil)
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	for _, name := range []string{
		"get_ip_rotation_policy", "get_ip_rotation_auto_authorization",
		"list_ip_rotation_approvals", "list_ip_rotation_policy_decisions",
		"simulate_ip_rotation_policy",
	} {
		if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{"server_id": "tw1"}}); err == nil {
			t.Errorf("%s is registered without the policy surface", name)
		}
	}
}

// TestNoPolicyWriteToolExists is the structural assertion: no registered tool can
// change automation.
//
// It enumerates the tools the server advertises and fails if any name looks like a
// policy write. The read-only projection already makes a write impossible to
// implement, and this catches a future tool that bypassed the projection.
func TestNoPolicyWriteToolExists(t *testing.T) {
	ctx := context.Background()
	session := connectPolicyServer(t, newMemPolicyStore(), automationEngineFor(newMemPolicyStore(), newMemAutomationAlerts()))

	res, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	forbidden := []string{
		"upsert_ip_rotation_policy", "delete_ip_rotation_policy", "pause_ip_rotation_policy",
		"grant_ip_rotation_auto_authorization", "revoke_ip_rotation_auto_authorization",
		"set_ip_rotation_global_pause", "approve_ip_rotation_approval", "reject_ip_rotation_approval",
		"create_ip_rotation_policy", "update_ip_rotation_policy",
	}
	names := map[string]bool{}
	for _, tool := range res.Tools {
		names[tool.Name] = true
		for _, bad := range forbidden {
			if tool.Name == bad {
				t.Errorf("MCP advertises %q, which can change automation; it must stay on the Admin API", bad)
			}
		}
	}
	// The read-only tools must be there, so this test cannot pass by registering
	// nothing at all.
	for _, want := range []string{
		"get_ip_rotation_policy", "get_ip_rotation_auto_authorization",
		"list_ip_rotation_approvals", "list_ip_rotation_policy_decisions",
		"simulate_ip_rotation_policy",
	} {
		if !names[want] {
			t.Errorf("read-only tool %q is missing", want)
		}
	}
}

// TestGetPolicyRedactsAndReportsDerivedState proves the read tool returns the
// derived auto-authorization state and the global pause, so a client can tell
// "automatic but not authorized" from "automatic and live".
func TestGetPolicyRedactsAndReportsDerivedState(t *testing.T) {
	ctx := context.Background()
	policies := newMemPolicyStore()
	policies.policies["tw1"] = policy.Policy{
		ServerID: "tw1", Mode: policy.ModeAutomatic, Revision: 3,
		Match:              policy.MatchRules{AlertNames: []string{"PublicIPUnreachable"}},
		MaxEventAgeSeconds: 300, ApprovalTTLSeconds: 900,
		NotifyGroupIDs: []string{"ng-1"},
	}
	policies.pauses["global"] = policy.GlobalPause{Paused: true, PausedBy: "admin@example.com", Reason: "freeze", Revision: 2}
	session := connectPolicyServer(t, policies, automationEngineFor(policies, newMemAutomationAlerts()))

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "get_ip_rotation_policy", Arguments: map[string]any{"server_id": "tw1"},
	})
	if err != nil || res.IsError {
		t.Fatalf("get_ip_rotation_policy: err=%v text=%s", err, toolText(res))
	}
	var out getIPRotationPolicyOutput
	decodeToolJSON(t, res, &out)
	if !out.Policy.Configured {
		t.Error("configured = false for an existing policy")
	}
	if out.Policy.Mode != string(policy.ModeAutomatic) {
		t.Errorf("mode = %q, want automatic", out.Policy.Mode)
	}
	if !out.Policy.GlobalPaused {
		t.Error("global pause was not reported")
	}
	// automatic without a grant is missing, not active: the client must be able to
	// see that automatic is configured but cannot act.
	if out.Policy.AutoAuthState != string(policy.AutoAuthMissing) {
		t.Errorf("auto_authorization_state = %q, want missing", out.Policy.AutoAuthState)
	}
	// actionable describes the policy alone and deliberately excludes the global
	// pause, which is a separate document reported separately. A client that wants
	// "may automation act at all right now" must combine the two, which is why both
	// are on the response.
	if !out.Policy.Actionable {
		t.Error("actionable = false; the policy itself is automatic, unpaused and has match rules")
	}
	if !out.Policy.GlobalPaused {
		t.Error("global_paused = false while the emergency stop is on")
	}
}

// TestSimulateHasNoSideEffects proves the preview tool writes nothing and reports
// side_effects=false.
func TestSimulateHasNoSideEffects(t *testing.T) {
	ctx := context.Background()
	policies := newMemPolicyStore()
	alerts := newMemAutomationAlerts()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	alerts.addFiring("tw1", "gaep_1", "gaev_1", now.Add(-30*time.Second))
	policies.policies["tw1"] = policy.Policy{
		ServerID: "tw1", Mode: policy.ModeNotifyOnly, Revision: 1,
		Match:              policy.MatchRules{AlertNames: []string{"PublicIPUnreachable"}},
		MaxEventAgeSeconds: 300, ApprovalTTLSeconds: 900,
	}
	session := connectPolicyServer(t, policies, automationEngineFor(policies, alerts))

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "simulate_ip_rotation_policy", Arguments: map[string]any{"event_id": "gaev_1"},
	})
	if err != nil || res.IsError {
		t.Fatalf("simulate: err=%v text=%s", err, toolText(res))
	}
	var out simulateIPRotationPolicyOutput
	decodeToolJSON(t, res, &out)
	if out.SideEffects {
		t.Error("side_effects = true for a preview")
	}
	if !out.Decision.DryRun {
		t.Error("the preview decision is not marked dry_run")
	}
	if len(policies.decisions) != 0 {
		t.Fatalf("a preview persisted %d decision(s), want 0", len(policies.decisions))
	}
}

// TestPolicyToolsAuditAsPolicyResource proves every policy tool's audit row is
// filed under the policy resource rather than the rotation one.
func TestPolicyToolsAuditAsPolicyResource(t *testing.T) {
	for _, name := range []string{
		"get_ip_rotation_policy", "get_ip_rotation_auto_authorization",
		"list_ip_rotation_approvals", "list_ip_rotation_policy_decisions",
		"simulate_ip_rotation_policy",
	} {
		if got := mcpResourceType(name); got != resourceTypeIPRotationPolicy {
			t.Errorf("mcpResourceType(%q) = %q, want %q", name, got, resourceTypeIPRotationPolicy)
		}
	}
	// The pre-existing rotation tools must keep their own classification, so the
	// two surfaces stay distinguishable in the audit.
	for _, name := range []string{"get_ip_rotation", "submit_ip_rotation", "preflight_ip_rotation"} {
		if got := mcpResourceType(name); got != "ip_rotation" {
			t.Errorf("mcpResourceType(%q) = %q, want ip_rotation", name, got)
		}
	}
}

// TestAutomaticPolicyStillCannotLaunderAnMCPSubmit is the load-bearing regression.
//
// It sets up exactly the state automation would act on — an enabled Server, a
// live automatic policy, a valid auto-authorization bound to the current config
// revision — and then proves the pre-existing MCP write path is still refused
// without a human confirmation.
//
// Without this assertion a future change could quietly let automation "stand in"
// for the human confirmation on the old tool, which would give a token the
// ability to rotate an IP on its own.
func TestAutomaticPolicyStillCannotLaunderAnMCPSubmit(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	rotationStore := newMemIPRotationStore()
	rotationStore.now = now
	exec := executor.New(rotationStore, nil, nil, nil, nil, executor.Config{
		Clock: func() time.Time { return rotationStore.now },
	})

	policies := newMemPolicyStore()
	policies.policies["tw1"] = policy.Policy{
		ServerID: "tw1", Mode: policy.ModeAutomatic, Revision: 1,
		Match:              policy.MatchRules{AlertNames: []string{"PublicIPUnreachable"}},
		MaxEventAgeSeconds: 300, ApprovalTTLSeconds: 900,
	}
	grant, err := policy.NormalizeGrant(policy.AutoAuthorization{
		ServerID: "tw1", GrantedBy: "admin@example.com",
	}, 1, now)
	if err != nil {
		t.Fatalf("normalize grant: %v", err)
	}
	policies.grants["tw1"] = grant
	if !grant.Active(1, now) {
		t.Fatal("the seeded auto-authorization is not active; the regression would be vacuous")
	}

	// The server is wired with BOTH surfaces, so the old tool is not refused merely
	// because automation is missing.
	srv := NewServer(mcpStoreOver{Store: nil, rotation: rotationStore}, nil, nil, nil, exec,
		WithIPRotationPolicy(policies, automationEngineFor(policies, newMemAutomationAlerts())))
	t1, t2 := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, t1, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v1"}, nil)
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	for _, args := range []map[string]any{
		// No confirmer at all.
		{"server_id": "tw1", "idempotency_key": "key-00000001",
			"expected_current_ip": "203.0.113.10", "confirmation_id": "iprc_forged"},
		// A blank confirmer, which must not count as one.
		{"server_id": "tw1", "idempotency_key": "key-00000001",
			"expected_current_ip": "203.0.113.10", "confirmation_id": "iprc_forged", "confirmed_by": "  "},
		// A *non-empty* confirmer with a forged confirmation id. This is the case that
		// matters most: naming a human is not enough, because the confirmation must be
		// one that human actually created through an authenticated session. A caller
		// who can type a plausible address must not be able to pair it with a
		// made-up confirmation and rotate.
		{"server_id": "tw1", "idempotency_key": "key-00000002",
			"expected_current_ip": "203.0.113.10", "confirmation_id": "iprc_forged",
			"confirmed_by": "admin@example.test"},
		// A non-empty confirmer with no confirmation id at all.
		{"server_id": "tw1", "idempotency_key": "key-00000003",
			"expected_current_ip": "203.0.113.10", "confirmed_by": "admin@example.test"},
	} {
		res, callErr := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "submit_ip_rotation", Arguments: args,
		})
		if callErr == nil && !res.IsError {
			t.Fatalf("an automatic policy with a live grant let MCP submit without a human confirmation: %v", args)
		}
		// The refusal must name the missing piece: either the confirmer or the
		// confirmation. Asserting one specific word would make the test brittle against
		// which check fires first, while still failing if the refusal is unexplained.
		text := toolText(res)
		if !strings.Contains(text, "confirmed_by") && !strings.Contains(text, "confirmation") {
			t.Fatalf("refusal does not name the missing authorization: %s", text)
		}
	}
	if len(rotationStore.ops) != 0 {
		t.Fatalf("a refused submit created %d operation(s), want 0", len(rotationStore.ops))
	}
}

// TestPreflightStillCannotSelfAuthorize proves the read-only preflight still mints
// no confirmation even when automation is enabled, so a token cannot obtain one
// through the preview surface either.
func TestPreflightStillCannotSelfAuthorize(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	rotationStore := newMemIPRotationStore()
	rotationStore.now = now
	exec := executor.New(rotationStore, nil, nil, nil, nil, executor.Config{
		Clock: func() time.Time { return rotationStore.now },
	})
	policies := newMemPolicyStore()
	policies.policies["tw1"] = policy.Policy{
		ServerID: "tw1", Mode: policy.ModeAutomatic, Revision: 1,
		Match:              policy.MatchRules{AlertNames: []string{"PublicIPUnreachable"}},
		MaxEventAgeSeconds: 300, ApprovalTTLSeconds: 900,
	}

	srv := NewServer(mcpStoreOver{Store: nil, rotation: rotationStore}, nil, nil, nil, exec,
		WithIPRotationPolicy(policies, automationEngineFor(policies, newMemAutomationAlerts())))
	t1, t2 := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, t1, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v1"}, nil)
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "preflight_ip_rotation",
		Arguments: map[string]any{"server_id": "tw1", "confirmed_by": "spoofed@example.test"},
	})
	if err != nil || res.IsError {
		t.Fatalf("preflight: err=%v text=%s", err, toolText(res))
	}
	if strings.Contains(toolText(res), `"confirmation_id"`) {
		t.Fatalf("MCP preflight minted a confirmation_id: %s", toolText(res))
	}
}

// TestListApprovalsRejectsUnknownStatus proves a bad filter is refused rather than
// matching nothing, which would be indistinguishable from "no approvals".
func TestListApprovalsRejectsUnknownStatus(t *testing.T) {
	ctx := context.Background()
	session := connectPolicyServer(t, newMemPolicyStore(), automationEngineFor(newMemPolicyStore(), newMemAutomationAlerts()))
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "list_ip_rotation_approvals", Arguments: map[string]any{"status": "maybe"},
	})
	if err == nil && !res.IsError {
		t.Fatal("an unknown status filter was accepted")
	}
	if text := toolText(res); !strings.Contains(text, "invalid status") {
		t.Fatalf("refusal does not name the invalid status: %s", text)
	}
}

// mcpStoreOver presents the in-memory rotation store as a store.Store.
//
// The embedded nil Store means every method except the rotation reads the
// rotation path uses would panic, which is exactly the guarantee these tests
// want: a submit that got past the human-confirmation guard and reached another
// collection would fail loudly rather than pass silently.
type mcpStoreOver struct {
	store.Store
	rotation *memIPRotationStore
}

func (s mcpStoreOver) GetIPRotationConfig(ctx context.Context, serverID string) (store.IPRotationConfig, error) {
	return s.rotation.GetIPRotationConfig(ctx, serverID)
}

func (s mcpStoreOver) GetIPRotationCurrentIP(ctx context.Context, serverID string) (store.IPRotationCurrentIP, error) {
	return s.rotation.GetIPRotationCurrentIP(ctx, serverID)
}

func (s mcpStoreOver) GetIPRotationOperation(ctx context.Context, serverID, id string) (store.IPRotationOperation, error) {
	return s.rotation.GetIPRotationOperation(ctx, serverID, id)
}

func (s mcpStoreOver) ListIPRotationOperations(ctx context.Context, serverID string, limit int64, pageToken string) ([]store.IPRotationOperation, string, error) {
	return nil, "", nil
}

// decodeToolJSON decodes the structured content of a tool result.
func decodeToolJSON(t *testing.T, res *mcp.CallToolResult, out any) {
	t.Helper()
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content: %v", err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("decode structured content %s: %v", raw, err)
	}
}

// iprotation is imported for the confirmed state the mem rotation store seeds.
var _ = iprotation.IPStateConfirmed
