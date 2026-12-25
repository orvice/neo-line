package grafanawebhook

import (
	"context"
	"errors"
	"testing"
	"time"
)

// storeFactory 为单个子测试构造一套隔离的 Store。
type storeFactory func(t *testing.T) Store

// runStoreContract 是内存实现与 MongoDB 实现共享的存储契约测试。
//
// 同一份用例跑两套实现，是保证“内存与 MongoDB 分页、过滤、排序及脱敏
// 结果完全一致”的最直接手段：任何一方语义漂移都会让这个套件失败。
func runStoreContract(t *testing.T, newStore storeFactory) {
	t.Helper()
	ctx := context.Background()

	t.Run("apply creates episode and event", func(t *testing.T) {
		s := newStore(t)
		event := mustEvent(t, "firing", serverTW1, testNow)
		result, err := s.ApplyEvent(ctx, event)
		if err != nil {
			t.Fatalf("ApplyEvent: %v", err)
		}
		if result.Disposition != DispositionCreated {
			t.Fatalf("disposition = %q, want created", result.Disposition)
		}
		if result.Episode.EpisodeID != event.EpisodeID {
			t.Fatalf("episode id = %q, want %q", result.Episode.EpisodeID, event.EpisodeID)
		}
		if result.Episode.State != StateFiring {
			t.Fatalf("episode state = %q, want firing", result.Episode.State)
		}
		if result.Episode.DeliveryCount != 1 {
			t.Fatalf("delivery_count = %d, want 1", result.Episode.DeliveryCount)
		}

		stored, err := s.GetAlertEvent(ctx, event.EventID)
		if err != nil {
			t.Fatalf("GetAlertEvent: %v", err)
		}
		if stored.EventID != event.EventID || stored.EpisodeID != event.EpisodeID {
			t.Fatalf("stored event = %+v, want the applied one", stored)
		}
		if _, err := s.GetAlertEvent(ctx, "gaev_missing"); !errors.Is(err, ErrEventNotFound) {
			t.Fatalf("GetAlertEvent(missing) error = %v, want ErrEventNotFound", err)
		}
		episode, err := s.GetEpisode(ctx, event.EpisodeID)
		if err != nil {
			t.Fatalf("GetEpisode: %v", err)
		}
		if episode.EpisodeID != event.EpisodeID {
			t.Fatalf("GetEpisode id = %q, want %q", episode.EpisodeID, event.EpisodeID)
		}
		if _, err := s.GetEpisode(ctx, "gaep_missing"); !errors.Is(err, ErrEpisodeNotFound) {
			t.Fatalf("GetEpisode(missing) error = %v, want ErrEpisodeNotFound", err)
		}
	})

	t.Run("duplicate delivery is deduplicated and counted", func(t *testing.T) {
		s := newStore(t)
		event := mustEvent(t, "firing", serverTW1, testNow)
		if _, err := s.ApplyEvent(ctx, event); err != nil {
			t.Fatalf("first ApplyEvent: %v", err)
		}
		result, err := s.ApplyEvent(ctx, event)
		if err != nil {
			t.Fatalf("second ApplyEvent: %v", err)
		}
		if result.Disposition != DispositionDeduplicated {
			t.Fatalf("disposition = %q, want deduplicated", result.Disposition)
		}
		if result.Episode.DeliveryCount != 2 {
			t.Fatalf("delivery_count = %d, want 2", result.Episode.DeliveryCount)
		}
		events, _, err := s.ListAlertEvents(ctx, AlertEventFilter{EpisodeID: event.EpisodeID}, 0, "")
		if err != nil {
			t.Fatalf("ListAlertEvents: %v", err)
		}
		if len(events) != 1 {
			t.Fatalf("stored %d events, want 1 (dedup must not create a second document)", len(events))
		}
	})

	t.Run("resolved with different endsAt is still deduplicated", func(t *testing.T) {
		// Stage 1 交接约束：resolved 的 event_id 含 ends_at，因此同周期
		// 不同 endsAt 的重复 resolved 必须靠 dedup_key / 状态已应用来去重。
		s := newStore(t)
		firing := mustEvent(t, "firing", serverTW1, testNow)
		if _, err := s.ApplyEvent(ctx, firing); err != nil {
			t.Fatalf("ApplyEvent(firing): %v", err)
		}
		end1 := testNow.Add(10 * time.Minute)
		resolved1 := mustResolvedEvent(t, firing, end1)
		first, err := s.ApplyEvent(ctx, resolved1)
		if err != nil {
			t.Fatalf("ApplyEvent(resolved1): %v", err)
		}
		if first.Disposition != DispositionCreated {
			t.Fatalf("first resolved disposition = %q, want created", first.Disposition)
		}

		end2 := testNow.Add(20 * time.Minute)
		resolved2 := mustResolvedEvent(t, firing, end2)
		if resolved2.EventID == resolved1.EventID {
			t.Fatal("test setup: the two resolved events must have different event_id")
		}
		second, err := s.ApplyEvent(ctx, resolved2)
		if err != nil {
			t.Fatalf("ApplyEvent(resolved2): %v", err)
		}
		if second.Disposition != DispositionDeduplicated {
			t.Fatalf("second resolved disposition = %q, want deduplicated", second.Disposition)
		}
		if second.Episode.State != StateResolved {
			t.Fatalf("episode state = %q, want resolved", second.Episode.State)
		}
	})

	t.Run("resolved then late firing never regresses", func(t *testing.T) {
		s := newStore(t)
		firing := mustEvent(t, "firing", serverTW1, testNow)
		if _, err := s.ApplyEvent(ctx, firing); err != nil {
			t.Fatalf("ApplyEvent(firing): %v", err)
		}
		resolved := mustResolvedEvent(t, firing, testNow.Add(10*time.Minute))
		if _, err := s.ApplyEvent(ctx, resolved); err != nil {
			t.Fatalf("ApplyEvent(resolved): %v", err)
		}
		result, err := s.ApplyEvent(ctx, firing)
		if err != nil {
			t.Fatalf("ApplyEvent(late firing): %v", err)
		}
		if result.Disposition != DispositionStaleOutOfOrder {
			t.Fatalf("disposition = %q, want stale_out_of_order", result.Disposition)
		}
		if result.Episode.State != StateResolved {
			t.Fatalf("episode state = %q, want resolved (must not regress)", result.Episode.State)
		}
		episode, err := s.GetEpisode(ctx, firing.EpisodeID)
		if err != nil {
			t.Fatalf("GetEpisode: %v", err)
		}
		if episode.State != StateResolved {
			t.Fatalf("persisted state = %q, want resolved", episode.State)
		}
	})

	t.Run("resolved before firing closes the episode", func(t *testing.T) {
		s := newStore(t)
		firing := mustEvent(t, "firing", serverTW1, testNow)
		resolved := mustResolvedEvent(t, firing, testNow.Add(10*time.Minute))
		first, err := s.ApplyEvent(ctx, resolved)
		if err != nil {
			t.Fatalf("ApplyEvent(resolved first): %v", err)
		}
		if first.Disposition != DispositionCreated {
			t.Fatalf("disposition = %q, want created", first.Disposition)
		}
		if first.Episode.State != StateResolved {
			t.Fatalf("episode state = %q, want resolved", first.Episode.State)
		}
		second, err := s.ApplyEvent(ctx, firing)
		if err != nil {
			t.Fatalf("ApplyEvent(late firing): %v", err)
		}
		if second.Disposition != DispositionStaleOutOfOrder {
			t.Fatalf("disposition = %q, want stale_out_of_order", second.Disposition)
		}
		if second.Episode.State != StateResolved {
			t.Fatalf("episode state = %q, want resolved", second.Episode.State)
		}
	})

	t.Run("older episode is stale and does not move the watermark", func(t *testing.T) {
		s := newStore(t)
		newer := mustEventAt(t, "firing", serverTW1, testNow.Add(time.Hour), "fp-watermark")
		if _, err := s.ApplyEvent(ctx, newer); err != nil {
			t.Fatalf("ApplyEvent(newer): %v", err)
		}
		older := mustEventAt(t, "firing", serverTW1, testNow, "fp-watermark")
		result, err := s.ApplyEvent(ctx, older)
		if err != nil {
			t.Fatalf("ApplyEvent(older): %v", err)
		}
		if result.Disposition != DispositionStaleEpisode {
			t.Fatalf("disposition = %q, want stale_episode", result.Disposition)
		}
		// 旧周期的事件文档仍然落库（可追溯），但不得成为活动告警。
		active, _, err := s.ListActiveAlerts(ctx, ActiveAlertFilter{}, 0, "")
		if err != nil {
			t.Fatalf("ListActiveAlerts: %v", err)
		}
		for _, episode := range active {
			if episode.EpisodeID == older.EpisodeID {
				t.Fatalf("stale episode %q must not be active", older.EpisodeID)
			}
		}
	})

	t.Run("older resolved closes a stale active episode", func(t *testing.T) {
		// 旧周期先开了口子（例如水位线当时还不存在），随后新周期到达，
		// 然后旧周期的 resolved 迟到：必须能关闭旧周期，否则
		// list_active_alerts 会永久残留幽灵告警。
		s := newStore(t)
		olderFiring := mustEventAt(t, "firing", serverTW1, testNow, "fp-close-old")
		if _, err := s.ApplyEvent(ctx, olderFiring); err != nil {
			t.Fatalf("ApplyEvent(older firing): %v", err)
		}
		newerFiring := mustEventAt(t, "firing", serverTW1, testNow.Add(time.Hour), "fp-close-old")
		if _, err := s.ApplyEvent(ctx, newerFiring); err != nil {
			t.Fatalf("ApplyEvent(newer firing): %v", err)
		}
		olderResolved := mustResolvedEvent(t, olderFiring, testNow.Add(30*time.Minute))
		result, err := s.ApplyEvent(ctx, olderResolved)
		if err != nil {
			t.Fatalf("ApplyEvent(older resolved): %v", err)
		}
		if result.Disposition != DispositionStaleEpisode {
			t.Fatalf("disposition = %q, want stale_episode", result.Disposition)
		}
		episode, err := s.GetEpisode(ctx, olderFiring.EpisodeID)
		if err != nil {
			t.Fatalf("GetEpisode(older): %v", err)
		}
		if episode.State != StateResolved {
			t.Fatalf("older episode state = %q, want resolved", episode.State)
		}
	})

	t.Run("active states may advance between each other", func(t *testing.T) {
		// no_data → firing 是真实的数据恢复，必须允许并作为新迁移通知。
		s := newStore(t)
		noData := mustSignalEvent(t, SignalNoData, StateNoData, serverTW1, testNow, "fp-active-advance")
		if _, err := s.ApplyEvent(ctx, noData); err != nil {
			t.Fatalf("ApplyEvent(no_data): %v", err)
		}
		firing := mustSignalEvent(t, SignalMetricAlert, StateFiring, serverTW1, testNow, "fp-active-advance")
		result, err := s.ApplyEvent(ctx, firing)
		if err != nil {
			t.Fatalf("ApplyEvent(firing): %v", err)
		}
		if result.Disposition != DispositionCreated {
			t.Fatalf("disposition = %q, want created", result.Disposition)
		}
		if result.Episode.State != StateFiring {
			t.Fatalf("episode state = %q, want firing", result.Episode.State)
		}
	})

	t.Run("no_data is never reported as firing", func(t *testing.T) {
		s := newStore(t)
		noData := mustSignalEvent(t, SignalNoData, StateNoData, serverTW1, testNow, "fp-nodata-isolation")
		result, err := s.ApplyEvent(ctx, noData)
		if err != nil {
			t.Fatalf("ApplyEvent: %v", err)
		}
		if result.Episode.State == StateFiring {
			t.Fatal("no_data must never be persisted as firing")
		}
		if result.Episode.SignalKind != SignalNoData {
			t.Fatalf("signal_kind = %q, want no_data", result.Episode.SignalKind)
		}
	})

	t.Run("list alert events filters and pagination", func(t *testing.T) {
		s := newStore(t)
		base := testNow
		events := []NormalizedAlertEvent{
			mustEventAt(t, "firing", serverTW1, base, "fp-events-1"),
			mustEventAt(t, "firing", serverTW2, base.Add(time.Minute), "fp-events-2"),
			mustSignalEvent(t, SignalNoData, StateNoData, serverTW1, base.Add(2*time.Minute), "fp-events-3"),
		}
		for _, event := range events {
			if _, err := s.ApplyEvent(ctx, event); err != nil {
				t.Fatalf("ApplyEvent(%s): %v", event.EventID, err)
			}
		}

		all, next, err := s.ListAlertEvents(ctx, AlertEventFilter{}, 0, "")
		if err != nil {
			t.Fatalf("ListAlertEvents: %v", err)
		}
		if len(all) != 3 || next != "" {
			t.Fatalf("ListAlertEvents() = (%d, %q), want (3, \"\")", len(all), next)
		}
		// 倒序：received_at 最新在前。
		if !all[0].ReceivedAt.After(all[1].ReceivedAt) && !all[0].ReceivedAt.Equal(all[1].ReceivedAt) {
			t.Fatalf("events not sorted by received_at desc: %v", all)
		}

		byServer, _, err := s.ListAlertEvents(ctx, AlertEventFilter{ServerID: serverTW1}, 0, "")
		if err != nil {
			t.Fatalf("ListAlertEvents(server): %v", err)
		}
		if len(byServer) != 2 {
			t.Fatalf("by server = %d, want 2", len(byServer))
		}
		bySignal, _, err := s.ListAlertEvents(ctx, AlertEventFilter{SignalKind: SignalNoData}, 0, "")
		if err != nil {
			t.Fatalf("ListAlertEvents(signal): %v", err)
		}
		if len(bySignal) != 1 {
			t.Fatalf("by signal = %d, want 1", len(bySignal))
		}

		first, next, err := s.ListAlertEvents(ctx, AlertEventFilter{}, 2, "")
		if err != nil {
			t.Fatalf("ListAlertEvents page 1: %v", err)
		}
		if len(first) != 2 || next == "" {
			t.Fatalf("page 1 = (%d, %q), want (2, non-empty)", len(first), next)
		}
		second, next2, err := s.ListAlertEvents(ctx, AlertEventFilter{}, 2, next)
		if err != nil {
			t.Fatalf("ListAlertEvents page 2: %v", err)
		}
		if len(second) != 1 || next2 != "" {
			t.Fatalf("page 2 = (%d, %q), want (1, \"\")", len(second), next2)
		}
		if _, _, err := s.ListAlertEvents(ctx, AlertEventFilter{}, 2, "bogus"); !errors.Is(err, ErrInvalidPageToken) {
			t.Fatalf("invalid page token error = %v, want ErrInvalidPageToken", err)
		}
	})

	t.Run("list active alerts excludes resolved", func(t *testing.T) {
		s := newStore(t)
		active := mustEvent(t, "firing", serverTW1, testNow)
		if _, err := s.ApplyEvent(ctx, active); err != nil {
			t.Fatalf("ApplyEvent(active): %v", err)
		}
		closed := mustEventAt(t, "firing", serverTW1, testNow.Add(time.Minute), "fp-closed")
		if _, err := s.ApplyEvent(ctx, closed); err != nil {
			t.Fatalf("ApplyEvent(closed): %v", err)
		}
		resolved := mustResolvedEvent(t, closed, testNow.Add(5*time.Minute))
		if _, err := s.ApplyEvent(ctx, resolved); err != nil {
			t.Fatalf("ApplyEvent(resolved): %v", err)
		}

		episodes, _, err := s.ListActiveAlerts(ctx, ActiveAlertFilter{}, 0, "")
		if err != nil {
			t.Fatalf("ListActiveAlerts: %v", err)
		}
		if len(episodes) != 1 {
			t.Fatalf("active episodes = %d, want 1", len(episodes))
		}
		if episodes[0].EpisodeID != active.EpisodeID {
			t.Fatalf("active episode = %q, want %q", episodes[0].EpisodeID, active.EpisodeID)
		}
		for _, episode := range episodes {
			if episode.State == StateResolved {
				t.Fatalf("ListActiveAlerts returned resolved episode %q", episode.EpisodeID)
			}
		}
	})

	t.Run("list server alerts", func(t *testing.T) {
		s := newStore(t)
		if _, err := s.ApplyEvent(ctx, mustEvent(t, "firing", serverTW1, testNow)); err != nil {
			t.Fatalf("ApplyEvent(tw1): %v", err)
		}
		if _, err := s.ApplyEvent(ctx, mustEvent(t, "firing", serverTW2, testNow)); err != nil {
			t.Fatalf("ApplyEvent(tw2): %v", err)
		}
		episodes, _, err := s.ListServerAlerts(ctx, serverTW1, ServerAlertFilter{}, 0, "")
		if err != nil {
			t.Fatalf("ListServerAlerts: %v", err)
		}
		if len(episodes) != 1 {
			t.Fatalf("episodes = %d, want 1", len(episodes))
		}
		if episodes[0].ServerID != serverTW1 {
			t.Fatalf("episode server_id = %q, want %q", episodes[0].ServerID, serverTW1)
		}
		// 空 server_id 必须返回空集合，绝不能退化为全表。
		empty, _, err := s.ListServerAlerts(ctx, "", ServerAlertFilter{}, 0, "")
		if err != nil {
			t.Fatalf("ListServerAlerts(empty): %v", err)
		}
		if len(empty) != 0 {
			t.Fatalf("empty server_id returned %d episodes, want 0", len(empty))
		}
	})

	t.Run("server mapping lifecycle", func(t *testing.T) {
		s := newStore(t)
		mapping, err := s.UpsertServerMapping(ctx, ServerMapping{
			LabelKey:   "node",
			LabelValue: "tw1",
			ServerID:   serverTW1,
			Note:       "primary node alias",
		})
		if err != nil {
			t.Fatalf("UpsertServerMapping: %v", err)
		}
		if mapping.ID == "" {
			t.Fatal("mapping id must be assigned")
		}
		if mapping.LabelKey != "node" {
			t.Fatalf("label_key = %q, want node", mapping.LabelKey)
		}

		serverID, found, err := s.LookupServerMapping(ctx, "node", "tw1")
		if err != nil {
			t.Fatalf("LookupServerMapping: %v", err)
		}
		if !found || serverID != serverTW1 {
			t.Fatalf("LookupServerMapping = (%q,%v), want (%q,true)", serverID, found, serverTW1)
		}
		// 大小写不敏感：标签键归一化后应命中同一行。
		if _, found, err := s.LookupServerMapping(ctx, "Node", "tw1"); err != nil || !found {
			t.Fatalf("LookupServerMapping(Node) = (_,%v,%v), want found", found, err)
		}
		if _, found, _ := s.LookupServerMapping(ctx, "node", "unknown"); found {
			t.Fatal("LookupServerMapping(unknown) must not be found")
		}

		// 同一唯一键 upsert 应更新而不是新增。
		updated, err := s.UpsertServerMapping(ctx, ServerMapping{
			LabelKey:   "node",
			LabelValue: "tw1",
			ServerID:   serverTW2,
			Note:       "retargeted",
		})
		if err != nil {
			t.Fatalf("UpsertServerMapping(update): %v", err)
		}
		if updated.ID != mapping.ID {
			t.Fatalf("mapping id drifted: %q -> %q", mapping.ID, updated.ID)
		}
		if updated.ServerID != serverTW2 {
			t.Fatalf("server_id = %q, want %q", updated.ServerID, serverTW2)
		}
		list, _, err := s.ListServerMappings(ctx, 0, "")
		if err != nil {
			t.Fatalf("ListServerMappings: %v", err)
		}
		if len(list) != 1 {
			t.Fatalf("mappings = %d, want 1", len(list))
		}

		if err := s.DeleteServerMapping(ctx, mapping.ID); err != nil {
			t.Fatalf("DeleteServerMapping: %v", err)
		}
		if _, err := s.GetServerMapping(ctx, mapping.ID); !errors.Is(err, ErrMappingNotFound) {
			t.Fatalf("GetServerMapping(after delete) error = %v, want ErrMappingNotFound", err)
		}
		if err := s.DeleteServerMapping(ctx, mapping.ID); !errors.Is(err, ErrMappingNotFound) {
			t.Fatalf("DeleteServerMapping(again) error = %v, want ErrMappingNotFound", err)
		}
	})

	t.Run("server mapping validation", func(t *testing.T) {
		s := newStore(t)
		if _, err := s.UpsertServerMapping(ctx, ServerMapping{LabelValue: "tw1", ServerID: serverTW1}); !errors.Is(err, ErrInvalidMapping) {
			t.Fatalf("missing label_key error = %v, want ErrInvalidMapping", err)
		}
		if _, err := s.UpsertServerMapping(ctx, ServerMapping{LabelKey: "node", ServerID: serverTW1}); !errors.Is(err, ErrInvalidMapping) {
			t.Fatalf("missing label_value error = %v, want ErrInvalidMapping", err)
		}
		if _, err := s.UpsertServerMapping(ctx, ServerMapping{LabelKey: "node", LabelValue: "tw1"}); !errors.Is(err, ErrInvalidMapping) {
			t.Fatalf("missing server_id error = %v, want ErrInvalidMapping", err)
		}
	})

	t.Run("invalid event is rejected", func(t *testing.T) {
		s := newStore(t)
		cases := []struct {
			name  string
			event NormalizedAlertEvent
		}{
			{name: "no event id", event: NormalizedAlertEvent{DedupKey: "k", EpisodeID: "e", Fingerprint: "f", SignalKind: SignalMetricAlert, State: StateFiring, StartsAt: testNow}},
			{name: "no dedup key", event: NormalizedAlertEvent{EventID: "i", EpisodeID: "e", Fingerprint: "f", SignalKind: SignalMetricAlert, State: StateFiring, StartsAt: testNow}},
			{name: "no episode id", event: NormalizedAlertEvent{EventID: "i", DedupKey: "k", Fingerprint: "f", SignalKind: SignalMetricAlert, State: StateFiring, StartsAt: testNow}},
			{name: "no fingerprint", event: NormalizedAlertEvent{EventID: "i", DedupKey: "k", EpisodeID: "e", SignalKind: SignalMetricAlert, State: StateFiring, StartsAt: testNow}},
			{name: "bad signal", event: NormalizedAlertEvent{EventID: "i", DedupKey: "k", EpisodeID: "e", Fingerprint: "f", SignalKind: "nope", State: StateFiring, StartsAt: testNow}},
			{name: "bad state", event: NormalizedAlertEvent{EventID: "i", DedupKey: "k", EpisodeID: "e", Fingerprint: "f", SignalKind: SignalMetricAlert, State: "nope", StartsAt: testNow}},
			{name: "no starts_at", event: NormalizedAlertEvent{EventID: "i", DedupKey: "k", EpisodeID: "e", Fingerprint: "f", SignalKind: SignalMetricAlert, State: StateFiring}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := s.ApplyEvent(ctx, tc.event); !errors.Is(err, ErrInvalidEvent) {
					t.Fatalf("ApplyEvent error = %v, want ErrInvalidEvent", err)
				}
			})
		}
	})

	t.Run("concurrent duplicate delivery creates exactly once", func(t *testing.T) {
		s := newStore(t)
		event := mustEvent(t, "firing", serverTW1, testNow)
		const workers = 16
		type outcome struct {
			disposition Disposition
			err         error
		}
		results := make(chan outcome, workers)
		start := make(chan struct{})
		for i := 0; i < workers; i++ {
			go func() {
				<-start
				result, err := s.ApplyEvent(ctx, event)
				results <- outcome{disposition: result.Disposition, err: err}
			}()
		}
		close(start)

		created := 0
		deduped := 0
		for i := 0; i < workers; i++ {
			out := <-results
			if out.err != nil {
				t.Fatalf("concurrent ApplyEvent error: %v", out.err)
			}
			switch out.disposition {
			case DispositionCreated:
				created++
			case DispositionDeduplicated:
				deduped++
			default:
				t.Fatalf("unexpected disposition %q", out.disposition)
			}
		}
		if created != 1 {
			t.Fatalf("created = %d, want exactly 1", created)
		}
		if deduped != workers-1 {
			t.Fatalf("deduplicated = %d, want %d", deduped, workers-1)
		}
	})

	t.Run("concurrent firing and resolved never regress", func(t *testing.T) {
		s := newStore(t)
		firing := mustEvent(t, "firing", serverTW1, testNow)
		resolved := mustResolvedEvent(t, firing, testNow.Add(10*time.Minute))

		const workers = 8
		start := make(chan struct{})
		errs := make(chan error, workers*2)
		for i := 0; i < workers; i++ {
			go func() {
				<-start
				_, err := s.ApplyEvent(ctx, firing)
				errs <- err
			}()
			go func() {
				<-start
				_, err := s.ApplyEvent(ctx, resolved)
				errs <- err
			}()
		}
		close(start)
		for i := 0; i < workers*2; i++ {
			if err := <-errs; err != nil {
				t.Fatalf("concurrent ApplyEvent error: %v", err)
			}
		}
		episode, err := s.GetEpisode(ctx, firing.EpisodeID)
		if err != nil {
			t.Fatalf("GetEpisode: %v", err)
		}
		if episode.State != StateResolved {
			t.Fatalf("final state = %q, want resolved", episode.State)
		}
	})

	t.Run("ensure indexes is idempotent", func(t *testing.T) {
		s := newStore(t)
		for i := 0; i < 3; i++ {
			if err := s.EnsureIndexes(ctx); err != nil {
				t.Fatalf("EnsureIndexes attempt %d: %v", i+1, err)
			}
		}
	})
}

