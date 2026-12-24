package grafanawebhook

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
)

// countingSink 记录 EventSink 被调用的次数与内容，用于断言“绝不重复通知”。
type countingSink struct {
	mu        sync.Mutex
	delivered []NormalizedAlertEvent
	failNext  error
}

func (s *countingSink) DeliverEvent(_ context.Context, event NormalizedAlertEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNext != nil {
		err := s.failNext
		s.failNext = nil
		return err
	}
	s.delivered = append(s.delivered, event)
	return nil
}

func (s *countingSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.delivered)
}

func (s *countingSink) events() []NormalizedAlertEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]NormalizedAlertEvent, len(s.delivered))
	copy(out, s.delivered)
	return out
}

// newTestProcessor 构造一套带内存存储与计数 sink 的处理器。
//
// 默认预置 node=tw1/tw2/tw3 的显式映射，使测试反映生产配置：仅靠
// labels.node 的告警必须经映射表才能解析到 Server。
func newTestProcessor(t *testing.T, opts ...MemoryStoreOption) (*Processor, *MemoryStore, *countingSink) {
	t.Helper()
	store := NewMemoryStore(append([]MemoryStoreOption{WithMemoryServers(serverTW1, serverTW2, serverTW3)}, opts...)...)
	seedNodeMappings(t, store)
	normalizer := NewNormalizer("grafana-main",
		WithClock(fixedClock{t: testNow}),
		WithMapper(NewMapper(store, store)),
	)
	sink := &countingSink{}
	processor := NewProcessor(store, normalizer,
		WithProcessorClock(fixedClock{t: testNow}),
		WithProcessorSink(sink),
	)
	return processor, store, sink
}

// seedNodeMappings 预置 node 别名映射。
func seedNodeMappings(t *testing.T, store *MemoryStore) {
	t.Helper()
	ctx := context.Background()
	for _, entry := range []struct {
		labelValue string
		serverID   string
	}{
		{labelValue: "tw1", serverID: serverTW1},
		{labelValue: "tw2", serverID: serverTW2},
		{labelValue: "tw3", serverID: serverTW3},
	} {
		if _, err := store.UpsertServerMapping(ctx, ServerMapping{
			LabelKey:   "node",
			LabelValue: entry.labelValue,
			ServerID:   entry.serverID,
		}); err != nil {
			t.Fatalf("seed mapping node=%s: %v", entry.labelValue, err)
		}
	}
}

// fixtureBody 读取 testdata 中的原始字节，供处理器端到端使用。
func fixtureBody(t *testing.T, name string) []byte {
	t.Helper()
	payload, _ := loadFixture(t, name)
	body, err := marshalPayload(payload)
	if err != nil {
		t.Fatalf("marshal fixture %s: %v", name, err)
	}
	return body
}

func TestProcessorAcceptsFiringAndNotifiesOnce(t *testing.T) {
	processor, store, sink := newTestProcessor(t)
	body := fixtureBody(t, "firing_server_id.json")

	result, err := processor.ProcessPayload(context.Background(), body)
	if err != nil {
		t.Fatalf("ProcessPayload: %v", err)
	}
	if !result.OK() {
		t.Fatalf("result not OK: %+v", result)
	}
	if result.Accepted != 1 || result.Created != 1 {
		t.Fatalf("accepted/created = %d/%d, want 1/1", result.Accepted, result.Created)
	}
	if result.Notified != 1 || sink.count() != 1 {
		t.Fatalf("notified = %d, sink = %d, want 1/1", result.Notified, sink.count())
	}
	delivered := sink.events()[0]
	if delivered.ServerID != serverTW1 {
		t.Fatalf("delivered server_id = %q, want %q", delivered.ServerID, serverTW1)
	}
	if !delivered.IsActionableAlert() {
		t.Fatal("delivered event must be actionable")
	}
	episode, err := store.GetEpisode(context.Background(), delivered.EpisodeID)
	if err != nil {
		t.Fatalf("GetEpisode: %v", err)
	}
	if episode.State != StateFiring {
		t.Fatalf("episode state = %q, want firing", episode.State)
	}
}

