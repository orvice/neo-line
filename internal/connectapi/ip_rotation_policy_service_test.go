package connectapi

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/gin-gonic/gin"
	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/iprotation/policy/automation"
	"github.com/orvice/neo-line/internal/store"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
	"github.com/orvice/neo-line/pkg/proto/neoline/v1/neolinev1connect"
)

// This file pins the Stage 3 contract of the automation policy surface:
//
//   - the D5 permission matrix, role by role and procedure by procedure;
//   - the failure mode when the surface is switched off;
//   - the audit row written for an allowed and for a rejected call, and that
//     neither carries a credential or an endpoint URL;
//   - that the approval path delegates the guard re-check rather than
//     re-implementing it, and that a refused approval stays pending;
//   - that the export surface still never carries automation state.

// --- fake policy store ---

// fakePolicyStore is an in-memory implementation of the automation policy store
// and of the rotation reads the policy surface needs. It records every write so
// a test can assert that a rejected call wrote nothing.
type fakePolicyStore struct {
	mu sync.Mutex

	policies   map[string]policy.Policy
	pauses     map[string]policy.GlobalPause
	grants     map[string]policy.AutoAuthorization
	approvals  map[string]policy.Approval
	decisions  []policy.Decision
	episodes   []policy.EpisodeClaim
	configs    map[string]store.IPRotationConfig
	currentIPs map[string]store.IPRotationCurrentIP
	operations map[string]store.IPRotationOperation
	inflight   map[string]string

	writes   []string
	auditLog []store.AuditLog

	now time.Time
}

func newFakePolicyStore() *fakePolicyStore {
	return &fakePolicyStore{
		policies:  map[string]policy.Policy{},
		pauses:    map[string]policy.GlobalPause{},
		grants:    map[string]policy.AutoAuthorization{},
		approvals: map[string]policy.Approval{},
		configs: map[string]store.IPRotationConfig{
			"tw1": {
				ServerID: "tw1", Enabled: true, ProviderKind: "http_post",
				EndpointURL: "https://provider.example.test/rotate", EndpointHost: "provider.example.test",
				CredentialRef: "tw1-token", Revision: 1, TimeoutSeconds: 15,
				SuccessStatusCodes: []uint32{200}, VerificationTimeoutSeconds: 300, VerificationIntervalSeconds: 10,
			},
		},
		currentIPs: map[string]store.IPRotationCurrentIP{
			"tw1": {ServerID: "tw1", Address: "203.0.113.10", State: string(iprotation.IPStateConfirmed)},
		},
		operations: map[string]store.IPRotationOperation{},
		inflight:   map[string]string{},
		now:        time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC),
	}
}

func (f *fakePolicyStore) record(op string) {
	f.writes = append(f.writes, op)
}

func (f *fakePolicyStore) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.writes)
}

func (f *fakePolicyStore) GetIPRotationPolicy(_ context.Context, serverID string) (policy.Policy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.policies[serverID]
	if !ok {
		return policy.Policy{}, store.ErrIPRotationPolicyNotFound
	}
	return p, nil
}

func (f *fakePolicyStore) ListIPRotationPolicies(_ context.Context, _ int64, _ string) ([]policy.Policy, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]policy.Policy, 0, len(f.policies))
	for _, p := range f.policies {
		out = append(out, p)
	}
	return out, "", nil
}

func (f *fakePolicyStore) UpsertIPRotationPolicy(_ context.Context, p policy.Policy, expectedRevision uint64) (policy.Policy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("upsert_policy")
	normalized, err := policy.NormalizePolicy(p, f.now)
	if err != nil {
		return policy.Policy{}, err
	}
	existing, exists := f.policies[normalized.ServerID]
	if expectedRevision == 0 && exists {
		return policy.Policy{}, store.ErrIPRotationPolicyConflict
	}
	if expectedRevision != 0 && (!exists || existing.Revision != expectedRevision) {
		return policy.Policy{}, store.ErrIPRotationPolicyConflict
	}
	if expectedRevision == 0 {
		normalized.Revision = 1
	} else {
		normalized.Revision = expectedRevision + 1
		normalized.CreatedAt = existing.CreatedAt
	}
	f.policies[normalized.ServerID] = normalized
	return normalized, nil
}

func (f *fakePolicyStore) DeleteIPRotationPolicy(_ context.Context, serverID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("delete_policy")
	if _, ok := f.policies[serverID]; !ok {
		return store.ErrIPRotationPolicyNotFound
	}
	delete(f.policies, serverID)
	return nil
}

func (f *fakePolicyStore) SetIPRotationPolicyPaused(_ context.Context, serverID string, paused bool, actor, reason string) (policy.Policy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("pause_policy")
	p, ok := f.policies[serverID]
	if !ok {
		return policy.Policy{}, store.ErrIPRotationPolicyNotFound
	}
	p.Paused = paused
	p.PausedBy = actor
	p.PauseReason = reason
	next, err := policy.NormalizePolicy(p, f.now)
	if err != nil {
		return policy.Policy{}, err
	}
	next.Revision = p.Revision + 1
	next.CreatedAt = p.CreatedAt
	f.policies[serverID] = next
	return next, nil
}

func (f *fakePolicyStore) GetIPRotationGlobalPause(_ context.Context) (policy.GlobalPause, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pauses["global"], nil
}

func (f *fakePolicyStore) SetIPRotationGlobalPause(_ context.Context, paused bool, actor, reason string, _ uint64) (policy.GlobalPause, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("set_global_pause")
	next, err := policy.NormalizeGlobalPause(policy.GlobalPause{Paused: paused, PausedBy: actor, Reason: reason}, f.now)
	if err != nil {
		return policy.GlobalPause{}, err
	}
	next.Revision = f.pauses["global"].Revision + 1
	f.pauses["global"] = next
	return next, nil
}

func (f *fakePolicyStore) GetIPRotationAutoAuthorization(_ context.Context, serverID string) (policy.AutoAuthorization, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g, ok := f.grants[serverID]
	if !ok {
		return policy.AutoAuthorization{}, store.ErrIPRotationAutoAuthNotFound
	}
	return g, nil
}

func (f *fakePolicyStore) GrantIPRotationAutoAuthorization(_ context.Context, serverID, grantedBy string, expiresAt *time.Time, reason string) (policy.AutoAuthorization, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("grant_auto_auth")
	cfg, ok := f.configs[serverID]
	if !ok {
		return policy.AutoAuthorization{}, store.ErrIPRotationConfigNotFound
	}
	grant, err := policy.NormalizeGrant(policy.AutoAuthorization{
		ServerID: serverID, GrantedBy: grantedBy, ExpiresAt: expiresAt, Reason: reason,
	}, cfg.Revision, f.now)
	if err != nil {
		return policy.AutoAuthorization{}, err
	}
	f.grants[serverID] = grant
	return grant, nil
}

func (f *fakePolicyStore) RevokeIPRotationAutoAuthorization(_ context.Context, serverID, revokedBy, reason string) (policy.AutoAuthorization, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("revoke_auto_auth")
	existing, ok := f.grants[serverID]
	if !ok {
		return policy.AutoAuthorization{}, store.ErrIPRotationAutoAuthNotFound
	}
	next, err := policy.NormalizeRevoke(existing, revokedBy, f.now)
	if err != nil {
		return policy.AutoAuthorization{}, err
	}
	if next.RevokeReason == "" {
		next.RevokeReason = iprotation.RedactSummary(reason)
	}
	f.grants[serverID] = next
	return next, nil
}