// mustEvent 构造一条标准 firing 事件。
func mustEvent(t *testing.T, status string, serverID string, startsAt time.Time) NormalizedAlertEvent {
	t.Helper()
	return mustEventAt(t, status, serverID, startsAt, "fp-default")
}

// mustEventAt 构造一条带指定指纹的事件。
func mustEventAt(t *testing.T, status string, serverID string, startsAt time.Time, fingerprint string) NormalizedAlertEvent {
	t.Helper()
	state := StateFiring
	if status == "resolved" {
		state = StateResolved
	}
	return buildStoreEvent(t, SignalMetricAlert, state, serverID, startsAt, fingerprint, nil)
}

// mustSignalEvent 构造一条指定信号与状态的事件。
func mustSignalEvent(t *testing.T, signal SignalKind, state LifecycleState, serverID string, startsAt time.Time, fingerprint string) NormalizedAlertEvent {
	t.Helper()
	return buildStoreEvent(t, signal, state, serverID, startsAt, fingerprint, nil)
}

// mustResolvedEvent 基于既有事件构造同周期的 resolved 事件。
func mustResolvedEvent(t *testing.T, firing NormalizedAlertEvent, endsAt time.Time) NormalizedAlertEvent {
	t.Helper()
	event := buildStoreEvent(t, firing.SignalKind, StateResolved, firing.ServerID, firing.StartsAt, firing.Fingerprint, &endsAt)
	if event.EpisodeID != firing.EpisodeID {
		t.Fatalf("test setup: resolved episode %q != firing episode %q", event.EpisodeID, firing.EpisodeID)
	}
	return event
}

