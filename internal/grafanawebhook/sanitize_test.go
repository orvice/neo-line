package grafanawebhook

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSanitizerDropsSensitiveLabels(t *testing.T) {
	sanitizer := NewSanitizer()
	labels := sanitizer.Labels(map[string]string{
		"alertname":     "NeoLineMonitorDown",
		"severity":      "critical",
		"authorization": "Bearer super-secret",
		"api_token":     "tok_live_123",
		"cookie":        "session=deadbeef",
		"x_secret":      "shhh",
		"private_key":   "-----BEGIN PRIVATE KEY-----",
		"session_id":    "sess-1",
		"unknown_key":   "kept out by allowlist",
	})
	if labels["alertname"] != "NeoLineMonitorDown" {
		t.Fatalf("alertname = %q, want NeoLineMonitorDown", labels["alertname"])
	}
	if labels["severity"] != "critical" {
		t.Fatalf("severity = %q, want critical", labels["severity"])
	}
	for _, key := range []string{"authorization", "api_token", "cookie", "x_secret", "private_key", "session_id", "unknown_key"} {
		if _, ok := labels[key]; ok {
			t.Fatalf("label %q must be dropped", key)
		}
	}
}

func TestSanitizerDropsLabelWithSensitiveValue(t *testing.T) {
	sanitizer := NewSanitizer()
	labels := sanitizer.Labels(map[string]string{
		"alertname": "X",
		"node":      "tw1",
		// 键本身无害，但值里带 token。
		"instance": "https://user:pw@host/metrics?token=abc",
	})
	if _, ok := labels["instance"]; ok {
		t.Fatal("label whose value contains a secret marker must be dropped")
	}
	if labels["node"] != "tw1" {
		t.Fatalf("node = %q, want tw1", labels["node"])
	}
}

func TestSanitizerStripsURLSecrets(t *testing.T) {
	sanitizer := NewSanitizer()
	summary := sanitizer.Summary(map[string]string{
		"summary": "see https://grafana.internal.example.com/d/abc?orgId=1&from=now-6h for details",
	}, "")
	if strings.Contains(summary, "orgId") || strings.Contains(summary, "from=") {
		t.Fatalf("summary kept URL query parameters: %q", summary)
	}
	if !strings.Contains(summary, "https://grafana.internal.example.com/d/abc") {
		t.Fatalf("summary lost the URL path: %q", summary)
	}
}

func TestSanitizerStripsURLUserinfo(t *testing.T) {
	sanitizer := NewSanitizer()
	summary := sanitizer.Summary(map[string]string{
		"summary": "probe at https://admin:hunter2@probe.internal.example.com/status failed",
	}, "")
	if strings.Contains(summary, "hunter2") || strings.Contains(summary, "admin:") {
		t.Fatalf("summary kept URL userinfo: %q", summary)
	}
	if !strings.Contains(summary, "probe.internal.example.com/status") {
		t.Fatalf("summary lost the host: %q", summary)
	}
}

func TestSanitizerDropsSummaryWithSecretMarker(t *testing.T) {
	sanitizer := NewSanitizer()
	if got := sanitizer.Summary(map[string]string{"summary": "request used token abc123"}, ""); got != "" {
		t.Fatalf("summary = %q, want empty when it mentions a secret", got)
	}
}

func TestSanitizerFallsBackThroughAnnotationKeys(t *testing.T) {
	sanitizer := NewSanitizer()
	if got := sanitizer.Summary(map[string]string{"description": "from description"}, ""); got != "from description" {
		t.Fatalf("summary = %q, want the description fallback", got)
	}
	if got := sanitizer.Summary(nil, "from message"); got != "from message" {
		t.Fatalf("summary = %q, want the message fallback", got)
	}
}

func TestSanitizerTruncatesLongSummary(t *testing.T) {
	sanitizer := NewSanitizer()
	long := strings.Repeat("告", MaxSummaryLength+100)
	got := sanitizer.Summary(map[string]string{"summary": long}, "")
	if utf8.RuneCountInString(got) != MaxSummaryLength {
		t.Fatalf("summary rune count = %d, want %d", utf8.RuneCountInString(got), MaxSummaryLength)
	}
	if !utf8.ValidString(got) {
		t.Fatal("truncated summary must stay valid UTF-8")
	}
}

func TestSanitizerCollapsesWhitespace(t *testing.T) {
	sanitizer := NewSanitizer()
	got := sanitizer.Summary(map[string]string{"summary": "line one\n\n\tline two   line three"}, "")
	if strings.ContainsAny(got, "\n\t") {
		t.Fatalf("summary still contains control whitespace: %q", got)
	}
	if got != "line one line two line three" {
		t.Fatalf("summary = %q, want collapsed whitespace", got)
	}
}

func TestSanitizerValuesKeepsOnlyNumbers(t *testing.T) {
	sanitizer := NewSanitizer()
	raw := map[string]json.RawMessage{
		"A": json.RawMessage(`0`),
		"B": json.RawMessage(`3.5`),
		"C": json.RawMessage(`"42.5"`),
		"D": json.RawMessage(`"not-a-number"`),
		"E": json.RawMessage(`[1,2,3]`),
		"F": json.RawMessage(`null`),
		"G": json.RawMessage(`{"value": 7}`),
	}
	values := sanitizer.Values(raw)
	want := map[string]float64{"A": 0, "B": 3.5, "C": 42.5, "E": 1, "G": 7}
	for key, wantValue := range want {
		got, ok := values[key]
		if !ok {
			t.Fatalf("values[%q] missing", key)
		}
		if got != wantValue {
			t.Fatalf("values[%q] = %v, want %v", key, got, wantValue)
		}
	}
	for _, key := range []string{"D", "F"} {
		if _, ok := values[key]; ok {
			t.Fatalf("values[%q] must be dropped", key)
		}
	}
}

