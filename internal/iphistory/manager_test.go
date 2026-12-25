package iphistory

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/store"
)

// fixedNow is the reference instant of the observation tests.
var fixedNow = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// sameSet compares two address sets treating nil and empty as equal, because a
// tracker stores no key for an empty family.
func sameSet(a, b []string) bool {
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

// refresh runs one manual refresh and fails the test on error.
func refresh(t *testing.T, m *Manager, serverID string) store.ServerIPObservationResult {
	t.Helper()
	result, err := m.RefreshServerIP(context.Background(), serverID)
	if err != nil {
		t.Fatalf("RefreshServerIP(%q): %v", serverID, err)
	}
	return result
}

// refreshErr runs one manual refresh and returns its error.
func refreshErr(m *Manager, serverID string) error {
	_, err := m.RefreshServerIP(context.Background(), serverID)
	return err
}

// TestObservationFirstSuccessEstablishesBaseline covers scenario 1 and 3: the
// first successful observation records a history row with no previous set and
// change_source UNKNOWN.
func TestObservationFirstSuccessEstablishesBaseline(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, []string{"2001:db8::1"}, 120)
	clock := newFakeClock(fixedNow)
	m := newTestManager(st, resolver, clock)

	result := refresh(t, m, "srv_1")

	if !result.Changed {
		t.Fatal("the first observation must record a history entry")
	}
	if result.HistoryEntry == nil {
		t.Fatal("history entry missing")
	}
	if len(result.HistoryEntry.PreviousIPv4) != 0 || len(result.HistoryEntry.PreviousIPv6) != 0 {
		t.Fatalf("first entry must have no previous set: %+v", result.HistoryEntry)
	}
	if result.HistoryEntry.ChangeSource != store.ChangeSourceUnknown {
		t.Fatalf("change_source = %q, want Unknown", result.HistoryEntry.ChangeSource)
	}
	if result.HistoryEntry.OperationID != "" {
		t.Fatalf("operation_id = %q, want empty", result.HistoryEntry.OperationID)
	}

	tracker := st.tracker("srv_1")
	if tracker.Health != store.ServerIPObservationHealthHealthy {
		t.Fatalf("health = %q, want Healthy", tracker.Health)
	}
	if tracker.ConsecutiveFailures != 0 {
		t.Fatalf("consecutive_failures = %d, want 0", tracker.ConsecutiveFailures)
	}
	if !reflect.DeepEqual(tracker.IPv4Addresses, []string{"192.0.2.10"}) {
		t.Fatalf("ipv4 = %v", tracker.IPv4Addresses)
	}
	if !reflect.DeepEqual(tracker.IPv6Addresses, []string{"2001:db8::1"}) {
		t.Fatalf("ipv6 = %v", tracker.IPv6Addresses)
	}
	if tracker.LastTTLSeconds != 120 {
		t.Fatalf("last_ttl_seconds = %d, want 120", tracker.LastTTLSeconds)
	}
	if !tracker.LastObservedAt.Equal(fixedNow) || !tracker.LastSuccessAt.Equal(fixedNow) {
		t.Fatalf("observed/success = %v / %v", tracker.LastObservedAt, tracker.LastSuccessAt)
	}
	// The next sample follows the observed TTL.
	if !tracker.NextSampleAt.Equal(fixedNow.Add(120 * time.Second)) {
		t.Fatalf("next_sample_at = %v, want %v", tracker.NextSampleAt, fixedNow.Add(120*time.Second))
	}
}

