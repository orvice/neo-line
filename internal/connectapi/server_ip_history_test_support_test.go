package connectapi

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/orvice/neo-line/internal/iphistory"
	"github.com/orvice/neo-line/internal/store"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// ipHistoryTestStore is a store.Store that implements the narrow DDNS tracking
// contract plus session lookup and audit capture. It keeps the real store's
// observable semantics — a missing tracker is ErrNoDocuments, a missing Server is
// ErrNoDocuments, DDNS hosts are validated by the store's own normalizer — so the
// Connect handlers are exercised against behaviour MongoDB would produce.
type ipHistoryTestStore struct {
	store.Store
	mu sync.Mutex

	sessions map[string]store.Session
	servers  map[string]store.Server
	trackers map[string]store.ServerIPTracker
	history  []store.ServerIPHistoryEntry
	grants   map[string]store.ServerIPRefreshGrant
	tokens   map[string]store.McpToken
	audits   []store.AuditLog
}

func newIPHistoryTestStore() *ipHistoryTestStore {
	return &ipHistoryTestStore{
		sessions: map[string]store.Session{},
		servers:  map[string]store.Server{},
		trackers: map[string]store.ServerIPTracker{},
		grants:   map[string]store.ServerIPRefreshGrant{},
		tokens:   map[string]store.McpToken{},
	}
}

func (f *ipHistoryTestStore) addServer(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.servers[id] = store.Server{ID: id, Name: id}
}

func (f *ipHistoryTestStore) addSession(token, role string) {
	f.addSessionExpiring(token, role, time.Now().Add(time.Hour))
}

// addSessionExpiring registers a session with an explicit expiry, so a test can
// create an already-expired one.
func (f *ipHistoryTestStore) addSessionExpiring(token, role string, expiresAt time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions[token] = store.Session{
		Token: token, UserID: "u-" + token, Email: token + "@example.com", Role: role,
		ExpiresAt: expiresAt,
	}
}

func (f *ipHistoryTestStore) addToken(id, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens[id] = store.McpToken{ID: id, Name: name}
}

func (f *ipHistoryTestStore) auditEntries() []store.AuditLog {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]store.AuditLog(nil), f.audits...)
}

func (f *ipHistoryTestStore) auditEntriesFor(resourceType string) []store.AuditLog {
	out := make([]store.AuditLog, 0)
	for _, entry := range f.auditEntries() {
		if entry.ResourceType == resourceType {
			out = append(out, entry)
		}
	}
	return out
}

func (f *ipHistoryTestStore) seedTracker(t store.ServerIPTracker) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t.Health == "" {
		t.Health = store.ServerIPObservationHealthUnknown
	}
	f.trackers[t.ServerID] = t
}

func (f *ipHistoryTestStore) seedHistory(entries ...store.ServerIPHistoryEntry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.history = append(f.history, entries...)
}

// --- store.Store surface used by the API ---

func (f *ipHistoryTestStore) GetSession(_ context.Context, token string) (store.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	session, ok := f.sessions[token]
	if !ok {
		return store.Session{}, mongo.ErrNoDocuments
	}
	if !session.ExpiresAt.After(time.Now()) {
		return store.Session{}, mongo.ErrNoDocuments
	}
	return session, nil
}

func (f *ipHistoryTestStore) GetServer(_ context.Context, id string) (store.Server, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	server, ok := f.servers[id]
	if !ok {
		return store.Server{}, mongo.ErrNoDocuments
	}
	return server, nil
}

func (f *ipHistoryTestStore) SaveAuditLog(_ context.Context, entry store.AuditLog) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audits = append(f.audits, entry)
	return nil
}

// --- store.ServerIPHistoryStore surface ---

func (f *ipHistoryTestStore) GetServerIPTracker(_ context.Context, serverID string) (store.ServerIPTracker, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tracker, ok := f.trackers[serverID]
	if !ok {
		return store.ServerIPTracker{}, mongo.ErrNoDocuments
	}
	return tracker, nil
}

