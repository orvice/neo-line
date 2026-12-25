package grafanawebhook

import (
	"context"
	"testing"
	"time"
)

func TestClassifyFourStates(t *testing.T) {
	classifier := NewClassifier()
	cases := []struct {
		name       string
		alert      RawAlert
		wantSignal SignalKind
		wantState  LifecycleState
		wantErr    bool
	}{
		{
			name:       "metric firing",
			alert:      RawAlert{Status: "firing", Labels: map[string]string{"alertname": "NeoLineMonitorDown"}},
			wantSignal: SignalMetricAlert,
			wantState:  StateFiring,
		},
		{
			name:       "metric resolved",
			alert:      RawAlert{Status: "resolved", Labels: map[string]string{"alertname": "NeoLineMonitorDown"}},
			wantSignal: SignalMetricAlert,
			wantState:  StateResolved,
		},
		{
			name:       "datasource no data stays out of firing",
			alert:      RawAlert{Status: "firing", Labels: map[string]string{"alertname": "DatasourceNoData"}},
			wantSignal: SignalNoData,
			wantState:  StateNoData,
		},
		{
			name:       "datasource error stays out of firing",
			alert:      RawAlert{Status: "firing", Labels: map[string]string{"alertname": "DatasourceError"}},
			wantSignal: SignalCollectionError,
			wantState:  StateCollectionError,
		},
		{
			name:       "state reason nodata",
			alert:      RawAlert{Status: "firing", Labels: map[string]string{"alertname": "NeoLineNodeTrafficLow", "grafana_state_reason": "nodata"}},
			wantSignal: SignalNoData,
			wantState:  StateNoData,
		},
		{
			name:       "state reason error",
			alert:      RawAlert{Status: "firing", Labels: map[string]string{"alertname": "NeoLineNodeTrafficLow", "grafana_state_reason": "error"}},
			wantSignal: SignalCollectionError,
			wantState:  StateCollectionError,
		},
		{
			name:       "no value placeholder label",
			alert:      RawAlert{Status: "firing", Labels: map[string]string{"alertname": "X", "instance": "[no value]"}},
			wantSignal: SignalNoData,
			wantState:  StateNoData,
		},
		{
			name:       "no value placeholder annotation",
			alert:      RawAlert{Status: "firing", Labels: map[string]string{"alertname": "X"}, Annotations: map[string]string{"summary": "[no value]"}},
			wantSignal: SignalNoData,
			wantState:  StateNoData,
		},
		{
			name:       "resolved no data keeps no_data signal",
			alert:      RawAlert{Status: "resolved", Labels: map[string]string{"alertname": "DatasourceNoData"}},
			wantSignal: SignalNoData,
			wantState:  StateResolved,
		},
		{
			name:       "resolved collection error keeps error signal",
			alert:      RawAlert{Status: "resolved", Labels: map[string]string{"alertname": "DatasourceError"}},
			wantSignal: SignalCollectionError,
			wantState:  StateResolved,
		},
		{
			name:       "explicit no_data status",
			alert:      RawAlert{Status: "no_data", Labels: map[string]string{"alertname": "X"}},
			wantSignal: SignalNoData,
			wantState:  StateNoData,
		},
		{
			name:       "explicit error status",
			alert:      RawAlert{Status: "error", Labels: map[string]string{"alertname": "X"}},
			wantSignal: SignalCollectionError,
			wantState:  StateCollectionError,
		},
		{
			name:    "unknown status",
			alert:   RawAlert{Status: "pending", Labels: map[string]string{"alertname": "X"}},
			wantErr: true,
		},
		{
			name:    "empty status",
			alert:   RawAlert{Status: "", Labels: map[string]string{"alertname": "X"}},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			signal, state, reason, err := classifier.Classify(tc.alert)
			if tc.wantErr {
				if err == nil {
					t.Fatal("Classify() error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Classify() error: %v", err)
			}
			if signal != tc.wantSignal {
				t.Fatalf("signal_kind = %q, want %q", signal, tc.wantSignal)
			}
			if state != tc.wantState {
				t.Fatalf("state = %q, want %q", state, tc.wantState)
			}
			if state == StateFiring && signal != SignalMetricAlert {
				t.Fatalf("firing must imply metric_alert, got %q", signal)
			}
			if tc.wantSignal != SignalMetricAlert && reason == "" {
				t.Fatal("non-metric signals must carry a sanitized reason")
			}
		})
	}
}

