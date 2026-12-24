package iphistory

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/store"
)

// TestRetentionDefaultsTo365DaysThroughTheManager covers scenario 7's retention
// pass-through: a manager built without an explicit window keeps the 365-day
// default, and an explicit window is carried unchanged.
func TestRetentionDefaultsTo365DaysThroughTheManager(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		want int
	}{
		{name: "zero keeps 365 days", cfg: Config{}, want: 365},
		{name: "negative keeps 365 days", cfg: Config{RetentionDays: -5}, want: 365},
		{name: "explicit 30 days", cfg: Config{RetentionDays: 30}, want: 30},
		{name: "explicit 365 days", cfg: Config{RetentionDays: 365}, want: 365},
		{name: "explicit 730 days", cfg: Config{RetentionDays: 730}, want: 730},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(newFakeTrackerStore(), newFakeResolver(), tc.cfg)
			if got := m.Retention().DaysOrDefault(); got != tc.want {
				t.Fatalf("retention = %d days, want %d", got, tc.want)
			}
			if store.DefaultIPHistoryRetentionDays != 365 {
				t.Fatalf("store default = %d, want the agreed 365 days", store.DefaultIPHistoryRetentionDays)
			}
		})
	}
}

// TestPurgeExpiredHistoryRemovesOnlyExpiredRows covers scenario 7's cleanup
// boundary: rows strictly older than the 365-day cutoff go, the row exactly on
// the boundary stays, and the tracker keeps its last valid observation.
func TestPurgeExpiredHistoryRemovesOnlyExpiredRows(t *testing.T) {
	now := fixedNow
	cutoff := Retention{}.Cutoff(now)

	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	// Seed the tracker with a last valid observation and a history spanning the
	// retention boundary.
	st.put(store.ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true,
		IPv4Addresses: []string{"192.0.2.10"},
		Health:        store.ServerIPObservationHealthHealthy,
		LastSuccessAt: now, Version: 1,
	})
	st.mu.Lock()
	st.history = []store.ServerIPHistoryEntry{
		{ID: "expired", ServerID: "srv_1", ObservedAt: cutoff.Add(-time.Second)},
		{ID: "boundary", ServerID: "srv_1", ObservedAt: cutoff},
		{ID: "recent", ServerID: "srv_1", ObservedAt: now.Add(-time.Hour)},
	}
	st.mu.Unlock()

	m := newTestManager(st, newFakeResolver(), newFakeClock(now))
	removed, err := m.PurgeExpiredHistory(context.Background())
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1 (only the row before the cutoff)", removed)
	}
	if got := st.purgeCutoff(); !got.Equal(cutoff) {
		t.Fatalf("purge cutoff = %v, want %v", got, cutoff)
	}

	rows := st.historyRows()
	if len(rows) != 2 {
		t.Fatalf("history rows = %d, want 2", len(rows))
	}
	for _, entry := range rows {
		if entry.ID == "expired" {
			t.Fatal("the expired row survived the purge")
		}
	}

	// The last valid observation is never part of retention.
	tracker := st.tracker("srv_1")
	if !tracker.HasLastValidAddresses() {
		t.Fatal("purging history removed the tracker's last valid observation")
	}
	if tracker.LastSuccessAt.IsZero() {
		t.Fatal("purging history cleared the tracker's last success time")
	}
}

// TestPurgeExpiredHistoryHonoursCustomRetention covers a configured window: a
// 30-day retention expires data a 365-day window would keep.
func TestPurgeExpiredHistoryHonoursCustomRetention(t *testing.T) {
	now := fixedNow
	st := newFakeTrackerStore()
	st.mu.Lock()
	st.history = []store.ServerIPHistoryEntry{
		{ID: "old", ServerID: "srv_1", ObservedAt: now.Add(-31 * 24 * time.Hour)},
		{ID: "recent", ServerID: "srv_1", ObservedAt: now.Add(-29 * 24 * time.Hour)},
	}
	st.mu.Unlock()

	m := NewManager(st, newFakeResolver(), Config{RetentionDays: 30})
	m.SetClock(newFakeClock(now))
	m.SetReplicaID("replica-retention")

	removed, err := m.PurgeExpiredHistory(context.Background())
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1 with a 30 day window", removed)
	}
	if got := st.historyLen(); got != 1 {
		t.Fatalf("history rows = %d, want 1", got)
	}
	if rows := st.historyRows(); rows[0].ID != "recent" {
		t.Fatalf("kept %q, want the 29 day old row", rows[0].ID)
	}
}

// TestPurgeExpiredHistoryOnEmptyStore covers the no-op case: nothing expired
// means nothing removed and no error.
func TestPurgeExpiredHistoryOnEmptyStore(t *testing.T) {
	m := newTestManager(newFakeTrackerStore(), newFakeResolver(), newFakeClock(fixedNow))
	removed, err := m.PurgeExpiredHistory(context.Background())
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if removed != 0 {
		t.Fatalf("removed = %d, want 0", removed)
	}
}

// TestPurgeExpiredHistoryReportsStoreFailure covers a failing cleanup: the
// error surfaces instead of being reported as "nothing to do".
func TestPurgeExpiredHistoryReportsStoreFailure(t *testing.T) {
	st := newFakeTrackerStore()
	st.purgeErr = errors.New("mongo unavailable")
	m := newTestManager(st, newFakeResolver(), newFakeClock(fixedNow))

	if _, err := m.PurgeExpiredHistory(context.Background()); err == nil {
		t.Fatal("a failing purge must surface its error")
	}
}

// TestPurgeNeverRemovesTheCurrentObservationAfterYearLongGap proves the tracker
// outlives its history: a Server unobserved for longer than the window keeps its
// last valid address even after every history row expired.
func TestPurgeNeverRemovesTheCurrentObservationAfterYearLongGap(t *testing.T) {
	observedAt := fixedNow
	st := newFakeTrackerStore()
	mustPutTracker(st, "srv_1", "ddns.example.com")
	st.put(store.ServerIPTracker{
		ServerID: "srv_1", DDNSHost: "ddns.example.com", Enabled: true,
		IPv4Addresses:  []string{"192.0.2.10"},
		IPv6Addresses:  []string{"2001:db8::1"},
		Health:         store.ServerIPObservationHealthHealthy,
		LastObservedAt: observedAt,
		LastSuccessAt:  observedAt,
		LastTTLSeconds: 120,
		Version:        1,
	})
	st.mu.Lock()
	st.history = []store.ServerIPHistoryEntry{
		{ID: "only", ServerID: "srv_1", ObservedAt: observedAt},
	}
	st.mu.Unlock()

	// Two years later the only history row has expired.
	later := observedAt.Add(2 * 365 * 24 * time.Hour)
	m := newTestManager(st, newFakeResolver(), newFakeClock(later))
	removed, err := m.PurgeExpiredHistory(context.Background())
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want the single stale row", removed)
	}
	if st.historyLen() != 0 {
		t.Fatalf("history rows = %d, want 0", st.historyLen())
	}

	tracker := st.tracker("srv_1")
	if !tracker.HasLastValidAddresses() {
		t.Fatal("the tracker lost its last valid addresses when history expired")
	}
	if got := tracker.IPv4Addresses; len(got) != 1 || got[0] != "192.0.2.10" {
		t.Fatalf("ipv4 = %v", got)
	}
	if tracker.LastTTLSeconds != 120 {
		t.Fatalf("last_ttl_seconds = %d, want 120", tracker.LastTTLSeconds)
	}
}