// TestObservationUnorderedAndDuplicateAddressesAreNotAChange covers scenario 1:
// the same address set in a different order, with duplicates, is not a change.
func TestObservationUnorderedAndDuplicateAddressesAreNotAChange(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveSeq("ddns.example.com",
		DNSObservation{IPv4: []string{"192.0.2.10", "192.0.2.20"}, MinTTLSeconds: 120},
		DNSObservation{IPv4: []string{"192.0.2.20", "192.0.2.10"}, MinTTLSeconds: 120},
		DNSObservation{IPv4: []string{"192.0.2.20", "192.0.2.20", "192.0.2.10"}, MinTTLSeconds: 90},
	)
	clock := newFakeClock(fixedNow)
	m := newTestManager(st, resolver, clock)

	first := refresh(t, m, "srv_1")
	if !first.Changed {
		t.Fatal("the first observation is a change")
	}
	if st.historyLen() != 1 {
		t.Fatalf("history rows = %d, want 1", st.historyLen())
	}

	clock.Advance(2 * time.Minute)
	second := refresh(t, m, "srv_1")
	if second.Changed {
		t.Fatal("a reordered answer must not be a change")
	}
	if second.HistoryEntry != nil {
		t.Fatalf("reordered answer produced a history entry: %+v", second.HistoryEntry)
	}
	if st.historyLen() != 1 {
		t.Fatalf("history rows = %d after a reordered sample, want 1", st.historyLen())
	}

	clock.Advance(2 * time.Minute)
	third := refresh(t, m, "srv_1")
	if third.Changed {
		t.Fatal("a duplicated address must not be a change")
	}
	if st.historyLen() != 1 {
		t.Fatalf("history rows = %d after a duplicated sample, want 1", st.historyLen())
	}
	// The set itself is still normalized on the tracker.
	if want := []string{"192.0.2.10", "192.0.2.20"}; !reflect.DeepEqual(st.tracker("srv_1").IPv4Addresses, want) {
		t.Fatalf("ipv4 = %v, want %v", st.tracker("srv_1").IPv4Addresses, want)
	}
}

// TestObservationRepeatedSampleRefreshesTimestampsOnly covers scenario 2:
// repeated identical observations update the observation timestamps and TTL but
// never append history.
func TestObservationRepeatedSampleRefreshesTimestampsOnly(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveSeq("ddns.example.com",
		DNSObservation{IPv4: []string{"192.0.2.10"}, MinTTLSeconds: 120},
		DNSObservation{IPv4: []string{"192.0.2.10"}, MinTTLSeconds: 240},
	)
	clock := newFakeClock(fixedNow)
	m := newTestManager(st, resolver, clock)

	refresh(t, m, "srv_1")
	firstObserved := st.tracker("srv_1").LastObservedAt
	firstSuccess := st.tracker("srv_1").LastSuccessAt

	clock.Advance(5 * time.Minute)
	second := refresh(t, m, "srv_1")

	if second.Changed {
		t.Fatal("an identical observation must not be a change")
	}
	tracker := st.tracker("srv_1")
	if !tracker.LastObservedAt.After(firstObserved) {
		t.Fatalf("last_observed_at was not refreshed: %v", tracker.LastObservedAt)
	}
	if !tracker.LastSuccessAt.After(firstSuccess) {
		t.Fatalf("last_success_at was not refreshed: %v", tracker.LastSuccessAt)
	}
	if tracker.LastTTLSeconds != 240 {
		t.Fatalf("last_ttl_seconds = %d, want the newest observed TTL 240", tracker.LastTTLSeconds)
	}
	if tracker.Health != store.ServerIPObservationHealthHealthy {
		t.Fatalf("health = %q", tracker.Health)
	}
	if st.historyLen() != 1 {
		t.Fatalf("history rows = %d, want 1", st.historyLen())
	}
}