func (f *ipHistoryTestStore) UpsertServerIPTracker(_ context.Context, p store.ServerIPTrackerUpsert) (store.ServerIPTracker, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.servers[p.ServerID]; !ok {
		return store.ServerIPTracker{}, store.ErrInvalidServerIDs
	}
	// Delegate validation to the production normalizer so a rejected DDNS host
	// fails exactly as it would against MongoDB.
	normalized, err := store.NormalizeDDNSHost(p.DDNSHost)
	if err != nil {
		return store.ServerIPTracker{}, err
	}
	interval := p.IntervalSeconds
	if interval == 0 {
		interval = store.DefaultServerIPIntervalSeconds
	}
	if interval < store.MinServerIPIntervalSeconds || interval > store.MaxServerIPIntervalSeconds {
		return store.ServerIPTracker{}, store.ErrInvalidServerIPInterval
	}
	tracker, ok := f.trackers[p.ServerID]
	if !ok {
		tracker = store.ServerIPTracker{
			ServerID:  p.ServerID,
			Health:    store.ServerIPObservationHealthUnknown,
			CreatedAt: time.Now().UTC(),
		}
	}
	if tracker.DDNSHost != "" && tracker.DDNSHost != normalized {
		tracker.IPv4Addresses = nil
		tracker.IPv6Addresses = nil
		tracker.Health = store.ServerIPObservationHealthUnknown
		tracker.ConsecutiveFailures = 0
		tracker.LastError = ""
	}
	tracker.DDNSHost = normalized
	tracker.Enabled = p.Enabled
	tracker.IntervalSeconds = interval
	tracker.UpdatedAt = time.Now().UTC()
	f.trackers[p.ServerID] = tracker
	return tracker, nil
}

func (f *ipHistoryTestStore) DeleteServerIPTracker(_ context.Context, serverID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.trackers[serverID]; !ok {
		return mongo.ErrNoDocuments
	}
	delete(f.trackers, serverID)
	return nil
}

func (f *ipHistoryTestStore) ListServerIPHistory(_ context.Context, p store.ServerIPHistoryListParams) ([]store.ServerIPHistoryEntry, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p.ServerID == "" {
		return nil, "", store.ErrInvalidServerIDs
	}
	matched := make([]store.ServerIPHistoryEntry, 0)
	for _, entry := range f.history {
		if entry.ServerID != p.ServerID {
			continue
		}
		if p.OperationID != "" && entry.OperationID != p.OperationID {
			continue
		}
		matched = append(matched, entry)
	}
	// Newest first, mirroring the production sort.
	sort.Slice(matched, func(i, j int) bool {
		return matched[i].ObservedAt.After(matched[j].ObservedAt)
	})
	limit := p.Limit
	if limit <= 0 {
		limit = 50
	}
	start := 0
	if p.PageToken != "" {
		// The fake paging token is just an offset, which is enough to prove the
		// handler forwards paging and returns next_page_token.
		if _, err := fmt.Sscan(p.PageToken, &start); err != nil {
			return nil, "", errors.New("invalid page_token")
		}
	}
	if start >= len(matched) {
		return nil, "", nil
	}
	end := start + int(limit)
	if end > len(matched) {
		end = len(matched)
	}
	next := ""
	if end < len(matched) {
		next = fmt.Sprint(end)
	}
	return matched[start:end], next, nil
}

func (f *ipHistoryTestStore) FindDueServerIPTrackers(context.Context, time.Time, int64) ([]store.ServerIPTracker, error) {
	return nil, nil
}