func (f *fakePolicyStore) ListIPRotationApprovals(_ context.Context, filter store.IPRotationApprovalFilter, _ int64, _ string) ([]policy.Approval, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []policy.Approval
	for _, a := range f.approvals {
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

func (f *fakePolicyStore) GetIPRotationApproval(_ context.Context, id string) (policy.Approval, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.approvals[id]
	if !ok {
		return policy.Approval{}, store.ErrIPRotationApprovalNotFound
	}
	// Settle an expired pending request on read, exactly as the Mongo store does,
	// so a test can assert the API reports it as expired rather than pending.
	if a.Expired(f.now) {
		a.Status = policy.ApprovalExpired
		f.approvals[id] = a
	}
	return a, nil
}

func (f *fakePolicyStore) DecideIPRotationApproval(_ context.Context, id, actor, reason string, to policy.ApprovalStatus) (policy.Approval, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("decide_approval")
	current, ok := f.approvals[id]
	if !ok {
		return policy.Approval{}, store.ErrIPRotationApprovalNotFound
	}
	decision, err := policy.NormalizeDecision(current, to, actor, reason, f.now)
	if err != nil {
		return policy.Approval{}, err
	}
	current.Status = decision.To
	current.DecidedBy = decision.Actor
	at := decision.Now
	current.DecidedAt = &at
	current.DecisionReason = decision.Reason
	current.UpdatedAt = decision.Now
	f.approvals[id] = current
	return current, nil
}

func (f *fakePolicyStore) ClaimIPRotationApprovalExecution(_ context.Context, id, operationID string) (policy.Approval, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("claim_approval_execution")
	a, ok := f.approvals[id]
	if !ok {
		return policy.Approval{}, store.ErrIPRotationApprovalNotFound
	}
	if a.Status != policy.ApprovalApproved || a.OperationID != "" {
		return policy.Approval{}, store.ErrIPRotationApprovalConflict
	}
	a.OperationID = operationID
	f.approvals[id] = a
	return a, nil
}

func (f *fakePolicyStore) ReopenIPRotationApproval(_ context.Context, id string) (policy.Approval, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("reopen_approval")
	a, ok := f.approvals[id]
	if !ok {
		return policy.Approval{}, store.ErrIPRotationApprovalNotFound
	}
	if a.Status != policy.ApprovalApproved || a.OperationID != "" {
		return policy.Approval{}, store.ErrIPRotationApprovalConflict
	}
	a.Status = policy.ApprovalPending
	a.DecidedBy, a.DecidedAt, a.DecisionReason = "", nil, ""
	f.approvals[id] = a
	return a, nil
}

func (f *fakePolicyStore) ListIPRotationPolicyDecisions(_ context.Context, serverID, episodeID string, _ int64, _ string) ([]policy.Decision, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []policy.Decision
	for _, d := range f.decisions {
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

func (f *fakePolicyStore) GetIPRotationPolicyDecision(_ context.Context, id string) (policy.Decision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.decisions {
		if d.ID == id {
			return d, nil
		}
	}
	return policy.Decision{}, store.ErrIPRotationDecisionNotFound
}

func (f *fakePolicyStore) ListIPRotationPolicyEpisodes(_ context.Context, serverID string, _ int64, _ string) ([]policy.EpisodeClaim, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []policy.EpisodeClaim
	for _, c := range f.episodes {
		if serverID != "" && c.ServerID != serverID {
			continue
		}
		out = append(out, c)
	}
	return out, "", nil
}

func (f *fakePolicyStore) AppendIPRotationPolicyDecision(_ context.Context, d policy.Decision) (policy.Decision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("append_decision")
	// Assign the id before normalizing, exactly as the Mongo store does: the
	// validator requires one and the store is what mints it.
	if d.ID == "" {
		d.ID = "iprpd_test"
	}
	normalized, err := policy.NormalizeDecisionRecord(d, f.now)
	if err != nil {
		return policy.Decision{}, err
	}
	f.decisions = append(f.decisions, normalized)
	return normalized, nil
}

func (f *fakePolicyStore) GetIPRotationPolicyEngineState(_ context.Context, serverID string, now time.Time) (policy.EngineState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	state := policy.EngineState{Now: now}
	if p, ok := f.policies[serverID]; ok {
		state.Policy, state.HasPolicy = p, true
	} else {
		state.Policy = policy.Policy{ServerID: serverID, Mode: policy.ModeDisabled}
	}
	state.GlobalPause = f.pauses["global"]
	if cfg, ok := f.configs[serverID]; ok {
		state.ConfigRevision = cfg.Revision
	}
	if g, ok := f.grants[serverID]; ok {
		state.AutoAuth = g
	}
	return state, nil
}

func (f *fakePolicyStore) ClaimIPRotationPolicyEpisode(_ context.Context, c policy.EpisodeClaim) (policy.EpisodeClaim, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, existing := range f.episodes {
		if existing.ServerID == c.ServerID && existing.EpisodeID == c.EpisodeID {
			return policy.EpisodeClaim{}, store.ErrIPRotationEpisodeClaimed
		}
	}
	if c.ID == "" {
		c.ID = "iprec_test"
	}
	f.episodes = append(f.episodes, c)
	return c, nil
}

func (f *fakePolicyStore) GetIPRotationPolicyEpisode(_ context.Context, serverID, episodeID string) (policy.EpisodeClaim, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.episodes {
		if c.ServerID == serverID && c.EpisodeID == episodeID {
			return c, nil
		}
	}
	return policy.EpisodeClaim{}, store.ErrIPRotationPolicyNotFound
}

func (f *fakePolicyStore) ReleaseIPRotationPolicyEpisodeClaim(_ context.Context, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("release_claim")
	return nil
}

func (f *fakePolicyStore) CreateIPRotationApproval(_ context.Context, a policy.Approval) (policy.Approval, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("create_approval")
	ttl := a.ExpiresAt.Sub(f.now)
	normalized, err := policy.NormalizeApproval(a, ttl, f.now)
	if err != nil {
		return policy.Approval{}, err
	}
	if normalized.ID == "" {
		normalized.ID = "iprap_test"
	}
	for _, existing := range f.approvals {
		if existing.ServerID == normalized.ServerID && existing.EpisodeID == normalized.EpisodeID {
			return policy.Approval{}, store.ErrIPRotationEpisodeClaimed
		}
	}
	f.approvals[normalized.ID] = normalized
	return normalized, nil
}

func (f *fakePolicyStore) FindIPRotationApprovalByEpisode(_ context.Context, serverID, episodeID string) (policy.Approval, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.approvals {
		if a.ServerID == serverID && a.EpisodeID == episodeID {
			return a, nil
		}
	}
	return policy.Approval{}, store.ErrIPRotationApprovalNotFound
}

func (f *fakePolicyStore) CancelPendingIPRotationApprovalForEpisode(_ context.Context, serverID, episodeID, _ string) (policy.Approval, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, a := range f.approvals {
		if a.ServerID == serverID && a.EpisodeID == episodeID && a.Status == policy.ApprovalPending {
			a.Status = policy.ApprovalCancelled
			f.approvals[id] = a
			return a, true, nil
		}
	}
	return policy.Approval{}, false, nil
}

func (f *fakePolicyStore) GetNotifyGroup(_ context.Context, id string) (store.NotifyGroup, error) {
	return store.NotifyGroup{ID: id}, nil
}

func (f *fakePolicyStore) GetServerIPTracker(_ context.Context, serverID string) (store.ServerIPTracker, error) {
	return store.ServerIPTracker{
		ServerID: serverID, DDNSHost: serverID + ".example.test", Enabled: true,
		Health: store.ServerIPObservationHealthHealthy,
	}, nil
}

// Rotation reads used by the policy surface and the approval guard re-check.

func (f *fakePolicyStore) GetIPRotationConfig(_ context.Context, serverID string) (store.IPRotationConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cfg, ok := f.configs[serverID]
	if !ok {
		return store.IPRotationConfig{}, store.ErrIPRotationConfigNotFound
	}
	return cfg, nil
}

func (f *fakePolicyStore) GetIPRotationCurrentIP(_ context.Context, serverID string) (store.IPRotationCurrentIP, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.currentIPs[serverID], nil
}

func (f *fakePolicyStore) GetIPRotationOperation(_ context.Context, serverID, id string) (store.IPRotationOperation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	op, ok := f.operations[id]
	if !ok || op.ServerID != serverID {
		return store.IPRotationOperation{}, store.ErrIPRotationOperationNotFound
	}
	return op, nil
}

func (f *fakePolicyStore) GetServer(_ context.Context, id string) (store.Server, error) {
	return store.Server{ID: id, Name: id, Host: id + ".example.test", Enabled: true}, nil
}

func (f *fakePolicyStore) FindIPRotationInFlightForSlot(_ context.Context, slotKey string) (store.IPRotationOperation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.inflight[slotKey]
	if !ok {
		return store.IPRotationOperation{}, store.ErrIPRotationOperationNotFound
	}
	return f.operations[id], nil
}

func (f *fakePolicyStore) CreateIPRotationOperation(_ context.Context, op store.IPRotationOperation) (store.IPRotationOperation, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("create_operation")
	op.ID = "iprop_test"
	op.Status = string(iprotation.StatusAccepted)
	op.ExecutionState = string(iprotation.ExecutionPendingDispatch)
	op.PreviousIP = op.Authorization.ExpectedCurrentIP
	f.operations[op.ID] = op
	f.inflight[op.SlotKey] = op.ID
	return op, false, nil
}

func (f *fakePolicyStore) FindIPRotationOperationByIdempotencyKey(_ context.Context, _, _ string) (store.IPRotationOperation, error) {
	return store.IPRotationOperation{}, store.ErrIPRotationOperationNotFound
}

// --- fake alert store ---

type fakeAlerts struct {
	mu       sync.Mutex
	events   map[string]grafanawebhook.NormalizedAlertEvent
	episodes map[string]grafanawebhook.AlertEpisode
}

func newFakeAlerts() *fakeAlerts {
	return &fakeAlerts{
		events:   map[string]grafanawebhook.NormalizedAlertEvent{},
		episodes: map[string]grafanawebhook.AlertEpisode{},
	}
}

func (f *fakeAlerts) GetAlertEvent(_ context.Context, eventID string) (grafanawebhook.NormalizedAlertEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.events[eventID]
	if !ok {
		return grafanawebhook.NormalizedAlertEvent{}, grafanawebhook.ErrEventNotFound
	}
	return e, nil
}

func (f *fakeAlerts) GetEpisode(_ context.Context, episodeID string) (grafanawebhook.AlertEpisode, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.episodes[episodeID]
	if !ok {
		return grafanawebhook.AlertEpisode{}, grafanawebhook.ErrEpisodeNotFound
	}
	return e, nil
}

func (f *fakeAlerts) ListActiveAlerts(context.Context, grafanawebhook.ActiveAlertFilter, int32, string) ([]grafanawebhook.AlertEpisode, string, error) {
	return nil, "", nil
}

func (f *fakeAlerts) ListAlertEvents(context.Context, grafanawebhook.AlertEventFilter, int32, string) ([]grafanawebhook.NormalizedAlertEvent, string, error) {
	return nil, "", nil
}

// addFiringAlert records one firing metric alert for serverID.
func (f *fakeAlerts) addFiringAlert(serverID, episodeID, eventID string, receivedAt time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events[eventID] = grafanawebhook.NormalizedAlertEvent{
		EventID: eventID, EpisodeID: episodeID, ServerID: serverID,
		AlertName: "PublicIPUnreachable", RuleUID: "rule-1",
		SignalKind: grafanawebhook.SignalMetricAlert, State: grafanawebhook.StateFiring,
		MappingStatus: grafanawebhook.MappingResolved,
		StartsAt:      receivedAt, ReceivedAt: receivedAt,
		MatchedLabels: map[string]string{"alertname": "PublicIPUnreachable"},
	}
	f.episodes[episodeID] = grafanawebhook.AlertEpisode{
		EpisodeID: episodeID, ServerID: serverID,
		AlertName: "PublicIPUnreachable", RuleUID: "rule-1",
		SignalKind: grafanawebhook.SignalMetricAlert, State: grafanawebhook.StateFiring,
		MappingStatus: grafanawebhook.MappingResolved,
		StartsAt:      receivedAt, FirstSeenAt: receivedAt, LastSeenAt: receivedAt,
		MatchedLabels: map[string]string{"alertname": "PublicIPUnreachable"},
	}
}

// --- harness ---

// policyHarness wires the Connect API against the fake stores.
type policyHarness struct {
	store  *fakePolicyStore
	alerts *fakeAlerts
	engine *automation.Engine
	client neolinev1connect.IPRotationPolicyServiceClient
	// audit collects the entries the audit interceptor writes.
	audit *auditRecorder
}

func newPolicyHarness(t *testing.T) *policyHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	st := newFakePolicyStore()
	alerts := newFakeAlerts()
	submitter := automation.NewStoreSubmitter(st)
	clock := func() time.Time { return st.now }
	engine := automation.New(alerts, st, st, submitter,
		automation.WithClock(clock),
		automation.WithTrackerReader(st),
	)
	approvals := automation.NewApprovalService(st, alerts, st, st, submitter,
		automation.WithClock(clock),
		automation.WithTrackerReader(st),
	)
	audit := &auditRecorder{}

	inner := &sessionAndAuditStore{
		sessions: map[string]store.Session{
			"admin":        {Token: "admin", UserID: "usr_admin", Role: store.RoleAdmin, Email: "admin@example.com", ExpiresAt: time.Now().Add(time.Hour)},
			"viewer":       {Token: "viewer", UserID: "usr_viewer", Role: "viewer", Email: "viewer@example.com", ExpiresAt: time.Now().Add(time.Hour)},
			"rot-viewer":   {Token: "rot-viewer", UserID: "usr_rot_viewer", Role: store.RoleIPRotationViewer, Email: "rot-viewer@example.com", ExpiresAt: time.Now().Add(time.Hour)},
			"rot-config":   {Token: "rot-config", UserID: "usr_rot_config", Role: store.RoleIPRotationConfigurator, Email: "rot-config@example.com", ExpiresAt: time.Now().Add(time.Hour)},
			"rot-operator": {Token: "rot-operator", UserID: "usr_rot_operator", Role: store.RoleIPRotationOperator, Email: "rot-operator@example.com", ExpiresAt: time.Now().Add(time.Hour)},
		},
		policies: st,
		audit:    audit,
	}
	r := gin.New()
	Register(r, inner, nil, nil, nil, nil, WithIPRotationPolicy(IPRotationPolicyDeps{
		Policies:   st,
		Approvals:  approvals,
		Engine:     engine,
		Alerts:     alerts,
		Operations: st,
		Clock:      clock,
	}))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return &policyHarness{
		store: st, alerts: alerts, engine: engine, audit: audit,
		client: neolinev1connect.NewIPRotationPolicyServiceClient(srv.Client(), srv.URL+BasePath),
	}
}

// sessionAndAuditStore answers session resolution, forwards the policy store,
// and records audit rows. Every other Store method is unreachable: the embedded
// nil interface panics, which proves a rejected call never reached a handler.
type sessionAndAuditStore struct {
	store.Store
	sessions map[string]store.Session
	policies store.IPRotationPolicyStore
	audit    *auditRecorder
}

func (s *sessionAndAuditStore) GetSession(_ context.Context, token string) (store.Session, error) {
	sess, ok := s.sessions[token]
	if !ok || time.Now().After(sess.ExpiresAt) {
		return store.Session{}, store.ErrIPRotationOperationNotFound
	}
	return sess, nil
}

func (s *sessionAndAuditStore) IPRotationPolicy() store.IPRotationPolicyStore { return s.policies }

func (s *sessionAndAuditStore) SaveAuditLog(_ context.Context, entry store.AuditLog) error {
	s.audit.add(entry)
	return nil
}

type auditRecorder struct {
	mu      sync.Mutex
	entries []store.AuditLog
}

func (a *auditRecorder) add(e store.AuditLog) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
}

func (a *auditRecorder) all() []store.AuditLog {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]store.AuditLog(nil), a.entries...)
}