// TestObservationAddressFamilyTransitions covers scenario 3: pure IPv4, pure
// IPv6, dual stack and per-family additions and removals.
func TestObservationAddressFamilyTransitions(t *testing.T) {
	type step struct {
		name    string
		obs     DNSObservation
		changed bool
		prev4   []string
		prev6   []string
		cur4    []string
		cur6    []string
	}
	steps := []step{
		{
			name:    "ipv4 only baseline",
			obs:     DNSObservation{IPv4: []string{"192.0.2.10"}, MinTTLSeconds: 120},
			changed: true,
			cur4:    []string{"192.0.2.10"},
		},
		{
			name:    "add ipv6 becomes dual stack",
			obs:     DNSObservation{IPv4: []string{"192.0.2.10"}, IPv6: []string{"2001:db8::1"}, MinTTLSeconds: 120},
			changed: true,
			prev4:   []string{"192.0.2.10"},
			cur4:    []string{"192.0.2.10"},
			cur6:    []string{"2001:db8::1"},
		},
		{
			name:    "drop ipv4 becomes ipv6 only",
			obs:     DNSObservation{IPv6: []string{"2001:db8::1"}, MinTTLSeconds: 120},
			changed: true,
			prev4:   []string{"192.0.2.10"},
			prev6:   []string{"2001:db8::1"},
			cur6:    []string{"2001:db8::1"},
		},
		{
			name:    "change the ipv6 address",
			obs:     DNSObservation{IPv6: []string{"2001:db8::2"}, MinTTLSeconds: 120},
			changed: true,
			prev6:   []string{"2001:db8::1"},
			cur6:    []string{"2001:db8::2"},
		},
		{
			name:    "add a second ipv6 address",
			obs:     DNSObservation{IPv6: []string{"2001:db8::2", "2001:db8::3"}, MinTTLSeconds: 120},
			changed: true,
			prev6:   []string{"2001:db8::2"},
			cur6:    []string{"2001:db8::2", "2001:db8::3"},
		},
		{
			name:    "same set again is not a change",
			obs:     DNSObservation{IPv6: []string{"2001:db8::3", "2001:db8::2"}, MinTTLSeconds: 120},
			changed: false,
		},
		{
			name:    "back to ipv4 only",
			obs:     DNSObservation{IPv4: []string{"192.0.2.30"}, MinTTLSeconds: 120},
			changed: true,
			prev6:   []string{"2001:db8::2", "2001:db8::3"},
			cur4:    []string{"192.0.2.30"},
		},
	}

	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	answers := make([]DNSObservation, 0, len(steps))
	for _, s := range steps {
		answers = append(answers, s.obs)
	}
	resolver.resolveSeq("ddns.example.com", answers...)
	clock := newFakeClock(fixedNow)
	m := newTestManager(st, resolver, clock)

	wantRows := 0
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			result := refresh(t, m, "srv_1")
			if result.Changed != s.changed {
				t.Fatalf("changed = %v, want %v", result.Changed, s.changed)
			}
			if s.changed {
				wantRows++
				if result.HistoryEntry == nil {
					t.Fatal("changed result must carry a history entry")
				}
				if !sameSet(result.HistoryEntry.PreviousIPv4, s.prev4) {
					t.Fatalf("previous_ipv4 = %v, want %v", result.HistoryEntry.PreviousIPv4, s.prev4)
				}
				if !sameSet(result.HistoryEntry.PreviousIPv6, s.prev6) {
					t.Fatalf("previous_ipv6 = %v, want %v", result.HistoryEntry.PreviousIPv6, s.prev6)
				}
				if !sameSet(result.HistoryEntry.CurrentIPv4, s.cur4) {
					t.Fatalf("current_ipv4 = %v, want %v", result.HistoryEntry.CurrentIPv4, s.cur4)
				}
				if !sameSet(result.HistoryEntry.CurrentIPv6, s.cur6) {
					t.Fatalf("current_ipv6 = %v, want %v", result.HistoryEntry.CurrentIPv6, s.cur6)
				}
				// Sampling never attributes a change to an operation.
				if result.HistoryEntry.ChangeSource != store.ChangeSourceUnknown {
					t.Fatalf("change_source = %q, want Unknown", result.HistoryEntry.ChangeSource)
				}
				if result.HistoryEntry.OperationID != "" {
					t.Fatalf("operation_id = %q, want empty", result.HistoryEntry.OperationID)
				}
			} else if result.HistoryEntry != nil {
				t.Fatalf("unchanged observation produced an entry: %+v", result.HistoryEntry)
			}
			if st.historyLen() != wantRows {
				t.Fatalf("history rows = %d, want %d", st.historyLen(), wantRows)
			}
			clock.Advance(time.Minute)
		})
	}
}

