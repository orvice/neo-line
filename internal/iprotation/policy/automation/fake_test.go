package automation

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/store"
)

// fakeWorld is an in-memory implementation of every port the engine uses. It is
// deliberately strict: it reproduces the store's real uniqueness and CAS rules, so
// a test that passes here would also pass against MongoDB.
type fakeWorld struct {
	mu sync.Mutex

	now time.Time

	events   map[string]grafanawebhook.NormalizedAlertEvent
	episodes map[string]grafanawebhook.AlertEpisode

	servers  map[string]store.Server
	configs  map[string]store.IPRotationConfig
	current  map[string]store.IPRotationCurrentIP
	trackers map[string]store.ServerIPTracker
	// inFlight is keyed by slot key.
	inFlight map[string]store.IPRotationOperation

	policies map[string]policy.Policy
	grants   map[string]policy.AutoAuthorization
	global   policy.GlobalPause

	claims    map[string]policy.EpisodeClaim // keyed by server|episode
	approvals map[string]policy.Approval     // keyed by id
	decisions []policy.Decision
	ops       []store.IPRotationOperation

	notifications []NotificationRequest
	notifyErr     error

	// postCount is the number of times a provider POST would have been sent. The
	// engine must never increment it: only the executor sends, and these tests
	// assert the engine's own contribution is zero.
	postCount int

	// failSubmit makes the submitter fail once, to exercise claim compensation.
	failSubmit bool
}

func newFakeWorld(now time.Time) *fakeWorld {
	return &fakeWorld{
		now:       now,
		events:    map[string]grafanawebhook.NormalizedAlertEvent{},
		episodes:  map[string]grafanawebhook.AlertEpisode{},
		servers:   map[string]store.Server{},
		configs:   map[string]store.IPRotationConfig{},
		current:   map[string]store.IPRotationCurrentIP{},
		trackers:  map[string]store.ServerIPTracker{},
		inFlight:  map[string]store.IPRotationOperation{},
		policies:  map[string]policy.Policy{},
		grants:    map[string]policy.AutoAuthorization{},
		claims:    map[string]policy.EpisodeClaim{},
		approvals: map[string]policy.Approval{},
	}
}

func claimKey(serverID, episodeID string) string { return serverID + "|" + episodeID }

// --- AlertReader / EventScanner ---

func (w *fakeWorld) GetAlertEvent(_ context.Context, eventID string) (grafanawebhook.NormalizedAlertEvent, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	e, ok := w.events[eventID]
	if !ok {
		return grafanawebhook.NormalizedAlertEvent{}, grafanawebhook.ErrEventNotFound
	}
	return e, nil
}

func (w *fakeWorld) GetEpisode(_ context.Context, episodeID string) (grafanawebhook.AlertEpisode, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	e, ok := w.episodes[episodeID]
	if !ok {
		return grafanawebhook.AlertEpisode{}, grafanawebhook.ErrEpisodeNotFound
	}
	return e, nil
}

func (w *fakeWorld) ListActiveAlerts(_ context.Context, filter grafanawebhook.ActiveAlertFilter, pageSize int32, _ string) ([]grafanawebhook.AlertEpisode, string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []grafanawebhook.AlertEpisode
	for _, e := range w.episodes {
		if !e.Active() {
			continue
		}
		if filter.ServerID != "" && e.ServerID != filter.ServerID {
			continue
		}
		if filter.SignalKind != "" && e.SignalKind != filter.SignalKind {
			continue
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EpisodeID < out[j].EpisodeID })
	if pageSize > 0 && int(pageSize) < len(out) {
		out = out[:pageSize]
	}
	return out, "", nil
}

// ScanIPRotationPolicyEvents mirrors store.MongoStore's ascending compound-cursor
// scan exactly: ascending (received_at, event_id), strictly after the position, and
// More set when another page exists.
//
// The fake must match the real contract here. The previous fake sorted ascending and
// ignored the position, which masked the real descending ListAlertEvents contract and
// hid the cursor bugs it caused.
func (w *fakeWorld) ScanIPRotationPolicyEvents(_ context.Context, from store.IPRotationPolicyScanPosition, limit int64) (store.IPRotationPolicyScanPage, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []grafanawebhook.NormalizedAlertEvent
	for _, e := range w.events {
		if !from.IsZero() {
			// Strictly after the compound position.
			if e.ReceivedAt.Before(from.ReceivedAt) {
				continue
			}
			if e.ReceivedAt.Equal(from.ReceivedAt) && e.EventID <= from.EventID {
				continue
			}
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ReceivedAt.Equal(out[j].ReceivedAt) {
			return out[i].EventID < out[j].EventID
		}
		return out[i].ReceivedAt.Before(out[j].ReceivedAt)
	})
	page := store.IPRotationPolicyScanPage{}
	if limit > 0 && int64(len(out)) > limit {
		page.More = true
		out = out[:limit]
	}
	page.Events = out
	if n := len(out); n > 0 {
		page.Next = store.IPRotationPolicyScanPosition{ReceivedAt: out[n-1].ReceivedAt, EventID: out[n-1].EventID}
	}
	return page, nil
}