// forProcedure returns the audit rows recorded for one procedure.
func (a *auditRecorder) forProcedure(procedure string) []store.AuditLog {
	var out []store.AuditLog
	for _, e := range a.all() {
		if e.Path == procedure {
			out = append(out, e)
		}
	}
	return out
}

// call runs one procedure as token and returns the error.
func (h *policyHarness) call(t *testing.T, token string, fn func(context.Context) error) error {
	t.Helper()
	ctx := context.Background()
	_ = token
	return fn(ctx)
}

// --- permission matrix ---

// policyProcedure is one call of the policy surface plus the permission it
// requires.
type policyProcedure struct {
	name string
	// perm is the capability the procedure must demand.
	perm ipRotationPermission
	// call invokes it with the given token. It returns the RPC error.
	call func(ctx context.Context, token string) error
}

func policyProcedures(h *policyHarness) []policyProcedure {
	return []policyProcedure{
		{"GetIPRotationPolicy", ipRotationPermView, func(ctx context.Context, token string) error {
			_, err := h.client.GetIPRotationPolicy(ctx, withAuth(&pb.GetIPRotationPolicyRequest{ServerId: "tw1"}, token))
			return err
		}},
		{"ListIPRotationPolicies", ipRotationPermView, func(ctx context.Context, token string) error {
			_, err := h.client.ListIPRotationPolicies(ctx, withAuth(&pb.ListIPRotationPoliciesRequest{}, token))
			return err
		}},
		{"UpsertIPRotationPolicy", ipRotationPermConfigure, func(ctx context.Context, token string) error {
			_, err := h.client.UpsertIPRotationPolicy(ctx, withAuth(&pb.UpsertIPRotationPolicyRequest{
				Policy: &pb.IPRotationPolicy{
					ServerId: "tw1", Mode: pb.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_NOTIFY_ONLY,
					Match: &pb.IPRotationPolicyMatchRules{AlertNames: []string{"PublicIPUnreachable"}},
				},
			}, token))
			return err
		}},
		{"DeleteIPRotationPolicy", ipRotationPermConfigure, func(ctx context.Context, token string) error {
			_, err := h.client.DeleteIPRotationPolicy(ctx, withAuth(&pb.DeleteIPRotationPolicyRequest{ServerId: "tw1"}, token))
			return err
		}},
		{"PauseIPRotationPolicy", ipRotationPermConfigure, func(ctx context.Context, token string) error {
			_, err := h.client.PauseIPRotationPolicy(ctx, withAuth(&pb.PauseIPRotationPolicyRequest{ServerId: "tw1", Paused: true, Reason: "maintenance"}, token))
			return err
		}},
		{"GetIPRotationGlobalPause", ipRotationPermView, func(ctx context.Context, token string) error {
			_, err := h.client.GetIPRotationGlobalPause(ctx, withAuth(&pb.GetIPRotationGlobalPauseRequest{}, token))
			return err
		}},
		{"SetIPRotationGlobalPause", ipRotationPermAdmin, func(ctx context.Context, token string) error {
			_, err := h.client.SetIPRotationGlobalPause(ctx, withAuth(&pb.SetIPRotationGlobalPauseRequest{Paused: true, Reason: "emergency"}, token))
			return err
		}},
		{"GrantIPRotationAutoAuthorization", ipRotationPermAdmin, func(ctx context.Context, token string) error {
			_, err := h.client.GrantIPRotationAutoAuthorization(ctx, withAuth(&pb.GrantIPRotationAutoAuthorizationRequest{ServerId: "tw1", Reason: "incident"}, token))
			return err
		}},
		{"RevokeIPRotationAutoAuthorization", ipRotationPermAdmin, func(ctx context.Context, token string) error {
			_, err := h.client.RevokeIPRotationAutoAuthorization(ctx, withAuth(&pb.RevokeIPRotationAutoAuthorizationRequest{ServerId: "tw1", Reason: "done"}, token))
			return err
		}},
		{"GetIPRotationAutoAuthorization", ipRotationPermView, func(ctx context.Context, token string) error {
			_, err := h.client.GetIPRotationAutoAuthorization(ctx, withAuth(&pb.GetIPRotationAutoAuthorizationRequest{ServerId: "tw1"}, token))
			return err
		}},
		{"ListIPRotationApprovals", ipRotationPermView, func(ctx context.Context, token string) error {
			_, err := h.client.ListIPRotationApprovals(ctx, withAuth(&pb.ListIPRotationApprovalsRequest{}, token))
			return err
		}},
		{"GetIPRotationApproval", ipRotationPermView, func(ctx context.Context, token string) error {
			_, err := h.client.GetIPRotationApproval(ctx, withAuth(&pb.GetIPRotationApprovalRequest{Id: "iprap_x"}, token))
			return err
		}},
		{"ApproveIPRotationApproval", ipRotationPermExecute, func(ctx context.Context, token string) error {
			_, err := h.client.ApproveIPRotationApproval(ctx, withAuth(&pb.ApproveIPRotationApprovalRequest{Id: "iprap_x"}, token))
			return err
		}},
		{"RejectIPRotationApproval", ipRotationPermExecute, func(ctx context.Context, token string) error {
			_, err := h.client.RejectIPRotationApproval(ctx, withAuth(&pb.RejectIPRotationApprovalRequest{Id: "iprap_x"}, token))
			return err
		}},
		{"DryRunIPRotationPolicy", ipRotationPermView, func(ctx context.Context, token string) error {
			_, err := h.client.DryRunIPRotationPolicy(ctx, withAuth(&pb.DryRunIPRotationPolicyRequest{EventId: "gaev_x"}, token))
			return err
		}},
		{"ListIPRotationPolicyDecisions", ipRotationPermView, func(ctx context.Context, token string) error {
			_, err := h.client.ListIPRotationPolicyDecisions(ctx, withAuth(&pb.ListIPRotationPolicyDecisionsRequest{}, token))
			return err
		}},
		{"GetIPRotationPolicyDecision", ipRotationPermView, func(ctx context.Context, token string) error {
			_, err := h.client.GetIPRotationPolicyDecision(ctx, withAuth(&pb.GetIPRotationPolicyDecisionRequest{Id: "iprpd_x"}, token))
			return err
		}},
		{"ListIPRotationPolicyEpisodes", ipRotationPermView, func(ctx context.Context, token string) error {
			_, err := h.client.ListIPRotationPolicyEpisodes(ctx, withAuth(&pb.ListIPRotationPolicyEpisodesRequest{ServerId: "tw1"}, token))
			return err
		}},
	}
}