// TestObservationFailurePreservesLastValidValue covers scenario 4: every failure
// mode only moves the observation health; the last valid address set, the last
// success time and the last TTL survive, and no history row is written.
func TestObservationFailurePreservesLastValidValue(t *testing.T) {
	failures := map[string]error{
		"nxdomain":              errors.Join(ErrNoDNSAddress, errors.New("NXDOMAIN")),
		"timeout":               errors.Join(ErrDNSLookupFailed, errors.New("i/o timeout")),
		"servfail":              errors.Join(ErrDNSLookupFailed, errors.New("SERVFAIL")),
		"refused":               errors.Join(ErrDNSLookupFailed, errors.New("REFUSED")),
		"partial stack failure": errors.Join(ErrDNSLookupFailed, errors.New("A succeeded but AAAA timed out")),
		"both stacks empty":     ErrNoDNSAddress,
	}
	for name, failure := range failures {
		t.Run(name, func(t *testing.T) {
			st := newFakeTrackerStore()
			mustPutTracker(st, "srv_1", "ddns.example.com")
			resolver := newFakeResolver()
			resolver.set("ddns.example.com",
				fakeAnswer{obs: DNSObservation{IPv4: []string{"192.0.2.10"}, IPv6: []string{"2001:db8::1"}, MinTTLSeconds: 120}},
				fakeAnswer{err: failure},
			)
			clock := newFakeClock(fixedNow)
			m := newTestManager(st, resolver, clock)

			refresh(t, m, "srv_1")
			before := st.tracker("srv_1")
			if !before.HasLastValidAddresses() {
				t.Fatal("baseline observation did not record addresses")
			}

			clock.Advance(10 * time.Minute)
			result, err := m.RefreshServerIP(context.Background(), "srv_1")
			if err != nil {
				// A failed lookup is a recorded observation, not an API error.
				t.Fatalf("a failed observation must be committed, not returned as an error: %v", err)
			}
			if result.Changed {
				t.Fatal("a failure must never report a change")
			}
			if result.HistoryEntry != nil {
				t.Fatalf("a failure produced a history entry: %+v", result.HistoryEntry)
			}

			after := st.tracker("srv_1")
			if !reflect.DeepEqual(after.IPv4Addresses, before.IPv4Addresses) {
				t.Fatalf("ipv4 overwritten by a failure: %v -> %v", before.IPv4Addresses, after.IPv4Addresses)
			}
			if !reflect.DeepEqual(after.IPv6Addresses, before.IPv6Addresses) {
				t.Fatalf("ipv6 overwritten by a failure: %v -> %v", before.IPv6Addresses, after.IPv6Addresses)
			}
			if !after.LastSuccessAt.Equal(before.LastSuccessAt) {
				t.Fatalf("last_success_at overwritten: %v -> %v", before.LastSuccessAt, after.LastSuccessAt)
			}
			if after.LastTTLSeconds != before.LastTTLSeconds {
				t.Fatalf("last_ttl_seconds overwritten: %d -> %d", before.LastTTLSeconds, after.LastTTLSeconds)
			}
			if after.Health != store.ServerIPObservationHealthError {
				t.Fatalf("health = %q, want Error", after.Health)
			}
			if after.ConsecutiveFailures != 1 {
				t.Fatalf("consecutive_failures = %d, want 1", after.ConsecutiveFailures)
			}
			if after.LastError == "" {
				t.Fatal("last_error must carry a failure summary")
			}
			if !after.LastObservedAt.After(before.LastObservedAt) {
				t.Fatalf("last_observed_at not refreshed on failure: %v", after.LastObservedAt)
			}
			if st.historyLen() != 1 {
				t.Fatalf("history rows = %d, want 1: a failure must not write history", st.historyLen())
			}
		})
	}
}

