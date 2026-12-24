package iphistory

import (
	"testing"
	"time"
)

func TestScheduleDefaults(t *testing.T) {
	var s Schedule
	got := s.normalized()
	if got.MinInterval != DefaultMinSampleInterval {
		t.Fatalf("min = %v, want %v", got.MinInterval, DefaultMinSampleInterval)
	}
	if got.MaxInterval != DefaultMaxSampleInterval {
		t.Fatalf("max = %v, want %v", got.MaxInterval, DefaultMaxSampleInterval)
	}
	if DefaultMinSampleInterval != 60*time.Second {
		t.Fatalf("default min = %v, want 60s", DefaultMinSampleInterval)
	}
	if DefaultMaxSampleInterval != 300*time.Second {
		t.Fatalf("default max = %v, want 300s", DefaultMaxSampleInterval)
	}
}

func TestScheduleKeepsWindowOrdered(t *testing.T) {
	// A configuration whose max is below its min collapses to the min instead
	// of producing an inverted window.
	s := Schedule{MinInterval: 120 * time.Second, MaxInterval: 30 * time.Second}.normalized()
	if s.MaxInterval != s.MinInterval {
		t.Fatalf("max = %v, want it raised to min %v", s.MaxInterval, s.MinInterval)
	}
}

func TestScheduleSuccessIntervalClampsTTL(t *testing.T) {
	s := Schedule{}
	cases := []struct {
		name      string
		ttl       uint32
		base      time.Duration
		want      time.Duration
		rationale string
	}{
		{name: "ttl 0 clamps up to 60s", ttl: 0, base: 0, want: 60 * time.Second,
			rationale: "a server that publishes no TTL still samples every minute"},
		{name: "ttl 0 with a 180s base clamps to 60s", ttl: 0, base: 180 * time.Second, want: 60 * time.Second,
			rationale: "a zero TTL clamps to the floor before the base can tighten it"},
		{name: "ttl 0 with a 45s base clamps to 60s", ttl: 0, base: 45 * time.Second, want: 60 * time.Second,
			rationale: "the base period cannot go below the floor"},
		{name: "ttl 1 clamps up to 60s", ttl: 1, base: 300 * time.Second, want: 60 * time.Second,
			rationale: "a very short TTL must not hammer DNS"},
		{name: "ttl 30 clamps up to 60s", ttl: 30, base: 300 * time.Second, want: 60 * time.Second,
			rationale: "below the floor"},
		{name: "ttl 59 clamps up to 60s", ttl: 59, base: 300 * time.Second, want: 60 * time.Second,
			rationale: "just below the floor"},
		{name: "ttl 60 is the lower bound", ttl: 60, base: 300 * time.Second, want: 60 * time.Second,
			rationale: "exactly the floor"},
		{name: "ttl 61 is honoured", ttl: 61, base: 300 * time.Second, want: 61 * time.Second,
			rationale: "just above the floor"},
		{name: "ttl 180 is honoured", ttl: 180, base: 300 * time.Second, want: 180 * time.Second,
			rationale: "inside the window"},
		{name: "ttl 299 is honoured", ttl: 299, base: 300 * time.Second, want: 299 * time.Second,
			rationale: "just below the ceiling"},
		{name: "ttl 300 with a 60s base takes the base", ttl: 300, base: 60 * time.Second, want: 60 * time.Second,
			rationale: "a configured base period tightens a long TTL"},
		{name: "ttl 301 clamps down to 300s", ttl: 301, base: 0, want: 300 * time.Second,
			rationale: "just above the ceiling"},
		{name: "ttl 3600 clamps down to 300s", ttl: 3600, base: 0, want: 300 * time.Second,
			rationale: "a long TTL must not stall detection"},
		{name: "ttl 3600 with a 120s base takes the base", ttl: 3600, base: 120 * time.Second, want: 120 * time.Second,
			rationale: "the base period tightens a long TTL"},
		{name: "ttl 120 with a 3600s base keeps the TTL", ttl: 120, base: 3600 * time.Second, want: 120 * time.Second,
			rationale: "the base period never loosens the observed TTL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := s.SuccessInterval(tc.ttl, tc.base)
			if got != tc.want {
				t.Fatalf("SuccessInterval(ttl=%d, base=%v) = %v, want %v (%s)",
					tc.ttl, tc.base, got, tc.want, tc.rationale)
			}
		})
	}
}