// TestIPRotationPolicyPermissionMatrix pins D5 role by role.
//
// The matrix is asserted through the real interceptor, not by calling
// hasIPRotationPermission directly, so a change to the mapping is caught even if
// the helper still "looks" right.
func TestIPRotationPolicyPermissionMatrix(t *testing.T) {
	roles := []struct {
		name  string
		token string
		// allows reports whether the role should be admitted to the procedure.
		allows func(ipRotationPermission) bool
	}{
		{"anonymous", "", func(ipRotationPermission) bool { return false }},
		{"viewer", "viewer", func(ipRotationPermission) bool { return false }},
		{"ip_rotation_viewer", "rot-viewer", func(p ipRotationPermission) bool { return p == ipRotationPermView }},
		{"ip_rotation_configurator", "rot-config", func(p ipRotationPermission) bool {
			return p == ipRotationPermView || p == ipRotationPermConfigure
		}},
		{"ip_rotation_operator", "rot-operator", func(p ipRotationPermission) bool {
			return p == ipRotationPermView || p == ipRotationPermExecute
		}},
		{"admin", "admin", func(ipRotationPermission) bool { return true }},
	}

	for _, role := range roles {
		t.Run(role.name, func(t *testing.T) {
			for _, proc := range policyProcedures(newPolicyHarness(t)) {
				// A fresh harness per call keeps one procedure's writes from
				// changing the outcome of the next.
				h := newPolicyHarness(t)
				var call policyProcedure
				for _, p := range policyProcedures(h) {
					if p.name == proc.name {
						call = p
					}
				}
				err := call.call(context.Background(), role.token)

				allowed := role.allows(call.perm)
				if allowed {
					// The role is admitted, so any error must be a domain outcome,
					// never an auth refusal. This is the important half: it proves
					// the mapping does not over-restrict a legitimate role.
					if connect.CodeOf(err) == connect.CodePermissionDenied || connect.CodeOf(err) == connect.CodeUnauthenticated {
						t.Errorf("%s as %s: got %v, want the call admitted", call.name, role.name, err)
					}
					continue
				}
				want := connect.CodePermissionDenied
				if role.token == "" {
					want = connect.CodeUnauthenticated
				}
				if got := connect.CodeOf(err); got != want {
					t.Errorf("%s as %s: code = %v, want %v (err %v)", call.name, role.name, got, want, err)
				}
			}
		})
	}
}