// TestObservationFailureBackoffAndRecovery covers scenario 4 and 5: failures
// back off within the window, a recovery with the same addresses is not a
// change, and a recovery with new addresses records the change from the last
// valid set.
func TestObservationFailureBackoffAndRecovery(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.set("ddns.example.com",
		fakeAnswer{obs: DNSObservation{IPv4: []string{"192.0.2.10"}, MinTTLSeconds: 120}},
		fakeAnswer{err: errLookupFailure},
		fakeAnswer{err: errLookupFailure},
		fakeAnswer{err: errLookupFailure},
		fakeAnswer{obs: DNSObservation{IPv4: []string{"192.0.2.10"}, MinTTLSeconds: 120}},
		fakeAnswer{obs: DNSObservation{IPv4: []string{"192.0.2.99"}, MinTTLSeconds: 120}},
	)
	clock := newFakeClock(fixedNow)
	m := newTestManager(st, resolver, clock)

	refresh(t, m, "srv_1")

	// Each failure increments the counter and backs off further, capped at the
	// schedule maximum.
	wantBackoff := []time.Duration{60 * time.Second, 120 * time.Second, 240 * time.Second}
	for i, want := range wantBackoff {
		clock.Advance(time.Minute)
		at := clock.Now()
		refresh(t, m, "srv_1")
		tracker := st.tracker("srv_1")
		if tracker.ConsecutiveFailures != uint32(i+1) {
			t.Fatalf("attempt %d: consecutive_failures = %d, want %d", i+1, tracker.ConsecutiveFailures, i+1)
		}
		if got := tracker.NextSampleAt.Sub(at); got != want {
			t.Fatalf("attempt %d: backoff = %v, want %v", i+1, got, want)
		}
		if !reflect.DeepEqual(tracker.IPv4Addresses, []string{"192.0.2.10"}) {
			t.Fatalf("attempt %d: last valid value lost: %v", i+1, tracker.IPv4Addresses)
		}
	}

	// Recovery with the same addresses: health clears, no history row.
	clock.Advance(time.Minute)
	recovered := refresh(t, m, "srv_1")
	if recovered.Changed {
		t.Fatal("recovering to the same address set must not be a change")
	}
	tracker := st.tracker("srv_1")
	if tracker.Health != store.ServerIPObservationHealthHealthy {
		t.Fatalf("health = %q, want Healthy", tracker.Health)
	}
	if tracker.ConsecutiveFailures != 0 {
		t.Fatalf("consecutive_failures = %d, want 0", tracker.ConsecutiveFailures)
	}
	if tracker.LastError != "" {
		t.Fatalf("last_error = %q, want empty after recovery", tracker.LastError)
	}
	if st.historyLen() != 1 {
		t.Fatalf("history rows = %d, want 1", st.historyLen())
	}

	// A later real change records the transition from the last valid set.
	clock.Advance(time.Minute)
	changed := refresh(t, m, "srv_1")
	if !changed.Changed {
		t.Fatal("a new address after recovery must be a change")
	}
	if want := []string{"192.0.2.10"}; !reflect.DeepEqual(changed.HistoryEntry.PreviousIPv4, want) {
		t.Fatalf("previous_ipv4 = %v, want %v", changed.HistoryEntry.PreviousIPv4, want)
	}
	if want := []string{"192.0.2.99"}; !reflect.DeepEqual(changed.HistoryEntry.CurrentIPv4, want) {
		t.Fatalf("current_ipv4 = %v, want %v", changed.HistoryEntry.CurrentIPv4, want)
	}
	if st.historyLen() != 2 {
		t.Fatalf("history rows = %d, want 2", st.historyLen())
	}
}

// TestObservationFailureOnFirstObservation covers scenario 4 for a tracker that
// never succeeded: health is Error and no addresses appear from nowhere.
func TestObservationFailureOnFirstObservation(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveErr("ddns.example.com", errLookupFailure)
	clock := newFakeClock(fixedNow)
	m := newTestManager(st, resolver, clock)

	result := refresh(t, m, "srv_1")
	if result.Changed {
		t.Fatal("a failing first observation must not report a change")
	}
	tracker := st.tracker("srv_1")
	if tracker.HasLastValidAddresses() {
		t.Fatalf("a failure invented addresses: %v / %v", tracker.IPv4Addresses, tracker.IPv6Addresses)
	}
	if tracker.Health != store.ServerIPObservationHealthError {
		t.Fatalf("health = %q, want Error", tracker.Health)
	}
	if tracker.LastSuccessAt.IsZero() == false {
		t.Fatalf("last_success_at must stay zero, got %v", tracker.LastSuccessAt)
	}
	if st.historyLen() != 0 {
		t.Fatalf("history rows = %d, want 0", st.historyLen())
	}
}

// TestObservationTTLDrivesNextSample covers scenario 5 end to end: the observed
// TTL, clamped into 60..300s, sets next_sample_at. The tracker here configures
// the default 300s base period, which never loosens the clamped TTL.
func TestObservationTTLDrivesNextSample(t *testing.T) {
	cases := []struct {
		name string
		ttl  uint32
		want time.Duration
	}{
		{name: "ttl 0 clamps to 60s", ttl: 0, want: 60 * time.Second},
		{name: "ttl 1 clamps to 60s", ttl: 1, want: 60 * time.Second},
		{name: "ttl 30 clamps to 60s", ttl: 30, want: 60 * time.Second},
		{name: "ttl 60 stays 60s", ttl: 60, want: 60 * time.Second},
		{name: "ttl 120 stays 120s", ttl: 120, want: 120 * time.Second},
		{name: "ttl 300 stays 300s", ttl: 300, want: 300 * time.Second},
		{name: "ttl 600 clamps to 300s", ttl: 600, want: 300 * time.Second},
		{name: "ttl 86400 clamps to 300s", ttl: 86400, want: 300 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newFakeTrackerStore()
			mustPutTracker(st, "srv_1", "ddns.example.com")
			resolver := newFakeResolver()
			resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, tc.ttl)
			clock := newFakeClock(fixedNow)
			m := newTestManager(st, resolver, clock)

			refresh(t, m, "srv_1")
			tracker := st.tracker("srv_1")
			if got := tracker.NextSampleAt.Sub(fixedNow); got != tc.want {
				t.Fatalf("next sample in %v, want %v", got, tc.want)
			}
		})
	}
}

