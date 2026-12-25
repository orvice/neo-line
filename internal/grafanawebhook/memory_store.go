package grafanawebhook

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

// MemoryStore 是并发安全的内存存储实现。
//
// 它与 MongoStore 共享同一套裁决逻辑（decideDelivery），因此默认的
// `go test ./...` 可以在完全没有 MongoDB 的环境下跑完整套存储契约测试。
// 故障注入 hook 用于验证“持久化失败绝不误报成功”与故障恢复后的重投去重。
type MemoryStore struct {
	mu       sync.RWMutex
	episodes map[string]storedEpisode
	events   map[string]NormalizedAlertEvent
	series   map[string]seriesWatermark
	mappings map[string]ServerMapping
	// servers 模拟 servers 集合，只记录存在的 server_id。
	servers map[string]struct{}

	// clock 供测试注入固定时间。
	clock Clock
	// beforeWrite 在每个写操作真正生效前调用；返回 error 即模拟存储故障，
	// 且该次写必须完全不生效（原子性）。这是“绝不误报成功”的关键 hook。
	beforeWrite func(op string) error
}

// MemoryStoreOption 配置 MemoryStore。
type MemoryStoreOption func(*MemoryStore)

// WithMemoryClock 注入时钟。
func WithMemoryClock(clock Clock) MemoryStoreOption {
	return func(s *MemoryStore) {
		if clock != nil {
			s.clock = clock
		}
	}
}

// WithMemoryServers 预置 servers 集合中存在的 server_id。
func WithMemoryServers(ids ...string) MemoryStoreOption {
	return func(s *MemoryStore) {
		for _, id := range ids {
			if id = strings.TrimSpace(id); id != "" {
				s.servers[id] = struct{}{}
			}
		}
	}
}