func TestProcessorDeduplicatesRepeatedDelivery(t *testing.T) {
	processor, _, sink := newTestProcessor(t)
	body := fixtureBody(t, "firing_server_id.json")
	ctx := context.Background()

	first, err := processor.ProcessPayload(ctx, body)
	if err != nil {
		t.Fatalf("first ProcessPayload: %v", err)
	}
	if first.Notified != 1 {
		t.Fatalf("first notified = %d, want 1", first.Notified)
	}
	second, err := processor.ProcessPayload(ctx, body)
	if err != nil {
		t.Fatalf("second ProcessPayload: %v", err)
	}
	if second.Deduplicated != 1 {
		t.Fatalf("second deduplicated = %d, want 1", second.Deduplicated)
	}
	if second.Notified != 0 {
		t.Fatalf("second notified = %d, want 0", second.Notified)
	}
	if sink.count() != 1 {
		t.Fatalf("sink count = %d, want 1 (no duplicate notification)", sink.count())
	}
}

func TestProcessorDoesNotNotifyNoDataOrCollectionError(t *testing.T) {
	cases := []struct {
		fixture string
		want    LifecycleState
	}{
		{fixture: "no_data_datasource.json", want: StateNoData},
		{fixture: "collection_error_datasource.json", want: StateCollectionError},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			processor, store, sink := newTestProcessor(t)
			result, err := processor.ProcessPayload(context.Background(), fixtureBody(t, tc.fixture))
			if err != nil {
				t.Fatalf("ProcessPayload: %v", err)
			}
			if result.Accepted != 1 {
				t.Fatalf("accepted = %d, want 1", result.Accepted)
			}
			if result.Notified != 0 || sink.count() != 0 {
				t.Fatalf("notified = %d, sink = %d, want 0 (no-data must not notify)", result.Notified, sink.count())
			}
			episode, err := store.GetEpisode(context.Background(), result.Events[0].EpisodeID)
			if err != nil {
				t.Fatalf("GetEpisode: %v", err)
			}
			if episode.State != tc.want {
				t.Fatalf("state = %q, want %q", episode.State, tc.want)
			}
			if episode.State == StateFiring {
				t.Fatal("no-data/collection-error must never be stored as firing")
			}
		})
	}
}

func TestProcessorUnknownNodeIsRecordedButNotActionable(t *testing.T) {
	processor, store, sink := newTestProcessor(t)
	result, err := processor.ProcessPayload(context.Background(), fixtureBody(t, "unknown_node.json"))
	if err != nil {
		t.Fatalf("ProcessPayload: %v", err)
	}
	if result.Accepted != 1 {
		t.Fatalf("accepted = %d, want 1 (unmapped events are still recorded)", result.Accepted)
	}
	if result.Notified != 0 || sink.count() != 0 {
		t.Fatalf("unmapped event must not notify, got notified=%d", result.Notified)
	}
	event := result.Events[0]
	if event.MappingStatus != MappingUnmapped || event.ServerID != "" {
		t.Fatalf("event mapping = (%q,%q), want (unmapped,\"\")", event.MappingStatus, event.ServerID)
	}
	if event.IsActionableAlert() {
		t.Fatal("unmapped event must not be actionable")
	}
	// 仍然可查询，供运维追溯。
	stored, err := store.GetAlertEvent(context.Background(), event.EventID)
	if err != nil {
		t.Fatalf("GetAlertEvent: %v", err)
	}
	if stored.MappingStatus != MappingUnmapped {
		t.Fatalf("stored mapping_status = %q, want unmapped", stored.MappingStatus)
	}
}

