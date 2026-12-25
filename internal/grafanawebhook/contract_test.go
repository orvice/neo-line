package grafanawebhook

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// memoryEventQuery 是一个最小实现，用来证明 EventQuery 契约可被实现，
// 并且分页/错误语义与 internal/store 的约定一致。Stage 2 会用 MongoDB
// 实现同一契约，因此本测试同时充当契约符合性基线。
type memoryEventQuery struct {
	mu     sync.Mutex
	events []NormalizedAlertEvent
	byID   map[string]NormalizedAlertEvent
}

var errNotFound = errors.New("event not found")

func newMemoryEventQuery(events ...NormalizedAlertEvent) *memoryEventQuery {
	q := &memoryEventQuery{byID: make(map[string]NormalizedAlertEvent, len(events))}
	for _, e := range events {
		q.events = append(q.events, e)
		q.byID[e.EventID] = e
	}
	return q
}

// page 应用冻结的分页语义：非正数按默认值、超过上限按上限、非法 token 报错。
func page[T any](items []T, pageSize int32, pageToken string) ([]T, string, error) {
	limit := int(NormalizePageSize(pageSize))
	offset, err := DecodePageToken(pageToken)
	if err != nil {
		return nil, "", err
	}
	if offset >= int64(len(items)) {
		return []T{}, "", nil
	}
	end := int(offset) + limit
	if end >= len(items) {
		return items[offset:], "", nil
	}
	return items[offset:end], EncodePageToken(int64(end)), nil
}

func (q *memoryEventQuery) ListAlertEvents(_ context.Context, filter AlertEventFilter, pageSize int32, pageToken string) ([]NormalizedAlertEvent, string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	matched := make([]NormalizedAlertEvent, 0, len(q.events))
	for _, e := range q.events {
		if filter.ServerID != "" && e.ServerID != filter.ServerID {
			continue
		}
		if filter.EpisodeID != "" && e.EpisodeID != filter.EpisodeID {
			continue
		}
		if filter.State != "" && e.State != filter.State {
			continue
		}
		if filter.SignalKind != "" && e.SignalKind != filter.SignalKind {
			continue
		}
		if filter.MappingStatus != "" && e.MappingStatus != filter.MappingStatus {
			continue
		}
		matched = append(matched, e)
	}
	return page(matched, pageSize, pageToken)
}

func (q *memoryEventQuery) GetAlertEvent(_ context.Context, eventID string) (NormalizedAlertEvent, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	event, ok := q.byID[eventID]
	if !ok {
		return NormalizedAlertEvent{}, errNotFound
	}
	return event, nil
}

func (q *memoryEventQuery) ListActiveAlerts(_ context.Context, filter ActiveAlertFilter, pageSize int32, pageToken string) ([]AlertEpisode, string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	episodes := make([]AlertEpisode, 0, len(q.events))
	for _, e := range q.events {
		if !e.State.Active() {
			continue
		}
		if filter.ServerID != "" && e.ServerID != filter.ServerID {
			continue
		}
		if filter.SignalKind != "" && e.SignalKind != filter.SignalKind {
			continue
		}
		episodes = append(episodes, AlertEpisode{
			EpisodeID:     e.EpisodeID,
			SignalKind:    e.SignalKind,
			State:         e.State,
			ServerID:      e.ServerID,
			StartsAt:      e.StartsAt,
			FirstSeenAt:   e.ReceivedAt,
			LastSeenAt:    e.LastSeenAt,
			MappingStatus: e.MappingStatus,
		})
	}
	return page(episodes, pageSize, pageToken)
}

func (q *memoryEventQuery) ListServerAlerts(_ context.Context, serverID string, filter ServerAlertFilter, pageSize int32, pageToken string) ([]AlertEpisode, string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	episodes := make([]AlertEpisode, 0, len(q.events))
	for _, e := range q.events {
		if serverID == "" || e.ServerID != serverID {
			continue
		}
		if filter.State != "" && e.State != filter.State {
			continue
		}
		if filter.SignalKind != "" && e.SignalKind != filter.SignalKind {
			continue
		}
		episodes = append(episodes, AlertEpisode{
			EpisodeID:     e.EpisodeID,
			SignalKind:    e.SignalKind,
			State:         e.State,
			ServerID:      e.ServerID,
			StartsAt:      e.StartsAt,
			FirstSeenAt:   e.ReceivedAt,
			LastSeenAt:    e.LastSeenAt,
			MappingStatus: e.MappingStatus,
		})
	}
	return page(episodes, pageSize, pageToken)
}