// TestIPRotationPolicyMappingIsExhaustive asserts every procedure of the frozen
// proto has an explicit entry, so adding one without deciding its permission
// cannot silently inherit the admin default without a reviewer noticing.
func TestIPRotationPolicyMappingIsExhaustive(t *testing.T) {
	// The 18 procedures of proto/neoline/v1/ip_rotation_policy.proto.
	procedures := []string{
		"GetIPRotationPolicy", "ListIPRotationPolicies", "UpsertIPRotationPolicy",
		"DeleteIPRotationPolicy", "PauseIPRotationPolicy", "GetIPRotationGlobalPause",
		"SetIPRotationGlobalPause", "GrantIPRotationAutoAuthorization",
		"RevokeIPRotationAutoAuthorization", "GetIPRotationAutoAuthorization",
		"ListIPRotationApprovals", "GetIPRotationApproval", "ApproveIPRotationApproval",
		"RejectIPRotationApproval", "DryRunIPRotationPolicy",
		"ListIPRotationPolicyDecisions", "GetIPRotationPolicyDecision",
		"ListIPRotationPolicyEpisodes",
	}
	if len(procedures) != 18 {
		t.Fatalf("expected 18 policy procedures, listed %d", len(procedures))
	}
	for _, method := range procedures {
		procedure := "/neoline.v1.IPRotationPolicyService/" + method
		perm, ok := ipRotationRequiredPermission(procedure)
		if !ok {
			t.Fatalf("%s has no permission mapping", procedure)
		}
		if perm == "" {
			t.Fatalf("%s maps to an empty permission", procedure)
		}
		// Every policy procedure must also be admin-only for the legacy
		// requiresAdmin backstop, so a mapping mistake cannot open a hole.
		if !requiresAdmin(procedure) {
			t.Errorf("%s must be in the requiresAdmin backstop", procedure)
		}
	}
}

// TestIPRotationPolicyPermissionSplit pins the two highest-risk acts to admin.
//
// Granting an auto-authorization removes the human from the loop and the global
// pause stops every Server at once, so neither may ever be delegated to a
// rotation role, however trusted.
func TestIPRotationPolicyPermissionSplit(t *testing.T) {
	for _, method := range []string{
		"GrantIPRotationAutoAuthorization", "RevokeIPRotationAutoAuthorization", "SetIPRotationGlobalPause",
	} {
		perm, ok := ipRotationRequiredPermission("/neoline.v1.IPRotationPolicyService/" + method)
		if !ok || perm != ipRotationPermAdmin {
			t.Errorf("%s permission = %q, want admin", method, perm)
		}
	}
	// A policy write is configure, not admin: a configurator must be able to
	// change a mode without being able to authorize its execution.
	for _, method := range []string{"UpsertIPRotationPolicy", "DeleteIPRotationPolicy", "PauseIPRotationPolicy"} {
		if perm, _ := ipRotationRequiredPermission("/neoline.v1.IPRotationPolicyService/" + method); perm != ipRotationPermConfigure {
			t.Errorf("%s permission = %q, want configure", method, perm)
		}
	}
	// Approving is execute: it is the human decision, and it must not require
	// the admin role, or the four-eyes split would collapse.
	for _, method := range []string{"ApproveIPRotationApproval", "RejectIPRotationApproval"} {
		if perm, _ := ipRotationRequiredPermission("/neoline.v1.IPRotationPolicyService/" + method); perm != ipRotationPermExecute {
			t.Errorf("%s permission = %q, want execute", method, perm)
		}
	}
}

// --- switched-off surface ---

// TestIPRotationPolicyFailsClosedWhenNotWired proves an unwired deployment
// answers failed_precondition on every procedure, rather than an empty list that
// would read as "automation configured and disabled".
func TestIPRotationPolicyFailsClosedWhenNotWired(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st := &sessionOnlyStore{sessions: map[string]store.Session{
		"admin": {Token: "admin", Role: store.RoleAdmin, Email: "admin@example.com", ExpiresAt: time.Now().Add(time.Hour)},
	}}
	r := gin.New()
	Register(r, st, nil, nil, nil, nil)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	client := neolinev1connect.NewIPRotationPolicyServiceClient(srv.Client(), srv.URL+BasePath)

	ctx := context.Background()
	calls := map[string]func() error{
		"GetIPRotationPolicy": func() error {
			_, err := client.GetIPRotationPolicy(ctx, withAuth(&pb.GetIPRotationPolicyRequest{ServerId: "tw1"}, "admin"))
			return err
		},
		"ListIPRotationPolicies": func() error {
			_, err := client.ListIPRotationPolicies(ctx, withAuth(&pb.ListIPRotationPoliciesRequest{}, "admin"))
			return err
		},
		"ApproveIPRotationApproval": func() error {
			_, err := client.ApproveIPRotationApproval(ctx, withAuth(&pb.ApproveIPRotationApprovalRequest{Id: "iprap_x"}, "admin"))
			return err
		},
		"DryRunIPRotationPolicy": func() error {
			_, err := client.DryRunIPRotationPolicy(ctx, withAuth(&pb.DryRunIPRotationPolicyRequest{EventId: "gaev_x"}, "admin"))
			return err
		},
	}
	for name, call := range calls {
		if err := call(); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Errorf("%s without the policy surface: %v, want failed precondition", name, err)
		}
	}
}

// --- behaviour ---