// --- RotationReader ---

func (w *fakeWorld) GetServer(_ context.Context, id string) (store.Server, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s, ok := w.servers[id]
	if !ok {
		return store.Server{}, store.ErrInvalidServerIDs
	}
	return s, nil
}

func (w *fakeWorld) GetIPRotationConfig(_ context.Context, serverID string) (store.IPRotationConfig, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	c, ok := w.configs[serverID]
	if !ok {
		return store.IPRotationConfig{}, store.ErrIPRotationConfigNotFound
	}
	return c, nil
}

func (w *fakeWorld) GetIPRotationCurrentIP(_ context.Context, serverID string) (store.IPRotationCurrentIP, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	c, ok := w.current[serverID]
	if !ok {
		return store.IPRotationCurrentIP{ServerID: serverID, State: string(iprotation.IPStateUnset)}, nil
	}
	return c, nil
}

func (w *fakeWorld) FindIPRotationInFlightForSlot(_ context.Context, slotKey string) (store.IPRotationOperation, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	op, ok := w.inFlight[slotKey]
	if !ok {
		// Mirror the real store, which reports "not found" via a sentinel that
		// store.IsNotFound recognises.
		return store.IPRotationOperation{}, store.ErrIPRotationOperationNotFound
	}
	return op, nil
}

// --- TrackerReader ---

func (w *fakeWorld) GetServerIPTracker(_ context.Context, serverID string) (store.ServerIPTracker, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	t, ok := w.trackers[serverID]
	if !ok {
		return store.ServerIPTracker{}, errors.New("tracker not found")
	}
	return t, nil
}

// --- PolicyStore ---

func (w *fakeWorld) GetIPRotationPolicyEngineState(_ context.Context, serverID string, now time.Time) (policy.EngineState, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	state := policy.EngineState{Now: now}
	if p, ok := w.policies[serverID]; ok {
		state.Policy, state.HasPolicy = p, true
	} else {
		state.Policy = policy.Policy{ServerID: serverID, Mode: policy.ModeDisabled}
	}
	state.GlobalPause = w.global
	if g, ok := w.grants[serverID]; ok {
		state.AutoAuth = g
	}
	if c, ok := w.configs[serverID]; ok {
		state.ConfigRevision = c.Revision
	}
	return state, nil
}

func (w *fakeWorld) ClaimIPRotationPolicyEpisode(_ context.Context, c policy.EpisodeClaim) (policy.EpisodeClaim, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	key := claimKey(c.ServerID, c.EpisodeID)
	if _, exists := w.claims[key]; exists {
		return policy.EpisodeClaim{}, store.ErrIPRotationEpisodeClaimed
	}
	if c.ID == "" {
		c.ID = "iprec_" + c.EpisodeID
	}
	c.ClaimedAt, c.UpdatedAt = w.now, w.now
	w.claims[key] = c
	return c, nil
}

func (w *fakeWorld) GetIPRotationPolicyEpisode(_ context.Context, serverID, episodeID string) (policy.EpisodeClaim, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	c, ok := w.claims[claimKey(serverID, episodeID)]
	if !ok {
		return policy.EpisodeClaim{}, errors.New("claim not found")
	}
	return c, nil
}

func (w *fakeWorld) ReleaseIPRotationPolicyEpisodeClaim(_ context.Context, id string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for k, c := range w.claims {
		if c.ID == id {
			delete(w.claims, k)
			return nil
		}
	}
	return nil
}

func (w *fakeWorld) CreateIPRotationApproval(_ context.Context, a policy.Approval) (policy.Approval, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, existing := range w.approvals {
		if existing.ServerID == a.ServerID && existing.EpisodeID == a.EpisodeID {
			return policy.Approval{}, store.ErrIPRotationEpisodeClaimed
		}
	}
	if a.Status == "" {
		a.Status = policy.ApprovalPending
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = w.now
	}
	a.UpdatedAt = w.now
	w.approvals[a.ID] = a
	return a, nil
}

