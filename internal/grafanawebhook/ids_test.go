package grafanawebhook

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestEpisodeIDIsDeterministicAcrossEquivalentTimes(t *testing.T) {
	utc := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	shanghai := utc.In(time.FixedZone("CST", 8*3600))

	first := EpisodeID("grafana-main", "fp-1", utc)
	second := EpisodeID("grafana-main", "fp-1", shanghai)
	if first != second {
		t.Fatalf("episode_id differs for the same instant: %q vs %q", first, second)
	}
	if !strings.HasPrefix(first, episodeIDPrefix) {
		t.Fatalf("episode_id = %q, want %q prefix", first, episodeIDPrefix)
	}
	if len(first) != len(episodeIDPrefix)+idHashLength {
		t.Fatalf("episode_id = %q, want %d hex chars after prefix", first, idHashLength)
	}
}

func TestEpisodeIDVariesBySourceFingerprintAndStart(t *testing.T) {
	start := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	base := EpisodeID("grafana-main", "fp-1", start)
	cases := map[string]string{
		"other source":      EpisodeID("grafana-dr", "fp-1", start),
		"other fingerprint": EpisodeID("grafana-main", "fp-2", start),
		"other start":       EpisodeID("grafana-main", "fp-1", start.Add(time.Second)),
	}
	for name, got := range cases {
		if got == base {
			t.Fatalf("%s must produce a different episode_id", name)
		}
	}
}

func TestFiringAndResolvedShareEpisodeID(t *testing.T) {
	firingPayload, firingDigest := loadFixture(t, "firing_server_id.json")
	resolvedPayload, resolvedDigest := loadFixture(t, "resolved_same_episode.json")
	normalizer := standardNormalizer(t)

	firingResult, err := normalizer.Normalize(context.Background(), firingPayload, firingDigest)
	if err != nil {
		t.Fatalf("Normalize(firing) error: %v", err)
	}
	resolvedResult, err := normalizer.Normalize(context.Background(), resolvedPayload, resolvedDigest)
	if err != nil {
		t.Fatalf("Normalize(resolved) error: %v", err)
	}

	firing := firingResult.Events[0]
	resolved := resolvedResult.Events[0]
	if firing.EpisodeID != resolved.EpisodeID {
		t.Fatalf("episode_id differs: firing=%q resolved=%q", firing.EpisodeID, resolved.EpisodeID)
	}
	if firing.EventID == resolved.EventID {
		t.Fatal("event_id must differ between firing and resolved")
	}
	if firing.DedupKey == resolved.DedupKey {
		t.Fatal("dedup_key must differ between firing and resolved")
	}
	if resolved.EndsAt == nil {
		t.Fatal("resolved event must carry ends_at")
	}
	if got, want := *resolved.EndsAt, time.Date(2026, 12, 24, 10, 15, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("ends_at = %s, want %s", got, want)
	}
}

func TestDedupKeyIsStableForRepeatedDeliveries(t *testing.T) {
	payload, digest := loadFixture(t, "firing_server_id.json")
	normalizer := standardNormalizer(t)
	first, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	// 同一载荷重复投递（时钟不同）必须得到完全相同的标识。
	later := NewNormalizer("grafana-main",
		WithClock(fixedClock{t: testNow.Add(2 * time.Hour)}),
		WithMapper(NewMapper(newFakeServers(serverTW1), newFakeMappings(nil))),
	)
	second, err := later.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	a, b := first.Events[0], second.Events[0]
	if a.EventID != b.EventID {
		t.Fatalf("event_id not idempotent: %q vs %q", a.EventID, b.EventID)
	}
	if a.DedupKey != b.DedupKey {
		t.Fatalf("dedup_key not idempotent: %q vs %q", a.DedupKey, b.DedupKey)
	}
	if a.EpisodeID != b.EpisodeID {
		t.Fatalf("episode_id not idempotent: %q vs %q", a.EpisodeID, b.EpisodeID)
	}
}