// TestRefreshRejectsUnconfiguredTrackers covers scenario 6: a manual refresh
// never invents a tracker and never resolves the Server's own Host field.
func TestRefreshRejectsUnconfiguredTrackers(t *testing.T) {
	t.Run("no tracker at all", func(t *testing.T) {
		st := newFakeTrackerStore()
		resolver := newFakeResolver()
		m := newTestManager(st, resolver, newFakeClock(fixedNow))

		err := refreshErr(m, "srv_missing")
		if !errors.Is(err, ErrTrackerNotFound) {
			t.Fatalf("err = %v, want ErrTrackerNotFound", err)
		}
		if resolver.callCount("srv_missing") != 0 {
			t.Fatal("a missing tracker must not trigger a lookup")
		}
	})

	t.Run("tracker without ddns_host", func(t *testing.T) {
		st := newFakeTrackerStore()
		st.put(store.ServerIPTracker{
			ServerID: "srv_1", Enabled: true, Health: store.ServerIPObservationHealthUnknown, Version: 1,
		})
		resolver := newFakeResolver()
		m := newTestManager(st, resolver, newFakeClock(fixedNow))

		err := refreshErr(m, "srv_1")
		if !errors.Is(err, ErrTrackerNotConfigured) {
			t.Fatalf("err = %v, want ErrTrackerNotConfigured", err)
		}
		if len(resolver.calls) != 0 {
			t.Fatalf("an unconfigured tracker must not trigger a lookup: %v", resolver.calls)
		}
	})

	t.Run("empty server id", func(t *testing.T) {
		st := newFakeTrackerStore()
		m := newTestManager(st, newFakeResolver(), newFakeClock(fixedNow))
		if err := refreshErr(m, "  "); !errors.Is(err, store.ErrInvalidServerIDs) {
			t.Fatalf("err = %v, want ErrInvalidServerIDs", err)
		}
	})
}

// TestRefreshWorksOnDisabledTracker covers scenario 6: a manual refresh ignores
// the enabled flag, because an admin asked for it explicitly.
func TestRefreshWorksOnDisabledTracker(t *testing.T) {
	st := newFakeTrackerStore()
	tracker := mustPutTracker(st, "srv_1", "ddns.example.com")
	tracker.Enabled = false
	st.put(tracker)
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	m := newTestManager(st, resolver, newFakeClock(fixedNow))

	result := refresh(t, m, "srv_1")
	if !result.Changed {
		t.Fatal("a manual refresh of a disabled tracker must still observe")
	}
	if st.tracker("srv_1").Enabled {
		t.Fatal("a manual refresh must not re-enable the tracker")
	}
}

// TestRefreshRunsBeforeTheNextScheduledSample covers scenario 6: a manual
// refresh is not blocked by next_sample_at.
func TestRefreshRunsBeforeTheNextScheduledSample(t *testing.T) {
	st := newFakeTrackerStore()
	tracker := mustPutTracker(st, "srv_1", "ddns.example.com")
	tracker.NextSampleAt = fixedNow.Add(time.Hour)
	st.put(tracker)
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	m := newTestManager(st, resolver, newFakeClock(fixedNow))

	if result := refresh(t, m, "srv_1"); !result.Changed {
		t.Fatal("a manual refresh must ignore next_sample_at")
	}
}

// TestRefreshConflictsWithALiveLease covers scenario 6: a manual refresh and a
// background sample can never run the same Server concurrently.
func TestRefreshConflictsWithALiveLease(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	clock := newFakeClock(fixedNow)
	m := newTestManager(st, resolver, clock)

	// Another replica already holds the lease.
	expires := fixedNow.Add(time.Minute)
	held := st.tracker("srv_1")
	held.LeaseOwner = "replica-other"
	held.LeaseExpiresAt = &expires
	st.put(held)

	err := refreshErr(m, "srv_1")
	if !errors.Is(err, ErrRefreshInProgress) {
		t.Fatalf("err = %v, want ErrRefreshInProgress", err)
	}
	if len(resolver.calls) != 0 {
		t.Fatal("a refresh must not resolve DNS while another replica holds the lease")
	}
	if st.historyLen() != 0 {
		t.Fatalf("history rows = %d, want 0", st.historyLen())
	}
}

