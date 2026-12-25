package iphistory

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/orvice/neo-line/internal/store"
)

// fakeResolver is a DNSResolver whose answers are scripted per host. It never
// touches the network, so the whole suite is hermetic.
type fakeResolver struct {
	mu      sync.Mutex
	answers map[string][]fakeAnswer // host -> queued answers
	calls   map[string]int
	// gate blocks every lookup until it is closed, so a test can hold a lease
	// open and race a second attempt against it.
	gate chan struct{}
	// started receives the host of every lookup that has begun.
	started chan string
	// inflight and maxInflight measure concurrent lookups, proving that two
	// observations of one Server never overlap.
	inflight    int
	maxInflight int
}

type fakeAnswer struct {
	obs DNSObservation
	err error
}

func newFakeResolver() *fakeResolver {
	return &fakeResolver{
		answers: make(map[string][]fakeAnswer),
		calls:   make(map[string]int),
		started: make(chan string, 64),
	}
}

// set replaces the answer queue of a host. The last answer repeats forever, so
// a test only scripts the transitions it cares about.
func (r *fakeResolver) set(host string, answers ...fakeAnswer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answers[host] = answers
}

// resolveOK scripts a successful answer for a host.
func (r *fakeResolver) resolveOK(host string, ipv4, ipv6 []string, ttl uint32) {
	r.set(host, fakeAnswer{obs: DNSObservation{IPv4: ipv4, IPv6: ipv6, MinTTLSeconds: ttl}})
}

// resolveSeq scripts a sequence of successful answers, one per lookup.
func (r *fakeResolver) resolveSeq(host string, answers ...DNSObservation) {
	queue := make([]fakeAnswer, 0, len(answers))
	for _, obs := range answers {
		queue = append(queue, fakeAnswer{obs: obs})
	}
	r.set(host, queue...)
}

// resolveErr scripts a failing answer for a host.
func (r *fakeResolver) resolveErr(host string, err error) {
	r.set(host, fakeAnswer{err: err})
}

// callCount reports how many lookups a host received.
func (r *fakeResolver) callCount(host string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[host]
}

func (r *fakeResolver) Lookup(ctx context.Context, host string) (DNSObservation, error) {
	r.mu.Lock()
	r.calls[host]++
	r.inflight++
	if r.inflight > r.maxInflight {
		r.maxInflight = r.inflight
	}
	r.mu.Unlock()

	select {
	case r.started <- host:
	default:
	}
	if r.gate != nil {
		select {
		case <-r.gate:
		case <-ctx.Done():
			r.mu.Lock()
			r.inflight--
			r.mu.Unlock()
			return DNSObservation{}, ctx.Err()
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.inflight--
	queue := r.answers[host]
	if len(queue) == 0 {
		return DNSObservation{}, fmt.Errorf("%w: %s has no scripted answer", ErrDNSLookupFailed, host)
	}
	answer := queue[0]
	if len(queue) > 1 {
		r.answers[host] = queue[1:]
	}
	return answer.obs, answer.err
}

// peakConcurrency reports the largest number of simultaneous lookups observed.
func (r *fakeResolver) peakConcurrency() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.maxInflight
}

// fakeClock is a manually advanced clock.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(at time.Time) *fakeClock { return &fakeClock{now: at} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// fakeTrackerStore is an in-memory Store with the same atomic semantics as the
// MongoDB primitives: a claim is exclusive per Server and a commit only
// succeeds for the current lease owner and version. It lets the engine's
// concurrency and failure rules be tested without a database.
type fakeTrackerStore struct {
	mu       sync.Mutex
	trackers map[string]store.ServerIPTracker
	history  []store.ServerIPHistoryEntry
	// claimErr forces TryClaimServerIPTrackerLease to fail.
	claimErr error
	// commitErr forces CommitServerIPObservation to fail.
	commitErr error
	// findErr forces FindDueServerIPTrackers to fail.
	findErr error
	// purgeErr forces DeleteExpiredServerIPHistory to fail.
	purgeErr error
	// lastPurgeCutoff records the cutoff of the most recent purge call.
	lastPurgeCutoff time.Time
	// commits counts successful commit attempts.
	commits int
	// claimAttempts counts lease claim attempts and claimReached closes once
	// claimTarget attempts have been observed, so a test can wait for a whole
	// burst to reach the claim before releasing a held lookup.
	claimAttempts int
	claimTarget   int
	claimReached  chan struct{}
}

// expectClaims makes claimReached close after n claim attempts.
func (s *fakeTrackerStore) expectClaims(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claimTarget = n
	s.claimReached = make(chan struct{})
}

// claimsDone returns the channel that closes once the expected claims arrived.
func (s *fakeTrackerStore) claimsDone() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.claimReached
}

