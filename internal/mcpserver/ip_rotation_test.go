package mcpserver

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/executor"
	"github.com/orvice/neo-line/internal/store"
)

// TestIPRotationSubmitRequiresHumanConfirmer proves an MCP token cannot
// authorize a rotation by itself: submit_ip_rotation refuses calls without
// confirmed_by.
func TestIPRotationToolsRequireAHumanConfirmer(t *testing.T) {
	ctx := context.Background()
	client, cleanup := connectIPRotationServer(t, nil, executorStub())
	t.Cleanup(cleanup)

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"submit_ip_rotation", map[string]any{"server_id": "tw1", "confirmation_id": "iprc_x"}},
		{"submit_ip_rotation", map[string]any{
			"server_id": "tw1", "idempotency_key": "key-00000001",
			"expected_current_ip": "203.0.113.10", "confirmation_id": "iprc_x",
		}},
		{"submit_ip_rotation", map[string]any{
			"server_id": "tw1", "idempotency_key": "key-00000001",
			"expected_current_ip": "203.0.113.10", "confirmation_id": "iprc_x",
			"confirmed_by": "   ",
		}},
	} {
		res, err := client.CallTool(ctx, &mcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
		text := ""
		if err != nil {
			text = err.Error()
		} else if res.IsError {
			text = toolText(res)
		} else {
			t.Fatalf("%s %v: an MCP token authorized a rotation without a human confirmer", tc.tool, tc.args)
		}
		if !strings.Contains(text, "confirmed_by") {
			t.Fatalf("%s %v: refusal does not name confirmed_by: %s", tc.tool, tc.args, text)
		}
	}
}

