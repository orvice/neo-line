package grafanawebhook

import (
	"context"
	"testing"
	"time"
)

func TestMapperMatchesLabelKeysCaseInsensitively(t *testing.T) {
	mappings := newFakeMappings(map[string]string{"node=tw1": serverTW1})
	mapper := NewMapper(newFakeServers(serverTW1), mappings)

	for _, labels := range []map[string]string{
		{"server_id": serverTW1},
		{"Server_ID": serverTW1},
		{"SERVER_ID": serverTW1},
	} {
		resolution := mapper.Resolve(context.Background(), labels)
		if resolution.MappingStatus != MappingResolved {
			t.Fatalf("labels %v: mapping_status = %q, want resolved", labels, resolution.MappingStatus)
		}
		if resolution.ServerID != serverTW1 {
			t.Fatalf("labels %v: server_id = %q, want %q", labels, resolution.ServerID, serverTW1)
		}
	}

	resolution := mapper.Resolve(context.Background(), map[string]string{"Node": "tw1"})
	if resolution.MappingStatus != MappingResolved || resolution.ServerID != serverTW1 {
		t.Fatalf("Node=tw1 resolution = %+v, want resolved to %q", resolution, serverTW1)
	}
}

func TestClassifierMatchesLabelKeysCaseInsensitively(t *testing.T) {
	classifier := NewClassifier()
	alert := RawAlert{
		Status: "firing",
		Labels: map[string]string{"AlertName": "DatasourceNoData"},
	}
	signal, state, _, err := classifier.Classify(alert)
	if err != nil {
		t.Fatalf("Classify() error: %v", err)
	}
	if signal != SignalNoData || state != StateNoData {
		t.Fatalf("Classify() = (%q,%q), want (no_data,no_data)", signal, state)
	}

	reasonAlert := RawAlert{
		Status: "firing",
		Labels: map[string]string{"alertname": "X", "Grafana_State_Reason": "error"},
	}
	signal, state, _, err = classifier.Classify(reasonAlert)
	if err != nil {
		t.Fatalf("Classify() error: %v", err)
	}
	if signal != SignalCollectionError || state != StateCollectionError {
		t.Fatalf("Classify() = (%q,%q), want (collection_error,collection_error)", signal, state)
	}
}

func TestNormalizeFallsBackToGroupStatus(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload := Payload{
		Status: "firing",
		Alerts: []RawAlert{{
			// 单条告警省略 status，Grafana 在部分代理实现下会这样。
			Labels:   map[string]string{"alertname": "X", "server_id": serverTW1},
			StartsAt: flexTime{Time: testNow},
		}},
	}
	result, err := normalizer.Normalize(context.Background(), payload, "digest")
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
}

func TestNormalizeRejectsUnknownStatus(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload := Payload{
		Alerts: []RawAlert{{
			Status:   "pending",
			Labels:   map[string]string{"alertname": "X", "server_id": serverTW1},
			StartsAt: flexTime{Time: testNow},
		}},
	}
	result, err := normalizer.Normalize(context.Background(), payload, "digest")
	if !errorsIs(err, ErrNoAcceptableAlerts) {
		t.Fatalf("Normalize() error = %v, want ErrNoAcceptableAlerts", err)
	}
	if len(result.Rejected) != 1 || result.Rejected[0].Reason != ReasonInvalidStatus {
		t.Fatalf("rejected = %+v, want one invalid_status", result.Rejected)
	}
}

func TestNormalizeDoesNotMutateInputPayload(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "group_batch_multi_node.json")
	before := make([]map[string]string, len(payload.Alerts))
	for i, alert := range payload.Alerts {
		copied := make(map[string]string, len(alert.Labels))
		for k, v := range alert.Labels {
			copied[k] = v
		}
		before[i] = copied
	}

	if _, err := normalizer.Normalize(context.Background(), payload, digest); err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}

	for i, alert := range payload.Alerts {
		if len(alert.Labels) != len(before[i]) {
			t.Fatalf("alert[%d] label count changed: %d -> %d", i, len(before[i]), len(alert.Labels))
		}
		for k, v := range before[i] {
			if alert.Labels[k] != v {
				t.Fatalf("alert[%d] label %q mutated: %q -> %q", i, k, v, alert.Labels[k])
			}
		}
	}
}

func TestNormalizeDoesNotShareLabelMapWithPayload(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "firing_server_id.json")
	result, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	event := result.Events[0]
	event.MatchedLabels["alertname"] = "mutated"
	if payload.Alerts[0].Labels["alertname"] == "mutated" {
		t.Fatal("MatchedLabels must be a copy, not an alias of the payload labels")
	}
}