// TestRefreshTakesOverAnExpiredLease covers scenario 6: an expired lease is
// reclaimable, so a crashed replica never blocks observation forever.
func TestRefreshTakesOverAnExpiredLease(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	clock := newFakeClock(fixedNow)
	m := newTestManager(st, resolver, clock)

	expired := fixedNow.Add(-time.Minute)
	stale := st.tracker("srv_1")
	stale.LeaseOwner = "replica-dead"
	stale.LeaseExpiresAt = &expired
	st.put(stale)

	if result := refresh(t, m, "srv_1"); !result.Changed {
		t.Fatal("an expired lease must be reclaimable")
	}
	tracker := st.tracker("srv_1")
	if tracker.LeaseOwner != "" || tracker.LeaseExpiresAt != nil {
		t.Fatalf("the commit must release the lease: %q / %v", tracker.LeaseOwner, tracker.LeaseExpiresAt)
	}
}

// TestRefreshFailureKeepsLastValidValueAndNeverRotates covers scenario 6's
// failure rule: a failing manual refresh preserves the last valid value and
// touches no rotation path.
func TestRefreshFailureKeepsLastValidValueAndNeverRotates(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.set("ddns.example.com",
		fakeAnswer{obs: DNSObservation{IPv4: []string{"192.0.2.10"}, MinTTLSeconds: 120}},
		fakeAnswer{err: errLookupFailure},
	)
	clock := newFakeClock(fixedNow)
	m := newTestManager(st, resolver, clock)

	refresh(t, m, "srv_1")
	before := st.tracker("srv_1")

	clock.Advance(30 * time.Second)
	result, err := m.RefreshServerIP(context.Background(), "srv_1")
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if result.Changed {
		t.Fatal("a failed refresh must not report a change")
	}
	after := st.tracker("srv_1")
	if !reflect.DeepEqual(after.IPv4Addresses, before.IPv4Addresses) {
		t.Fatalf("ipv4 overwritten: %v -> %v", before.IPv4Addresses, after.IPv4Addresses)
	}
	if after.Health != store.ServerIPObservationHealthError {
		t.Fatalf("health = %q, want Error", after.Health)
	}
	if st.historyLen() != 1 {
		t.Fatalf("history rows = %d, want 1", st.historyLen())
	}
	// The feature is read-only: no store method used here can rotate an IP.
	// The Manager's Store interface has no rotation primitive at all.
}

// TestObservationCommitFailureIsReported covers the write-failure path: the
// manager surfaces the commit error instead of pretending the sample succeeded.
func TestObservationCommitFailureIsReported(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	m := newTestManager(st, resolver, newFakeClock(fixedNow))

	st.commitErr = errFakeCommit
	_, err := m.RefreshServerIP(context.Background(), "srv_1")
	if !errors.Is(err, errFakeCommit) {
		t.Fatalf("err = %v, want the commit error", err)
	}
}

// TestObservationClaimFailureIsReported covers an unexpected claim error.
func TestObservationClaimFailureIsReported(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	st.claimErr = errors.New("claim backend down")
	m := newTestManager(st, newFakeResolver(), newFakeClock(fixedNow))

	_, err := m.RefreshServerIP(context.Background(), "srv_1")
	if err == nil || errors.Is(err, ErrRefreshInProgress) {
		t.Fatalf("err = %v, want the underlying claim error", err)
	}
}

// TestObservationErrorSummaryIsBoundedAndSingleLine covers the stored summary:
// it must stay small and contain no line breaks.
func TestObservationErrorSummaryIsBoundedAndSingleLine(t *testing.T) {
	t.Run("collapses whitespace", func(t *testing.T) {
		got := summarizeObservationError(errors.New("first line\nsecond\tline   spaced"))
		if strings.ContainsAny(got, "\n\t") {
			t.Fatalf("summary contains a control character: %q", got)
		}
		if got != "first line second line spaced" {
			t.Fatalf("summary = %q", got)
		}
	})

	t.Run("truncates long errors", func(t *testing.T) {
		got := summarizeObservationError(errors.New(strings.Repeat("x", maxErrorSummaryLength*2)))
		if len([]rune(got)) > maxErrorSummaryLength+1 {
			t.Fatalf("summary length = %d, want at most %d", len([]rune(got)), maxErrorSummaryLength+1)
		}
	})

	t.Run("nil is empty", func(t *testing.T) {
		if got := summarizeObservationError(nil); got != "" {
			t.Fatalf("summary = %q, want empty", got)
		}
	})

	t.Run("stored summary is bounded", func(t *testing.T) {
		st := newFakeTrackerStore()
		mustPutTracker(st, "srv_1", "ddns.example.com")
		resolver := newFakeResolver()
		resolver.resolveErr("ddns.example.com", errors.New(strings.Repeat("boom ", 200)))
		m := newTestManager(st, resolver, newFakeClock(fixedNow))
		refresh(t, m, "srv_1")
		if got := st.tracker("srv_1").LastError; len([]rune(got)) > maxErrorSummaryLength+1 {
			t.Fatalf("stored last_error length = %d runes", len([]rune(got)))
		}
	})
}

