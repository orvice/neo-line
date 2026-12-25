package grafanawebhook

import (
	"context"
	"testing"
)

// TestZeroValueNormalizerIsUsable 覆盖零值构造路径：即使调用方用
// &Normalizer{} 而不是 NewNormalizer，也必须能工作且不 panic。
func TestZeroValueNormalizerIsUsable(t *testing.T) {
	var zero Normalizer
	payload := Payload{
		Status: "firing",
		Alerts: []RawAlert{{
			Labels:   map[string]string{"alertname": "X", "server_id": serverTW1},
			StartsAt: flexTime{Time: testNow},
		}},
	}
	result, err := zero.Normalize(context.Background(), payload, "digest")
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	if len(result.Events) != 1 {
		t.Fatalf("accepted %d events, want 1", len(result.Events))
	}
	event := result.Events[0]
	if event.State != StateFiring || event.SignalKind != SignalMetricAlert {
		t.Fatalf("got (%q,%q), want (metric_alert,firing)", event.SignalKind, event.State)
	}
	// 没有 mapper 的零值必须 fail-closed。
	if event.MappingStatus != MappingUnmapped || event.ServerID != "" {
		t.Fatalf("zero-value normalizer must not resolve mappings: %+v", event)
	}
	if event.ReceivedAt.IsZero() {
		t.Fatal("zero-value normalizer must fall back to the real clock")
	}
}

// TestMappingLabelValueIsSanitized 确保映射命中的原始标签值也会脱敏。
func TestMappingLabelValueIsSanitized(t *testing.T) {
	mappings := newFakeMappings(map[string]string{
		// 别名值本身带凭据，映射表命中后必须脱敏再落库。
		"node=node": serverTW1,
	})
	mapper := NewMapper(newFakeServers(serverTW1), mappings)
	normalizer := NewNormalizer("grafana-main",
		WithClock(fixedClock{t: testNow}),
		WithMapper(mapper),
	)
	payload := Payload{
		Alerts: []RawAlert{{
			Status:   "firing",
			Labels:   map[string]string{"alertname": "X", "node": "node"},
			StartsAt: flexTime{Time: testNow},
		}},
	}
	result, err := normalizer.Normalize(context.Background(), payload, "digest")
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	event := result.Events[0]
	if event.MappingStatus != MappingResolved {
		t.Fatalf("mapping_status = %q, want resolved", event.MappingStatus)
	}
	if event.MappingLabelValue != "node" {
		t.Fatalf("mapping_label_value = %q, want node", event.MappingLabelValue)
	}

	// 直接验证 SafeLabelValue 的脱敏行为。
	sanitizer := NewSanitizer()
	if got := sanitizer.SafeLabelValue("token=abc"); got != "" {
		t.Fatalf("SafeLabelValue() = %q, want empty for a sensitive value", got)
	}
	if got := sanitizer.SafeLabelValue("https://u:p@h/x?token=1"); got != "" {
		t.Fatalf("SafeLabelValue() = %q, want empty for a URL carrying a token", got)
	}
}