func TestSanitizerValuesRejectsNonFinite(t *testing.T) {
	sanitizer := NewSanitizer()
	values := sanitizer.Values(map[string]json.RawMessage{
		"A": json.RawMessage(`1e400`),
	})
	if len(values) != 0 {
		t.Fatalf("values = %v, want empty for out-of-range numbers", values)
	}
}

func TestSanitizerValuesCapsEntryCount(t *testing.T) {
	sanitizer := NewSanitizer()
	raw := make(map[string]json.RawMessage, maxValuesCount*2)
	for i := 0; i < maxValuesCount*2; i++ {
		raw["ref"+string(rune('A'+i%26))+string(rune('a'+i/26))] = json.RawMessage(`1`)
	}
	values := sanitizer.Values(raw)
	if len(values) > maxValuesCount {
		t.Fatalf("values count = %d, want <= %d", len(values), maxValuesCount)
	}
}

func TestSanitizerCustomAllowlist(t *testing.T) {
	sanitizer := NewSanitizer(WithLabelAllowlist("datacenter"))
	labels := sanitizer.Labels(map[string]string{"datacenter": "sg1", "alertname": "X"})
	if labels["datacenter"] != "sg1" {
		t.Fatalf("custom allowlist not applied: %v", labels)
	}
	if labels["alertname"] != "X" {
		t.Fatal("default allowlist must survive custom options")
	}
}

func TestSanitizerCustomSensitiveSubstring(t *testing.T) {
	sanitizer := NewSanitizer(WithSensitiveSubstrings("internal-host"))
	labels := sanitizer.Labels(map[string]string{"instance": "internal-host-1"})
	if _, ok := labels["instance"]; ok {
		t.Fatal("custom sensitive substring not applied")
	}
}

func TestSanitizerIsSafeToShare(t *testing.T) {
	// 同一 sanitizer 必须能被并发复用（只读状态）。
	sanitizer := NewSanitizer()
	labels := sanitizer.Labels(map[string]string{"alertname": "X", "node": "tw1"})
	labels["alertname"] = "mutated"
	again := sanitizer.Labels(map[string]string{"alertname": "X", "node": "tw1"})
	if again["alertname"] != "X" {
		t.Fatal("Labels must return a copy, not shared state")
	}
}

func TestNormalizeFixtureSanitizesSecrets(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "sensitive_headers.json")
	result, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	event := result.Events[0]

	for _, key := range []string{"authorization", "api_token", "cookie"} {
		if _, ok := event.MatchedLabels[key]; ok {
			t.Fatalf("matched_labels leaked %q", key)
		}
	}
	// 摘要里既不能有 token 明文，也不能有 URL query。
	rendered := event.Summary
	for _, marker := range []string{"tok_live_abcdef123456", "orgId", "api_key", "hunter2"} {
		if strings.Contains(rendered, marker) {
			t.Fatalf("summary leaked %q: %q", marker, rendered)
		}
	}
	// values 只保留纯数值：A=0 是数字，E="42.5" 可解析，C 数组取首个数值，
	// B（非数字字符串）与 D（null）必须被丢弃。
	if _, ok := event.Values["B"]; ok {
		t.Fatal("values[B] must be dropped: not a number")
	}
	if _, ok := event.Values["D"]; ok {
		t.Fatal("values[D] must be dropped: null")
	}
	if got, ok := event.Values["C"]; !ok || got != 1 {
		t.Fatalf("values[C] = (%v,%v), want (1,true): first numeric element", got, ok)
	}
	if got, ok := event.Values["E"]; !ok || got != 42.5 {
		t.Fatalf("values[E] = (%v,%v), want (42.5,true)", got, ok)
	}
	// 载荷摘要存在，但原文没有被保存。
	if event.PayloadSHA256 == "" {
		t.Fatal("payload_sha256 must be set")
	}
	if strings.Contains(rendered, "payload_sha256") {
		t.Fatal("summary must not embed internal fields")
	}
}

func TestNoDataVariantsAreNeverFiring(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "no_data_variants.json")
	result, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	if len(result.Events) != 2 {
		t.Fatalf("accepted %d events, want 2", len(result.Events))
	}
	for _, event := range result.Events {
		if event.State == StateFiring {
			t.Fatalf("event %q fell into firing from a no-data variant", event.EventID)
		}
		if event.SignalKind != SignalNoData {
			t.Fatalf("signal_kind = %q, want no_data", event.SignalKind)
		}
		if event.IsActionableAlert() || event.ShouldNotify() {
			t.Fatalf("no-data variant %q must be inert", event.EventID)
		}
	}
}

func TestNormalizedEventHasNoRawPayloadFields(t *testing.T) {
	// 冻结契约不得包含任何承载原始请求的字段。用 JSON 标签做一次兜底检查。
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "sensitive_headers.json")
	result, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	encoded, err := json.Marshal(result.Events[0])
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	rendered := string(encoded)
	for _, forbidden := range []string{"tok_live_abcdef123456", "super-secret-token-value", "deadbeef", "hunter2", "orgId=1"} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("serialized event leaked %q: %s", forbidden, rendered)
		}
	}
}