// buildStoreEvent 用 Stage 1 的确定性标识函数构造事件，保证与生产一致。
func buildStoreEvent(t *testing.T, signal SignalKind, state LifecycleState, serverID string, startsAt time.Time, fingerprint string, endsAt *time.Time) NormalizedAlertEvent {
	t.Helper()
	episodeID := EpisodeID("grafana-main", fingerprint, startsAt)
	mappingStatus := MappingResolved
	if serverID == "" {
		mappingStatus = MappingUnmapped
	}
	return NormalizedAlertEvent{
		EventID:       EventID(episodeID, state, endsAt),
		DedupKey:      DedupKey(episodeID, state),
		EpisodeID:     episodeID,
		SourceID:      "grafana-main",
		Fingerprint:   fingerprint,
		GroupKey:      "group-key",
		Receiver:      "neoline-alerts",
		AlertName:     "NeoLineMonitorDown",
		RuleName:      "NeoLineMonitorDown",
		Severity:      "critical",
		SignalKind:    signal,
		State:         state,
		StartsAt:      startsAt,
		EndsAt:        endsAt,
		ReceivedAt:    startsAt,
		LastSeenAt:    startsAt,
		DeliveryCount: 1,
		ServerID:      serverID,
		MappingStatus: mappingStatus,
		MappingSource: MappingSourceLabelServerID,
		MatchedLabels: map[string]string{"alertname": "NeoLineMonitorDown", "server_id": serverID},
		Summary:       "monitor down",
		PayloadSHA256: "digest",
	}
}