// TestMCPPreflightCannotSelfAuthorizeSubmit proves P1-6: calling
// preflight_ip_rotation over MCP never mints a confirmation_id, so an MCP token
// cannot self-approve submit_ip_rotation; only a confirmation created by a real
// human admin session (source=api) with a matching confirmed_by succeeds.
func TestMCPPreflightCannotSelfAuthorizeSubmit(t *testing.T) {
	ctx := context.Background()
	st := newMemIPRotationStore()
	exec := executor.New(st, nil, nil, nil, nil, executor.Config{
		Clock: func() time.Time { return st.now },
	})
	client, cleanup := connectIPRotationServer(t, nil, exec)
	t.Cleanup(cleanup)

	// 1. MCP preflight succeeds read-only but returns NO confirmation_id.
	res, err := client.CallTool(ctx, &mcp.CallToolParams{
		Name:      "preflight_ip_rotation",
		Arguments: map[string]any{"server_id": "tw1", "confirmed_by": "spoofed@example.test"},
	})
	if err != nil || res.IsError {
		t.Fatalf("preflight_ip_rotation failed: err=%v text=%s", err, toolText(res))
	}
	if strings.Contains(toolText(res), `"confirmation_id"`) {
		t.Fatalf("MCP preflight minted a confirmation_id: %s", toolText(res))
	}

	// 2. Submitting with an empty or forged confirmation_id is rejected.
	res, err = client.CallTool(ctx, &mcp.CallToolParams{
		Name: "submit_ip_rotation",
		Arguments: map[string]any{
			"server_id":           "tw1",
			"idempotency_key":     "key-mcp-0001",
			"expected_current_ip": "203.0.113.10",
			"confirmation_id":     "iprc_forged",
			"confirmed_by":        "spoofed@example.test",
		},
	})
	if err == nil && !res.IsError {
		t.Fatalf("forged submit succeeded: %s", toolText(res))
	}

	// 3. A human admin creates a confirmation via an authenticated API session.
	humanPF, err := exec.Preflight(ctx, "tw1", "admin@example.test", "api")
	if err != nil || !humanPF.Eligible || humanPF.ConfirmationID == "" {
		t.Fatalf("human api preflight: %v eligible=%v id=%q", err, humanPF.Eligible, humanPF.ConfirmationID)
	}

	// 4. Mismatched confirmed_by is rejected.
	res, err = client.CallTool(ctx, &mcp.CallToolParams{
		Name: "submit_ip_rotation",
		Arguments: map[string]any{
			"server_id":           "tw1",
			"idempotency_key":     "key-mcp-0002",
			"expected_current_ip": "203.0.113.10",
			"confirmation_id":     humanPF.ConfirmationID,
			"confirmed_by":        "other@example.test",
		},
	})
	if err == nil && !res.IsError {
		t.Fatalf("submit with wrong confirmed_by succeeded: %s", toolText(res))
	}

	// 5. Matching confirmed_by with the human admin's confirmation_id succeeds.
	res, err = client.CallTool(ctx, &mcp.CallToolParams{
		Name: "submit_ip_rotation",
		Arguments: map[string]any{
			"server_id":           "tw1",
			"idempotency_key":     "key-mcp-0003",
			"expected_current_ip": "203.0.113.10",
			"confirmation_id":     humanPF.ConfirmationID,
			"confirmed_by":        "admin@example.test",
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("valid human-authorized MCP submit failed: err=%v text=%s", err, toolText(res))
	}
	if !strings.Contains(toolText(res), `"authorized_by":"admin@example.test"`) {
		t.Fatalf("unexpected submit response: %s", toolText(res))
	}
}

// TestMCPResolveMarkRecoveryFailed proves P2-8: MCP can transition an
// outcome_unknown operation to recovery_failed (and rejects mixing it with
// observed_ip).
func TestMCPResolveMarkRecoveryFailed(t *testing.T) {
	ctx := context.Background()
	st := newMemIPRotationStore()
	st.ops["iprop_unk"] = store.IPRotationOperation{
		ID:             "iprop_unk",
		ServerID:       "tw1",
		SlotKey:        "server:tw1",
		Status:         string(iprotation.StatusOutcomeUnknown),
		ExecutionState: string(iprotation.ExecutionFinished),
		PreviousIP:     "203.0.113.10",
	}
	st.inflight["server:tw1"] = "iprop_unk"
	exec := executor.New(st, nil, nil, nil, nil, executor.Config{
		Clock: func() time.Time { return st.now },
	})
	client, cleanup := connectIPRotationServer(t, nil, exec)
	t.Cleanup(cleanup)

	// Mutually exclusive with observed_ip.
	res, err := client.CallTool(ctx, &mcp.CallToolParams{
		Name: "resolve_ip_rotation_operation",
		Arguments: map[string]any{
			"server_id":            "tw1",
			"operation_id":         "iprop_unk",
			"observed_ip":          "203.0.113.11",
			"mark_recovery_failed": true,
		},
	})
	if err == nil && !res.IsError {
		t.Fatalf("expected error for mutually exclusive fields: %s", toolText(res))
	}

	res, err = client.CallTool(ctx, &mcp.CallToolParams{
		Name: "resolve_ip_rotation_operation",
		Arguments: map[string]any{
			"server_id":            "tw1",
			"operation_id":         "iprop_unk",
			"mark_recovery_failed": true,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("mark_recovery_failed failed: err=%v text=%s", err, toolText(res))
	}
	if !strings.Contains(toolText(res), `"status":"recovery_failed"`) {
		t.Fatalf("unexpected response: %s", toolText(res))
	}
}

// TestIPRotationToolsAreAbsentWithoutExecutor proves the tools are only
// registered when the executor is wired, so a deployment that disabled rotation
// does not advertise an unusable surface.
func TestIPRotationToolsAreAbsentWithoutExecutor(t *testing.T) {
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
	defer session.Close()

	for _, name := range []string{"get_ip_rotation", "preflight_ip_rotation", "submit_ip_rotation"} {
		if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{"server_id": "tw1"}}); err == nil {
			t.Errorf("%s is registered without an executor", name)
		}
	}
}

func connectIPRotationServer(t *testing.T, st store.Store, exec *executor.Service) (*mcp.ClientSession, func()) {
	t.Helper()
	ctx := context.Background()
	srv := NewServer(st, nil, nil, nil, exec)
	t1, t2 := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, t1, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v1"}, nil)
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	return session, func() { _ = session.Close() }
}

func toolText(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if text, ok := c.(*mcp.TextContent); ok {
			b.WriteString(text.Text)
		}
	}
	return b.String()
}

// executorStub returns a non-nil executor whose store is nil. The tests only
// exercise the confirmed_by guard, which runs before any store call.
func executorStub() *executor.Service {
	return &executor.Service{}
}

// memIPRotationStore is a minimal in-memory executor.Store for MCP auth and
// recovery tests.
type memIPRotationStore struct {
	mu       sync.Mutex
	servers  map[string]store.Server
	configs  map[string]store.IPRotationConfig
	states   map[string]store.IPRotationCurrentIP
	ops      map[string]store.IPRotationOperation
	inflight map[string]string
	confirms map[string]store.IPRotationConfirmation
	now      time.Time
}

func newMemIPRotationStore() *memIPRotationStore {
	return &memIPRotationStore{
		servers: map[string]store.Server{
			"tw1": {ID: "tw1", Name: "tw1", Host: "tw1.example.test", Enabled: true},
		},
		configs: map[string]store.IPRotationConfig{
			"tw1": {
				ServerID: "tw1", Enabled: true, ProviderKind: "http_post",
				EndpointURL: "https://provider.example.test/rotate", EndpointHost: "provider.example.test",
				CredentialRef: "tw1-token", Revision: 1, TimeoutSeconds: 15,
				SuccessStatusCodes: []uint32{200}, VerificationTimeoutSeconds: 300, VerificationIntervalSeconds: 10,
			},
		},
		states: map[string]store.IPRotationCurrentIP{
			"tw1": {ServerID: "tw1", Address: "203.0.113.10", State: string(iprotation.IPStateConfirmed)},
		},
		ops:      map[string]store.IPRotationOperation{},
		inflight: map[string]string{},
		confirms: map[string]store.IPRotationConfirmation{},
		now:      time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
	}
}

func (m *memIPRotationStore) GetServer(_ context.Context, id string) (store.Server, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.servers[id]
	if !ok {
		return store.Server{}, store.ErrIPRotationConfigNotFound
	}
	return s, nil
}
func (m *memIPRotationStore) GetIPRotationConfig(_ context.Context, serverID string) (store.IPRotationConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.configs[serverID]
	if !ok {
		return store.IPRotationConfig{}, store.ErrIPRotationConfigNotFound
	}
	return c, nil
}
func (m *memIPRotationStore) GetIPRotationCurrentIP(_ context.Context, serverID string) (store.IPRotationCurrentIP, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.states[serverID]; ok {
		return cur, nil
	}
	return store.IPRotationCurrentIP{ServerID: serverID, State: string(iprotation.IPStateUnset)}, nil
}
func (m *memIPRotationStore) GetIPRotationOperation(_ context.Context, serverID, id string) (store.IPRotationOperation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	op, ok := m.ops[id]
	if !ok || op.ServerID != serverID {
		return store.IPRotationOperation{}, store.ErrIPRotationOperationNotFound
	}
	return op, nil
}
func (m *memIPRotationStore) FindInFlightIPRotationOperation(ctx context.Context, serverID string) (store.IPRotationOperation, error) {
	return m.FindIPRotationInFlightForSlot(ctx, "server:"+serverID)
}
func (m *memIPRotationStore) FindIPRotationInFlightForSlot(_ context.Context, slotKey string) (store.IPRotationOperation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.inflight[slotKey]
	if !ok {
		return store.IPRotationOperation{}, store.ErrIPRotationOperationNotFound
	}
	return m.ops[id], nil
}
func (m *memIPRotationStore) FindIPRotationOperationByIdempotencyKey(_ context.Context, _, _ string) (store.IPRotationOperation, error) {
	return store.IPRotationOperation{}, store.ErrIPRotationOperationNotFound
}
func (m *memIPRotationStore) CreateIPRotationOperation(_ context.Context, op store.IPRotationOperation) (store.IPRotationOperation, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.inflight[op.SlotKey]; ok {
		return store.IPRotationOperation{}, false, store.ErrIPRotationInFlight
	}
	op.ID = "iprop_created"
	op.Status = string(iprotation.StatusAccepted)
	op.ExecutionState = string(iprotation.ExecutionPendingDispatch)
	op.PreviousIP = op.Authorization.ExpectedCurrentIP
	m.ops[op.ID] = op
	m.inflight[op.SlotKey] = op.ID
	return op, false, nil
}
func (m *memIPRotationStore) CompleteIPRotationOperation(_ context.Context, c store.IPRotationCompletion) (store.IPRotationOperation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	op, ok := m.ops[c.OperationID]
	if !ok {
		return store.IPRotationOperation{}, store.ErrIPRotationOperationNotFound
	}
	if !iprotation.CanTransition(iprotation.Status(op.Status), c.To) {
		return store.IPRotationOperation{}, store.ErrIPRotationTransition
	}
	op.Status = string(c.To)
	op.ErrorCode = string(c.ErrorCode)
	op.Summary = c.Summary
	if c.To.IsTerminal() {
		op.ExecutionState = string(iprotation.ExecutionFinished)
		delete(m.inflight, op.SlotKey)
	}
	m.ops[op.ID] = op
	return op, nil
}
func (m *memIPRotationStore) ClaimIPRotationDispatch(_ context.Context, _ string, _ time.Time, _ time.Duration) (store.IPRotationOperation, error) {
	return store.IPRotationOperation{}, store.ErrIPRotationDispatchConflict
}
func (m *memIPRotationStore) MarkIPRotationVerifying(_ context.Context, _ string, _ uint32, _ string, _, _ time.Time, _ []store.IPRotationVerification, _ time.Time) (store.IPRotationOperation, error) {
	return store.IPRotationOperation{}, store.ErrIPRotationTransition
}
func (m *memIPRotationStore) RecordIPRotationVerifications(_ context.Context, _ string, _ []store.IPRotationVerification, _ string, _ *time.Time, _ time.Time) (store.IPRotationOperation, error) {
	return store.IPRotationOperation{}, store.ErrIPRotationTransition
}
func (m *memIPRotationStore) ListIPRotationDispatchCandidates(_ context.Context, _ time.Time, _ int64) ([]store.IPRotationDispatchCandidate, error) {
	return nil, nil
}
func (m *memIPRotationStore) ListIPRotationVerificationCandidates(_ context.Context, _ time.Time, _ int64) ([]store.IPRotationDispatchCandidate, error) {
	return nil, nil
}
func (m *memIPRotationStore) ListIPRotationUnresolvedOperations(_ context.Context, _ time.Time, _ time.Duration, _ int64) ([]store.IPRotationOperation, error) {
	return nil, nil
}
func (m *memIPRotationStore) CreateIPRotationConfirmation(_ context.Context, c store.IPRotationConfirmation) (store.IPRotationConfirmation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c.ID == "" {
		c.ID = "iprc_human_1"
	}
	m.confirms[c.ID] = c
	return c, nil
}
func (m *memIPRotationStore) GetIPRotationConfirmation(_ context.Context, id string) (store.IPRotationConfirmation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.confirms[id]
	if !ok {
		return store.IPRotationConfirmation{}, store.ErrIPRotationConfirmationInvalid
	}
	return c, nil
}
func (m *memIPRotationStore) ConsumeIPRotationConfirmation(_ context.Context, id, serverID, expectedIP string, revision uint64, confirmedBy string, now time.Time) (store.IPRotationConfirmation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.confirms[id]
	if !ok || c.ServerID != serverID || c.ExpectedIP != expectedIP || c.ConfigRevision != revision ||
		c.Source != "api" || confirmedBy == "" || c.ConfirmedBy != confirmedBy ||
		c.ConsumedAt != nil || !c.ExpiresAt.After(now) {
		return store.IPRotationConfirmation{}, store.ErrIPRotationConfirmationInvalid
	}
	c.ConsumedAt = &now
	m.confirms[id] = c
	return c, nil
}
func (m *memIPRotationStore) ReleaseIPRotationConfirmation(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.confirms[id]; ok {
		c.ConsumedAt = nil
		m.confirms[id] = c
	}
	return nil
}