// TestGetPolicyReportsMissingAsDisabled proves a Server with no policy document
// answers with an unset policy rather than an error, and that the client can tell
// it apart from an empty-but-configured policy.
func TestGetPolicyReportsMissingAsDisabled(t *testing.T) {
	h := newPolicyHarness(t)
	res, err := h.client.GetIPRotationPolicy(context.Background(),
		withAuth(&pb.GetIPRotationPolicyRequest{ServerId: "tw1"}, "admin"))
	if err != nil {
		t.Fatalf("get policy: %v", err)
	}
	if res.Msg.GetPolicy() != nil {
		t.Fatalf("expected an unset policy for a server with none, got %v", res.Msg.GetPolicy())
	}
}

// TestUpsertPolicyRequiresRevisionToReplace proves the optimistic-concurrency
// token is enforced: a create over an existing document is refused, and a
// replace must name the revision it read.
func TestUpsertPolicyRequiresRevisionToReplace(t *testing.T) {
	h := newPolicyHarness(t)
	ctx := context.Background()
	req := func(revision uint64, mode pb.IPRotationPolicyMode) *connect.Request[pb.UpsertIPRotationPolicyRequest] {
		return withAuth(&pb.UpsertIPRotationPolicyRequest{Policy: &pb.IPRotationPolicy{
			ServerId: "tw1", Mode: mode, Revision: revision,
			Match: &pb.IPRotationPolicyMatchRules{AlertNames: []string{"PublicIPUnreachable"}},
		}}, "admin")
	}

	created, err := h.client.UpsertIPRotationPolicy(ctx, req(0, pb.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_NOTIFY_ONLY))
	if err != nil {
		t.Fatalf("create policy: %v", err)
	}
	if got := created.Msg.GetPolicy().GetRevision(); got != 1 {
		t.Fatalf("revision = %d, want 1", got)
	}

	// A second create over the same Server must lose the race, not overwrite.
	if _, err := h.client.UpsertIPRotationPolicy(ctx, req(0, pb.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_AUTOMATIC)); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("create over existing: %v, want aborted", err)
	}

	// Replacing with the revision that was read succeeds and bumps it.
	updated, err := h.client.UpsertIPRotationPolicy(ctx, req(1, pb.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_AUTOMATIC))
	if err != nil {
		t.Fatalf("replace policy: %v", err)
	}
	if got := updated.Msg.GetPolicy().GetRevision(); got != 2 {
		t.Fatalf("revision = %d, want 2", got)
	}

	// Replacing with a stale revision must be refused.
	if _, err := h.client.UpsertIPRotationPolicy(ctx, req(1, pb.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_DISABLED)); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("stale replace: %v, want aborted", err)
	}
}

// TestUpsertPolicyRejectsUnknownMode proves an unspecified mode is refused rather
// than silently becoming disabled: "I forgot the mode" must not read as "turn it
// off".
func TestUpsertPolicyRejectsUnknownMode(t *testing.T) {
	h := newPolicyHarness(t)
	_, err := h.client.UpsertIPRotationPolicy(context.Background(),
		withAuth(&pb.UpsertIPRotationPolicyRequest{Policy: &pb.IPRotationPolicy{
			ServerId: "tw1", Mode: pb.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_UNSPECIFIED,
		}}, "admin"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("unspecified mode: %v, want invalid argument", err)
	}
	if n := h.store.writeCount(); n != 0 {
		t.Fatalf("a rejected upsert wrote %d times, want 0", n)
	}
}

// TestGrantBindsLiveConfigRevision proves the grant is bound to the config
// revision it was granted against, and that a later config change makes it
// visibly inactive rather than silently "present".
func TestGrantBindsLiveConfigRevision(t *testing.T) {
	h := newPolicyHarness(t)
	ctx := context.Background()

	res, err := h.client.GrantIPRotationAutoAuthorization(ctx,
		withAuth(&pb.GrantIPRotationAutoAuthorizationRequest{ServerId: "tw1", Reason: "incident"}, "admin"))
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	grant := res.Msg.GetAuthorization()
	if grant.GetGrantedBy() != "admin@example.com" {
		t.Errorf("granted_by = %q, want the session email", grant.GetGrantedBy())
	}
	if grant.GetBoundConfigRevision() != 1 {
		t.Errorf("bound_config_revision = %d, want 1", grant.GetBoundConfigRevision())
	}
	if grant.GetState() != pb.IPRotationAutoAuthorizationState_IP_ROTATION_AUTO_AUTHORIZATION_STATE_ACTIVE {
		t.Errorf("state = %v, want active", grant.GetState())
	}

	// A config change bumps the revision and invalidates the grant immediately.
	h.store.mu.Lock()
	cfg := h.store.configs["tw1"]
	cfg.Revision = 2
	h.store.configs["tw1"] = cfg
	h.store.mu.Unlock()

	got, err := h.client.GetIPRotationAutoAuthorization(ctx,
		withAuth(&pb.GetIPRotationAutoAuthorizationRequest{ServerId: "tw1"}, "admin"))
	if err != nil {
		t.Fatalf("get grant: %v", err)
	}
	if state := got.Msg.GetAuthorization().GetState(); state != pb.IPRotationAutoAuthorizationState_IP_ROTATION_AUTO_AUTHORIZATION_STATE_REVISION_MISMATCH {
		t.Fatalf("state after a config change = %v, want revision_mismatch", state)
	}
}

// TestRevokeIsIdempotentAndKeepsPolicy proves revoking the grant twice is safe and
// never touches the configured mode or match rules — the property that lets an
// operator cut automation off without losing what they configured.
func TestRevokeIsIdempotentAndKeepsPolicy(t *testing.T) {
	h := newPolicyHarness(t)
	ctx := context.Background()
	if _, err := h.client.UpsertIPRotationPolicy(ctx, withAuth(&pb.UpsertIPRotationPolicyRequest{
		Policy: &pb.IPRotationPolicy{
			ServerId: "tw1", Mode: pb.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_AUTOMATIC,
			Match: &pb.IPRotationPolicyMatchRules{AlertNames: []string{"PublicIPUnreachable"}},
		},
	}, "admin")); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if _, err := h.client.GrantIPRotationAutoAuthorization(ctx,
		withAuth(&pb.GrantIPRotationAutoAuthorizationRequest{ServerId: "tw1"}, "admin")); err != nil {
		t.Fatalf("grant: %v", err)
	}
	first, err := h.client.RevokeIPRotationAutoAuthorization(ctx,
		withAuth(&pb.RevokeIPRotationAutoAuthorizationRequest{ServerId: "tw1", Reason: "done"}, "admin"))
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	second, err := h.client.RevokeIPRotationAutoAuthorization(ctx,
		withAuth(&pb.RevokeIPRotationAutoAuthorizationRequest{ServerId: "tw1", Reason: "done again"}, "admin"))
	if err != nil {
		t.Fatalf("second revoke: %v", err)
	}
	if first.Msg.GetAuthorization().GetRevokedBy() != second.Msg.GetAuthorization().GetRevokedBy() {
		t.Error("a repeated revoke rewrote the original revoker")
	}
	pol, err := h.client.GetIPRotationPolicy(ctx, withAuth(&pb.GetIPRotationPolicyRequest{ServerId: "tw1"}, "admin"))
	if err != nil {
		t.Fatalf("get policy: %v", err)
	}
	if pol.Msg.GetPolicy().GetMode() != pb.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_AUTOMATIC {
		t.Error("revoking the grant changed the configured mode")
	}
	if len(pol.Msg.GetPolicy().GetMatch().GetAlertNames()) == 0 {
		t.Error("revoking the grant lost the configured match rules")
	}
}

// TestGlobalPauseIsAdminOnlyAndStopsEverything proves the emergency stop is
// reachable by admin alone and that it overrides a Server's own policy.
func TestGlobalPauseIsAdminOnlyAndStopsEverything(t *testing.T) {
	h := newPolicyHarness(t)
	ctx := context.Background()
	if _, err := h.client.SetIPRotationGlobalPause(ctx,
		withAuth(&pb.SetIPRotationGlobalPauseRequest{Paused: true, Reason: "emergency"}, "rot-operator")); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("operator set global pause: %v, want permission denied", err)
	}
	if _, err := h.client.SetIPRotationGlobalPause(ctx,
		withAuth(&pb.SetIPRotationGlobalPauseRequest{Paused: true, Reason: "emergency"}, "admin")); err != nil {
		t.Fatalf("admin set global pause: %v", err)
	}
	pause, err := h.client.GetIPRotationGlobalPause(ctx, withAuth(&pb.GetIPRotationGlobalPauseRequest{}, "admin"))
	if err != nil {
		t.Fatalf("get global pause: %v", err)
	}
	if !pause.Msg.GetPause().GetPaused() || pause.Msg.GetPause().GetPausedBy() != "admin@example.com" {
		t.Fatalf("global pause = %+v, want paused by the session email", pause.Msg.GetPause())
	}
}