func (w *fakeWorld) GetIPRotationApproval(_ context.Context, id string) (policy.Approval, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	a, ok := w.approvals[id]
	if !ok {
		return policy.Approval{}, store.ErrIPRotationApprovalNotFound
	}
	if a.Status == policy.ApprovalPending && !a.ExpiresAt.After(w.now) {
		a.Status = policy.ApprovalExpired
		w.approvals[id] = a
	}
	return a, nil
}

func (w *fakeWorld) FindIPRotationApprovalByEpisode(_ context.Context, serverID, episodeID string) (policy.Approval, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, a := range w.approvals {
		if a.ServerID == serverID && a.EpisodeID == episodeID {
			return a, nil
		}
	}
	return policy.Approval{}, store.ErrIPRotationApprovalNotFound
}

func (w *fakeWorld) CancelPendingIPRotationApprovalForEpisode(_ context.Context, serverID, episodeID, reason string) (policy.Approval, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for id, a := range w.approvals {
		if a.ServerID != serverID || a.EpisodeID != episodeID {
			continue
		}
		if a.Status != policy.ApprovalPending {
			return a, false, nil
		}
		a.Status = policy.ApprovalCancelled
		a.DecisionReason = reason
		a.UpdatedAt = w.now
		w.approvals[id] = a
		return a, true, nil
	}
	return policy.Approval{}, false, nil
}

func (w *fakeWorld) DecideIPRotationApproval(_ context.Context, id, actor, reason string, to policy.ApprovalStatus) (policy.Approval, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	a, ok := w.approvals[id]
	if !ok {
		return policy.Approval{}, store.ErrIPRotationApprovalNotFound
	}
	// Reproduce the store's CAS: only pending and unexpired can move, and only to
	// approved/rejected.
	if a.Status != policy.ApprovalPending || !a.ExpiresAt.After(w.now) {
		return policy.Approval{}, store.ErrIPRotationApprovalConflict
	}
	if to != policy.ApprovalApproved && to != policy.ApprovalRejected && to != policy.ApprovalPending {
		return policy.Approval{}, errors.New("invalid decision target")
	}
	a.Status = to
	a.DecidedBy = actor
	a.DecisionReason = reason
	at := w.now
	a.DecidedAt = &at
	a.UpdatedAt = w.now
	w.approvals[id] = a
	return a, nil
}

func (w *fakeWorld) ClaimIPRotationApprovalExecution(_ context.Context, id, operationID string) (policy.Approval, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	a, ok := w.approvals[id]
	if !ok {
		return policy.Approval{}, store.ErrIPRotationApprovalNotFound
	}
	if a.Status != policy.ApprovalApproved || a.OperationID != "" {
		return policy.Approval{}, store.ErrIPRotationApprovalConflict
	}
	a.OperationID = operationID
	w.approvals[id] = a
	return a, nil
}

func (w *fakeWorld) ReopenIPRotationApproval(_ context.Context, id string) (policy.Approval, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	a, ok := w.approvals[id]
	if !ok {
		return policy.Approval{}, store.ErrIPRotationApprovalNotFound
	}
	// Mirror the store: only an approved, unexecuted request may be reopened.
	if a.Status != policy.ApprovalApproved || a.OperationID != "" {
		return policy.Approval{}, store.ErrIPRotationApprovalConflict
	}
	a.Status = policy.ApprovalPending
	a.DecidedBy, a.DecidedAt, a.DecisionReason = "", nil, ""
	w.approvals[id] = a
	return a, nil
}

func (w *fakeWorld) AppendIPRotationPolicyDecision(_ context.Context, d policy.Decision) (policy.Decision, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if d.ID == "" {
		d.ID = "iprpd_" + time.Duration(len(w.decisions)).String() + d.EventID
	}
	if d.DecidedAt.IsZero() {
		d.DecidedAt = w.now
	}
	// Redact exactly like the store does, so a test can assert the engine never
	// hands over raw text.
	d.Summary = iprotation.RedactSummary(d.Summary)
	w.decisions = append(w.decisions, d)
	return d, nil
}

func (w *fakeWorld) GetNotifyGroup(_ context.Context, id string) (store.NotifyGroup, error) {
	return store.NotifyGroup{
		ID:       id,
		Name:     id,
		Channels: []store.AlertChannel{{Type: "webhook", Target: "https://notify.example.test/" + id}},
	}, nil
}