// TestStaleEventsRemainQueryable 验证“被接受即等于可查”。
//
// 乱序与旧周期事件必须留下脱敏记录：processor 把它们计入 accepted，
// 如果存储层没有落库，那就是谎报接收成功。这个用例同时约束内存与
// MongoDB 两套实现。
func TestStaleEventsRemainQueryable(t *testing.T) {
	run := func(t *testing.T, newStore storeFactory) {
		t.Helper()
		ctx := context.Background()
		s := newStore(t)

		firing := mustEvent(t, "firing", serverTW1, testNow)
		if _, err := s.ApplyEvent(ctx, firing); err != nil {
			t.Fatalf("ApplyEvent(firing): %v", err)
		}
		resolved := mustResolvedEvent(t, firing, testNow.Add(10*time.Minute))
		if _, err := s.ApplyEvent(ctx, resolved); err != nil {
			t.Fatalf("ApplyEvent(resolved): %v", err)
		}

		// 迟到的 firing：判为 stale_out_of_order，但必须可查。
		stale, err := s.ApplyEvent(ctx, firing)
		if err != nil {
			t.Fatalf("ApplyEvent(late firing): %v", err)
		}
		if stale.Disposition != DispositionStaleOutOfOrder {
			t.Fatalf("disposition = %q, want stale_out_of_order", stale.Disposition)
		}
		if _, err := s.GetAlertEvent(ctx, firing.EventID); err != nil {
			t.Fatalf("stale event must remain queryable: %v", err)
		}

		// 旧周期事件：判为 stale_episode，同样必须可查。
		newer := mustEventAt(t, "firing", serverTW1, testNow.Add(time.Hour), "fp-stale-query")
		if _, err := s.ApplyEvent(ctx, newer); err != nil {
			t.Fatalf("ApplyEvent(newer): %v", err)
		}
		older := mustEventAt(t, "firing", serverTW1, testNow, "fp-stale-query")
		result, err := s.ApplyEvent(ctx, older)
		if err != nil {
			t.Fatalf("ApplyEvent(older): %v", err)
		}
		if result.Disposition != DispositionStaleEpisode {
			t.Fatalf("disposition = %q, want stale_episode", result.Disposition)
		}
		stored, err := s.GetAlertEvent(ctx, older.EventID)
		if err != nil {
			t.Fatalf("stale episode event must remain queryable: %v", err)
		}
		if stored.EpisodeID != older.EpisodeID {
			t.Fatalf("stored episode = %q, want %q", stored.EpisodeID, older.EpisodeID)
		}
	}

	t.Run("memory", func(t *testing.T) {
		run(t, func(t *testing.T) Store {
			return NewMemoryStore(WithMemoryServers(serverTW1, serverTW2, serverTW3))
		})
	})
	t.Run("mongo", func(t *testing.T) {
		uri := mongoURI(t)
		run(t, func(t *testing.T) Store { return newTestMongoStore(t, uri) })
	})
}