func (f *ipHistoryTestStore) TryClaimServerIPTrackerLease(_ context.Context, p store.ServerIPTrackerClaimParams) (store.ServerIPTracker, error) {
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

func (f *ipHistoryTestStore) CommitServerIPObservation(_ context.Context, c store.ServerIPObservationCommit) (store.ServerIPObservationResult, error) {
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
	next.UpdatedAt = c.Now
	if !c.Success {
		// A failed observation never touches the last valid addresses.
		next.Health = store.ServerIPObservationHealthError
		next.ConsecutiveFailures = existing.ConsecutiveFailures + 1
		next.LastError = c.ErrorSummary
		next.LeaseOwner = ""
		next.LeaseExpiresAt = nil
		next.Version++
		f.trackers[c.ServerID] = next
		return store.ServerIPObservationResult{Tracker: next}, nil
	}
	changed := !sameStrings(existing.IPv4Addresses, c.IPv4) || !sameStrings(existing.IPv6Addresses, c.IPv6)
	next.IPv4Addresses = c.IPv4
	next.IPv6Addresses = c.IPv6
	next.Health = store.ServerIPObservationHealthHealthy
	next.ConsecutiveFailures = 0
	next.LastError = ""
	next.LastSuccessAt = c.Now
	next.LastTTLSeconds = c.TTLSeconds
	next.LeaseOwner = ""
	next.LeaseExpiresAt = nil
	next.Version++
	f.trackers[c.ServerID] = next
	result := store.ServerIPObservationResult{Tracker: next}
	if changed {
		entry := store.ServerIPHistoryEntry{
			ID:           "siph_" + fmt.Sprint(len(f.history)+1),
			ServerID:     existing.ServerID,
			DDNSHost:     existing.DDNSHost,
			PreviousIPv4: existing.IPv4Addresses,
			PreviousIPv6: existing.IPv6Addresses,
			CurrentIPv4:  c.IPv4,
			CurrentIPv6:  c.IPv6,
			TTLSeconds:   c.TTLSeconds,
			ObservedAt:   c.Now,
			ChangeSource: store.ChangeSourceUnknown,
		}
		f.history = append(f.history, entry)
		result.Changed = true
		result.HistoryEntry = &entry
	}
	return result, nil
}

func (f *ipHistoryTestStore) ListServerIPRefreshGrants(context.Context) ([]store.ServerIPRefreshGrant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.ServerIPRefreshGrant, 0, len(f.grants))
	for _, grant := range f.grants {
		out = append(out, grant)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].McpTokenID < out[j].McpTokenID })
	return out, nil
}

func (f *ipHistoryTestStore) GrantServerIPRefresh(_ context.Context, mcpTokenID, grantedBy string) (store.ServerIPRefreshGrant, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	token, ok := f.tokens[mcpTokenID]
	if !ok {
		return store.ServerIPRefreshGrant{}, store.ErrMcpTokenNotFound
	}
	grant, ok := f.grants[mcpTokenID]
	if !ok {
		grant = store.ServerIPRefreshGrant{
			McpTokenID: mcpTokenID, GrantedBy: grantedBy, CreatedAt: time.Now().UTC(),
		}
	}
	grant.McpTokenName = token.Name
	f.grants[mcpTokenID] = grant
	return grant, nil
}

func (f *ipHistoryTestStore) RevokeServerIPRefresh(_ context.Context, mcpTokenID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.grants[mcpTokenID]; !ok {
		return mongo.ErrNoDocuments
	}
	delete(f.grants, mcpTokenID)
	return nil
}

func (f *ipHistoryTestStore) HasServerIPRefreshGrant(_ context.Context, mcpTokenID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.grants[mcpTokenID]
	return ok, nil
}

func (f *ipHistoryTestStore) DeleteExpiredServerIPHistory(context.Context, time.Time) (int64, error) {
	return 0, nil
}

// --- helpers ---

func sameStrings(a, b []string) bool {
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

// scriptedResolver returns one scripted answer, or a failure, per lookup.
type scriptedResolver struct {
	mu    sync.Mutex
	obs   iphistory.DNSObservation
	err   error
	calls int
}

func (r *scriptedResolver) Lookup(context.Context, string) (iphistory.DNSObservation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return r.obs, r.err
}

func (r *scriptedResolver) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

var (
	_ store.Store                = (*ipHistoryTestStore)(nil)
	_ store.ServerIPHistoryStore = (*ipHistoryTestStore)(nil)
	_ iphistory.DNSResolver      = (*scriptedResolver)(nil)
)
