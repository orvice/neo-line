package store

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestNormalizeDDNSHost(t *testing.T) {
	valid := map[string]string{
		"example.com":               "example.com",
		"DDNS.Example.COM":          "ddns.example.com",
		"host.example.com.":         "host.example.com",
		"  spaced.example.com  ":    "spaced.example.com",
		"my-host.sub.example.com":   "my-host.sub.example.com",
		"a1.b2.example.com":         "a1.b2.example.com",
		"123.example.com":           "123.example.com",
		"xn--fiqs8s.example.com":    "xn--fiqs8s.example.com",
		"host-with-365d.example.io": "host-with-365d.example.io",
	}
	for in, want := range valid {
		t.Run("valid/"+in, func(t *testing.T) {
			got, err := NormalizeDDNSHost(in)
			if err != nil {
				t.Fatalf("NormalizeDDNSHost(%q) error: %v", in, err)
			}
			if got != want {
				t.Fatalf("NormalizeDDNSHost(%q) = %q, want %q", in, got, want)
			}
		})
	}

	invalid := map[string]string{
		"empty string":          "",
		"whitespace only":       "   ",
		"bare ipv4":             "192.0.2.10",
		"bare ipv4 with spaces": " 198.51.100.7 ",
		"bare ipv6":             "2001:db8::1",
		"bracketed ipv6":        "[2001:db8::1]",
		"ipv4 in brackets":      "[192.0.2.10]",
		"single label":          "localhost",
		"trailing dot only":     ".",
		"empty label":           "host..example.com",
		"leading hyphen label":  "-host.example.com",
		"trailing hyphen label": "host-.example.com",
		"underscore":            "host_name.example.com",
		"space inside":          "bad host.example.com",
		"slash":                 "http://example.com",
		"port suffix":           "example.com:80",
		"at sign":               "user@example.com",
		"unicode":               "例子.example.com",
	}
	for name, in := range invalid {
		t.Run("invalid/"+name, func(t *testing.T) {
			if got, err := NormalizeDDNSHost(in); err == nil {
				t.Fatalf("NormalizeDDNSHost(%q) = %q, want error", in, got)
			} else if !errors.Is(err, ErrInvalidDDNSHost) {
				t.Fatalf("NormalizeDDNSHost(%q) error = %v, want ErrInvalidDDNSHost", in, err)
			}
		})
	}
}

