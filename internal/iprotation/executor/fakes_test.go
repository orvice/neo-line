package executor

import (
	"context"
	"errors"
	"net/netip"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/store"
)

// fakeStore is an in-memory Store that reproduces the compare-and-set semantics
// the executor depends on: the dispatch marker can be claimed once, the
// in-flight slot is unique, and completions are conditional on the current
// status.
type fakeStore struct {
	mu       sync.Mutex
	servers  map[string]store.Server
	configs  map[string]store.IPRotationConfig
	states   map[string]store.IPRotationCurrentIP
	ops      map[string]store.IPRotationOperation
	byKey    map[string]string // serverID|key -> op id
	inflight map[string]string // slotKey -> op id
	confirms map[string]store.IPRotationConfirmation
	now      time.Time
	seq      int
	// completions counts CompleteIPRotationOperation calls, to prove a single
	// terminal transition per operation.
	completions int
	// failGetConfig makes GetIPRotationConfig return an error, to simulate an
	// unreadable state.
	failGetConfig error
	// failGetState makes GetIPRotationCurrentIP return an error.
	failGetState error
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		servers:  map[string]store.Server{},
		configs:  map[string]store.IPRotationConfig{},
		states:   map[string]store.IPRotationCurrentIP{},
		ops:      map[string]store.IPRotationOperation{},
		byKey:    map[string]string{},
		inflight: map[string]string{},
		confirms: map[string]store.IPRotationConfirmation{},
		now:      time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

func (f *fakeStore) GetServer(_ context.Context, id string) (store.Server, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.servers[id]
	if !ok {
		return store.Server{}, store.ErrIPRotationConfigNotFound
	}
	return s, nil
}

func (f *fakeStore) GetIPRotationConfig(_ context.Context, serverID string) (store.IPRotationConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failGetConfig != nil {
		return store.IPRotationConfig{}, f.failGetConfig
	}
	c, ok := f.configs[serverID]
	if !ok {
		return store.IPRotationConfig{}, store.ErrIPRotationConfigNotFound
	}
	return c, nil
}

func (f *fakeStore) GetIPRotationCurrentIP(_ context.Context, serverID string) (store.IPRotationCurrentIP, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failGetState != nil {
		return store.IPRotationCurrentIP{}, f.failGetState
	}
	if cur, ok := f.states[serverID]; ok {
		return cur, nil
	}
	return store.IPRotationCurrentIP{ServerID: serverID, State: string(iprotation.IPStateUnset)}, nil
}

func (f *fakeStore) GetIPRotationOperation(_ context.Context, serverID, id string) (store.IPRotationOperation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	op, ok := f.ops[id]
	if !ok || op.ServerID != serverID {
		return store.IPRotationOperation{}, store.ErrIPRotationOperationNotFound
	}
	return op, nil
}

func (f *fakeStore) FindInFlightIPRotationOperation(_ context.Context, serverID string) (store.IPRotationOperation, error) {
	return f.FindIPRotationInFlightForSlot(context.Background(), "server:"+serverID)
}

func (f *fakeStore) FindIPRotationInFlightForSlot(_ context.Context, slotKey string) (store.IPRotationOperation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.inflight[slotKey]
	if !ok {
		return store.IPRotationOperation{}, store.ErrIPRotationOperationNotFound
	}
	return f.ops[id], nil
}

func (f *fakeStore) FindIPRotationOperationByIdempotencyKey(_ context.Context, serverID, key string) (store.IPRotationOperation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.byKey[serverID+"|"+key]
	if !ok {
		return store.IPRotationOperation{}, store.ErrIPRotationOperationNotFound
	}
	return f.ops[id], nil
}

func (f *fakeStore) CreateIPRotationOperation(_ context.Context, op store.IPRotationOperation) (store.IPRotationOperation, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Mirror prepareIPRotationOperation: canonical expected IP, request hash,
	// status, dispatch marker and a generated id.
	expected, err := iprotation.CanonicalIPv4(op.Authorization.ExpectedCurrentIP)
	if err != nil {
		return store.IPRotationOperation{}, false, err
	}
	op.Authorization.ExpectedCurrentIP = expected
	op.PreviousIP = expected
	op.RequestHash = iprotation.RequestHash(op.ServerID, expected, iprotation.SanitizeReason(op.Authorization.Reason))
	if op.ID == "" {
		f.seq++
		op.ID = "iprop_" + op.ServerID + "_" + strconv.Itoa(f.seq)
	}

	key := op.ServerID + "|" + op.IdempotencyKey
	if id, ok := f.byKey[key]; ok {
		existing := f.ops[id]
		if existing.RequestHash != op.RequestHash {
			return store.IPRotationOperation{}, false, store.ErrIPRotationIdempotencyConflict
		}
		return existing, true, nil
	}
	if _, ok := f.inflight[op.SlotKey]; ok {
		return store.IPRotationOperation{}, false, store.ErrIPRotationInFlight
	}
	cur := f.states[op.ServerID]
	if cur.State != string(iprotation.IPStateConfirmed) {
		return store.IPRotationOperation{}, false, store.ErrIPRotationCurrentIPUnverified
	}
	if cur.Address != op.PreviousIP {
		return store.IPRotationOperation{}, false, store.ErrIPRotationStaleCurrentIP
	}
	op.Status = string(iprotation.StatusAccepted)
	op.ExecutionState = string(iprotation.ExecutionPendingDispatch)
	if op.CreatedAt.IsZero() {
		op.CreatedAt = f.now
	}
	f.ops[op.ID] = op
	f.byKey[key] = op.ID
	f.inflight[op.SlotKey] = op.ID
	return op, false, nil
}

func (f *fakeStore) CompleteIPRotationOperation(_ context.Context, c store.IPRotationCompletion) (store.IPRotationOperation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	op, ok := f.ops[c.OperationID]
	if !ok {
		return store.IPRotationOperation{}, store.ErrIPRotationOperationNotFound
	}
	if !iprotation.CanTransition(iprotation.Status(op.Status), c.To) {
		return store.IPRotationOperation{}, store.ErrIPRotationTransition
	}
	if c.ExpectedExecutionState != "" && op.ExecutionState != string(c.ExpectedExecutionState) {
		return store.IPRotationOperation{}, store.ErrIPRotationTransition
	}
	f.completions++
	op.Status = string(c.To)
	op.ErrorCode = string(c.ErrorCode)
	op.Summary = c.Summary
	op.ProviderHTTPStatus = c.ProviderHTTPStatus
	if c.ExecutionState != "" {
		op.ExecutionState = string(c.ExecutionState)
	}
	if c.To.IsTerminal() {
		op.ExecutionState = string(iprotation.ExecutionFinished)
		op.NextVerificationAt = nil
		t := c.Now
		op.FinishedAt = &t
	}
	if c.ResultIP != "" {
		op.ResultIP = c.ResultIP
	}
	if c.ObservedIP != "" {
		op.ObservedIP = c.ObservedIP
	}
	if c.Verifications != nil {
		op.Verifications = c.Verifications
	}
	op.UpdatedAt = c.Now
	f.ops[op.ID] = op
	if c.To.IsTerminal() {
		if f.inflight[op.SlotKey] == op.ID {
			delete(f.inflight, op.SlotKey)
		}
	}
	f.states[op.ServerID] = stateAfter(op, c)
	return op, nil
}

func stateAfter(op store.IPRotationOperation, c store.IPRotationCompletion) store.IPRotationCurrentIP {
	switch c.To {
	case iprotation.StatusChanged, iprotation.StatusServiceUnrecovered:
		return store.IPRotationCurrentIP{ServerID: op.ServerID, Address: c.ResultIP, State: string(iprotation.IPStateConfirmed), LastOperationID: op.ID}
	case iprotation.StatusUnchanged, iprotation.StatusFailed:
		return store.IPRotationCurrentIP{ServerID: op.ServerID, Address: op.PreviousIP, State: string(iprotation.IPStateConfirmed), LastOperationID: op.ID}
	default:
		return store.IPRotationCurrentIP{ServerID: op.ServerID, Address: op.PreviousIP, State: string(iprotation.IPStateUnverified), LastOperationID: op.ID}
	}
}

func (f *fakeStore) ClaimIPRotationDispatch(_ context.Context, opID string, now time.Time, _ time.Duration) (store.IPRotationOperation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	op, ok := f.ops[opID]
	if !ok {
		return store.IPRotationOperation{}, store.ErrIPRotationOperationNotFound
	}
	if op.Status != string(iprotation.StatusAccepted) || op.ExecutionState != string(iprotation.ExecutionPendingDispatch) {
		return store.IPRotationOperation{}, store.ErrIPRotationDispatchConflict
	}
	op.ExecutionState = string(iprotation.ExecutionDispatching)
	op.DispatchedAt = &now
	op.UpdatedAt = now
	f.ops[opID] = op
	return op, nil
}

func (f *fakeStore) MarkIPRotationVerifying(_ context.Context, opID string, httpStatus uint32, observedIP string, deadline, next time.Time, verifications []store.IPRotationVerification, now time.Time) (store.IPRotationOperation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	op, ok := f.ops[opID]
	if !ok {
		return store.IPRotationOperation{}, store.ErrIPRotationOperationNotFound
	}
	if op.ExecutionState != string(iprotation.ExecutionDispatching) {
		return store.IPRotationOperation{}, store.ErrIPRotationTransition
	}
	op.ExecutionState = string(iprotation.ExecutionVerifying)
	op.ProviderHTTPStatus = httpStatus
	if observedIP != "" {
		op.ResultIP = observedIP
		op.ObservedIP = observedIP
	}
	op.VerificationDeadlineAt = &deadline
	op.NextVerificationAt = &next
	op.Verifications = verifications
	op.UpdatedAt = now
	f.ops[opID] = op
	return op, nil
}

func (f *fakeStore) RecordIPRotationVerifications(_ context.Context, opID string, verifications []store.IPRotationVerification, observedIP string, next *time.Time, now time.Time) (store.IPRotationOperation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	op, ok := f.ops[opID]
	if !ok {
		return store.IPRotationOperation{}, store.ErrIPRotationOperationNotFound
	}
	op.Verifications = verifications
	op.NextVerificationAt = next
	op.UpdatedAt = now
	if observedIP != "" {
		op.ObservedIP = observedIP
	}
	f.ops[opID] = op
	return op, nil
}

func (f *fakeStore) ListIPRotationDispatchCandidates(_ context.Context, _ time.Time, _ int64) ([]store.IPRotationDispatchCandidate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.IPRotationDispatchCandidate
	for _, op := range f.ops {
		if op.Status == string(iprotation.StatusAccepted) && op.ExecutionState == string(iprotation.ExecutionPendingDispatch) {
			out = append(out, store.IPRotationDispatchCandidate{Operation: op, Config: f.configs[op.ServerID]})
		}
	}
	return out, nil
}

func (f *fakeStore) ListIPRotationVerificationCandidates(_ context.Context, now time.Time, _ int64) ([]store.IPRotationDispatchCandidate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.IPRotationDispatchCandidate
	for _, op := range f.ops {
		if op.Status != string(iprotation.StatusAccepted) || op.ExecutionState != string(iprotation.ExecutionVerifying) {
			continue
		}
		if op.NextVerificationAt != nil && op.NextVerificationAt.After(now) {
			continue
		}
		out = append(out, store.IPRotationDispatchCandidate{Operation: op, Config: f.configs[op.ServerID]})
	}
	return out, nil
}

func (f *fakeStore) ListIPRotationUnresolvedOperations(_ context.Context, now time.Time, lease time.Duration, _ int64) ([]store.IPRotationOperation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.IPRotationOperation
	for _, op := range f.ops {
		if op.Status != string(iprotation.StatusAccepted) || op.ExecutionState != string(iprotation.ExecutionDispatching) {
			continue
		}
		if op.DispatchedAt != nil && !op.DispatchedAt.After(now.Add(-lease)) {
			out = append(out, op)
		}
	}
	return out, nil
}

func (f *fakeStore) CreateIPRotationConfirmation(_ context.Context, c store.IPRotationConfirmation) (store.IPRotationConfirmation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c.ID == "" {
		c.ID = "iprc_" + c.ServerID + "_" + c.ExpectedIP
	}
	f.confirms[c.ID] = c
	return c, nil
}

func (f *fakeStore) GetIPRotationConfirmation(_ context.Context, id string) (store.IPRotationConfirmation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.confirms[id]
	if !ok {
		return store.IPRotationConfirmation{}, store.ErrIPRotationConfirmationInvalid
	}
	return c, nil
}

func (f *fakeStore) ConsumeIPRotationConfirmation(_ context.Context, id, serverID, expectedIP string, revision uint64, confirmedBy string, now time.Time) (store.IPRotationConfirmation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if confirmedBy == "" {
		return store.IPRotationConfirmation{}, store.ErrIPRotationConfirmationInvalid
	}
	c, ok := f.confirms[id]
	if !ok || c.ServerID != serverID || c.ExpectedIP != expectedIP || c.ConfigRevision != revision ||
		c.Source != "api" || c.ConfirmedBy != confirmedBy ||
		c.ConsumedAt != nil || !c.ExpiresAt.After(now) {
		return store.IPRotationConfirmation{}, store.ErrIPRotationConfirmationInvalid
	}
	c.ConsumedAt = &now
	f.confirms[id] = c
	return c, nil
}

func (f *fakeStore) ReleaseIPRotationConfirmation(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.confirms[id]; ok {
		c.ConsumedAt = nil
		f.confirms[id] = c
	}
	return nil
}

// fakeProvider records how many POSTs were sent, which is the property every
// concurrency and crash test asserts.
type fakeProvider struct {
	mu      sync.Mutex
	submits int
	result  iprotation.Result
	err     error
	queryN  int
}

func (p *fakeProvider) Submit(_ context.Context, _ iprotation.SubmitRequest) (iprotation.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.submits++
	if p.err != nil {
		return iprotation.Result{}, p.err
	}
	return p.result, nil
}

func (p *fakeProvider) Query(_ context.Context, _ iprotation.QueryRequest) (iprotation.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queryN++
	return iprotation.Result{Outcome: iprotation.OutcomeUnknown, ErrorCode: iprotation.ErrCodeResultUnverifiable}, nil
}

func (p *fakeProvider) submitCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.submits
}