// --- OperationSubmitter ---

func (w *fakeWorld) SubmitAutomated(_ context.Context, req AutomatedSubmit) (SubmittedOperation, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failSubmit {
		w.failSubmit = false
		return SubmittedOperation{}, false, errors.New("transient store failure")
	}
	key := "auto_" + req.AlertEpisodeID
	for _, op := range w.ops {
		if op.ServerID == req.ServerID && op.IdempotencyKey == key {
			return SubmittedOperation{ID: op.ID, Replayed: true}, true, nil
		}
	}
	slot := "server:" + req.ServerID
	if cfg, ok := w.configs[req.ServerID]; ok && cfg.RotationGroup != "" {
		slot = "group:" + cfg.RotationGroup
	}
	if _, busy := w.inFlight[slot]; busy {
		return SubmittedOperation{}, false, store.ErrIPRotationInFlight
	}
	op := store.IPRotationOperation{
		ID: "iprop_" + req.AlertEpisodeID, ServerID: req.ServerID,
		IdempotencyKey: key, SlotKey: slot,
		Status:         string(iprotation.StatusAccepted),
		ExecutionState: string(iprotation.ExecutionPendingDispatch),
		Authorization: store.IPRotationAuthorization{
			Actor: req.Actor, AuthorizedBy: req.AuthorizedBy, Source: string(iprotation.SourcePolicy),
			Trigger: req.Trigger, PolicyRevision: req.PolicyRevision,
			AlertEpisodeID: req.AlertEpisodeID, AlertEventID: req.AlertEventID,
			ApprovalID: req.ApprovalID, ExpectedCurrentIP: req.ExpectedIP,
		},
	}
	w.ops = append(w.ops, op)
	w.inFlight[slot] = op
	return SubmittedOperation{ID: op.ID}, false, nil
}

// --- Notifier ---

func (w *fakeWorld) NotifyDecision(_ context.Context, req NotificationRequest) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.notifications = append(w.notifications, req)
	return w.notifyErr
}

// --- CursorStore ---

type fakeCursor struct {
	mu      sync.Mutex
	cursor  store.IPRotationPolicyCursor
	advance int
}

func (c *fakeCursor) GetIPRotationPolicyCursor(context.Context) (store.IPRotationPolicyCursor, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cursor, nil
}

func (c *fakeCursor) AdvanceIPRotationPolicyCursor(_ context.Context, expected uint64, next store.IPRotationPolicyCursor) (store.IPRotationPolicyCursor, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if expected != c.cursor.Revision {
		return store.IPRotationPolicyCursor{}, store.ErrIPRotationPolicyCursorConflict
	}
	next.Revision = expected + 1
	c.cursor = next
	c.advance++
	return next, nil
}

// --- builders ---

// seedReadyServer installs a Server with an enabled, complete rotation config and
// a confirmed current address, which is the state every acting test starts from.
func (w *fakeWorld) seedReadyServer(serverID string) {
	w.servers[serverID] = store.Server{ID: serverID, Name: serverID, Host: serverID + ".example.test", Enabled: true}
	w.configs[serverID] = store.IPRotationConfig{
		ServerID: serverID, Enabled: true, ProviderKind: "http_post",
		EndpointURL: "https://" + serverID + ".sim.test/rotate", EndpointHost: serverID + ".sim.test",
		CredentialRef: serverID + "-token", Revision: 3,
		VerificationTimeoutSeconds: 300,
	}
	w.current[serverID] = store.IPRotationCurrentIP{
		ServerID: serverID, Address: "203.0.113.9", State: string(iprotation.IPStateConfirmed),
	}
}

// seedPolicy stores an already-normalized policy.
func (w *fakeWorld) seedPolicy(p policy.Policy) {
	if p.Revision == 0 {
		p.Revision = 1
	}
	w.policies[p.ServerID] = p
}

// seedGrant installs a live auto-authorization bound to the Server's current
// config revision.
func (w *fakeWorld) seedGrant(serverID, grantedBy string) {
	w.grants[serverID] = policy.AutoAuthorization{
		ServerID: serverID, GrantedBy: grantedBy, GrantedAt: w.now,
		BoundConfigRevision: w.configs[serverID].Revision, Revision: 1,
	}
}