// 编译期断言：memoryEventQuery 满足冻结的 EventQuery 契约。
var _ EventQuery = (*memoryEventQuery)(nil)

// fakeSink 是内存版 EventSink，用于证明通知出口契约可用。
type fakeSink struct {
	mu        sync.Mutex
	delivered []NormalizedAlertEvent
}

func (s *fakeSink) DeliverEvent(_ context.Context, event NormalizedAlertEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delivered = append(s.delivered, event)
	return nil
}

var _ EventSink = (*fakeSink)(nil)

// buildEvents 用真实归一化流程生成事件，保证测试数据与生产形状一致。
func buildEvents(t *testing.T, fixtures ...string) []NormalizedAlertEvent {
	t.Helper()
	normalizer := standardNormalizer(t)
	var events []NormalizedAlertEvent
	for _, name := range fixtures {
		payload, digest := loadFixture(t, name)
		result, err := normalizer.Normalize(context.Background(), payload, digest)
		if err != nil {
			t.Fatalf("Normalize(%s) error: %v", name, err)
		}
		events = append(events, result.Events...)
	}
	return events
}

func TestEventQueryContractIsImplementable(t *testing.T) {
	events := buildEvents(t, "firing_server_id.json", "no_data_datasource.json")
	query := newMemoryEventQuery(events...)
	ctx := context.Background()

	all, next, err := query.ListAlertEvents(ctx, AlertEventFilter{}, 0, "")
	if err != nil {
		t.Fatalf("ListAlertEvents() error: %v", err)
	}
	if len(all) != len(events) {
		t.Fatalf("ListAlertEvents() returned %d, want %d", len(all), len(events))
	}
	if next != "" {
		t.Fatalf("nextPageToken = %q, want empty", next)
	}

	got, err := query.GetAlertEvent(ctx, events[0].EventID)
	if err != nil {
		t.Fatalf("GetAlertEvent() error: %v", err)
	}
	if got.EventID != events[0].EventID {
		t.Fatalf("GetAlertEvent() = %q, want %q", got.EventID, events[0].EventID)
	}
	if _, err := query.GetAlertEvent(ctx, "gaev_missing"); !errors.Is(err, errNotFound) {
		t.Fatalf("GetAlertEvent(missing) error = %v, want not found", err)
	}

	active, _, err := query.ListActiveAlerts(ctx, ActiveAlertFilter{}, 0, "")
	if err != nil {
		t.Fatalf("ListActiveAlerts() error: %v", err)
	}
	for _, episode := range active {
		if !episode.Active() {
			t.Fatalf("ListActiveAlerts returned resolved episode %q", episode.EpisodeID)
		}
	}

	serverAlerts, _, err := query.ListServerAlerts(ctx, serverTW1, ServerAlertFilter{}, 0, "")
	if err != nil {
		t.Fatalf("ListServerAlerts() error: %v", err)
	}
	for _, episode := range serverAlerts {
		if episode.ServerID != serverTW1 {
			t.Fatalf("ListServerAlerts returned episode for %q", episode.ServerID)
		}
	}
}

func TestEventQueryPaginationSemantics(t *testing.T) {
	events := buildEvents(t, "group_batch_multi_node.json") // 3 条事件
	query := newMemoryEventQuery(events...)
	ctx := context.Background()

	first, next, err := query.ListAlertEvents(ctx, AlertEventFilter{}, 2, "")
	if err != nil {
		t.Fatalf("ListAlertEvents() error: %v", err)
	}
	if len(first) != 2 {
		t.Fatalf("first page = %d events, want 2", len(first))
	}
	if next != "2" {
		t.Fatalf("nextPageToken = %q, want 2", next)
	}

	second, next, err := query.ListAlertEvents(ctx, AlertEventFilter{}, 2, next)
	if err != nil {
		t.Fatalf("ListAlertEvents() error: %v", err)
	}
	if len(second) != 1 {
		t.Fatalf("second page = %d events, want 1", len(second))
	}
	if next != "" {
		t.Fatalf("nextPageToken = %q, want empty at the end", next)
	}

	// 非法 page_token 必须被拒绝，且不返回部分结果。
	if _, _, err := query.ListAlertEvents(ctx, AlertEventFilter{}, 2, "not-a-token"); !errors.Is(err, ErrInvalidPageToken) {
		t.Fatalf("invalid token error = %v, want ErrInvalidPageToken", err)
	}

	// 超过上限的 page_size 必须被截断到 MaxPageSize，而不是报错。
	big, _, err := query.ListAlertEvents(ctx, AlertEventFilter{}, 10000, "")
	if err != nil {
		t.Fatalf("ListAlertEvents() error: %v", err)
	}
	if len(big) != 3 {
		t.Fatalf("oversized page returned %d events, want 3", len(big))
	}
}