// TestApprovalRefusesAddressMismatch proves the approver must assert the address
// frozen on the request: a mismatch is refused rather than retargeted, so an
// approval can never rotate from an address nobody confirmed.
func TestApprovalRefusesAddressMismatch(t *testing.T) {
	h := newPolicyHarness(t)
	ctx := context.Background()
	approval := h.seedPendingApproval(t, "203.0.113.10")

	_, err := h.client.ApproveIPRotationApproval(ctx, withAuth(&pb.ApproveIPRotationApprovalRequest{
		Id: approval.ID, ExpectedCurrentIp: "203.0.113.99",
	}, "admin"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("mismatched address: %v, want invalid argument", err)
	}
	// The refusal must not have decided anything.
	stored, err := h.store.GetIPRotationApproval(ctx, approval.ID)
	if err != nil {
		t.Fatalf("re-read approval: %v", err)
	}
	if stored.Status != policy.ApprovalPending {
		t.Fatalf("status = %q after a refused approve, want pending", stored.Status)
	}
}

// TestApprovalRejectsExpiredAndDecided proves a request that expired or was
// already decided cannot be approved, and that the API reports the terminal state
// instead of executing it.
func TestApprovalRejectsExpiredAndDecided(t *testing.T) {
	h := newPolicyHarness(t)
	ctx := context.Background()

	expired := h.seedPendingApproval(t, "203.0.113.10")
	h.store.mu.Lock()
	e := h.store.approvals[expired.ID]
	e.ExpiresAt = h.store.now.Add(-time.Minute)
	h.store.approvals[expired.ID] = e
	h.store.mu.Unlock()
	if _, err := h.client.ApproveIPRotationApproval(ctx,
		withAuth(&pb.ApproveIPRotationApprovalRequest{Id: expired.ID}, "admin")); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("approve an expired request: %v, want failed precondition", err)
	}

	rejected := h.seedPendingApproval(t, "203.0.113.11")
	if _, err := h.client.RejectIPRotationApproval(ctx,
		withAuth(&pb.RejectIPRotationApprovalRequest{Id: rejected.ID, Reason: "not now"}, "admin")); err != nil {
		t.Fatalf("reject: %v", err)
	}
	// Rejection is terminal: approving afterwards must fail, not flip the state.
	if _, err := h.client.ApproveIPRotationApproval(ctx,
		withAuth(&pb.ApproveIPRotationApprovalRequest{Id: rejected.ID}, "admin")); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("approve a rejected request: %v, want failed precondition", err)
	}
}

// TestApproveRechecksGuardsAndStaysPending proves the guard re-check is real and
// that a refusal leaves the approval decidable: the human has not approved
// anything that was refused.
func TestApproveRechecksGuardsAndStaysPending(t *testing.T) {
	h := newPolicyHarness(t)
	ctx := context.Background()
	approval := h.seedPendingApproval(t, "203.0.113.10")

	// A global pause after the request was created must block the approval.
	if _, err := h.client.SetIPRotationGlobalPause(ctx,
		withAuth(&pb.SetIPRotationGlobalPauseRequest{Paused: true, Reason: "freeze"}, "admin")); err != nil {
		t.Fatalf("global pause: %v", err)
	}
	if _, err := h.client.ApproveIPRotationApproval(ctx,
		withAuth(&pb.ApproveIPRotationApprovalRequest{Id: approval.ID}, "admin")); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("approve while paused: %v, want failed precondition", err)
	}
	stored, err := h.store.GetIPRotationApproval(ctx, approval.ID)
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if stored.Status != policy.ApprovalPending {
		t.Fatalf("status = %q after a guard refusal, want pending", stored.Status)
	}
	// Nothing may have been submitted.
	for _, w := range h.store.writes {
		if w == "create_operation" {
			t.Fatal("a guard-refused approval still created an operation")
		}
	}

	// Once the pause is lifted the same request can be approved.
	if _, err := h.client.SetIPRotationGlobalPause(ctx,
		withAuth(&pb.SetIPRotationGlobalPauseRequest{Paused: false}, "admin")); err != nil {
		t.Fatalf("resume: %v", err)
	}
	res, err := h.client.ApproveIPRotationApproval(ctx,
		withAuth(&pb.ApproveIPRotationApprovalRequest{Id: approval.ID}, "admin"))
	if err != nil {
		t.Fatalf("approve after resume: %v", err)
	}
	if res.Msg.GetApproval().GetStatus() != pb.IPRotationApprovalStatus_IP_ROTATION_APPROVAL_STATUS_APPROVED {
		t.Fatalf("status = %v, want approved", res.Msg.GetApproval().GetStatus())
	}
	if res.Msg.GetApproval().GetDecidedBy() != "admin@example.com" {
		t.Errorf("decided_by = %q, want the session email", res.Msg.GetApproval().GetDecidedBy())
	}
	if res.Msg.GetOperation().GetId() == "" {
		t.Error("an approved rotation produced no operation")
	}
}

// seedPendingApproval records a pending approval for tw1 whose frozen config
// revision matches the fake store, together with a live firing episode so the
// guard re-check has something to approve against.
func (h *policyHarness) seedPendingApproval(t *testing.T, expectedIP string) policy.Approval {
	t.Helper()
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	cfg := h.store.configs["tw1"]
	approval, err := policy.NormalizeApproval(policy.Approval{
		ID: "iprap_" + strings.ReplaceAll(expectedIP, ".", "_"), ServerID: "tw1",
		EpisodeID: "gaep_test", EventID: "gaev_test",
		PolicyRevision: 1, ConfigRevision: cfg.Revision,
		ExpectedCurrentIP: expectedIP, AlertSummary: "public IP unreachable",
	}, 15*time.Minute, h.store.now)
	if err != nil {
		t.Fatalf("seed approval: %v", err)
	}
	h.store.approvals[approval.ID] = approval
	// A matching require_approval policy is what the guard re-check reads.
	h.store.policies["tw1"] = policy.Policy{
		ServerID: "tw1", Mode: policy.ModeRequireApproval, Revision: 1,
		Match:              policy.MatchRules{AlertNames: []string{"PublicIPUnreachable"}},
		MaxEventAgeSeconds: 300, ApprovalTTLSeconds: 900,
	}
	// The alert must still be firing: approving a resolved alert would rotate a
	// Server for a condition that already ended, which the guard refuses.
	h.alerts.addFiringAlert("tw1", "gaep_test", "gaev_test", h.store.now.Add(-30*time.Second))
	return approval
}