func TestEventIDIgnoresEndsAtForActiveStates(t *testing.T) {
	episodeID := EpisodeID("grafana-main", "fp", time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
	end := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	withoutEnd := EventID(episodeID, StateFiring, nil)
	withEnd := EventID(episodeID, StateFiring, &end)
	if withoutEnd != withEnd {
		t.Fatal("firing event_id must ignore ends_at")
	}
}

func TestSyntheticFingerprintIsDeterministic(t *testing.T) {
	alert := RawAlert{
		Status: "firing",
		Labels: map[string]string{
			"alertname": "NeoLineNodeTrafficLow",
			"node":      "tw1",
			"job":       "node-exporter",
		},
	}
	first, synthetic := Fingerprint(alert)
	if !synthetic {
		t.Fatal("expected a synthetic fingerprint")
	}
	if !strings.HasPrefix(first, "syn_") {
		t.Fatalf("fingerprint = %q, want syn_ prefix", first)
	}
	// 标签顺序不影响结果。
	reordered := RawAlert{Status: "firing", Labels: map[string]string{
		"job":       "node-exporter",
		"node":      "tw1",
		"alertname": "NeoLineNodeTrafficLow",
	}}
	second, _ := Fingerprint(reordered)
	if first != second {
		t.Fatalf("fingerprint not stable across label order: %q vs %q", first, second)
	}
	// 标签值变化必须改变指纹。
	changed := alert
	changed.Labels = map[string]string{"alertname": "NeoLineNodeTrafficLow", "node": "tw2", "job": "node-exporter"}
	if third, _ := Fingerprint(changed); third == first {
		t.Fatal("fingerprint must change when labels change")
	}
}

func TestSyntheticFingerprintPrefersGrafanaValue(t *testing.T) {
	alert := RawAlert{
		Status:      "firing",
		Fingerprint: "fp-provided",
		Labels:      map[string]string{"alertname": "X"},
	}
	got, synthetic := Fingerprint(alert)
	if got != "fp-provided" || synthetic {
		t.Fatalf("Fingerprint() = (%q,%v), want (fp-provided,false)", got, synthetic)
	}
}

func TestSyntheticFingerprintEmptyWithoutIdentity(t *testing.T) {
	got, synthetic := Fingerprint(RawAlert{Status: "firing"})
	if got != "" || synthetic {
		t.Fatalf("Fingerprint() = (%q,%v), want empty", got, synthetic)
	}
}

func TestSyntheticFingerprintUsesRuleUIDAnnotation(t *testing.T) {
	alert := RawAlert{
		Status:      "firing",
		Annotations: map[string]string{"rule_uid": "rule-42"},
	}
	got, synthetic := Fingerprint(alert)
	if !synthetic || got == "" {
		t.Fatalf("Fingerprint() = (%q,%v), want a synthetic fingerprint from rule_uid", got, synthetic)
	}
}

func TestNormalizeFixtureUsesSyntheticFingerprint(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "synthetic_fingerprint.json")
	result, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	event := result.Events[0]
	if !event.FingerprintSynthetic {
		t.Fatal("fixture has no fingerprint, so the synthetic flag must be set")
	}
	if !strings.HasPrefix(event.Fingerprint, "syn_") {
		t.Fatalf("fingerprint = %q, want syn_ prefix", event.Fingerprint)
	}
}

func TestEncodeDecodePageToken(t *testing.T) {
	if got := EncodePageToken(0); got != "" {
		t.Fatalf("EncodePageToken(0) = %q, want empty", got)
	}
	if got := EncodePageToken(50); got != "50" {
		t.Fatalf("EncodePageToken(50) = %q, want 50", got)
	}
	offset, err := DecodePageToken("")
	if err != nil || offset != 0 {
		t.Fatalf("DecodePageToken(\"\") = (%d,%v), want (0,nil)", offset, err)
	}
	offset, err = DecodePageToken("150")
	if err != nil || offset != 150 {
		t.Fatalf("DecodePageToken(\"150\") = (%d,%v), want (150,nil)", offset, err)
	}
	for _, bad := range []string{"-1", "abc", "1.5", " 3"} {
		if _, err := DecodePageToken(bad); err != ErrInvalidPageToken {
			t.Fatalf("DecodePageToken(%q) error = %v, want ErrInvalidPageToken", bad, err)
		}
	}
}

func TestNormalizePageSize(t *testing.T) {
	cases := []struct {
		in   int32
		want int32
	}{
		{0, DefaultPageSize},
		{-5, DefaultPageSize},
		{1, 1},
		{50, 50},
		{200, 200},
		{201, MaxPageSize},
		{10000, MaxPageSize},
	}
	for _, tc := range cases {
		if got := NormalizePageSize(tc.in); got != tc.want {
			t.Fatalf("NormalizePageSize(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}