func TestEventQueryFilters(t *testing.T) {
	events := buildEvents(t, "firing_server_id.json", "no_data_datasource.json", "collection_error_datasource.json")
	query := newMemoryEventQuery(events...)
	ctx := context.Background()

	cases := []struct {
		name   string
		filter AlertEventFilter
		want   int
	}{
		{name: "by state firing", filter: AlertEventFilter{State: StateFiring}, want: 1},
		{name: "by signal no_data", filter: AlertEventFilter{SignalKind: SignalNoData}, want: 1},
		{name: "by signal collection_error", filter: AlertEventFilter{SignalKind: SignalCollectionError}, want: 1},
		{name: "by server", filter: AlertEventFilter{ServerID: serverTW1}, want: 3},
		{name: "by unknown server", filter: AlertEventFilter{ServerID: "srv_other"}, want: 0},
		{name: "by mapping resolved", filter: AlertEventFilter{MappingStatus: MappingResolved}, want: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := query.ListAlertEvents(ctx, tc.filter, 0, "")
			if err != nil {
				t.Fatalf("ListAlertEvents() error: %v", err)
			}
			if len(got) != tc.want {
				t.Fatalf("ListAlertEvents() returned %d, want %d", len(got), tc.want)
			}
		})
	}
}

func TestEventSinkContract(t *testing.T) {
	events := buildEvents(t, "firing_server_id.json")
	sink := &fakeSink{}
	event := events[0]
	event.Disposition = DispositionCreated
	if !event.ShouldNotify() {
		t.Fatal("fixture event should notify once marked created")
	}
	if err := sink.DeliverEvent(context.Background(), event); err != nil {
		t.Fatalf("DeliverEvent() error: %v", err)
	}
	if len(sink.delivered) != 1 {
		t.Fatalf("sink received %d events, want 1", len(sink.delivered))
	}
}

func TestEventQueryIsReadOnlyUnderConcurrency(t *testing.T) {
	events := buildEvents(t, "group_batch_multi_node.json")
	query := newMemoryEventQuery(events...)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if _, _, err := query.ListAlertEvents(context.Background(), AlertEventFilter{}, 0, ""); err != nil {
					t.Errorf("ListAlertEvents() error: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestNormalizerIsSafeForConcurrentUse(t *testing.T) {
	normalizer := standardNormalizer(t)
	payload, digest := loadFixture(t, "group_batch_multi_node.json")
	var wg sync.WaitGroup
	results := make([][]NormalizedAlertEvent, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			result, err := normalizer.Normalize(context.Background(), payload, digest)
			if err != nil {
				t.Errorf("Normalize() error: %v", err)
				return
			}
			results[idx] = result.Events
		}(i)
	}
	wg.Wait()
	// 并发归一化必须产出完全一致的标识（无共享可变状态）。
	for i := 1; i < len(results); i++ {
		if len(results[i]) != len(results[0]) {
			t.Fatalf("run %d produced %d events, want %d", i, len(results[i]), len(results[0]))
		}
		for j := range results[i] {
			if results[i][j].EventID != results[0][j].EventID {
				t.Fatalf("event %d id differs across concurrent runs: %q vs %q", j, results[i][j].EventID, results[0][j].EventID)
			}
			if results[i][j].DedupKey != results[0][j].DedupKey {
				t.Fatalf("event %d dedup_key differs across concurrent runs", j)
			}
		}
	}
}

func TestNormalizerZeroValueIsSafe(t *testing.T) {
	var normalizer *Normalizer
	if _, err := normalizer.Normalize(context.Background(), Payload{}, "digest"); err == nil {
		t.Fatal("nil normalizer must return an error")
	}
}

func TestEpisodeActiveMatchesStateHelper(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	for _, state := range []LifecycleState{StateFiring, StateNoData, StateCollectionError, StateResolved} {
		episode := AlertEpisode{State: state, StartsAt: now}
		if episode.Active() != state.Active() {
			t.Fatalf("AlertEpisode.Active() disagrees with state helper for %q", state)
		}
	}
}
