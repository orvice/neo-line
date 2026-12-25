package grafanawebhook

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fixedClock 让归一化结果可重复。
type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t.UTC() }

var testNow = time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC)

// fakeServers 是内存版 ServerLookup。
type fakeServers struct {
	existing map[string]struct{}
	err      error
}

func newFakeServers(ids ...string) *fakeServers {
	f := &fakeServers{existing: make(map[string]struct{}, len(ids))}
	for _, id := range ids {
		f.existing[id] = struct{}{}
	}
	return f
}

func (f *fakeServers) ServerExists(_ context.Context, serverID string) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	_, ok := f.existing[serverID]
	return ok, nil
}

// fakeMappings 是内存版 ServerMappingLookup。
type fakeMappings struct {
	entries map[string]string // "key=value" -> serverID
	err     error
}

func newFakeMappings(entries map[string]string) *fakeMappings {
	if entries == nil {
		entries = map[string]string{}
	}
	return &fakeMappings{entries: entries}
}

func (f *fakeMappings) LookupServerMapping(_ context.Context, labelKey, labelValue string) (string, bool, error) {
	if f.err != nil {
		return "", false, f.err
	}
	serverID, ok := f.entries[labelKey+"="+labelValue]
	return serverID, ok, nil
}

// 测试中使用的稳定 ID。
const (
	serverTW1 = "srv_11111111-1111-1111-1111-111111111111"
	serverTW2 = "srv_22222222-2222-2222-2222-222222222222"
	serverTW3 = "srv_33333333-3333-3333-3333-333333333333"
)

// loadFixture 读取 testdata 下的样例载荷。
func loadFixture(t *testing.T, name string) (Payload, string) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	payload, err := ParsePayload(body)
	if err != nil {
		t.Fatalf("parse fixture %s: %v", name, err)
	}
	return payload, PayloadDigest(body)
}

// standardNormalizer 构造带完整映射能力的归一化器。
func standardNormalizer(t *testing.T, opts ...NormalizerOption) *Normalizer {
	t.Helper()
	servers := newFakeServers(serverTW1, serverTW2, serverTW3)
	mappings := newFakeMappings(map[string]string{
		"node=tw1": serverTW1,
		"node=tw2": serverTW2,
		"node=tw3": serverTW3,
	})
	base := []NormalizerOption{
		WithClock(fixedClock{t: testNow}),
		WithMapper(NewMapper(servers, mappings)),
	}
	return NewNormalizer("grafana-main", append(base, opts...)...)
}