func newFakeTrackerStore() *fakeTrackerStore {
	return &fakeTrackerStore{trackers: make(map[string]store.ServerIPTracker)}
}

// put installs a tracker as the store would hold it.
func (s *fakeTrackerStore) put(t store.ServerIPTracker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.Health == "" {
		t.Health = store.ServerIPObservationHealthUnknown
	}
	s.trackers[t.ServerID] = t
}

func (s *fakeTrackerStore) GetServerIPTracker(_ context.Context, serverID string) (store.ServerIPTracker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tracker, ok := s.trackers[serverID]
	if !ok {
		return store.ServerIPTracker{}, mongo.ErrNoDocuments
	}
	return tracker, nil
}

func (s *fakeTrackerStore) FindDueServerIPTrackers(_ context.Context, now time.Time, limit int64) ([]store.ServerIPTracker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.findErr != nil {
		return nil, s.findErr
	}
	if limit <= 0 {
		limit = 20
	}
	out := make([]store.ServerIPTracker, 0, len(s.trackers))
	for _, tracker := range s.trackers {
		if int64(len(out)) >= limit {
			break
		}
		if !tracker.Enabled || tracker.DDNSHost == "" {
			continue
		}
		if !tracker.NextSampleAt.IsZero() && tracker.NextSampleAt.After(now) {
			continue
		}
		if tracker.LeaseOwner != "" && tracker.LeaseExpiresAt != nil && tracker.LeaseExpiresAt.After(now) {
			continue
		}
		out = append(out, tracker)
	}
	return out, nil
}

func (s *fakeTrackerStore) TryClaimServerIPTrackerLease(_ context.Context, p store.ServerIPTrackerClaimParams) (store.ServerIPTracker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claimAttempts++
	if s.claimReached != nil && s.claimAttempts == s.claimTarget {
		close(s.claimReached)
	}
	if s.claimErr != nil {
		return store.ServerIPTracker{}, s.claimErr
	}
	tracker, ok := s.trackers[p.ServerID]
	if !ok || tracker.DDNSHost == "" {
		return store.ServerIPTracker{}, store.ErrServerIPTrackerLeaseConflict
	}
	if !p.ForceManual {
		if !tracker.Enabled {
			return store.ServerIPTracker{}, store.ErrServerIPTrackerLeaseConflict
		}
		if !tracker.NextSampleAt.IsZero() && tracker.NextSampleAt.After(p.Now) {
			return store.ServerIPTracker{}, store.ErrServerIPTrackerLeaseConflict
		}
	}
	if tracker.LeaseOwner != "" && tracker.LeaseExpiresAt != nil && tracker.LeaseExpiresAt.After(p.Now) {
		return store.ServerIPTracker{}, store.ErrServerIPTrackerLeaseConflict
	}
	tracker.LeaseOwner = p.Owner
	expires := p.LeaseExpires
	tracker.LeaseExpiresAt = &expires
	tracker.Version++
	tracker.UpdatedAt = p.Now
	s.trackers[p.ServerID] = tracker
	return tracker, nil
}

func (s *fakeTrackerStore) CommitServerIPObservation(_ context.Context, c store.ServerIPObservationCommit) (store.ServerIPObservationResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commits++
	if s.commitErr != nil {
		return store.ServerIPObservationResult{}, s.commitErr
	}
	existing, ok := s.trackers[c.ServerID]
	if !ok {
		return store.ServerIPObservationResult{}, store.ErrServerIPTrackerLeaseConflict
	}
	if existing.LeaseOwner != c.LeaseOwner || existing.Version != c.ExpectedVersion {
		return store.ServerIPObservationResult{}, store.ErrServerIPTrackerLeaseConflict
	}
	next, entry, err := nextTracker(existing, c)
	if err != nil {
		return store.ServerIPObservationResult{}, err
	}
	next.Version++
	next.LeaseOwner = ""
	next.LeaseExpiresAt = nil
	s.trackers[c.ServerID] = next
	result := store.ServerIPObservationResult{Tracker: next}
	if entry != nil {
		s.history = append(s.history, *entry)
		result.Changed = true
		result.HistoryEntry = entry
	}
	return result, nil
}