func TestStripURLSecretsPreservesSurroundingText(t *testing.T) {
	got := stripURLSecrets("a  https://u:p@h/x?q=1&token=t  b")
	if got != "a  https://h/x  b" {
		t.Fatalf("stripURLSecrets() = %q, want %q", got, "a  https://h/x  b")
	}
	if got := stripURLSecrets("no urls here"); got != "no urls here" {
		t.Fatalf("stripURLSecrets() = %q, want unchanged", got)
	}
	// 句末标点必须保留。
	if got := stripURLSecrets("see https://h/x?t=1."); got != "see https://h/x." {
		t.Fatalf("stripURLSecrets() = %q, want trailing period preserved", got)
	}
}

func TestSanitizerKeepsLabelWhitespace(t *testing.T) {
	// 标签值不经过空白压缩，只有摘要才压缩。
	sanitizer := NewSanitizer()
	labels := sanitizer.Labels(map[string]string{"node": "tw 1"})
	if labels["node"] != "tw 1" {
		t.Fatalf("node = %q, want whitespace preserved", labels["node"])
	}
}

func TestSummaryRespectsPriorityOrder(t *testing.T) {
	sanitizer := NewSanitizer()
	annotations := map[string]string{
		"summary":     "the summary",
		"description": "the description",
		"message":     "the message",
	}
	if got := sanitizer.Summary(annotations, "the fallback"); got != "the summary" {
		t.Fatalf("summary = %q, want the summary", got)
	}
	delete(annotations, "summary")
	if got := sanitizer.Summary(annotations, "the fallback"); got != "the description" {
		t.Fatalf("summary = %q, want the description", got)
	}
	delete(annotations, "description")
	if got := sanitizer.Summary(annotations, "the fallback"); got != "the message" {
		t.Fatalf("summary = %q, want the message", got)
	}
}

func TestNormalizePropagatesGroupMessageAsSummaryFallback(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload := Payload{
		Message: "group level message",
		Alerts: []RawAlert{{
			Status:   "firing",
			Labels:   map[string]string{"alertname": "X", "server_id": serverTW1},
			StartsAt: flexTime{Time: testNow},
		}},
	}
	result, err := normalizer.Normalize(context.Background(), payload, "digest")
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	if got := result.Events[0].Summary; got != "group level message" {
		t.Fatalf("summary = %q, want the group message fallback", got)
	}
}

func TestNormalizeRuleNameFallsBackToAlertName(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload := Payload{
		Alerts: []RawAlert{{
			Status:   "firing",
			Labels:   map[string]string{"alertname": "NeoLineMonitorDown", "server_id": serverTW1},
			StartsAt: flexTime{Time: testNow},
		}},
	}
	result, err := normalizer.Normalize(context.Background(), payload, "digest")
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	event := result.Events[0]
	if event.AlertName != "NeoLineMonitorDown" {
		t.Fatalf("alert_name = %q, want NeoLineMonitorDown", event.AlertName)
	}
	if event.RuleName != "NeoLineMonitorDown" {
		t.Fatalf("rule_name = %q, want the alert_name fallback", event.RuleName)
	}
}

func TestNormalizeCarriesServerAndMonitorIDsWhenResolved(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "firing_server_id.json")
	result, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	event := result.Events[0]
	if event.ServerID != serverTW1 {
		t.Fatalf("server_id = %q, want %q", event.ServerID, serverTW1)
	}
	if event.MonitorID != "mon_aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa" {
		t.Fatalf("monitor_id = %q, want the fixture monitor id", event.MonitorID)
	}
}

func TestTruncatedAlertsIsPropagated(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload := Payload{
		TruncatedAlerts: 4,
		Alerts: []RawAlert{{
			Status:   "firing",
			Labels:   map[string]string{"alertname": "X", "server_id": serverTW1},
			StartsAt: flexTime{Time: testNow},
		}},
	}
	result, err := normalizer.Normalize(context.Background(), payload, "digest")
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	if result.TruncatedAlerts != 4 {
		t.Fatalf("truncated_alerts = %d, want 4", result.TruncatedAlerts)
	}
}

func TestEndsAtIsNilForZeroTime(t *testing.T) {
	zero := flexTime{Time: time.Time{}}
	alert := RawAlert{
		Status:   "firing",
		Labels:   map[string]string{"alertname": "X", "server_id": serverTW1},
		StartsAt: flexTime{Time: testNow},
		EndsAt:   zero,
	}
	normalizer := standardNormalizer(t)
	result, err := normalizer.Normalize(context.Background(), Payload{Alerts: []RawAlert{alert}}, "digest")
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	if result.Events[0].EndsAt != nil {
		t.Fatalf("ends_at = %v, want nil", result.Events[0].EndsAt)
	}
}