func TestScheduleHonoursConfiguredWindow(t *testing.T) {
	// The window is configurable, so the clamp boundaries move with it.
	s := Schedule{MinInterval: 30 * time.Second, MaxInterval: 10 * time.Minute}
	cases := []struct {
		ttl  uint32
		want time.Duration
	}{
		{ttl: 5, want: 30 * time.Second},
		{ttl: 30, want: 30 * time.Second},
		{ttl: 45, want: 45 * time.Second},
		{ttl: 600, want: 10 * time.Minute},
		{ttl: 9000, want: 10 * time.Minute},
	}
	for _, tc := range cases {
		if got := s.SuccessInterval(tc.ttl, 0); got != tc.want {
			t.Fatalf("ttl=%d: got %v, want %v", tc.ttl, got, tc.want)
		}
	}
}

func TestScheduleNextSuccessIsAbsolute(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	got := Schedule{}.NextSuccess(now, 120, 0)
	want := now.Add(120 * time.Second)
	if !got.Equal(want) {
		t.Fatalf("next success = %v, want %v", got, want)
	}
}

func TestScheduleFailureIntervalBacksOff(t *testing.T) {
	s := Schedule{}
	cases := []struct {
		failures uint32
		want     time.Duration
	}{
		{failures: 0, want: 60 * time.Second},
		{failures: 1, want: 60 * time.Second},
		{failures: 2, want: 120 * time.Second},
		{failures: 3, want: 240 * time.Second},
		{failures: 4, want: 300 * time.Second},
		{failures: 5, want: 300 * time.Second},
		{failures: 100, want: 300 * time.Second},
	}
	for _, tc := range cases {
		if got := s.FailureInterval(tc.failures); got != tc.want {
			t.Fatalf("FailureInterval(%d) = %v, want %v", tc.failures, got, tc.want)
		}
	}
}

func TestScheduleFailureIntervalNeverExceedsMax(t *testing.T) {
	s := Schedule{MinInterval: 10 * time.Second, MaxInterval: 25 * time.Second}
	// Doubling from 10s would overshoot 25s; the result must stay at the cap.
	for failures := uint32(0); failures < 40; failures++ {
		got := s.FailureInterval(failures)
		if got > 25*time.Second {
			t.Fatalf("FailureInterval(%d) = %v, above the 25s cap", failures, got)
		}
		if got < 10*time.Second {
			t.Fatalf("FailureInterval(%d) = %v, below the 10s floor", failures, got)
		}
	}
}

func TestScheduleNextFailureIsAbsolute(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	got := Schedule{}.NextFailure(now, 3)
	want := now.Add(240 * time.Second)
	if !got.Equal(want) {
		t.Fatalf("next failure = %v, want %v", got, want)
	}
}

func TestRetentionDefaultsTo365Days(t *testing.T) {
	cases := []struct {
		name string
		r    Retention
		want int
	}{
		{name: "zero keeps the default", r: Retention{}, want: 365},
		{name: "negative keeps the default", r: Retention{Days: -1}, want: 365},
		{name: "explicit override", r: Retention{Days: 30}, want: 30},
		{name: "explicit 365", r: Retention{Days: 365}, want: 365},
		{name: "longer window", r: Retention{Days: 730}, want: 730},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.r.DaysOrDefault(); got != tc.want {
				t.Fatalf("DaysOrDefault() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestRetentionCutoffAndExpiry(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	r := Retention{} // 365 days
	cutoff := r.Cutoff(now)
	wantCutoff := now.Add(-365 * 24 * time.Hour)
	if !cutoff.Equal(wantCutoff) {
		t.Fatalf("cutoff = %v, want %v", cutoff, wantCutoff)
	}

	cases := []struct {
		name       string
		observedAt time.Time
		expired    bool
	}{
		{name: "one second before the cutoff is expired", observedAt: cutoff.Add(-time.Second), expired: true},
		{name: "exactly the cutoff is kept", observedAt: cutoff, expired: false},
		{name: "one second after the cutoff is kept", observedAt: cutoff.Add(time.Second), expired: false},
		{name: "recent observation is kept", observedAt: now.Add(-time.Hour), expired: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := r.Expired(tc.observedAt, now); got != tc.expired {
				t.Fatalf("Expired(%v) = %v, want %v", tc.observedAt, got, tc.expired)
			}
		})
	}
}

func TestRetentionCustomWindowMovesTheCutoff(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	short := Retention{Days: 30}
	if !short.Expired(now.Add(-31*24*time.Hour), now) {
		t.Fatal("31 days old data must expire with a 30 day window")
	}
	if short.Expired(now.Add(-29*24*time.Hour), now) {
		t.Fatal("29 days old data must be kept with a 30 day window")
	}
}