// nextTracker mirrors store's unexported observation state machine so the fake
// store behaves exactly like MongoDB. It is intentionally a re-implementation:
// the engine package must not depend on store internals.
func nextTracker(existing store.ServerIPTracker, c store.ServerIPObservationCommit) (store.ServerIPTracker, *store.ServerIPHistoryEntry, error) {
	next := existing
	next.LastObservedAt = c.Now
	next.NextSampleAt = c.NextSampleAt
	next.UpdatedAt = c.Now

	if !c.Success {
		next.Health = store.ServerIPObservationHealthError
		next.ConsecutiveFailures = existing.ConsecutiveFailures + 1
		next.LastError = c.ErrorSummary
		return next, nil, nil
	}

	ipv4 := canonicalSet(c.IPv4, true)
	ipv6 := canonicalSet(c.IPv6, false)
	if len(ipv4) == 0 && len(ipv6) == 0 {
		return store.ServerIPTracker{}, nil, store.ErrServerIPObservationEmpty
	}
	changed := !slices.Equal(existing.IPv4Addresses, ipv4) || !slices.Equal(existing.IPv6Addresses, ipv6)

	next.IPv4Addresses = ipv4
	next.IPv6Addresses = ipv6
	next.Health = store.ServerIPObservationHealthHealthy
	next.ConsecutiveFailures = 0
	next.LastError = ""
	next.LastSuccessAt = c.Now
	next.LastTTLSeconds = c.TTLSeconds
	if !changed {
		return next, nil, nil
	}
	return next, &store.ServerIPHistoryEntry{
		ID:           fmt.Sprintf("siph_fake_%d", c.Now.UnixNano()),
		ServerID:     existing.ServerID,
		DDNSHost:     existing.DDNSHost,
		PreviousIPv4: slices.Clone(existing.IPv4Addresses),
		PreviousIPv6: slices.Clone(existing.IPv6Addresses),
		CurrentIPv4:  slices.Clone(ipv4),
		CurrentIPv6:  slices.Clone(ipv6),
		TTLSeconds:   c.TTLSeconds,
		ObservedAt:   c.Now,
		ChangeSource: store.ChangeSourceUnknown,
	}, nil
}

// canonicalSet validates, deduplicates and sorts one address family.
func canonicalSet(addresses []string, wantIPv4 bool) []string {
	seen := make(map[string]struct{}, len(addresses))
	out := make([]string, 0, len(addresses))
	for _, raw := range addresses {
		addr, err := netip.ParseAddr(raw)
		if err != nil || addr.Is4() != wantIPv4 {
			continue
		}
		text := addr.String()
		if _, ok := seen[text]; ok {
			continue
		}
		seen[text] = struct{}{}
		out = append(out, text)
	}
	slices.Sort(out)
	return out
}

// historyLen reports how many history rows the store holds.
func (s *fakeTrackerStore) historyLen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.history)
}

// historyRows returns a copy of the recorded history.
func (s *fakeTrackerStore) historyRows() []store.ServerIPHistoryEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.history)
}

// tracker returns the stored tracker.
func (s *fakeTrackerStore) tracker(serverID string) store.ServerIPTracker {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trackers[serverID]
}

// commitCount reports how many commit attempts the store saw.
func (s *fakeTrackerStore) commitCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commits
}

// DeleteExpiredServerIPHistory removes rows strictly older than cutoff, exactly
// like the MongoDB primitive, and reports how many it removed.
func (s *fakeTrackerStore) DeleteExpiredServerIPHistory(_ context.Context, cutoff time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.purgeErr != nil {
		return 0, s.purgeErr
	}
	kept := make([]store.ServerIPHistoryEntry, 0, len(s.history))
	var removed int64
	for _, entry := range s.history {
		if entry.ObservedAt.Before(cutoff) {
			removed++
			continue
		}
		kept = append(kept, entry)
	}
	s.history = kept
	s.lastPurgeCutoff = cutoff
	return removed, nil
}

// purgeCutoff reports the cutoff of the most recent purge call.
func (s *fakeTrackerStore) purgeCutoff() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPurgeCutoff
}

var _ Store = (*fakeTrackerStore)(nil)
var _ DNSResolver = (*fakeResolver)(nil)
var _ Clock = (*fakeClock)(nil)

// errLookupFailure is the canonical scripted resolver failure.
var errLookupFailure = fmt.Errorf("%w: i/o timeout", ErrDNSLookupFailed)

// newTestManager builds a manager over the fakes with a deterministic identity.
func newTestManager(st Store, resolver DNSResolver, clock Clock) *Manager {
	m := NewManager(st, resolver, Config{})
	m.SetClock(clock)
	m.SetReplicaID("replica-test")
	return m
}

// claimForTest marks the manager as running so its poll path may claim leases.
// Production flips this inside StartBackground; direct poll tests need it set.
func claimForTest(m *Manager) {
	m.claiming.Store(true)
}

// mustPutTracker installs an enabled tracker with a due sample time.
func mustPutTracker(st *fakeTrackerStore, serverID, host string) store.ServerIPTracker {
	tracker := store.ServerIPTracker{
		ServerID:        serverID,
		DDNSHost:        host,
		Enabled:         true,
		IntervalSeconds: 300,
		Health:          store.ServerIPObservationHealthUnknown,
		Version:         1,
	}
	st.put(tracker)
	return tracker
}

// errFakeCommit forces a commit failure in tests.
var errFakeCommit = errors.New("fake commit failure")