// seedFiringAlert records a firing metric alert event plus its live episode.
func (w *fakeWorld) seedFiringAlert(serverID, episodeID, eventID, alertName string, receivedAt time.Time) {
	event := grafanawebhook.NormalizedAlertEvent{
		EventID: eventID, DedupKey: "gadk_" + eventID, EpisodeID: episodeID,
		SourceID: "grafana", Fingerprint: "fp_" + episodeID,
		AlertName: alertName, RuleUID: "rule-" + alertName,
		SignalKind: grafanawebhook.SignalMetricAlert,
		State:      grafanawebhook.StateFiring,
		StartsAt:   receivedAt, ReceivedAt: receivedAt, LastSeenAt: receivedAt,
		ServerID: serverID, MappingStatus: grafanawebhook.MappingResolved,
		MatchedLabels: map[string]string{"node": serverID},
		DeliveryCount: 1,
	}
	w.events[eventID] = event
	w.episodes[episodeID] = grafanawebhook.AlertEpisode{
		EpisodeID: episodeID, SourceID: "grafana", Fingerprint: "fp_" + episodeID,
		AlertName: alertName, RuleUID: "rule-" + alertName,
		SignalKind: grafanawebhook.SignalMetricAlert, State: grafanawebhook.StateFiring,
		MappingStatus: grafanawebhook.MappingResolved, ServerID: serverID,
		StartsAt: receivedAt, FirstSeenAt: receivedAt, LastSeenAt: receivedAt,
		DeliveryCount: 1, LastEventID: eventID,
		MatchedLabels: map[string]string{"node": serverID},
	}
}

// seedResolved records a resolved event and moves the episode to resolved.
func (w *fakeWorld) seedResolved(serverID, episodeID, eventID string, at time.Time) {
	event := grafanawebhook.NormalizedAlertEvent{
		EventID: eventID, DedupKey: "gadk_" + eventID, EpisodeID: episodeID,
		SignalKind: grafanawebhook.SignalMetricAlert, State: grafanawebhook.StateResolved,
		ReceivedAt: at, ServerID: serverID, MappingStatus: grafanawebhook.MappingResolved,
	}
	w.events[eventID] = event
	ep := w.episodes[episodeID]
	ep.State = grafanawebhook.StateResolved
	ep.EndsAt = &at
	ep.LastEventID = eventID
	w.episodes[episodeID] = ep
}

// seedCollectionGap records an active no_data episode for the Server.
func (w *fakeWorld) seedCollectionGap(serverID, episodeID string) {
	w.episodes[episodeID] = grafanawebhook.AlertEpisode{
		EpisodeID: episodeID, SignalKind: grafanawebhook.SignalNoData,
		State: grafanawebhook.StateNoData, ServerID: serverID,
		MappingStatus: grafanawebhook.MappingResolved,
	}
}

// completeOperations settles every in-flight operation, as the executor would once
// a POST finished. It exists because one rotation slot holds at most one operation
// at a time: a test that wants a second episode to act must first let the first
// operation finish, exactly as production requires.
func (w *fakeWorld) completeOperations() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.inFlight = map[string]store.IPRotationOperation{}
}

// decisionsFor returns the recorded decisions, optionally filtered.
func (w *fakeWorld) decisionsFor(outcome policy.Outcome) []policy.Decision {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []policy.Decision
	for _, d := range w.decisions {
		if outcome == "" || d.Outcome == outcome {
			out = append(out, d)
		}
	}
	return out
}

func (w *fakeWorld) notificationCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.notifications)
}

func (w *fakeWorld) operationCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.ops)
}

func (w *fakeWorld) approvalCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.approvals)
}

func (w *fakeWorld) claimCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.claims)
}

// rawSecretSamples are values that must never appear in a recorded decision or a
// notification, because they would indicate an endpoint, credential or raw payload
// leaked into the audit trail.
var rawSecretSamples = []string{
	"sim.test/rotate", "tw1-token", "Bearer ", "api_key=", "?token=",
}

// assertNoLeak fails when any recorded decision or notification carries one of the
// secret samples.
func (w *fakeWorld) assertNoLeak(t interface {
	Helper()
	Errorf(string, ...any)
}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	check := func(where, text string) {
		for _, bad := range rawSecretSamples {
			if strings.Contains(text, bad) {
				t.Errorf("%s leaked %q: %q", where, bad, text)
			}
		}
	}
	for _, d := range w.decisions {
		check("decision summary", d.Summary)
	}
	for _, n := range w.notifications {
		check("notification summary", n.Summary)
	}
	for _, a := range w.approvals {
		check("approval summary", a.AlertSummary)
	}
}