// NewMemoryStore 构造空的内存存储。
func NewMemoryStore(opts ...MemoryStoreOption) *MemoryStore {
	s := &MemoryStore{
		episodes: make(map[string]storedEpisode),
		events:   make(map[string]NormalizedAlertEvent),
		series:   make(map[string]seriesWatermark),
		mappings: make(map[string]ServerMapping),
		servers:  make(map[string]struct{}),
		clock:    realClock{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// SetFaultHook 注入写故障 hook。传 nil 表示恢复正常。
//
// hook 收到操作名（如 "apply_event" / "upsert_mapping"），返回非 nil error
// 时该次写必须完全不生效。它模拟的是“MongoDB 暂时不可用”。
func (s *MemoryStore) SetFaultHook(hook func(op string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beforeWrite = hook
}

// AddServer 把 server_id 加入模拟的 servers 集合，便于测试映射解析。
func (s *MemoryStore) AddServer(serverID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id := strings.TrimSpace(serverID); id != "" {
		s.servers[id] = struct{}{}
	}
}

// RemoveServer 从模拟的 servers 集合移除 server_id，用于测试“目标已删除”。
func (s *MemoryStore) RemoveServer(serverID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.servers, serverID)
}

// now 返回归一化后的当前时间。
func (s *MemoryStore) now() time.Time {
	if s.clock == nil {
		return time.Now().UTC()
	}
	return normalizeTime(s.clock.Now())
}

// EnsureIndexes 对内存实现是空操作，保留以对齐 Store 契约。
func (s *MemoryStore) EnsureIndexes(context.Context) error { return nil }

// writeFault 在写操作前检查故障 hook。调用方必须已持有写锁。
func (s *MemoryStore) writeFault(op string) error {
	if s.beforeWrite == nil {
		return nil
	}
	return s.beforeWrite(op)
}

// ApplyEvent 原子裁决一条事件。
//
// 整个裁决 + 写入在同一把写锁内完成，因此并发重复投递最多只有一次返回
// DispositionCreated。故障 hook 在写入前调用；一旦返回 error，本次调用
// 不产生任何状态变化（事件、周期、水位线都不变），从而保证故障恢复后
// 重投能完整重放。
func (s *MemoryStore) ApplyEvent(_ context.Context, event NormalizedAlertEvent) (ApplyResult, error) {
	if err := validatePersistableEvent(event); err != nil {
		return ApplyResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	event = normalizeForStore(event, now)

	// 事件记录本身也是幂等键：同一 event_id 已存在时直接视为重复投递。
	// 这里先做一次快速判定，避免在故障恢复重投时重复写事件文档。
	existingEpisode, hasEpisode := s.episodes[event.EpisodeID]
	watermark, hasWatermark := s.series[event.Fingerprint]
	var episodePtr *storedEpisode
	if hasEpisode {
		episodePtr = &existingEpisode
	}
	var watermarkPtr *seriesWatermark
	if hasWatermark {
		watermarkPtr = &watermark
	}

	decision := decideDelivery(episodePtr, watermarkPtr, event)
	if err := s.writeFault("apply_event"); err != nil {
		return ApplyResult{}, err
	}
	// 先落事件文档：乱序与旧周期事件同样必须留下脱敏记录供追溯，
	// 这样 processor 把它们计入 accepted 才不是谎报。
	if existing, ok := s.events[event.EventID]; ok {
		// 命中既有事件：按契约累加其 delivery_count 并推进 last_seen_at。
		// 若不更新，GetAlertEvent/ListAlertEvents 暴露的这两个字段会永远
		// 停在首次投递（B4）。last_seen_at 用 max 保证不倒退。
		if event.ReceivedAt.After(existing.LastSeenAt) {
			existing.LastSeenAt = event.ReceivedAt
		}
		existing.DeliveryCount++
		s.events[event.EventID] = existing
		// 后续周期推进使用既有事件的身份字段，但投递时间仍取本次。
		event.EventID = existing.EventID
		event.DedupKey = existing.DedupKey
		event.EpisodeID = existing.EpisodeID
	} else {
		s.events[event.EventID] = event
	}

	if !decision.Advance {
		return s.recordDeliveryLocked(event, decision, hasEpisode)
	}

	if !hasEpisode {
		s.episodes[event.EpisodeID] = newEpisodeFromEvent(event)
	} else {
		s.episodes[event.EpisodeID] = advanceEpisode(existingEpisode, event)
	}
	if decision.UpdateWatermark {
		s.updateWatermarkLocked(event, now)
	}
	result := ApplyResult{
		Disposition: decision.Disposition,
		Episode:     s.episodes[event.EpisodeID].AlertEpisode,
	}
	return result, nil
}

// recordDeliveryLocked 处理不推进周期状态的投递（去重 / 同周期乱序 / 旧周期）。
//
// 它仍会累加投递计数并刷新 last_seen_at，让运维能看到“这条事件被投了多少次”，
// 但绝不推进状态或水位线。
//
// 时间语义（B4）：last_seen_at 取**本次投递**时间，且只允许单调前进。
// 否则 `firing(T0) → resolved(T1) → 迟到 firing(T2)` 会把周期时间线从 T1
// 写回 T0。
//
// 调用方已在此之前写入/更新事件文档，因此这里只处理周期文档。故障 hook
// 同样生效：计数更新也是一次写，失败必须如实返回。
func (s *MemoryStore) recordDeliveryLocked(event NormalizedAlertEvent, decision deliveryDecision, hasEpisode bool) (ApplyResult, error) {
	if !hasEpisode {
		return ApplyResult{Disposition: decision.Disposition}, nil
	}
	episode := s.episodes[event.EpisodeID]
	episode.DeliveryCount++
	if event.ReceivedAt.After(episode.LastSeenAt) {
		episode.LastSeenAt = event.ReceivedAt
	}
	s.episodes[event.EpisodeID] = episode
	return ApplyResult{Disposition: decision.Disposition, Episode: episode.AlertEpisode}, nil
}

// updateWatermarkLocked 只在事件起点不早于既有水位线时推进水位线。
func (s *MemoryStore) updateWatermarkLocked(event NormalizedAlertEvent, now time.Time) {
	current, ok := s.series[event.Fingerprint]
	if ok && event.StartsAt.Before(current.LatestStartsAt) {
		return
	}
	rank := StateRank(event.State)
	next := seriesWatermark{
		Fingerprint:     event.Fingerprint,
		LatestStartsAt:  event.StartsAt,
		LatestEpisodeID: event.EpisodeID,
		LatestState:     event.State,
		LatestStateRank: rank,
		UpdatedAt:       now,
	}
	if ok && event.StartsAt.Equal(current.LatestStartsAt) && current.LatestStateRank > rank {
		// 同一周期起点上的终态不能被活动态降级。
		next.LatestState = current.LatestState
		next.LatestStateRank = current.LatestStateRank
	}
	s.series[event.Fingerprint] = next
}

// GetEpisode 返回周期快照。
func (s *MemoryStore) GetEpisode(_ context.Context, episodeID string) (AlertEpisode, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	episode, ok := s.episodes[episodeID]
	if !ok {
		return AlertEpisode{}, ErrEpisodeNotFound
	}
	return episode.AlertEpisode, nil
}

// ServerExists 实查模拟的 servers 集合。
func (s *MemoryStore) ServerExists(_ context.Context, serverID string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.servers[serverID]
	return ok, nil
}

// ListAlertEvents 按 received_at 倒序返回事件，遵循冻结的分页契约。
func (s *MemoryStore) ListAlertEvents(_ context.Context, filter AlertEventFilter, pageSize int32, pageToken string) ([]NormalizedAlertEvent, string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	internal := eventQueryFilterFrom(filter)
	matched := make([]NormalizedAlertEvent, 0, len(s.events))
	for _, event := range s.events {
		if matchesEvent(event, internal) {
			matched = append(matched, event)
		}
	}
	sortEventsDesc(matched)
	return paginateItems(matched, pageSize, pageToken)
}

// GetAlertEvent 返回单条事件。
func (s *MemoryStore) GetAlertEvent(_ context.Context, eventID string) (NormalizedAlertEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	event, ok := s.events[eventID]
	if !ok {
		return NormalizedAlertEvent{}, ErrEventNotFound
	}
	return event, nil
}

// ListActiveAlerts 返回活动态周期，按 starts_at 倒序。
func (s *MemoryStore) ListActiveAlerts(_ context.Context, filter ActiveAlertFilter, pageSize int32, pageToken string) ([]AlertEpisode, string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	internal := activeFilterFrom(filter)
	matched := make([]AlertEpisode, 0, len(s.episodes))
	for _, episode := range s.episodes {
		if matchesEpisode(episode.AlertEpisode, internal) {
			matched = append(matched, episode.AlertEpisode)
		}
	}
	sortEpisodesDesc(matched)
	return paginateItems(matched, pageSize, pageToken)
}

// ListServerAlerts 返回指定 Server 的周期，按 starts_at 倒序。
func (s *MemoryStore) ListServerAlerts(_ context.Context, serverID string, filter ServerAlertFilter, pageSize int32, pageToken string) ([]AlertEpisode, string, error) {
	// 空 server_id 永远匹配不到任何周期：未映射事件不带 server_id，
	// 因此这里必须显式返回空集合而不是退化为“全表”。语义与 MongoStore 一致。
	if serverID == "" {
		if _, err := DecodePageToken(pageToken); err != nil {
			return nil, "", err
		}
		return []AlertEpisode{}, "", nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	internal := serverFilterFrom(serverID, filter)
	matched := make([]AlertEpisode, 0, len(s.episodes))
	for _, episode := range s.episodes {
		if matchesEpisode(episode.AlertEpisode, internal) {
			matched = append(matched, episode.AlertEpisode)
		}
	}
	sortEpisodesDesc(matched)
	return paginateItems(matched, pageSize, pageToken)
}

// UpsertServerMapping 新增或更新映射。同一 (label_key, label_value) 视为
// 同一条记录：更新时保留原 id 与 created_at，只改 server_id / note。
func (s *MemoryStore) UpsertServerMapping(_ context.Context, mapping ServerMapping) (ServerMapping, error) {
	if err := validateServerMapping(mapping); err != nil {
		return ServerMapping{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writeFault("upsert_mapping"); err != nil {
		return ServerMapping{}, err
	}
	now := s.now()
	key := mappingKey(mapping.LabelKey, mapping.LabelValue)
	for _, existing := range s.mappings {
		if mappingKey(existing.LabelKey, existing.LabelValue) != key {
			continue
		}
		updated := existing
		updated.ServerID = strings.TrimSpace(mapping.ServerID)
		updated.Note = mapping.Note
		updated.UpdatedAt = now
		s.mappings[updated.ID] = updated
		return updated, nil
	}
	created := mapping
	created.ID = mappingID(mapping.LabelKey, mapping.LabelValue)
	created.LabelKey = strings.ToLower(strings.TrimSpace(mapping.LabelKey))
	created.LabelValue = strings.TrimSpace(mapping.LabelValue)
	created.ServerID = strings.TrimSpace(mapping.ServerID)
	created.CreatedAt = now
	created.UpdatedAt = now
	s.mappings[created.ID] = created
	return created, nil
}

// ListServerMappings 按 (label_key, label_value) 排序分页返回映射。
func (s *MemoryStore) ListServerMappings(_ context.Context, pageSize int32, pageToken string) ([]ServerMapping, string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	all := make([]ServerMapping, 0, len(s.mappings))
	for _, mapping := range s.mappings {
		all = append(all, mapping)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].LabelKey != all[j].LabelKey {
			return all[i].LabelKey < all[j].LabelKey
		}
		return all[i].LabelValue < all[j].LabelValue
	})
	return paginateItems(all, pageSize, pageToken)
}

// GetServerMapping 按 id 返回映射。
func (s *MemoryStore) GetServerMapping(_ context.Context, id string) (ServerMapping, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	mapping, ok := s.mappings[id]
	if !ok {
		return ServerMapping{}, ErrMappingNotFound
	}
	return mapping, nil
}

// DeleteServerMapping 按 id 删除映射。
func (s *MemoryStore) DeleteServerMapping(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.mappings[id]; !ok {
		return ErrMappingNotFound
	}
	if err := s.writeFault("delete_mapping"); err != nil {
		return err
	}
	delete(s.mappings, id)
	return nil
}

// LookupServerMapping 按 (label_key, label_value) 精确查找。
//
// 标签键按小写归一化比较：Grafana 标签名通常是小写，但外部 exporter 可能
// 发送大小写变体；映射是安全边界，宁可多匹配一种大小写，也不允许因为
// 大小写差异静默降级为 unmapped。
func (s *MemoryStore) LookupServerMapping(_ context.Context, labelKey, labelValue string) (string, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	key := mappingKey(labelKey, labelValue)
	for _, mapping := range s.mappings {
		if mappingKey(mapping.LabelKey, mapping.LabelValue) == key {
			return mapping.ServerID, true, nil
		}
	}
	return "", false, nil
}

// mappingKey 归一化映射的唯一键。
func mappingKey(labelKey, labelValue string) string {
	return normalizeToken(labelKey) + "=" + strings.TrimSpace(labelValue)
}

// mappingID 由唯一键派生稳定的映射 id。
func mappingID(labelKey, labelValue string) string {
	return "gsm_" + digest(mappingKey(labelKey, labelValue))
}

// sortEventsDesc 按 received_at 倒序，时间相同则按 event_id 倒序，
// 保证分页结果稳定可复现。
func sortEventsDesc(events []NormalizedAlertEvent) {
	sort.Slice(events, func(i, j int) bool {
		if !events[i].ReceivedAt.Equal(events[j].ReceivedAt) {
			return events[i].ReceivedAt.After(events[j].ReceivedAt)
		}
		return events[i].EventID > events[j].EventID
	})
}

// sortEpisodesDesc 按 starts_at 倒序，时间相同则按 episode_id 倒序。
func sortEpisodesDesc(episodes []AlertEpisode) {
	sort.Slice(episodes, func(i, j int) bool {
		if !episodes[i].StartsAt.Equal(episodes[j].StartsAt) {
			return episodes[i].StartsAt.After(episodes[j].StartsAt)
		}
		return episodes[i].EpisodeID > episodes[j].EpisodeID
	})
}