func TestClassifierExtensionAllowlist(t *testing.T) {
	classifier := NewClassifier(
		WithNoDataAlertNames("NoSeries"),
		WithCollectionErrorAlertNames("QueryFailed"),
	)
	cases := []struct {
		alertname  string
		wantSignal SignalKind
		wantState  LifecycleState
	}{
		{alertname: "NoSeries", wantSignal: SignalNoData, wantState: StateNoData},
		{alertname: "noseries", wantSignal: SignalNoData, wantState: StateNoData},
		{alertname: "QueryFailed", wantSignal: SignalCollectionError, wantState: StateCollectionError},
		// 默认白名单必须仍然生效，扩展不能移除内置识别。
		{alertname: "DatasourceNoData", wantSignal: SignalNoData, wantState: StateNoData},
		{alertname: "DatasourceError", wantSignal: SignalCollectionError, wantState: StateCollectionError},
	}
	for _, tc := range cases {
		t.Run(tc.alertname, func(t *testing.T) {
			alert := RawAlert{Status: "firing", Labels: map[string]string{"alertname": tc.alertname}}
			signal, state, _, err := classifier.Classify(alert)
			if err != nil {
				t.Fatalf("Classify() error: %v", err)
			}
			if signal != tc.wantSignal || state != tc.wantState {
				t.Fatalf("Classify() = (%q,%q), want (%q,%q)", signal, state, tc.wantSignal, tc.wantState)
			}
		})
	}
}

func TestNoDataIsNeverActionable(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "no_data_datasource.json")
	result, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	event := result.Events[0]
	if event.State == StateFiring {
		t.Fatal("no_data must never be classified as firing")
	}
	if event.SignalKind != SignalNoData {
		t.Fatalf("signal_kind = %q, want no_data", event.SignalKind)
	}
	// 即便 server 已解析，无数据也不得作为自动化输入。
	if event.MappingStatus != MappingResolved {
		t.Fatalf("fixture expects a resolved mapping, got %q", event.MappingStatus)
	}
	if event.IsActionableAlert() {
		t.Fatal("no_data must never be actionable")
	}
	if event.ShouldNotify() {
		t.Fatal("no_data must never trigger a notification")
	}
}

func TestCollectionErrorIsNeverActionable(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "collection_error_datasource.json")
	result, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	event := result.Events[0]
	if event.State != StateCollectionError || event.SignalKind != SignalCollectionError {
		t.Fatalf("got (%q,%q), want (collection_error,collection_error)", event.SignalKind, event.State)
	}
	if event.IsActionableAlert() {
		t.Fatal("collection_error must never be actionable")
	}
	if event.ShouldNotify() {
		t.Fatal("collection_error must never trigger a notification")
	}
}

func TestFiringMetricIsActionable(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "firing_server_id.json")
	result, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	event := result.Events[0]
	if event.State != StateFiring || event.SignalKind != SignalMetricAlert {
		t.Fatalf("got (%q,%q), want (metric_alert,firing)", event.SignalKind, event.State)
	}
	if !event.IsActionableAlert() {
		t.Fatal("a resolved-mapping metric firing alert must be actionable")
	}
	// 通知还要求 Stage 2 判定为 created，此处尚未落库。
	if event.ShouldNotify() {
		t.Fatal("ShouldNotify must require DispositionCreated")
	}
	event.Disposition = DispositionCreated
	if !event.ShouldNotify() {
		t.Fatal("created firing metric alert must notify")
	}
}

func TestShouldNotifyRequiresResolvedMapping(t *testing.T) {
	event := NormalizedAlertEvent{
		State:         StateFiring,
		SignalKind:    SignalMetricAlert,
		MappingStatus: MappingAmbiguous,
		Disposition:   DispositionCreated,
	}
	if event.ShouldNotify() {
		t.Fatal("ambiguous mapping must not notify")
	}
	event.MappingStatus = MappingResolved
	event.ServerID = ""
	if event.ShouldNotify() {
		t.Fatal("resolved mapping without server_id must not notify")
	}
	event.ServerID = serverTW1
	if !event.ShouldNotify() {
		t.Fatal("created firing metric alert with resolved server must notify")
	}
	event.Disposition = DispositionDeduplicated
	if event.ShouldNotify() {
		t.Fatal("deduplicated delivery must not notify")
	}
}

func TestResolvedEventNotifiesOnlyForMetricAlerts(t *testing.T) {
	metric := NormalizedAlertEvent{
		State:         StateResolved,
		SignalKind:    SignalMetricAlert,
		MappingStatus: MappingResolved,
		ServerID:      serverTW1,
		Disposition:   DispositionCreated,
	}
	if !metric.ShouldNotify() {
		t.Fatal("resolved metric alert must notify")
	}
	noData := metric
	noData.SignalKind = SignalNoData
	if noData.ShouldNotify() {
		t.Fatal("resolved no_data must not notify")
	}
	collectionErr := metric
	collectionErr.SignalKind = SignalCollectionError
	if collectionErr.ShouldNotify() {
		t.Fatal("resolved collection_error must not notify")
	}
}