type fakeFactory struct {
	provider iprotation.Provider
	err      error
	built    int
}

func (f *fakeFactory) ProviderFor(_ context.Context, _ string, _ uint64) (iprotation.Provider, error) {
	f.built++
	if f.err != nil {
		return nil, f.err
	}
	return f.provider, nil
}

// fakeObserver answers DDNS and HTTPS checks from configured maps.
type fakeObserver struct {
	mu       sync.Mutex
	dns      map[string][]string
	httpsErr map[string]error
	dnsErr   error
	resolveN int
	httpsN   int
}

func (o *fakeObserver) ResolveIPv4(_ context.Context, hostname string) ([]netip.Addr, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.resolveN++
	if o.dnsErr != nil {
		return nil, o.dnsErr
	}
	var out []netip.Addr
	for _, s := range o.dns[hostname] {
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if len(out) == 0 {
		return nil, errors.New("no such host")
	}
	return out, nil
}

func (o *fakeObserver) CheckHTTPS(_ context.Context, rawURL string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.httpsN++
	if err, ok := o.httpsErr[rawURL]; ok {
		return err
	}
	return nil
}

func (o *fakeObserver) setDNS(host string, ips ...string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.dns[host] = ips
}

func (o *fakeObserver) setHTTPS(rawURL string, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.httpsErr[rawURL] = err
}

// newTestService wires a Service over the fakes with a fixed clock.
func newTestService(st *fakeStore, factory *fakeFactory, obs *fakeObserver) *Service {
	return New(st, factory, obs, nil, nil, Config{
		Clock: func() time.Time {
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.now
		},
		ConfirmationTTL: 2 * time.Minute,
		DispatchLease:   time.Minute,
	})
}

func (f *fakeStore) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

// seed creates a Server with an enabled config, a confirmed current IP and an
// optional DDNS/HTTPS verification target.
func (f *fakeStore) seed(serverID, currentIP string, mutate func(*store.IPRotationConfig)) {
	f.servers[serverID] = store.Server{ID: serverID, Name: serverID, Host: serverID + ".example.test", Enabled: true}
	cfg := store.IPRotationConfig{
		ServerID: serverID, Enabled: true, ProviderKind: "http_post",
		EndpointURL: "https://provider.example.test/rotate", EndpointHost: "provider.example.test",
		CredentialRef: "token", Revision: 1, TimeoutSeconds: 15,
		SuccessStatusCodes:         []uint32{200},
		VerificationTimeoutSeconds: 300, VerificationIntervalSeconds: 10,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	f.configs[serverID] = cfg
	f.states[serverID] = store.IPRotationCurrentIP{
		ServerID: serverID, Address: currentIP, State: string(iprotation.IPStateConfirmed),
	}
}

// confirmed runs preflight then submit, returning the recorded operation.
func confirmed(t *testing.T, svc *Service, st *fakeStore, serverID, key, ip, reason string) store.IPRotationOperation {
	t.Helper()
	pf, err := svc.Preflight(context.Background(), serverID, "admin@example.test", "api")
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if !pf.Eligible {
		t.Fatalf("preflight not eligible: %v", pf.Issues)
	}
	op, _, err := svc.Submit(context.Background(), SubmitRequest{
		ServerID: serverID, IdempotencyKey: key, ExpectedIP: ip, Reason: reason,
		ConfirmationID: pf.ConfirmationID, Actor: "admin@example.test",
		AuthorizedBy: "admin@example.test", Source: "api",
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	return op
}