func TestProcessorNodeAliasMappingNotifies(t *testing.T) {
	processor, _, sink := newTestProcessor(t)
	result, err := processor.ProcessPayload(context.Background(), fixtureBody(t, "firing_node_alias.json"))
	if err != nil {
		t.Fatalf("ProcessPayload: %v", err)
	}
	if result.Notified != 1 {
		t.Fatalf("notified = %d, want 1 (node alias should resolve)", result.Notified)
	}
	if result.Events[0].ServerID != serverTW1 {
		t.Fatalf("server_id = %q, want %q", result.Events[0].ServerID, serverTW1)
	}
	if result.Events[0].MappingSource != MappingSourceTable {
		t.Fatalf("mapping_source = %q, want %q", result.Events[0].MappingSource, MappingSourceTable)
	}
	if sink.count() != 1 {
		t.Fatalf("sink = %d, want 1", sink.count())
	}
}

func TestProcessorAmbiguousMappingDoesNotNotify(t *testing.T) {
	// 预置的 node=tw2 → tw2 与载荷里的 server_id=tw1 冲突，正是本用例要验证的。
	processor, _, sink := newTestProcessor(t)
	result, err := processor.ProcessPayload(context.Background(), fixtureBody(t, "ambiguous_conflict.json"))
	if err != nil {
		t.Fatalf("ProcessPayload: %v", err)
	}
	if result.Notified != 0 || sink.count() != 0 {
		t.Fatalf("ambiguous mapping must not notify, got notified=%d", result.Notified)
	}
	if result.Events[0].MappingStatus != MappingAmbiguous {
		t.Fatalf("mapping_status = %q, want ambiguous", result.Events[0].MappingStatus)
	}
	if result.Events[0].ServerID != "" {
		t.Fatalf("server_id = %q, want empty on conflict", result.Events[0].ServerID)
	}
}