func TestLifecycleStateHelpers(t *testing.T) {
	active := []LifecycleState{StateFiring, StateNoData, StateCollectionError}
	for _, state := range active {
		if !state.Active() {
			t.Fatalf("%q should be active", state)
		}
		if !state.Valid() {
			t.Fatalf("%q should be valid", state)
		}
	}
	if StateResolved.Active() {
		t.Fatal("resolved must not be active")
	}
	if LifecycleState("pending").Valid() {
		t.Fatal("unknown state must not be valid")
	}
	if SignalKind("other").Valid() {
		t.Fatal("unknown signal_kind must not be valid")
	}
	if MappingStatus("other").Valid() {
		t.Fatal("unknown mapping_status must not be valid")
	}
	if Disposition("other").Valid() {
		t.Fatal("unknown disposition must not be valid")
	}
}

func TestNormalizeRejectsBadAlertsPerItem(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload := Payload{
		Receiver: "neoline-alerts",
		GroupKey: "g",
		Alerts: []RawAlert{
			// 缺少 startsAt
			{Status: "firing", Labels: map[string]string{"alertname": "A", "server_id": serverTW1}},
			// 无 fingerprint 且无任何标签 → 无身份
			{Status: "firing", StartsAt: flexTime{Time: testNow}},
			// 合法条目
			{
				Status:   "firing",
				Labels:   map[string]string{"alertname": "A", "server_id": serverTW1},
				StartsAt: flexTime{Time: testNow},
			},
		},
	}
	result, err := normalizer.Normalize(context.Background(), payload, "digest")
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	if len(result.Events) != 1 {
		t.Fatalf("accepted %d events, want 1", len(result.Events))
	}
	if len(result.Rejected) != 2 {
		t.Fatalf("rejected %d alerts, want 2", len(result.Rejected))
	}
	if result.Rejected[0].Index != 0 || result.Rejected[0].Reason != ReasonMissingStartsAt {
		t.Fatalf("rejected[0] = %+v, want index 0 reason %s", result.Rejected[0], ReasonMissingStartsAt)
	}
	if result.Rejected[1].Index != 1 || result.Rejected[1].Reason != ReasonMissingIdentity {
		t.Fatalf("rejected[1] = %+v, want index 1 reason %s", result.Rejected[1], ReasonMissingIdentity)
	}
}

func TestNormalizeReturnsErrorWhenNothingAcceptable(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload := Payload{Alerts: []RawAlert{{Status: "firing", Labels: map[string]string{"alertname": "A"}}}}
	result, err := normalizer.Normalize(context.Background(), payload, "digest")
	if !errorsIs(err, ErrNoAcceptableAlerts) {
		t.Fatalf("Normalize() error = %v, want ErrNoAcceptableAlerts", err)
	}
	if len(result.Events) != 0 {
		t.Fatalf("accepted %d events, want 0", len(result.Events))
	}
	if len(result.Rejected) != 1 {
		t.Fatalf("rejected %d alerts, want 1", len(result.Rejected))
	}
}

func TestNormalizeUsesInjectedClock(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "firing_server_id.json")
	result, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	event := result.Events[0]
	if !event.ReceivedAt.Equal(testNow) || !event.LastSeenAt.Equal(testNow) {
		t.Fatalf("received/last seen = %s/%s, want %s", event.ReceivedAt, event.LastSeenAt, testNow)
	}
	if event.DeliveryCount != 1 {
		t.Fatalf("delivery_count = %d, want 1", event.DeliveryCount)
	}
	if event.EndsAt != nil {
		t.Fatalf("ends_at = %v, want nil for an unfinished alert", event.EndsAt)
	}
	if event.ReceivedAt.Location() != time.UTC {
		t.Fatalf("received_at location = %s, want UTC", event.ReceivedAt.Location())
	}
}

func TestNormalizeGroupMetadataIsPropagated(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "group_batch_multi_node.json")
	result, err := normalizer.Normalize(context.Background(), payload, digest)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}
	if len(result.Events) != 3 {
		t.Fatalf("accepted %d events, want 3", len(result.Events))
	}
	if result.GroupKey == "" || result.Receiver != "neoline-alerts" {
		t.Fatalf("group metadata not propagated: %+v", result)
	}
	for _, event := range result.Events {
		if event.GroupKey != result.GroupKey {
			t.Fatalf("event group_key = %q, want %q", event.GroupKey, result.GroupKey)
		}
		if event.Receiver != result.Receiver {
			t.Fatalf("event receiver = %q, want %q", event.Receiver, result.Receiver)
		}
	}
}