// TestObservationManyServersAreIndependent covers multi-Server isolation: one
// failing Server never disturbs another's state or history.
func TestObservationManyServersAreIndependent(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "one.example.com")
	mustPutTracker(st, "srv_2", "two.example.com")
	mustPutTracker(st, "srv_3", "three.example.com")
	resolver := newFakeResolver()
	resolver.resolveOK("one.example.com", []string{"192.0.2.10"}, nil, 120)
	resolver.resolveErr("two.example.com", errLookupFailure)
	resolver.resolveOK("three.example.com", nil, []string{"2001:db8::3"}, 60)
	m := newTestManager(st, resolver, newFakeClock(fixedNow))

	for _, id := range []string{"srv_1", "srv_2", "srv_3"} {
		if _, err := m.RefreshServerIP(context.Background(), id); err != nil {
			t.Fatalf("refresh %s: %v", id, err)
		}
	}

	if got := st.tracker("srv_1"); got.Health != store.ServerIPObservationHealthHealthy {
		t.Fatalf("srv_1 health = %q", got.Health)
	}
	if got := st.tracker("srv_2"); got.Health != store.ServerIPObservationHealthError {
		t.Fatalf("srv_2 health = %q", got.Health)
	}
	if got := st.tracker("srv_3"); got.Health != store.ServerIPObservationHealthHealthy {
		t.Fatalf("srv_3 health = %q", got.Health)
	}
	if st.historyLen() != 2 {
		t.Fatalf("history rows = %d, want 2 (the failing server records none)", st.historyLen())
	}
	for _, entry := range st.historyRows() {
		if entry.ServerID == "srv_2" {
			t.Fatalf("the failing server produced a history row: %+v", entry)
		}
	}
}

// TestObservationConcurrentRefreshesKeepOneHistoryRow covers scenarios 6 and 7
// at the manager level: concurrent refreshes of one Server never overlap, never
// double-write, and record at most one change.
//
// A loser that arrives while the lease is held is rejected with
// ErrRefreshInProgress; one that arrives after the winner released it observes
// again and finds no change. Both outcomes are correct, so the assertions are on
// the invariants rather than on a specific interleaving: at most one lookup at a
// time, exactly one history row, and one lookup per successful refresh.
func TestObservationConcurrentRefreshesKeepOneHistoryRow(t *testing.T) {
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	resolver := newFakeResolver()
	resolver.resolveOK("ddns.example.com", []string{"192.0.2.10"}, nil, 120)
	m := newTestManager(st, resolver, newFakeClock(fixedNow))

	const workers = 12
	var wg sync.WaitGroup
	var mu sync.Mutex
	var succeeded, conflicted int
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := m.RefreshServerIP(context.Background(), "srv_1")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				succeeded++
			case errors.Is(err, ErrRefreshInProgress):
				conflicted++
			default:
				t.Errorf("unexpected refresh error: %v", err)
			}
		}()
	}
	wg.Wait()

	if succeeded < 1 {
		t.Fatalf("successful refreshes = %d, want at least 1", succeeded)
	}
	if succeeded+conflicted != workers {
		t.Fatalf("succeeded %d + conflicted %d != %d workers", succeeded, conflicted, workers)
	}
	if st.historyLen() != 1 {
		t.Fatalf("history rows = %d, want 1: concurrent refreshes must not double-write", st.historyLen())
	}
	if got := resolver.peakConcurrency(); got > 1 {
		t.Fatalf("concurrent lookups peaked at %d, want at most 1", got)
	}
	if got, want := resolver.callCount("ddns.example.com"), succeeded; got != want {
		t.Fatalf("dns lookups = %d, want one per successful refresh (%d)", got, want)
	}
}