func TestProcessorRejectsMalformedPayload(t *testing.T) {
	processor, _, sink := newTestProcessor(t)
	cases := []struct {
		name string
		body string
		want error
	}{
		{name: "empty", body: "  ", want: ErrEmptyPayload},
		{name: "invalid json", body: "{", want: ErrInvalidPayload},
		{name: "no alerts", body: `{"alerts":[]}`, want: ErrInvalidPayload},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := processor.ProcessPayload(context.Background(), []byte(tc.body)); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
	if sink.count() != 0 {
		t.Fatalf("malformed payload must not notify, got %d", sink.count())
	}
}

func TestProcessorRejectsAllUnacceptableAlerts(t *testing.T) {
	processor, _, sink := newTestProcessor(t)
	// 缺少 startsAt 的单条告警：整组不可接受。
	body := []byte(`{"status":"firing","alerts":[{"status":"firing","labels":{"alertname":"X","server_id":"` + serverTW1 + `"}}]}`)
	result, err := processor.ProcessPayload(context.Background(), body)
	if !errors.Is(err, ErrNoAcceptableAlerts) {
		t.Fatalf("error = %v, want ErrNoAcceptableAlerts", err)
	}
	if result.Accepted != 0 {
		t.Fatalf("accepted = %d, want 0", result.Accepted)
	}
	if len(result.Rejected) != 1 || result.Rejected[0].Reason != ReasonMissingStartsAt {
		t.Fatalf("rejected = %+v, want one missing_starts_at", result.Rejected)
	}
	if sink.count() != 0 {
		t.Fatalf("rejected payload must not notify, got %d", sink.count())
	}
}

func TestProcessorMixedBatchIsolatesBadEntries(t *testing.T) {
	processor, _, sink := newTestProcessor(t)
	// 一条合法 + 一条缺少 startsAt + 一条未知节点：合法条必须照常处理。
	body := []byte(`{
		"receiver":"neoline-alerts","status":"firing","groupKey":"g",
		"alerts":[
			{"status":"firing","labels":{"alertname":"A","server_id":"` + serverTW1 + `"},"startsAt":"2026-12-24T10:00:00Z","fingerprint":"fp-good"},
			{"status":"firing","labels":{"alertname":"A","server_id":"` + serverTW1 + `"},"fingerprint":"fp-bad"},
			{"status":"firing","labels":{"alertname":"A","node":"ghost"},"startsAt":"2026-12-24T10:00:00Z","fingerprint":"fp-unknown"}
		]
	}`)
	result, err := processor.ProcessPayload(context.Background(), body)
	if err != nil {
		t.Fatalf("ProcessPayload: %v", err)
	}
	if result.Accepted != 2 {
		t.Fatalf("accepted = %d, want 2", result.Accepted)
	}
	if len(result.Rejected) != 1 || result.Rejected[0].Reason != ReasonMissingStartsAt {
		t.Fatalf("rejected = %+v, want one missing_starts_at", result.Rejected)
	}
	if result.Notified != 1 || sink.count() != 1 {
		t.Fatalf("notified = %d, want 1 (only the mapped alert)", result.Notified)
	}
}

// TestProcessorStoreFailureIsFailClosed 验证核心不变量：
// 存储失败时既不报告成功，也绝不触发 EventSink。
func TestProcessorStoreFailureIsFailClosed(t *testing.T) {
	processor, store, sink := newTestProcessor(t)
	store.SetFaultHook(func(string) error { return errors.New("mongo unavailable") })

	result, err := processor.ProcessPayload(context.Background(), fixtureBody(t, "firing_server_id.json"))
	if err == nil {
		t.Fatal("ProcessPayload must fail when the store fails")
	}
	if !errors.Is(err, ErrStoreUnavailable) {
		t.Fatalf("error = %v, want ErrStoreUnavailable", err)
	}
	if result.Accepted != 0 {
		t.Fatalf("accepted = %d, want 0 (must never count a failed write as accepted)", result.Accepted)
	}
	if result.Created != 0 {
		t.Fatalf("created = %d, want 0", result.Created)
	}
	if result.Failed != 1 {
		t.Fatalf("failed = %d, want 1", result.Failed)
	}
	if result.OK() {
		t.Fatal("OK() must be false when Failed > 0")
	}
	if result.Notified != 0 || sink.count() != 0 {
		t.Fatalf("notified = %d, sink = %d, want 0 (must not notify before persisting)", result.Notified, sink.count())
	}
	if len(result.Failures) != 1 || result.Failures[0].EventID == "" {
		t.Fatalf("failures = %+v, want one entry with an event id", result.Failures)
	}
}

// TestProcessorRecoversAfterStoreFailure 验证故障恢复后的重投：
// 首次成功落库并精确通知 1 次；再次重复投递幂等去重、不再通知。
func TestProcessorRecoversAfterStoreFailure(t *testing.T) {
	processor, store, sink := newTestProcessor(t)
	body := fixtureBody(t, "firing_server_id.json")
	ctx := context.Background()

	store.SetFaultHook(func(string) error { return errors.New("mongo unavailable") })
	if _, err := processor.ProcessPayload(ctx, body); err == nil {
		t.Fatal("first attempt must fail")
	}
	if sink.count() != 0 {
		t.Fatalf("sink = %d, want 0 after failure", sink.count())
	}

	// 故障恢复。
	store.SetFaultHook(nil)

	recovered, err := processor.ProcessPayload(ctx, body)
	if err != nil {
		t.Fatalf("recovery attempt: %v", err)
	}
	if recovered.Created != 1 {
		t.Fatalf("created = %d, want 1", recovered.Created)
	}
	if recovered.Notified != 1 || sink.count() != 1 {
		t.Fatalf("notified = %d, sink = %d, want 1 exactly", recovered.Notified, sink.count())
	}

	// 再次重复投递：幂等去重，不再通知。
	again, err := processor.ProcessPayload(ctx, body)
	if err != nil {
		t.Fatalf("repeat attempt: %v", err)
	}
	if again.Deduplicated != 1 {
		t.Fatalf("deduplicated = %d, want 1", again.Deduplicated)
	}
	if again.Notified != 0 || sink.count() != 1 {
		t.Fatalf("sink = %d, want 1 (no duplicate notification)", sink.count())
	}
}

// TestProcessorFaultRecoveryOnResolved 覆盖“部分事件成功、部分失败”的恢复路径：
// 故障期间的失败条必须在恢复后重投时补上，且不重复通知已成功的条。
func TestProcessorPartialFailureThenRecovery(t *testing.T) {
	processor, store, sink := newTestProcessor(t)
	body := fixtureBody(t, "group_batch_multi_node.json")
	ctx := context.Background()

	store.SetFaultHook(func(string) error { return errors.New("mongo unavailable") })
	if _, err := processor.ProcessPayload(ctx, body); err == nil {
		t.Fatal("first attempt must fail")
	}
	if sink.count() != 0 {
		t.Fatalf("sink = %d, want 0 after total failure", sink.count())
	}

	store.SetFaultHook(nil)
	result, err := processor.ProcessPayload(ctx, body)
	if err != nil {
		t.Fatalf("recovery attempt: %v", err)
	}
	if result.Accepted != 3 {
		t.Fatalf("accepted = %d, want 3", result.Accepted)
	}
	// tw1 与 tw2 解析成功会通知；tw3-unknown 未映射不通知。
	if result.Notified != 2 || sink.count() != 2 {
		t.Fatalf("notified = %d, sink = %d, want 2", result.Notified, sink.count())
	}
}

// TestProcessorConcurrentDuplicatesNotifyOnce 验证并发重复投递只通知一次。
func TestProcessorConcurrentDuplicatesNotifyOnce(t *testing.T) {
	processor, _, sink := newTestProcessor(t)
	body := fixtureBody(t, "firing_server_id.json")
	const workers = 12
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := processor.ProcessPayload(context.Background(), body); err != nil {
				errs <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent ProcessPayload error: %v", err)
	}
	if sink.count() != 1 {
		t.Fatalf("sink count = %d, want exactly 1", sink.count())
	}
}

// TestProcessorResolvedNotifiesOnce 验证 firing → resolved 各自通知一次，
// 且重复的 resolved 不再通知。
func TestProcessorResolvedNotifiesOnce(t *testing.T) {
	processor, _, sink := newTestProcessor(t)
	ctx := context.Background()

	if _, err := processor.ProcessPayload(ctx, fixtureBody(t, "firing_server_id.json")); err != nil {
		t.Fatalf("firing: %v", err)
	}
	resolved, err := processor.ProcessPayload(ctx, fixtureBody(t, "resolved_same_episode.json"))
	if err != nil {
		t.Fatalf("resolved: %v", err)
	}
	if resolved.Created != 1 || resolved.Notified != 1 {
		t.Fatalf("resolved created/notified = %d/%d, want 1/1", resolved.Created, resolved.Notified)
	}
	if sink.count() != 2 {
		t.Fatalf("sink = %d, want 2 (firing + resolved)", sink.count())
	}

	// 再次重复投递 resolved。
	again, err := processor.ProcessPayload(ctx, fixtureBody(t, "resolved_same_episode.json"))
	if err != nil {
		t.Fatalf("repeat resolved: %v", err)
	}
	if again.Deduplicated != 1 || again.Notified != 0 {
		t.Fatalf("repeat resolved dedup/notified = %d/%d, want 1/0", again.Deduplicated, again.Notified)
	}
	if sink.count() != 2 {
		t.Fatalf("sink = %d, want 2 (no duplicate resolved notification)", sink.count())
	}
}

// TestProcessorSinkFailureDoesNotRollBack 验证通知失败不影响已落库的事实，
// 也不会把本次投递标为存储失败。
func TestProcessorSinkFailureDoesNotRollBack(t *testing.T) {
	processor, store, sink := newTestProcessor(t)
	sink.failNext = errors.New("sink down")

	result, err := processor.ProcessPayload(context.Background(), fixtureBody(t, "firing_server_id.json"))
	if err != nil {
		t.Fatalf("ProcessPayload must succeed when only the sink fails: %v", err)
	}
	if result.Created != 1 {
		t.Fatalf("created = %d, want 1", result.Created)
	}
	if result.Notified != 0 {
		t.Fatalf("notified = %d, want 0 (sink failed)", result.Notified)
	}
	if sink.count() != 0 {
		t.Fatalf("sink = %d, want 0", sink.count())
	}
	// 事件仍然落库可查。
	if _, err := store.GetAlertEvent(context.Background(), result.Events[0].EventID); err != nil {
		t.Fatalf("event must still be persisted: %v", err)
	}
}

func TestProcessorWithoutSinkStillPersists(t *testing.T) {
	store := NewMemoryStore(WithMemoryServers(serverTW1))
	normalizer := NewNormalizer("grafana-main",
		WithClock(fixedClock{t: testNow}),
		WithMapper(NewMapper(store, store)),
	)
	processor := NewProcessor(store, normalizer, WithProcessorClock(fixedClock{t: testNow}))
	result, err := processor.ProcessPayload(context.Background(), fixtureBody(t, "firing_server_id.json"))
	if err != nil {
		t.Fatalf("ProcessPayload: %v", err)
	}
	if result.Created != 1 || result.Notified != 0 {
		t.Fatalf("created/notified = %d/%d, want 1/0", result.Created, result.Notified)
	}
}

func TestProcessorStaleEpisodeDoesNotNotify(t *testing.T) {
	processor, _, sink := newTestProcessor(t)
	ctx := context.Background()
	// 先投递较新的周期。
	newer := []byte(`{"receiver":"r","status":"firing","groupKey":"g","alerts":[{"status":"firing","labels":{"alertname":"A","server_id":"` + serverTW1 + `"},"startsAt":"2026-12-24T12:00:00Z","fingerprint":"fp-order"}]}`)
	if _, err := processor.ProcessPayload(ctx, newer); err != nil {
		t.Fatalf("newer: %v", err)
	}
	if sink.count() != 1 {
		t.Fatalf("sink = %d, want 1", sink.count())
	}
	// 再投递较旧的周期：判为 stale_episode 且不通知。
	older := []byte(`{"receiver":"r","status":"firing","groupKey":"g","alerts":[{"status":"firing","labels":{"alertname":"A","server_id":"` + serverTW1 + `"},"startsAt":"2026-12-24T09:00:00Z","fingerprint":"fp-order"}]}`)
	result, err := processor.ProcessPayload(ctx, older)
	if err != nil {
		t.Fatalf("older: %v", err)
	}
	if result.StaleEpisode != 1 {
		t.Fatalf("stale_episode = %d, want 1", result.StaleEpisode)
	}
	if result.Notified != 0 || sink.count() != 1 {
		t.Fatalf("sink = %d, want 1 (stale episode must not notify)", sink.count())
	}
}

func TestProcessResultHelpers(t *testing.T) {
	result := ProcessResult{Accepted: 2, Failed: 1, Rejected: []ParseError{{Index: 0, Reason: ReasonMissingStartsAt}}}
	if result.OK() {
		t.Fatal("OK() must be false when Failed > 0")
	}
	if result.Total() != 4 {
		t.Fatalf("Total() = %d, want 4", result.Total())
	}
	if !(ProcessResult{Accepted: 1}).OK() {
		t.Fatal("OK() must be true when nothing failed")
	}
}

func TestSanitizeFailureReason(t *testing.T) {
	if got := sanitizeFailureReason(ErrInvalidEvent); got != "invalid_event" {
		t.Fatalf("reason = %q, want invalid_event", got)
	}
	if got := sanitizeFailureReason(ErrTooManyConflicts); got != "too_many_conflicts" {
		t.Fatalf("reason = %q, want too_many_conflicts", got)
	}
	if got := sanitizeFailureReason(errors.New("boom")); got != "boom" {
		t.Fatalf("reason = %q, want boom", got)
	}
	if got := sanitizeFailureReason(nil); got != "" {
		t.Fatalf("reason = %q, want empty", got)
	}
	// 超长错误必须被截断，避免把基础设施细节整体写进失败记录。
	long := strings.Repeat("x", 500)
	if got := sanitizeFailureReason(errors.New(long)); len([]rune(got)) != 200 {
		t.Fatalf("reason length = %d, want 200", len([]rune(got)))
	}
}

func TestProcessorNowUsesInjectedClock(t *testing.T) {
	processor, _, _ := newTestProcessor(t)
	if got := processor.Now(); !got.Equal(testNow) {
		t.Fatalf("Now() = %s, want %s", got, testNow)
	}
}

// TestProcessorEndToEndAgainstMongo 在真实 MongoDB 上跑一遍完整流水线，
// 受 TEST_MONGO_URI 门控。
func TestProcessorEndToEndAgainstMongo(t *testing.T) {
	uri := mongoURI(t)
	store := newTestMongoStore(t, uri)
	ctx := context.Background()

	if _, err := store.UpsertServerMapping(ctx, ServerMapping{
		LabelKey:   "node",
		LabelValue: "tw1",
		ServerID:   serverTW1,
	}); err != nil {
		t.Fatalf("UpsertServerMapping: %v", err)
	}

	normalizer := NewNormalizer("grafana-main",
		WithClock(fixedClock{t: testNow}),
		WithMapper(NewMapper(store, store)),
	)
	sink := &countingSink{}
	processor := NewProcessor(store, normalizer,
		WithProcessorClock(fixedClock{t: testNow}),
		WithProcessorSink(sink),
	)

	// 1. firing 落库并通知。
	result, err := processor.ProcessPayload(ctx, fixtureBody(t, "firing_server_id.json"))
	if err != nil {
		t.Fatalf("firing: %v", err)
	}
	if result.Created != 1 || result.Notified != 1 {
		t.Fatalf("firing created/notified = %d/%d, want 1/1", result.Created, result.Notified)
	}
	episodeID := result.Events[0].EpisodeID

	// 2. 重复投递：去重不通知。
	dup, err := processor.ProcessPayload(ctx, fixtureBody(t, "firing_server_id.json"))
	if err != nil {
		t.Fatalf("duplicate: %v", err)
	}
	if dup.Deduplicated != 1 || dup.Notified != 0 {
		t.Fatalf("duplicate dedup/notified = %d/%d, want 1/0", dup.Deduplicated, dup.Notified)
	}
	if sink.count() != 1 {
		t.Fatalf("sink = %d, want 1", sink.count())
	}

	// 3. resolved 关闭同一周期并通知一次（同 fingerprint、同 startsAt）。
	resolved, err := processor.ProcessPayload(ctx, fixtureBody(t, "resolved_same_episode.json"))
	if err != nil {
		t.Fatalf("resolved: %v", err)
	}
	if resolved.Created != 1 || resolved.Notified != 1 {
		t.Fatalf("resolved created/notified = %d/%d, want 1/1", resolved.Created, resolved.Notified)
	}
	if resolved.Events[0].EpisodeID != episodeID {
		t.Fatalf("resolved episode = %q, want %q", resolved.Events[0].EpisodeID, episodeID)
	}
	episode, err := store.GetEpisode(ctx, episodeID)
	if err != nil {
		t.Fatalf("GetEpisode: %v", err)
	}
	if episode.State != StateResolved {
		t.Fatalf("episode state = %q, want resolved", episode.State)
	}
	if episode.EndsAt == nil {
		t.Fatal("resolved episode must carry ends_at")
	}

	// 4. 迟到的 firing 不得让状态倒退。
	late, err := processor.ProcessPayload(ctx, fixtureBody(t, "firing_server_id.json"))
	if err != nil {
		t.Fatalf("late firing: %v", err)
	}
	if late.StaleOutOfOrder != 1 {
		t.Fatalf("stale_out_of_order = %d, want 1", late.StaleOutOfOrder)
	}
	episode, err = store.GetEpisode(ctx, episodeID)
	if err != nil {
		t.Fatalf("GetEpisode(after late): %v", err)
	}
	if episode.State != StateResolved {
		t.Fatalf("episode state = %q, want resolved (no regression)", episode.State)
	}

	// 5. node 别名路径在真实 MongoDB 上同样解析成功。
	alias, err := processor.ProcessPayload(ctx, fixtureBody(t, "firing_node_alias.json"))
	if err != nil {
		t.Fatalf("node alias: %v", err)
	}
	if alias.Created != 1 || alias.Notified != 1 {
		t.Fatalf("alias created/notified = %d/%d, want 1/1", alias.Created, alias.Notified)
	}
	if alias.Events[0].ServerID != serverTW1 || alias.Events[0].MappingSource != MappingSourceTable {
		t.Fatalf("alias mapping = (%q,%q), want (%q,%q)",
			alias.Events[0].ServerID, alias.Events[0].MappingSource, serverTW1, MappingSourceTable)
	}

	// 6. 只读查询可用：活动态只剩 node 别名那条，已 resolved 的不在其中。
	active, _, err := store.ListActiveAlerts(ctx, ActiveAlertFilter{}, 0, "")
	if err != nil {
		t.Fatalf("ListActiveAlerts: %v", err)
	}
	if len(active) != 1 {
		t.Fatalf("active = %d, want 1", len(active))
	}
	if active[0].EpisodeID != alias.Events[0].EpisodeID {
		t.Fatalf("active episode = %q, want the alias episode", active[0].EpisodeID)
	}
	if sink.count() != 3 {
		t.Fatalf("sink = %d, want 3 (firing + resolved + alias firing)", sink.count())
	}
}

// TestMongoStoreIndexesAreCreated 验证 4 个集合的索引确实落地。
func TestMongoStoreIndexesAreCreated(t *testing.T) {
	uri := mongoURI(t)
	store := newTestMongoStore(t, uri)
	ctx := context.Background()

	expected := map[string][]string{
		CollectionEpisodes: {
			"by_episode_id", "by_fingerprint_starts_at", "by_state_starts_at", "by_server_starts_at",
		},
		CollectionEvents: {
			"by_event_id", "by_dedup_key", "by_received_at", "by_episode_received_at", "by_server_received_at",
		},
		CollectionSeries:         {"by_fingerprint"},
		CollectionServerMappings: {"by_label", "by_id", "by_server_id"},
	}
	for collection, wantNames := range expected {
		cursor, err := store.db.Collection(collection).Indexes().List(ctx)
		if err != nil {
			t.Fatalf("list indexes on %s: %v", collection, err)
		}
		var indexes []struct {
			Name string `bson:"name"`
		}
		if err := cursor.All(ctx, &indexes); err != nil {
			t.Fatalf("decode indexes on %s: %v", collection, err)
		}
		got := make(map[string]struct{}, len(indexes))
		for _, index := range indexes {
			got[index.Name] = struct{}{}
		}
		for _, want := range wantNames {
			if _, ok := got[want]; !ok {
				t.Fatalf("collection %s missing index %q (have %v)", collection, want, got)
			}
		}
	}

	// 唯一索引必须真的能拦住重复写入。
	if _, err := store.episodes().InsertOne(ctx, map[string]any{"episode_id": "gaep_dup"}); err != nil {
		t.Fatalf("insert first: %v", err)
	}
	if _, err := store.episodes().InsertOne(ctx, map[string]any{"episode_id": "gaep_dup"}); err == nil {
		t.Fatal("duplicate episode_id must be rejected by the unique index")
	}
}

// mongoURI 返回测试用 MongoDB URI，未配置时跳过当前测试。
func mongoURI(t *testing.T) string {
	t.Helper()
	uri := mongoTestURI
	if uri == "" {
		t.Skip("TEST_MONGO_URI not set")
	}
	return uri
}

// mongoTestURI 由 TestMain 从环境变量读取，便于在所有 MongoDB 用例间共享。
var mongoTestURI string