func TestNormalizeServerIPAddressSet(t *testing.T) {
	t.Run("ipv4 sorted deduplicated", func(t *testing.T) {
		got, err := normalizeServerIPAddressSet([]string{"192.0.2.20", "192.0.2.10", "192.0.2.20", " 192.0.2.10 "}, true)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"192.0.2.10", "192.0.2.20"}
		if !sameServerIPAddressSet(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("ipv6 sorted deduplicated", func(t *testing.T) {
		got, err := normalizeServerIPAddressSet([]string{"2001:db8::2", "2001:db8::1", "2001:db8::2"}, false)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"2001:db8::1", "2001:db8::2"}
		if !sameServerIPAddressSet(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("wrong family rejected", func(t *testing.T) {
		if _, err := normalizeServerIPAddressSet([]string{"2001:db8::1"}, true); !errors.Is(err, ErrInvalidServerIPAddress) {
			t.Fatalf("err = %v, want ErrInvalidServerIPAddress", err)
		}
		if _, err := normalizeServerIPAddressSet([]string{"192.0.2.10"}, false); !errors.Is(err, ErrInvalidServerIPAddress) {
			t.Fatalf("err = %v, want ErrInvalidServerIPAddress", err)
		}
	})

	t.Run("garbage rejected", func(t *testing.T) {
		if _, err := normalizeServerIPAddressSet([]string{"not-an-ip"}, true); !errors.Is(err, ErrInvalidServerIPAddress) {
			t.Fatalf("err = %v, want ErrInvalidServerIPAddress", err)
		}
	})

	t.Run("empty stays empty", func(t *testing.T) {
		got, err := normalizeServerIPAddressSet(nil, true)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("got %v, want empty", got)
		}
	})
}

func TestNormalizeServerIPTrackerUpsert(t *testing.T) {
	t.Run("defaults interval", func(t *testing.T) {
		got, err := normalizeServerIPTrackerUpsert(ServerIPTrackerUpsert{ServerID: "srv_1", DDNSHost: "Example.COM"})
		if err != nil {
			t.Fatal(err)
		}
		if got.IntervalSeconds != DefaultServerIPIntervalSeconds {
			t.Fatalf("IntervalSeconds = %d, want %d", got.IntervalSeconds, DefaultServerIPIntervalSeconds)
		}
		if got.DDNSHost != "example.com" {
			t.Fatalf("DDNSHost = %q, want example.com", got.DDNSHost)
		}
	})

	t.Run("interval bounds", func(t *testing.T) {
		for _, interval := range []uint32{1, MinServerIPIntervalSeconds - 1, MaxServerIPIntervalSeconds + 1} {
			_, err := normalizeServerIPTrackerUpsert(ServerIPTrackerUpsert{
				ServerID: "srv_1", DDNSHost: "example.com", IntervalSeconds: interval,
			})
			if !errors.Is(err, ErrInvalidServerIPInterval) {
				t.Fatalf("interval %d: err = %v, want ErrInvalidServerIPInterval", interval, err)
			}
		}
		for _, interval := range []uint32{MinServerIPIntervalSeconds, 300, MaxServerIPIntervalSeconds} {
			if _, err := normalizeServerIPTrackerUpsert(ServerIPTrackerUpsert{
				ServerID: "srv_1", DDNSHost: "example.com", IntervalSeconds: interval,
			}); err != nil {
				t.Fatalf("interval %d: unexpected error %v", interval, err)
			}
		}
	})

	t.Run("server id required", func(t *testing.T) {
		_, err := normalizeServerIPTrackerUpsert(ServerIPTrackerUpsert{DDNSHost: "example.com"})
		if !errors.Is(err, ErrInvalidServerIDs) {
			t.Fatalf("err = %v, want ErrInvalidServerIDs", err)
		}
	})

	t.Run("ip literal rejected", func(t *testing.T) {
		_, err := normalizeServerIPTrackerUpsert(ServerIPTrackerUpsert{ServerID: "srv_1", DDNSHost: "192.0.2.10"})
		if !errors.Is(err, ErrInvalidDDNSHost) {
			t.Fatalf("err = %v, want ErrInvalidDDNSHost", err)
		}
	})
}

func TestResolveIPHistoryRetentionDays(t *testing.T) {
	if DefaultIPHistoryRetentionDays != 365 {
		t.Fatalf("DefaultIPHistoryRetentionDays = %d, want 365", DefaultIPHistoryRetentionDays)
	}
	cases := map[int]int{
		0:    DefaultIPHistoryRetentionDays,
		-1:   DefaultIPHistoryRetentionDays,
		1:    1,
		90:   90,
		365:  365,
		3650: 3650,
	}
	for in, want := range cases {
		if got := ResolveIPHistoryRetentionDays(in); got != want {
			t.Fatalf("ResolveIPHistoryRetentionDays(%d) = %d, want %d", in, got, want)
		}
	}
}

func TestServerIPHistoryTTLIndexSpec(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	t.Run("default is 365 days", func(t *testing.T) {
		model := serverIPHistoryTTLIndexModel(0)
		opts := resolvedIndexOptions(t, model)
		if opts.ExpireAfterSeconds == nil {
			t.Fatal("TTL index has no expireAfterSeconds")
		}
		want := int32(365 * 24 * 60 * 60)
		if got := *opts.ExpireAfterSeconds; got != want {
			t.Fatalf("expireAfterSeconds = %d, want %d", got, want)
		}
		if opts.Name == nil || *opts.Name != serverIPHistoryTTLIndexName {
			t.Fatalf("index name = %v, want %q", opts.Name, serverIPHistoryTTLIndexName)
		}
		if !indexHasSingleKey(keysDocument(t, model), "observed_at") {
			t.Fatalf("TTL index must be a single-key index on observed_at")
		}
	})

	t.Run("custom retention days", func(t *testing.T) {
		for _, days := range []int{30, 90, 180, 730} {
			opts := resolvedIndexOptions(t, serverIPHistoryTTLIndexModel(days))
			want := int32(days * 24 * 60 * 60)
			if got := *opts.ExpireAfterSeconds; got != want {
				t.Fatalf("days %d: expireAfterSeconds = %d, want %d", days, got, want)
			}
		}
	})

	t.Run("cutoff matches retention window", func(t *testing.T) {
		if got, want := ServerIPHistoryRetentionCutoff(now, 0), now.Add(-365*24*time.Hour); !got.Equal(want) {
			t.Fatalf("default cutoff = %v, want %v", got, want)
		}
		if got, want := ServerIPHistoryRetentionCutoff(now, 30), now.Add(-30*24*time.Hour); !got.Equal(want) {
			t.Fatalf("30-day cutoff = %v, want %v", got, want)
		}
	})
}

// keysDocument renders an index model's key specification as BSON so it can be
// checked with indexHasSingleKey, the same parser used on live server specs.
func keysDocument(t *testing.T, model mongo.IndexModel) bson.Raw {
	t.Helper()
	raw, err := bson.Marshal(model.Keys)
	if err != nil {
		t.Fatalf("marshal keys: %v", err)
	}
	return raw
}

// resolvedIndexOptions flattens an IndexOptionsBuilder into the concrete
// options it would send to MongoDB, so tests can assert the TTL window and name
// instead of trusting the builder call.
func resolvedIndexOptions(t *testing.T, model mongo.IndexModel) options.IndexOptions {
	t.Helper()
	if model.Options == nil {
		t.Fatal("index model has no options")
	}
	var out options.IndexOptions
	for _, apply := range model.Options.List() {
		if err := apply(&out); err != nil {
			t.Fatalf("apply index option: %v", err)
		}
	}
	return out
}

func TestNextServerIPTrackerFirstObservationEstablishesBaseline(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	existing := ServerIPTracker{ServerID: "srv_1", DDNSHost: "ddns.example.com", Health: ServerIPObservationHealthUnknown}

	next, entry, err := nextServerIPTracker(existing, ServerIPObservationCommit{
		ServerID: "srv_1", Success: true, Now: now, TTLSeconds: 120,
		IPv4: []string{"192.0.2.20", "192.0.2.10"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if entry == nil {
		t.Fatal("first observation must record a history entry")
	}
	if !sameServerIPAddressSet(next.IPv4Addresses, []string{"192.0.2.10", "192.0.2.20"}) {
		t.Fatalf("ipv4 = %v", next.IPv4Addresses)
	}
	if next.Health != ServerIPObservationHealthHealthy {
		t.Fatalf("health = %q", next.Health)
	}
	if next.LastTTLSeconds != 120 {
		t.Fatalf("ttl = %d", next.LastTTLSeconds)
	}
	if entry.ChangeSource != ChangeSourceUnknown {
		t.Fatalf("change_source = %q, want %q", entry.ChangeSource, ChangeSourceUnknown)
	}
	if entry.OperationID != "" {
		t.Fatalf("operation_id = %q, want empty", entry.OperationID)
	}
	if len(entry.PreviousIPv4) != 0 || len(entry.PreviousIPv6) != 0 {
		t.Fatalf("first entry must have empty previous sets, got %v / %v", entry.PreviousIPv4, entry.PreviousIPv6)
	}
}

func TestNextServerIPTrackerUnorderedDuplicateSampleIsNotAChange(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	existing := ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "ddns.example.com",
		IPv4Addresses:  []string{"192.0.2.10", "192.0.2.20"},
		IPv6Addresses:  []string{"2001:db8::1"},
		Health:         ServerIPObservationHealthHealthy,
		LastSuccessAt:  now.Add(-5 * time.Minute),
		LastTTLSeconds: 60,
	}

	next, entry, err := nextServerIPTracker(existing, ServerIPObservationCommit{
		ServerID: "srv_1", Success: true, Now: now, TTLSeconds: 300,
		// Same set, reversed order, with a duplicate.
		IPv4: []string{"192.0.2.20", "192.0.2.10", "192.0.2.20"},
		IPv6: []string{"2001:db8::1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if entry != nil {
		t.Fatalf("repeated identical sample must not record history, got %+v", entry)
	}
	if !next.LastObservedAt.Equal(now) {
		t.Fatalf("last_observed_at = %v, want %v", next.LastObservedAt, now)
	}
	if next.LastTTLSeconds != 300 {
		t.Fatalf("last_ttl_seconds = %d, want 300", next.LastTTLSeconds)
	}
	if next.ConsecutiveFailures != 0 {
		t.Fatalf("consecutive_failures = %d, want 0", next.ConsecutiveFailures)
	}
}

func TestNextServerIPTrackerActualChangeRecordsHistory(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	existing := ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "ddns.example.com",
		IPv4Addresses: []string{"192.0.2.10"},
		Health:        ServerIPObservationHealthHealthy,
	}

	_, entry, err := nextServerIPTracker(existing, ServerIPObservationCommit{
		ServerID: "srv_1", Success: true, Now: now, TTLSeconds: 60,
		IPv4: []string{"192.0.2.11"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if entry == nil {
		t.Fatal("changed set must record history")
	}
	if !sameServerIPAddressSet(entry.PreviousIPv4, []string{"192.0.2.10"}) {
		t.Fatalf("previous = %v", entry.PreviousIPv4)
	}
	if !sameServerIPAddressSet(entry.CurrentIPv4, []string{"192.0.2.11"}) {
		t.Fatalf("current = %v", entry.CurrentIPv4)
	}
}

func TestNextServerIPTrackerFailureKeepsLastValidAddresses(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	lastSuccess := now.Add(-10 * time.Minute)
	existing := ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "ddns.example.com",
		IPv4Addresses:       []string{"192.0.2.10"},
		IPv6Addresses:       []string{"2001:db8::1"},
		Health:              ServerIPObservationHealthHealthy,
		LastSuccessAt:       lastSuccess,
		LastTTLSeconds:      120,
		ConsecutiveFailures: 1,
	}

	next, entry, err := nextServerIPTracker(existing, ServerIPObservationCommit{
		ServerID: "srv_1", Success: false, Now: now, ErrorSummary: "  SERVFAIL  ",
	})
	if err != nil {
		t.Fatal(err)
	}
	if entry != nil {
		t.Fatalf("failed observation must not record history, got %+v", entry)
	}
	if !sameServerIPAddressSet(next.IPv4Addresses, existing.IPv4Addresses) {
		t.Fatalf("ipv4 overwritten by failure: %v", next.IPv4Addresses)
	}
	if !sameServerIPAddressSet(next.IPv6Addresses, existing.IPv6Addresses) {
		t.Fatalf("ipv6 overwritten by failure: %v", next.IPv6Addresses)
	}
	if !next.LastSuccessAt.Equal(lastSuccess) {
		t.Fatalf("last_success_at changed by failure: %v", next.LastSuccessAt)
	}
	if next.LastTTLSeconds != 120 {
		t.Fatalf("last_ttl_seconds changed by failure: %d", next.LastTTLSeconds)
	}
	if next.Health != ServerIPObservationHealthError {
		t.Fatalf("health = %q, want %q", next.Health, ServerIPObservationHealthError)
	}
	if next.ConsecutiveFailures != 2 {
		t.Fatalf("consecutive_failures = %d, want 2", next.ConsecutiveFailures)
	}
	if next.LastError != "SERVFAIL" {
		t.Fatalf("last_error = %q, want SERVFAIL", next.LastError)
	}
}

func TestNextServerIPTrackerFailureOnFirstObservation(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	existing := ServerIPTracker{ServerID: "srv_1", DDNSHost: "ddns.example.com", Health: ServerIPObservationHealthUnknown}

	next, entry, err := nextServerIPTracker(existing, ServerIPObservationCommit{
		ServerID: "srv_1", Success: false, Now: now, ErrorSummary: "NXDOMAIN",
	})
	if err != nil {
		t.Fatal(err)
	}
	if entry != nil {
		t.Fatal("failure must not record history")
	}
	if next.HasLastValidAddresses() {
		t.Fatalf("unexpected addresses %v / %v", next.IPv4Addresses, next.IPv6Addresses)
	}
	if next.Health != ServerIPObservationHealthError || next.ConsecutiveFailures != 1 {
		t.Fatalf("health = %q failures = %d", next.Health, next.ConsecutiveFailures)
	}
}

func TestNextServerIPTrackerSuccessClearsFailureState(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	existing := ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "ddns.example.com",
		IPv4Addresses:       []string{"192.0.2.10"},
		Health:              ServerIPObservationHealthError,
		ConsecutiveFailures: 3,
		LastError:           "timeout",
	}

	next, entry, err := nextServerIPTracker(existing, ServerIPObservationCommit{
		ServerID: "srv_1", Success: true, Now: now, IPv4: []string{"192.0.2.10"}, TTLSeconds: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	if entry != nil {
		t.Fatalf("recovered identical set is not a change, got %+v", entry)
	}
	if next.Health != ServerIPObservationHealthHealthy {
		t.Fatalf("health = %q", next.Health)
	}
	if next.ConsecutiveFailures != 0 || next.LastError != "" {
		t.Fatalf("failure state not cleared: %d / %q", next.ConsecutiveFailures, next.LastError)
	}
	if !next.LastSuccessAt.Equal(now) {
		t.Fatalf("last_success_at = %v", next.LastSuccessAt)
	}
}

func TestNextServerIPTrackerRejectsEmptyAndMalformedSuccess(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	existing := ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "ddns.example.com", IPv4Addresses: []string{"192.0.2.10"},
	}

	if _, _, err := nextServerIPTracker(existing, ServerIPObservationCommit{Success: true, Now: now}); !errors.Is(err, ErrServerIPObservationEmpty) {
		t.Fatalf("empty success err = %v, want ErrServerIPObservationEmpty", err)
	}
	if _, _, err := nextServerIPTracker(existing, ServerIPObservationCommit{
		Success: true, Now: now, IPv4: []string{"not-an-ip"},
	}); !errors.Is(err, ErrInvalidServerIPAddress) {
		t.Fatalf("malformed success err = %v, want ErrInvalidServerIPAddress", err)
	}
}

func TestServerIPTrackerClaimable(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	activeLease := now.Add(time.Minute)
	expiredLease := now.Add(-time.Minute)
	base := ServerIPTracker{ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true}

	cases := []struct {
		name        string
		tracker     ServerIPTracker
		forceManual bool
		want        bool
	}{
		{name: "due and idle", tracker: base, want: true},
		{name: "not yet due", tracker: withNextSample(base, now.Add(time.Minute)), want: false},
		{name: "not yet due manual", tracker: withNextSample(base, now.Add(time.Minute)), forceManual: true, want: true},
		{name: "disabled", tracker: withEnabled(base, false), want: false},
		{name: "disabled manual", tracker: withEnabled(base, false), forceManual: true, want: true},
		{name: "lease held", tracker: withLease(base, "replica-a", &activeLease), want: false},
		{name: "lease held manual", tracker: withLease(base, "replica-a", &activeLease), forceManual: true, want: false},
		{name: "lease expired", tracker: withLease(base, "replica-a", &expiredLease), want: true},
		{name: "lease expired manual", tracker: withLease(base, "replica-a", &expiredLease), forceManual: true, want: true},
		{name: "no ddns host", tracker: ServerIPTracker{ServerID: "srv_1", Enabled: true}, want: false},
		{name: "no server id", tracker: ServerIPTracker{DDNSHost: "ddns.example.com", Enabled: true}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := serverIPTrackerClaimable(tc.tracker, now, tc.forceManual); got != tc.want {
				t.Fatalf("claimable = %v, want %v", got, tc.want)
			}
		})
	}
}

func withNextSample(t ServerIPTracker, at time.Time) ServerIPTracker {
	t.NextSampleAt = at
	return t
}

func withEnabled(t ServerIPTracker, enabled bool) ServerIPTracker {
	t.Enabled = enabled
	return t
}

func withLease(t ServerIPTracker, owner string, expires *time.Time) ServerIPTracker {
	t.LeaseOwner = owner
	t.LeaseExpiresAt = expires
	return t
}

// memoryIPTrackerStore is an in-memory implementation of the DDNS tracking
// primitives with the same atomic semantics as the MongoDB pipeline: lease
// claims are exclusive per Server and a commit only succeeds for the current
// lease owner and version. It lets the concurrency and failure rules be tested
// without a MongoDB instance.
type memoryIPTrackerStore struct {
	mu       sync.Mutex
	trackers map[string]ServerIPTracker
	history  []ServerIPHistoryEntry
	servers  map[string]Server
}

func newMemoryIPTrackerStore(servers ...string) *memoryIPTrackerStore {
	st := &memoryIPTrackerStore{
		trackers: make(map[string]ServerIPTracker),
		servers:  make(map[string]Server, len(servers)),
	}
	for _, id := range servers {
		st.servers[id] = Server{ID: id, Name: id}
	}
	return st
}

func (s *memoryIPTrackerStore) upsert(p ServerIPTrackerUpsert) (ServerIPTracker, error) {
	normalized, err := normalizeServerIPTrackerUpsert(p)
	if err != nil {
		return ServerIPTracker{}, err
	}
	if _, ok := s.servers[normalized.ServerID]; !ok {
		return ServerIPTracker{}, errors.New("server not found")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	tracker, ok := s.trackers[normalized.ServerID]
	if !ok {
		tracker = ServerIPTracker{
			ServerID: normalized.ServerID, Health: ServerIPObservationHealthUnknown,
			CreatedAt: now, Version: 1,
		}
	}
	if tracker.DDNSHost != "" && tracker.DDNSHost != normalized.DDNSHost {
		tracker.IPv4Addresses = nil
		tracker.IPv6Addresses = nil
		tracker.Health = ServerIPObservationHealthUnknown
		tracker.ConsecutiveFailures = 0
		tracker.LastError = ""
		tracker.LastSuccessAt = time.Time{}
		tracker.LastObservedAt = time.Time{}
		tracker.LastTTLSeconds = 0
	}
	tracker.DDNSHost = normalized.DDNSHost
	tracker.Enabled = normalized.Enabled
	tracker.IntervalSeconds = normalized.IntervalSeconds
	// Zero means immediately due, so tests can drive any fixed instant.
	tracker.NextSampleAt = time.Time{}
	tracker.UpdatedAt = now
	tracker.Version++
	s.trackers[normalized.ServerID] = tracker
	return tracker, nil
}

func (s *memoryIPTrackerStore) findDue(now time.Time, limit int64) []ServerIPTracker {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		limit = 20
	}
	var out []ServerIPTracker
	for _, tracker := range s.trackers {
		if int64(len(out)) >= limit {
			break
		}
		if serverIPTrackerClaimable(tracker, now, false) {
			out = append(out, tracker)
		}
	}
	return out
}

func (s *memoryIPTrackerStore) claim(p ServerIPTrackerClaimParams) (ServerIPTracker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tracker, ok := s.trackers[p.ServerID]
	if !ok {
		return ServerIPTracker{}, ErrServerIPTrackerLeaseConflict
	}
	if !serverIPTrackerClaimable(tracker, p.Now, p.ForceManual) {
		return ServerIPTracker{}, ErrServerIPTrackerLeaseConflict
	}
	tracker.LeaseOwner = p.Owner
	expires := p.LeaseExpires
	tracker.LeaseExpiresAt = &expires
	tracker.Version++
	tracker.UpdatedAt = p.Now
	s.trackers[p.ServerID] = tracker
	return tracker, nil
}

func (s *memoryIPTrackerStore) commit(c ServerIPObservationCommit) (ServerIPObservationResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.trackers[c.ServerID]
	if !ok {
		return ServerIPObservationResult{}, ErrServerIPTrackerLeaseConflict
	}
	if existing.LeaseOwner != c.LeaseOwner || existing.Version != c.ExpectedVersion {
		return ServerIPObservationResult{}, ErrServerIPTrackerLeaseConflict
	}
	next, entry, err := nextServerIPTracker(existing, c)
	if err != nil {
		return ServerIPObservationResult{}, err
	}
	next.Version++
	next.LeaseOwner = ""
	next.LeaseExpiresAt = nil
	s.trackers[c.ServerID] = next
	result := ServerIPObservationResult{Tracker: next}
	if entry != nil {
		s.history = append(s.history, *entry)
		result.Changed = true
		result.HistoryEntry = entry
	}
	return result, nil
}

func (s *memoryIPTrackerStore) deleteServer(serverID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.trackers, serverID)
	kept := s.history[:0]
	for _, entry := range s.history {
		if entry.ServerID != serverID {
			kept = append(kept, entry)
		}
	}
	s.history = kept
}

func TestMemoryIPTrackerLeaseIsExclusiveAcrossReplicas(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	st := newMemoryIPTrackerStore("srv_1")
	if _, err := st.upsert(ServerIPTrackerUpsert{ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	const replicas = 8
	var wg sync.WaitGroup
	claimed := make(chan ServerIPTracker, replicas)
	for i := 0; i < replicas; i++ {
		wg.Add(1)
		owner := "replica-" + string(rune('a'+i))
		go func(o string) {
			defer wg.Done()
			tracker, err := st.claim(ServerIPTrackerClaimParams{
				ServerID: "srv_1", Owner: o, Now: now, LeaseExpires: now.Add(time.Minute),
			})
			if err == nil {
				claimed <- tracker
			}
		}(owner)
	}
	wg.Wait()
	close(claimed)

	var winners []ServerIPTracker
	for tracker := range claimed {
		winners = append(winners, tracker)
	}
	if len(winners) != 1 {
		t.Fatalf("expected exactly 1 lease winner, got %d", len(winners))
	}
	if winners[0].LeaseOwner == "" {
		t.Fatal("winner has no lease owner")
	}
}

func TestMemoryIPTrackerExpiredLeaseIsReclaimable(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	st := newMemoryIPTrackerStore("srv_1")
	if _, err := st.upsert(ServerIPTrackerUpsert{ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.claim(ServerIPTrackerClaimParams{
		ServerID: "srv_1", Owner: "replica-a", Now: now, LeaseExpires: now.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.claim(ServerIPTrackerClaimParams{
		ServerID: "srv_1", Owner: "replica-b", Now: now.Add(30 * time.Second), LeaseExpires: now.Add(90 * time.Second),
	}); !errors.Is(err, ErrServerIPTrackerLeaseConflict) {
		t.Fatalf("live lease must reject the second replica, err = %v", err)
	}
	if _, err := st.claim(ServerIPTrackerClaimParams{
		ServerID: "srv_1", Owner: "replica-b", Now: now.Add(2 * time.Minute), LeaseExpires: now.Add(3 * time.Minute),
	}); err != nil {
		t.Fatalf("expired lease must be reclaimable: %v", err)
	}
}

func TestMemoryIPTrackerCommitRejectsStaleVersionAndForeignOwner(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	st := newMemoryIPTrackerStore("srv_1")
	if _, err := st.upsert(ServerIPTrackerUpsert{ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	claimed, err := st.claim(ServerIPTrackerClaimParams{
		ServerID: "srv_1", Owner: "replica-a", Now: now, LeaseExpires: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}

	// A different replica cannot commit under replica-a's lease.
	if _, err := st.commit(ServerIPObservationCommit{
		ServerID: "srv_1", LeaseOwner: "replica-b", ExpectedVersion: claimed.Version,
		Now: now, Success: true, IPv4: []string{"192.0.2.10"},
	}); !errors.Is(err, ErrServerIPTrackerLeaseConflict) {
		t.Fatalf("foreign owner err = %v, want ErrServerIPTrackerLeaseConflict", err)
	}
	// A stale version cannot commit even with the right owner.
	if _, err := st.commit(ServerIPObservationCommit{
		ServerID: "srv_1", LeaseOwner: "replica-a", ExpectedVersion: claimed.Version - 1,
		Now: now, Success: true, IPv4: []string{"192.0.2.10"},
	}); !errors.Is(err, ErrServerIPTrackerLeaseConflict) {
		t.Fatalf("stale version err = %v, want ErrServerIPTrackerLeaseConflict", err)
	}
	// The correct pair commits and releases the lease.
	result, err := st.commit(ServerIPObservationCommit{
		ServerID: "srv_1", LeaseOwner: "replica-a", ExpectedVersion: claimed.Version,
		Now: now, Success: true, IPv4: []string{"192.0.2.10"}, TTLSeconds: 60,
	})
	if err != nil {
		t.Fatalf("valid commit: %v", err)
	}
	if !result.Changed {
		t.Fatal("first observation must be recorded")
	}
	if result.Tracker.LeaseOwner != "" || result.Tracker.LeaseExpiresAt != nil {
		t.Fatalf("commit must release the lease, owner = %q", result.Tracker.LeaseOwner)
	}
	// A second commit with the same (now stale) version is rejected, proving a
	// replica cannot write twice from one claim.
	if _, err := st.commit(ServerIPObservationCommit{
		ServerID: "srv_1", LeaseOwner: "replica-a", ExpectedVersion: claimed.Version,
		Now: now, Success: true, IPv4: []string{"192.0.2.11"},
	}); !errors.Is(err, ErrServerIPTrackerLeaseConflict) {
		t.Fatalf("replayed commit err = %v, want ErrServerIPTrackerLeaseConflict", err)
	}
}

func TestMemoryIPTrackerConcurrentSamplingKeepsSingleHistoryRow(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	st := newMemoryIPTrackerStore("srv_1")
	if _, err := st.upsert(ServerIPTrackerUpsert{ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	const replicas = 8
	var wg sync.WaitGroup
	for i := 0; i < replicas; i++ {
		wg.Add(1)
		owner := "replica-" + string(rune('a'+i))
		go func(o string) {
			defer wg.Done()
			claimed, err := st.claim(ServerIPTrackerClaimParams{
				ServerID: "srv_1", Owner: o, Now: now, LeaseExpires: now.Add(time.Minute),
			})
			if err != nil {
				return // lost the lease: another replica is sampling
			}
			_, _ = st.commit(ServerIPObservationCommit{
				ServerID: "srv_1", LeaseOwner: o, ExpectedVersion: claimed.Version,
				Now: now, Success: true, IPv4: []string{"192.0.2.10"}, TTLSeconds: 60,
			})
		}(owner)
	}
	wg.Wait()

	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.history) != 1 {
		t.Fatalf("history rows = %d, want 1", len(st.history))
	}
	tracker := st.trackers["srv_1"]
	if !sameServerIPAddressSet(tracker.IPv4Addresses, []string{"192.0.2.10"}) {
		t.Fatalf("ipv4 = %v", tracker.IPv4Addresses)
	}
}

func TestMemoryIPTrackerFailureDoesNotOverwriteLastValidValue(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	st := newMemoryIPTrackerStore("srv_1")
	if _, err := st.upsert(ServerIPTrackerUpsert{ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	claimAndCommit := func(owner string, at time.Time, commit ServerIPObservationCommit) ServerIPObservationResult {
		t.Helper()
		claimed, err := st.claim(ServerIPTrackerClaimParams{
			ServerID: "srv_1", Owner: owner, Now: at, LeaseExpires: at.Add(time.Minute),
		})
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		commit.ServerID = "srv_1"
		commit.LeaseOwner = owner
		commit.ExpectedVersion = claimed.Version
		commit.Now = at
		result, err := st.commit(commit)
		if err != nil {
			t.Fatalf("commit: %v", err)
		}
		return result
	}

	claimAndCommit("replica-a", now, ServerIPObservationCommit{
		Success: true, IPv4: []string{"192.0.2.10"}, IPv6: []string{"2001:db8::1"}, TTLSeconds: 120,
	})
	failure := claimAndCommit("replica-a", now.Add(5*time.Minute), ServerIPObservationCommit{
		Success: false, ErrorSummary: "timeout",
	})
	if failure.Changed {
		t.Fatal("failure must not record history")
	}
	if !sameServerIPAddressSet(failure.Tracker.IPv4Addresses, []string{"192.0.2.10"}) ||
		!sameServerIPAddressSet(failure.Tracker.IPv6Addresses, []string{"2001:db8::1"}) {
		t.Fatalf("failure overwrote last valid addresses: %v / %v",
			failure.Tracker.IPv4Addresses, failure.Tracker.IPv6Addresses)
	}
	if failure.Tracker.Health != ServerIPObservationHealthError {
		t.Fatalf("health = %q, want Error", failure.Tracker.Health)
	}
	if failure.Tracker.LastTTLSeconds != 120 {
		t.Fatalf("ttl overwritten by failure: %d", failure.Tracker.LastTTLSeconds)
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.history) != 1 {
		t.Fatalf("history rows = %d, want 1", len(st.history))
	}
}

func TestMemoryIPTrackerChangingHostResetsObservation(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	st := newMemoryIPTrackerStore("srv_1")
	if _, err := st.upsert(ServerIPTrackerUpsert{ServerID: "srv_1", DDNSHost: "one.example.com", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	claimed, err := st.claim(ServerIPTrackerClaimParams{
		ServerID: "srv_1", Owner: "replica-a", Now: now, LeaseExpires: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.commit(ServerIPObservationCommit{
		ServerID: "srv_1", LeaseOwner: "replica-a", ExpectedVersion: claimed.Version,
		Now: now, Success: true, IPv4: []string{"192.0.2.10"},
	}); err != nil {
		t.Fatal(err)
	}

	updated, err := st.upsert(ServerIPTrackerUpsert{ServerID: "srv_1", DDNSHost: "two.example.com", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if updated.HasLastValidAddresses() {
		t.Fatalf("changing ddns_host must clear addresses, got %v", updated.IPv4Addresses)
	}
	if updated.Health != ServerIPObservationHealthUnknown {
		t.Fatalf("health = %q, want Unknown", updated.Health)
	}

	// Re-saving the same host keeps the observation.
	if _, err := st.upsert(ServerIPTrackerUpsert{ServerID: "srv_1", DDNSHost: "two.example.com", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	if st.trackers["srv_1"].DDNSHost != "two.example.com" {
		t.Fatalf("host = %q", st.trackers["srv_1"].DDNSHost)
	}
	st.mu.Unlock()
}

func TestMemoryIPTrackerDeleteServerCascades(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	st := newMemoryIPTrackerStore("srv_1", "srv_2")
	for _, id := range []string{"srv_1", "srv_2"} {
		if _, err := st.upsert(ServerIPTrackerUpsert{ServerID: id, DDNSHost: "host-" + strings.ReplaceAll(id, "_", "-") + ".example.com", Enabled: true}); err != nil {
			t.Fatal(err)
		}
		claimed, err := st.claim(ServerIPTrackerClaimParams{
			ServerID: id, Owner: "replica-a", Now: now, LeaseExpires: now.Add(time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.commit(ServerIPObservationCommit{
			ServerID: id, LeaseOwner: "replica-a", ExpectedVersion: claimed.Version,
			Now: now, Success: true, IPv4: []string{"192.0.2.10"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	st.deleteServer("srv_1")

	st.mu.Lock()
	defer st.mu.Unlock()
	if _, ok := st.trackers["srv_1"]; ok {
		t.Fatal("tracker survived server deletion")
	}
	for _, entry := range st.history {
		if entry.ServerID == "srv_1" {
			t.Fatalf("history survived server deletion: %+v", entry)
		}
	}
	if len(st.history) != 1 || st.history[0].ServerID != "srv_2" {
		t.Fatalf("unrelated server history was touched: %+v", st.history)
	}
}

func TestServerIPHistoryRetentionCleanupBoundary(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	cutoff := ServerIPHistoryRetentionCutoff(now, 0)
	entries := []ServerIPHistoryEntry{
		{ID: "old", ObservedAt: cutoff.Add(-time.Second)},
		{ID: "edge", ObservedAt: cutoff},
		{ID: "recent", ObservedAt: now},
	}
	var kept []string
	for _, entry := range entries {
		// Mirror the TTL index and DeleteExpiredServerIPHistory filter: only
		// strictly older rows expire.
		if entry.ObservedAt.Before(cutoff) {
			continue
		}
		kept = append(kept, entry.ID)
	}
	if strings.Join(kept, ",") != "edge,recent" {
		t.Fatalf("kept = %v, want [edge recent]", kept)
	}
}

func TestServerIPHistoryTTLIndexHasSingleObservedAtKey(t *testing.T) {
	model := serverIPHistoryTTLIndexModel(DefaultIPHistoryRetentionDays)
	raw := keysDocument(t, model)
	if !indexHasSingleKey(raw, "observed_at") {
		t.Fatal("TTL index key must be observed_at only")
	}
	var keys bson.D
	if err := bson.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 {
		t.Fatalf("TTL index has %d keys, want 1", len(keys))
	}
}