func TestParsePayloadRejectsInvalidInput(t *testing.T) {
	cases := []struct {
		name string
		body string
		want error
	}{
		{name: "empty", body: "   ", want: ErrEmptyPayload},
		{name: "not json", body: "{", want: ErrInvalidPayload},
		{name: "no alerts", body: `{"receiver":"x","alerts":[]}`, want: ErrInvalidPayload},
		{name: "trailing data", body: `{"alerts":[{"status":"firing"}]}{}`, want: ErrInvalidPayload},
		{name: "unknown status", body: `{"alerts":[{"status":"firing"}]}`, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParsePayload([]byte(tc.body))
			if tc.want == nil {
				if err != nil {
					t.Fatalf("ParsePayload() unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("ParsePayload() error = nil, want error")
			}
			if !errorsIs(err, tc.want) {
				t.Fatalf("ParsePayload() error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestParsePayloadRejectsTooManyAlerts(t *testing.T) {
	alerts := make([]map[string]any, maxPayloadAlerts+1)
	for i := range alerts {
		alerts[i] = map[string]any{"status": "firing", "labels": map[string]string{"alertname": "x"}}
	}
	body, err := json.Marshal(map[string]any{"alerts": alerts})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if _, err := ParsePayload(body); !errorsIs(err, ErrTooManyAlerts) {
		t.Fatalf("ParsePayload() error = %v, want ErrTooManyAlerts", err)
	}
}

func TestParsePayloadAcceptsEmptyAndNullTimes(t *testing.T) {
	body := `{"alerts":[{"status":"firing","startsAt":"","endsAt":null,"labels":{"alertname":"x"}}]}`
	payload, err := ParsePayload([]byte(body))
	if err != nil {
		t.Fatalf("ParsePayload() error: %v", err)
	}
	if !payload.Alerts[0].StartsAt.Time.IsZero() {
		t.Fatal("startsAt should decode as zero time")
	}
	if !payload.Alerts[0].EndsAt.Time.IsZero() {
		t.Fatal("endsAt should decode as zero time")
	}
}

func TestParsePayloadNormalizesTimesToUTC(t *testing.T) {
	body := `{"alerts":[{"status":"firing","startsAt":"2026-12-24T18:00:00+08:00","endsAt":"2026-12-24T20:00:00+08:00"}]}`
	payload, err := ParsePayload([]byte(body))
	if err != nil {
		t.Fatalf("ParsePayload() error: %v", err)
	}
	alert := payload.Alerts[0]
	if got, want := alert.StartsAt.Time, time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("startsAt = %s, want %s", got, want)
	}
	if got, want := alert.EndsAt.Time, time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("endsAt = %s, want %s", got, want)
	}
	if loc := alert.StartsAt.Time.Location(); loc != time.UTC {
		t.Fatalf("startsAt location = %s, want UTC", loc)
	}
}

func TestPayloadDigestIsStable(t *testing.T) {
	body := []byte(`{"alerts":[{"status":"firing"}]}`)
	first := PayloadDigest(body)
	second := PayloadDigest(body)
	if first != second {
		t.Fatalf("digest not stable: %s vs %s", first, second)
	}
	if len(first) != 64 {
		t.Fatalf("digest length = %d, want 64 hex chars", len(first))
	}
	if other := PayloadDigest([]byte(`{"alerts":[{"status":"resolved"}]}`)); other == first {
		t.Fatal("digest must differ for different payloads")
	}
}

func TestFixtureParsesAndNormalizes(t *testing.T) {
	fixtures := []string{
		"firing_server_id.json",
		"firing_node_alias.json",
		"resolved_same_episode.json",
		"no_data_datasource.json",
		"collection_error_datasource.json",
		"group_batch_multi_node.json",
		"missing_server_deleted.json",
		"ambiguous_conflict.json",
		"sensitive_headers.json",
		"unknown_node.json",
		"synthetic_fingerprint.json",
		"no_data_variants.json",
	}
	normalizer := standardNormalizer(t)
	for _, name := range fixtures {
		t.Run(name, func(t *testing.T) {
			payload, digest := loadFixture(t, name)
			if digest == "" {
				t.Fatal("payload digest must not be empty")
			}
			result, err := normalizer.Normalize(context.Background(), payload, digest)
			if err != nil {
				t.Fatalf("Normalize() error: %v", err)
			}
			if len(result.Events) == 0 {
				t.Fatal("Normalize() produced no events")
			}
			if len(result.Rejected) != 0 {
				t.Fatalf("Normalize() rejected %d alerts: %+v", len(result.Rejected), result.Rejected)
			}
			for _, event := range result.Events {
				if !event.SignalKind.Valid() {
					t.Fatalf("invalid signal_kind %q", event.SignalKind)
				}
				if !event.State.Valid() {
					t.Fatalf("invalid state %q", event.State)
				}
				if !event.MappingStatus.Valid() {
					t.Fatalf("invalid mapping_status %q", event.MappingStatus)
				}
				if event.EventID == "" || event.EpisodeID == "" || event.DedupKey == "" {
					t.Fatal("identifiers must not be empty")
				}
				if event.PayloadSHA256 != digest {
					t.Fatalf("payload_sha256 = %q, want %q", event.PayloadSHA256, digest)
				}
			}
		})
	}
}

// errorsIs 是 errors.Is 的薄封装，避免测试文件里重复导入。
func errorsIs(err, target error) bool {
	for err != nil {
		if err == target {
			return true
		}
		unwrapper, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = unwrapper.Unwrap()
	}
	return false
}