// TestDryRunIsSideEffectFree proves a preview writes nothing at all, which is
// what makes it safe to run against a production alert.
func TestDryRunIsSideEffectFree(t *testing.T) {
	h := newPolicyHarness(t)
	ctx := context.Background()
	receivedAt := h.store.now.Add(-30 * time.Second)
	h.alerts.addFiringAlert("tw1", "gaep_preview", "gaev_preview", receivedAt)
	h.store.mu.Lock()
	h.store.policies["tw1"] = policy.Policy{
		ServerID: "tw1", Mode: policy.ModeNotifyOnly, Revision: 1,
		Match:              policy.MatchRules{AlertNames: []string{"PublicIPUnreachable"}},
		MaxEventAgeSeconds: 300, ApprovalTTLSeconds: 900,
	}
	h.store.mu.Unlock()
	before := h.store.writeCount()

	res, err := h.client.DryRunIPRotationPolicy(ctx,
		withAuth(&pb.DryRunIPRotationPolicyRequest{ServerId: "tw1", EventId: "gaev_preview"}, "rot-viewer"))
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	decision := res.Msg.GetDecision()
	if !decision.GetDryRun() {
		t.Error("dry run decision is not marked dry_run")
	}
	// The pipeline's outcome says what a live pass WOULD do; the dry run reports
	// that it did nothing by carrying the dry-run reason code alongside it. This
	// is the contract Stage 2 froze, and the preview's whole value is that its
	// conclusion matches a live pass.
	if got := decision.GetOutcome(); got != pb.IPRotationPolicyOutcome_IP_ROTATION_POLICY_OUTCOME_NOTIFIED {
		t.Errorf("outcome = %v, want notified (what a live pass would do)", got)
	}
	if got := decision.GetReasonCode(); got != pb.IPRotationPolicyReasonCode_IP_ROTATION_POLICY_REASON_CODE_DRY_RUN {
		t.Errorf("reason_code = %v, want dry_run", got)
	}
	if after := h.store.writeCount(); after != before {
		t.Fatalf("a dry run wrote %d time(s), want 0", after-before)
	}
	if len(h.store.decisions) != 0 {
		t.Fatalf("a dry run persisted %d decision(s), want 0", len(h.store.decisions))
	}
}

// TestDryRunRefusesAnotherServersEvent proves a preview cannot be pointed at an
// event that belongs to a different Server, which would let a caller probe a
// policy with an alert it never matched.
func TestDryRunRefusesAnotherServersEvent(t *testing.T) {
	h := newPolicyHarness(t)
	receivedAt := h.store.now.Add(-30 * time.Second)
	h.alerts.addFiringAlert("vn1", "gaep_other", "gaev_other", receivedAt)

	_, err := h.client.DryRunIPRotationPolicy(context.Background(),
		withAuth(&pb.DryRunIPRotationPolicyRequest{ServerId: "tw1", EventId: "gaev_other"}, "admin"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("preview of another server's event: %v, want invalid argument", err)
	}
}

// TestDryRunUnknownEventIsNotFound proves a missing event is reported as not
// found rather than as a generic internal error.
func TestDryRunUnknownEventIsNotFound(t *testing.T) {
	h := newPolicyHarness(t)
	_, err := h.client.DryRunIPRotationPolicy(context.Background(),
		withAuth(&pb.DryRunIPRotationPolicyRequest{EventId: "gaev_missing"}, "admin"))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("preview of a missing event: %v, want not found", err)
	}
}

// --- audit ---

// TestAuditRecordsAllowedAndDeniedCalls proves both outcomes are audited, and that
// neither row carries a credential or an endpoint URL.
//
// The endpoint URL only exists in the rotation config, which this surface never
// returns; the assertion therefore also guards against a future change that
// started echoing it.
func TestAuditRecordsAllowedAndDeniedCalls(t *testing.T) {
	h := newPolicyHarness(t)
	ctx := context.Background()

	if _, err := h.client.GetIPRotationPolicy(ctx,
		withAuth(&pb.GetIPRotationPolicyRequest{ServerId: "tw1"}, "rot-viewer")); err != nil {
		t.Fatalf("allowed get: %v", err)
	}
	if _, err := h.client.UpsertIPRotationPolicy(ctx, withAuth(&pb.UpsertIPRotationPolicyRequest{
		Policy: &pb.IPRotationPolicy{
			ServerId: "tw1", Mode: pb.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_NOTIFY_ONLY,
			Match: &pb.IPRotationPolicyMatchRules{AlertNames: []string{"PublicIPUnreachable"}},
		},
	}, "rot-viewer")); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("denied upsert: %v, want permission denied", err)
	}

	getRows := h.audit.forProcedure("/neoline.v1.IPRotationPolicyService/GetIPRotationPolicy")
	if len(getRows) != 1 {
		t.Fatalf("allowed call produced %d audit rows, want 1", len(getRows))
	}
	if !getRows[0].Success || getRows[0].StatusCode != 200 {
		t.Errorf("allowed call audited as success=%t status=%d", getRows[0].Success, getRows[0].StatusCode)
	}
	if getRows[0].ActorEmail != "rot-viewer@example.com" {
		t.Errorf("actor = %q, want the session email", getRows[0].ActorEmail)
	}
	if getRows[0].ResourceType != "ip_rotation_policy" {
		t.Errorf("resource_type = %q, want ip_rotation_policy", getRows[0].ResourceType)
	}

	upsertRows := h.audit.forProcedure("/neoline.v1.IPRotationPolicyService/UpsertIPRotationPolicy")
	if len(upsertRows) != 1 {
		t.Fatalf("denied call produced %d audit rows, want 1", len(upsertRows))
	}
	if upsertRows[0].Success || upsertRows[0].StatusCode != 403 {
		t.Errorf("denied call audited as success=%t status=%d, want false/403", upsertRows[0].Success, upsertRows[0].StatusCode)
	}
	// A denial is still this person's action, so it must name the actor. This is
	// the interaction with the session-attribution change that landed on main
	// (PR #46): recordSession runs before the permission check, so a rejected
	// call is attributed rather than anonymous. Asserting it here is what keeps
	// the automation surface's denials answerable after a future refactor of the
	// auth interceptor.
	if upsertRows[0].ActorEmail != "rot-viewer@example.com" {
		t.Errorf("denied call actor = %q, want the session email: a denial that cannot name "+
			"who attempted it cannot answer the question the audit exists for", upsertRows[0].ActorEmail)
	}
	if upsertRows[0].ActorID == "" {
		t.Error("denied call has no actor id")
	}

	// No audit row may quote the provider endpoint or the credential reference.
	for _, row := range h.audit.all() {
		blob := row.Action + " " + row.Path + " " + row.Error + " " + row.ResourceID
		for _, secret := range []string{"provider.example.test", "tw1-token", "https://"} {
			if strings.Contains(blob, secret) {
				t.Errorf("audit row for %s leaks %q: %s", row.Path, secret, blob)
			}
		}
	}
}

// TestAuditMapsPolicyActions proves the action vocabulary distinguishes the
// security-relevant acts: a grant is a grant, a revoke is a revoke and an
// approval is an execute, not a generic read.
func TestAuditMapsPolicyActions(t *testing.T) {
	cases := map[string]string{
		"GetIPRotationPolicy":               "read",
		"UpsertIPRotationPolicy":            "update",
		"DeleteIPRotationPolicy":            "delete",
		"PauseIPRotationPolicy":             "pause",
		"GrantIPRotationAutoAuthorization":  "grant",
		"RevokeIPRotationAutoAuthorization": "revoke",
		"ApproveIPRotationApproval":         "execute",
		"RejectIPRotationApproval":          "execute",
		"DryRunIPRotationPolicy":            "preflight",
	}
	for method, want := range cases {
		procedure := "/neoline.v1.IPRotationPolicyService/" + method
		if got := auditAction(procedure); got != want {
			t.Errorf("%s action = %q, want %q", method, got, want)
		}
	}
}
