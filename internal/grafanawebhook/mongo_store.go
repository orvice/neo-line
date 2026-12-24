package grafanawebhook

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// maxApplyAttempts 是 ApplyEvent 在 CAS 冲突时的最大重试次数。
//
// 每次冲突都意味着另一个副本刚刚推进了同一周期或同一指纹，因此重试必须
// 重新读取快照并重新裁决。次数上限用于避免在极端热点下无限自旋；超过
// 上限返回 ErrTooManyConflicts（明确失败，绝不伪造成功）。
const maxApplyAttempts = 8

// MongoStore 是 Store 的 MongoDB 实现。
//
// 它只使用四个独立集合（外加只读的 servers），不改动任何既有集合结构。
// 并发安全依赖三处原子操作：
//
//  1. 事件文档的唯一索引 (event_id) —— 保证同一事件只写一次；
//  2. 周期文档的 CAS（基于 applied_states 与 state_rank 的过滤条件）——
//     保证同一 (episode_id, state) 只有一次 Created；
//  3. 水位线文档的 CAS（基于 latest_starts_at 的单调比较）——保证跨周期
//     乱序事件不会把水位线拉回去。
type MongoStore struct {
	db *mongo.Database
	// now 可被测试替换，默认使用真实时钟。
	now func() time.Time
}

// 编译期断言：MongoStore 满足 Store 契约。
var _ Store = (*MongoStore)(nil)

// NewMongoStore 用既有数据库句柄构造存储。
//
// 调用方通常从 *store.MongoStore 的 Database() accessor 取得 db；本包刻意
// 不 import internal/store，以保持 Stage 1 建立的零依赖边界，并避免与
// 并行分支争抢 internal/store 的大接口。
func NewMongoStore(db *mongo.Database) *MongoStore {
	return &MongoStore{db: db, now: func() time.Time { return time.Now().UTC() }}
}

// WithNow 覆盖时钟，仅供测试使用。
func (s *MongoStore) WithNow(now func() time.Time) *MongoStore {
	if now != nil {
		s.now = now
	}
	return s
}

// EnsureIndexes 幂等创建全部索引。
//
// 索引集合是运维契约的一部分：唯一索引承担去重职责，查询索引承担四项
// 只读查询的分页性能。重复调用必须无副作用。
func (s *MongoStore) EnsureIndexes(ctx context.Context) error {
	episodeModels := []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "episode_id", Value: 1}},
			Options: options.Index().SetUnique(true).SetName("by_episode_id"),
		},
		{
			Keys:    bson.D{{Key: "fingerprint", Value: 1}, {Key: "starts_at", Value: 1}},
			Options: options.Index().SetUnique(true).SetName("by_fingerprint_starts_at"),
		},
		{
			Keys:    bson.D{{Key: "state", Value: 1}, {Key: "starts_at", Value: -1}},
			Options: options.Index().SetName("by_state_starts_at"),
		},
		{
			Keys:    bson.D{{Key: "server_id", Value: 1}, {Key: "starts_at", Value: -1}},
			Options: options.Index().SetName("by_server_starts_at"),
		},
	}
	eventModels := []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "event_id", Value: 1}},
			Options: options.Index().SetUnique(true).SetName("by_event_id"),
		},
		{
			Keys:    bson.D{{Key: "dedup_key", Value: 1}},
			Options: options.Index().SetUnique(true).SetName("by_dedup_key"),
		},
		{
			Keys:    bson.D{{Key: "received_at", Value: -1}},
			Options: options.Index().SetName("by_received_at"),
		},
		{
			Keys:    bson.D{{Key: "episode_id", Value: 1}, {Key: "received_at", Value: -1}},
			Options: options.Index().SetName("by_episode_received_at"),
		},
		{
			Keys:    bson.D{{Key: "server_id", Value: 1}, {Key: "received_at", Value: -1}},
			Options: options.Index().SetName("by_server_received_at"),
		},
	}
	seriesModels := []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "fingerprint", Value: 1}},
			Options: options.Index().SetUnique(true).SetName("by_fingerprint"),
		},
	}
	mappingModels := []mongo.IndexModel{
		{
			Keys:    bson.D{{Key: "label_key", Value: 1}, {Key: "label_value", Value: 1}},
			Options: options.Index().SetUnique(true).SetName("by_label"),
		},
		{
			Keys:    bson.D{{Key: "id", Value: 1}},
			Options: options.Index().SetUnique(true).SetName("by_id"),
		},
		{
			Keys:    bson.D{{Key: "server_id", Value: 1}},
			Options: options.Index().SetName("by_server_id"),
		},
	}
	targets := []struct {
		collection string
		models     []mongo.IndexModel
	}{
		{CollectionEpisodes, episodeModels},
		{CollectionEvents, eventModels},
		{CollectionSeries, seriesModels},
		{CollectionServerMappings, mappingModels},
	}
	for _, target := range targets {
		if _, err := s.db.Collection(target.collection).Indexes().CreateMany(ctx, target.models); err != nil {
			return fmt.Errorf("create indexes on %s: %w", target.collection, err)
		}
	}
	return nil
}

// 集合访问器。
func (s *MongoStore) episodes() *mongo.Collection { return s.db.Collection(CollectionEpisodes) }
func (s *MongoStore) events() *mongo.Collection   { return s.db.Collection(CollectionEvents) }
func (s *MongoStore) series() *mongo.Collection   { return s.db.Collection(CollectionSeries) }
func (s *MongoStore) mappings() *mongo.Collection {
	return s.db.Collection(CollectionServerMappings)
}
func (s *MongoStore) servers() *mongo.Collection { return s.db.Collection(CollectionServers) }

// ApplyEvent 原子裁决一条事件。
//
// 流程（每次尝试都重新读取快照后重新裁决）：
//
//  1. 读取周期与水位线快照，调用 decideDelivery 得到结论。
//  2. 不推进状态 → 只对周期做 $inc delivery_count / $set last_seen_at 的
//     原子更新（旧周期 resolved 额外关闭状态），返回去重结论。
//  3. 需要推进 → 先以唯一索引插入事件文档（重复即视为已存在），再用 CAS
//     更新周期文档：过滤条件要求 applied_states 不含该状态且 state_rank
//     不大于新 rank。CAS 未命中说明有并发写入，重试。
//  4. 周期推进成功后推进水位线（同样用单调 CAS）。
//
// 任一步失败都返回 error，绝不返回 Created，因此调用方不可能在写库失败时
// 误报成功或提前触发 EventSink。
func (s *MongoStore) ApplyEvent(ctx context.Context, event NormalizedAlertEvent) (ApplyResult, error) {
	if err := validatePersistableEvent(event); err != nil {
		return ApplyResult{}, err
	}
	now := s.now().UTC()
	event = normalizeForStore(event, now)

	for attempt := 0; attempt < maxApplyAttempts; attempt++ {
		episode, hasEpisode, err := s.loadEpisode(ctx, event.EpisodeID)
		if err != nil {
			return ApplyResult{}, err
		}
		watermark, hasWatermark, err := s.loadWatermark(ctx, event.Fingerprint)
		if err != nil {
			return ApplyResult{}, err
		}
		var episodePtr *storedEpisode
		if hasEpisode {
			episodePtr = &episode
		}
		var watermarkPtr *seriesWatermark
		if hasWatermark {
			watermarkPtr = &watermark
		}

		decision := decideDelivery(episodePtr, watermarkPtr, event)

		// 先落事件文档，保证“被接受”等价于“可查”：乱序与旧周期事件同样
		// 必须留下脱敏记录供追溯，否则 processor 把它们计入 accepted 就成了
		// 谎报。重复投递命中唯一索引时返回已存在的那条。
		persisted, err := s.insertEventIfAbsent(ctx, event)
		if err != nil {
			return ApplyResult{}, err
		}

		if !decision.Advance {
			result, err := s.recordDelivery(ctx, persisted, decision, hasEpisode)
			if err != nil {
				return ApplyResult{}, err
			}
			if result != nil {
				return *result, nil
			}
			// CAS 未命中：有并发写入，重新读取后重试。
			continue
		}

		advanced, ok, err := s.advanceEpisodeCAS(ctx, persisted, episodePtr)
		if err != nil {
			return ApplyResult{}, err
		}
		if !ok {
			continue
		}
		if decision.UpdateWatermark {
			if err := s.advanceWatermarkCAS(ctx, persisted, now); err != nil {
				return ApplyResult{}, err
			}
		}
		return ApplyResult{Disposition: decision.Disposition, Episode: advanced.AlertEpisode}, nil
	}
	return ApplyResult{}, ErrTooManyConflicts
}

// loadEpisode 读取周期快照。
func (s *MongoStore) loadEpisode(ctx context.Context, episodeID string) (storedEpisode, bool, error) {
	var episode storedEpisode
	err := s.episodes().FindOne(ctx, bson.M{"episode_id": episodeID}).Decode(&episode)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return storedEpisode{}, false, nil
	}
	if err != nil {
		return storedEpisode{}, false, fmt.Errorf("load episode %s: %w", episodeID, err)
	}
	return episode, true, nil
}

// loadWatermark 读取指纹水位线。
func (s *MongoStore) loadWatermark(ctx context.Context, fingerprint string) (seriesWatermark, bool, error) {
	var watermark seriesWatermark
	err := s.series().FindOne(ctx, bson.M{"fingerprint": fingerprint}).Decode(&watermark)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return seriesWatermark{}, false, nil
	}
	if err != nil {
		return seriesWatermark{}, false, fmt.Errorf("load watermark %s: %w", fingerprint, err)
	}
	return watermark, true, nil
}

// recordDelivery 处理不推进周期状态的投递。
//
// 返回 (nil, nil) 表示 CAS 未命中需要重试；返回非 nil 表示已有确定结论。
func (s *MongoStore) recordDelivery(ctx context.Context, event NormalizedAlertEvent, decision deliveryDecision, hasEpisode bool) (*ApplyResult, error) {
	if !hasEpisode {
		// 没有周期文档可更新：结论本身已是终局（例如旧周期事件在周期已被
		// 清理后到达）。不创建空周期，直接返回。
		return &ApplyResult{Disposition: decision.Disposition}, nil
	}
	update := bson.M{
		"$inc": bson.M{"delivery_count": 1},
		"$set": bson.M{"last_seen_at": event.ReceivedAt},
	}
	filter := bson.M{"episode_id": event.EpisodeID}
	if decision.Advance {
		// 旧周期的 resolved：允许关闭状态，但绝不推进水位线。
		update["$set"] = bson.M{
			"state":          event.State,
			"signal_kind":    event.SignalKind,
			"ends_at":        event.EndsAt,
			"last_seen_at":   event.ReceivedAt,
			"last_event_id":  event.EventID,
			"state_rank":     StateRank(event.State),
			"mapping_status": event.MappingStatus,
			"mapping_source": event.MappingSource,
			"server_id":      event.ServerID,
			"monitor_id":     event.MonitorID,
		}
		update["$addToSet"] = bson.M{"applied_states": event.State}
		// 只在周期仍然活动时关闭，避免覆盖并发的终态。
		filter["state_rank"] = bson.M{"$lt": StateRank(event.State)}
	}
	var updated storedEpisode
	err := s.episodes().FindOneAndUpdate(ctx, filter, update,
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&updated)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("record delivery for %s: %w", event.EpisodeID, err)
	}
	return &ApplyResult{Disposition: decision.Disposition, Episode: updated.AlertEpisode}, nil
}

// insertEventIfAbsent 写入事件文档；命中唯一索引时返回已存在的文档。
//
// 这里刻意不把重复键当成错误：同一事件重复投递是正常语义，去重结论由
// 周期文档的 CAS 决定，而不是由插入是否成功决定。
//
// 关键细节：events 集合有两个唯一索引（event_id 与 dedup_key）。同一周期
// 不同 endsAt 的重复 resolved 会得到不同 event_id，却共享同一个 dedup_key
// ——此时冲突发生在 dedup_key 上，按 event_id 回查必然落空。因此必须先按
// event_id 查，查不到再按 dedup_key 查。
func (s *MongoStore) insertEventIfAbsent(ctx context.Context, event NormalizedAlertEvent) (NormalizedAlertEvent, error) {
	_, err := s.events().InsertOne(ctx, event)
	if err == nil {
		return event, nil
	}
	if !mongo.IsDuplicateKeyError(err) {
		return NormalizedAlertEvent{}, fmt.Errorf("insert event %s: %w", event.EventID, err)
	}
	existing, findErr := s.findEventByAnyUniqueKey(ctx, event)
	if findErr != nil {
		return NormalizedAlertEvent{}, fmt.Errorf("reload existing event %s: %w", event.EventID, findErr)
	}
	return existing, nil
}

// findEventByAnyUniqueKey 依次按 event_id 与 dedup_key 回查既有事件。
func (s *MongoStore) findEventByAnyUniqueKey(ctx context.Context, event NormalizedAlertEvent) (NormalizedAlertEvent, error) {
	for _, filter := range []bson.M{
		{"event_id": event.EventID},
		{"dedup_key": event.DedupKey},
	} {
		var existing NormalizedAlertEvent
		err := s.events().FindOne(ctx, filter).Decode(&existing)
		if err == nil {
			return existing, nil
		}
		if !errors.Is(err, mongo.ErrNoDocuments) {
			return NormalizedAlertEvent{}, err
		}
	}
	return NormalizedAlertEvent{}, errors.New("duplicate key without a matching event document")
}

// advanceEpisodeCAS 用 CAS 推进周期。
//
// 过滤条件同时表达两条不变量：
//   - applied_states 不含该状态（同一状态只能 Created 一次）；
//   - state_rank 不大于新 rank（状态不倒退）。
//
// 新建周期用 InsertOne，靠唯一索引 episode_id 兜底并发创建：冲突即说明
// 他人已先创建，返回 false 让调用方重新读取快照后再次裁决。
func (s *MongoStore) advanceEpisodeCAS(ctx context.Context, event NormalizedAlertEvent, current *storedEpisode) (storedEpisode, bool, error) {
	newRank := StateRank(event.State)

	if current == nil {
		created := newEpisodeFromEvent(event)
		_, err := s.episodes().InsertOne(ctx, created)
		if err == nil {
			return created, true, nil
		}
		if mongo.IsDuplicateKeyError(err) {
			return storedEpisode{}, false, nil
		}
		return storedEpisode{}, false, fmt.Errorf("insert episode %s: %w", event.EpisodeID, err)
	}

	filter := bson.M{
		"episode_id":     event.EpisodeID,
		"applied_states": bson.M{"$ne": event.State},
		"state_rank":     bson.M{"$lte": newRank},
	}
	next := advanceEpisode(*current, event)
	update := bson.M{
		"$set": bson.M{
			"state":          next.State,
			"signal_kind":    next.SignalKind,
			"mapping_status": next.MappingStatus,
			"mapping_source": next.MappingSource,
			"server_id":      next.ServerID,
			"monitor_id":     next.MonitorID,
			"ends_at":        next.EndsAt,
			"last_seen_at":   next.LastSeenAt,
			"last_event_id":  next.LastEventID,
			"state_rank":     next.StateRank,
			"alert_name":     next.AlertName,
			"rule_name":      next.RuleName,
			"severity":       next.Severity,
			"matched_labels": next.MatchedLabels,
			"summary":        next.Summary,
		},
		"$inc":      bson.M{"delivery_count": 1},
		"$addToSet": bson.M{"applied_states": event.State},
	}
	var updated storedEpisode
	err := s.episodes().FindOneAndUpdate(ctx, filter, update,
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&updated)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return storedEpisode{}, false, nil
	}
	if err != nil {
		return storedEpisode{}, false, fmt.Errorf("advance episode %s: %w", event.EpisodeID, err)
	}
	return updated, true, nil
}

// advanceWatermarkCAS 用单调 CAS 推进指纹水位线。
//
// 只有“事件起点不早于既有水位线”时才允许写入，因此旧周期事件绝不可能
// 把水位线拉回去。新建时用 upsert；并发创建由唯一索引兜底，冲突后下一轮
// 重试会读到对方写入的水位线并据此裁决。
func (s *MongoStore) advanceWatermarkCAS(ctx context.Context, event NormalizedAlertEvent, now time.Time) error {
	rank := StateRank(event.State)
	set := bson.M{
		"fingerprint":       event.Fingerprint,
		"latest_starts_at":  event.StartsAt,
		"latest_episode_id": event.EpisodeID,
		"latest_state":      event.State,
		"latest_state_rank": rank,
		"updated_at":        now,
	}
	filter := bson.M{
		"fingerprint":      event.Fingerprint,
		"latest_starts_at": bson.M{"$lte": event.StartsAt},
	}
	_, err := s.series().UpdateOne(ctx, filter, bson.M{"$set": set},
		options.UpdateOne().SetUpsert(true),
	)
	if err == nil {
		return nil
	}
	if mongo.IsDuplicateKeyError(err) {
		// 并发创建水位线：交给调用方重试，届时会读到已存在的水位线。
		return nil
	}
	return fmt.Errorf("advance watermark %s: %w", event.Fingerprint, err)
}

// GetEpisode 返回周期快照。
func (s *MongoStore) GetEpisode(ctx context.Context, episodeID string) (AlertEpisode, error) {
	var episode storedEpisode
	err := s.episodes().FindOne(ctx, bson.M{"episode_id": episodeID}).Decode(&episode)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return AlertEpisode{}, ErrEpisodeNotFound
	}
	if err != nil {
		return AlertEpisode{}, err
	}
	return episode.AlertEpisode, nil
}

// ServerExists 实查既有 servers 集合。
//
// 只做存在性判断，不读取任何 Server 字段：映射的可信性来自“目标确实存在”，
// 而不是来自名称或主机名的匹配。
func (s *MongoStore) ServerExists(ctx context.Context, serverID string) (bool, error) {
	if strings.TrimSpace(serverID) == "" {
		return false, nil
	}
	count, err := s.servers().CountDocuments(ctx, bson.M{"id": serverID}, options.Count().SetLimit(1))
	if err != nil {
		return false, fmt.Errorf("check server %s: %w", serverID, err)
	}
	return count > 0, nil
}

// ListAlertEvents 按 received_at 倒序分页返回事件。
func (s *MongoStore) ListAlertEvents(ctx context.Context, filter AlertEventFilter, pageSize int32, pageToken string) ([]NormalizedAlertEvent, string, error) {
	query := bson.M{}
	if filter.ServerID != "" {
		query["server_id"] = filter.ServerID
	}
	if filter.EpisodeID != "" {
		query["episode_id"] = filter.EpisodeID
	}
	if filter.Fingerprint != "" {
		query["fingerprint"] = filter.Fingerprint
	}
	if filter.AlertName != "" {
		query["alert_name"] = filter.AlertName
	}
	if filter.State != "" {
		query["state"] = filter.State
	}
	if filter.SignalKind != "" {
		query["signal_kind"] = filter.SignalKind
	}
	if filter.MappingStatus != "" {
		query["mapping_status"] = filter.MappingStatus
	}
	if rangeQuery := timeRangeQuery("received_at", filter.From, filter.To); rangeQuery != nil {
		query["received_at"] = rangeQuery
	}
	return findEventsPage(ctx, s.events(), query, pageSize, pageToken)
}

// GetAlertEvent 返回单条事件。
func (s *MongoStore) GetAlertEvent(ctx context.Context, eventID string) (NormalizedAlertEvent, error) {
	var event NormalizedAlertEvent
	err := s.events().FindOne(ctx, bson.M{"event_id": eventID}).Decode(&event)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return NormalizedAlertEvent{}, ErrEventNotFound
	}
	if err != nil {
		return NormalizedAlertEvent{}, err
	}
	return event, nil
}

// ListActiveAlerts 只返回非 resolved 的活动态周期。
func (s *MongoStore) ListActiveAlerts(ctx context.Context, filter ActiveAlertFilter, pageSize int32, pageToken string) ([]AlertEpisode, string, error) {
	query := bson.M{
		"state": bson.M{"$in": []LifecycleState{StateFiring, StateNoData, StateCollectionError}},
	}
	if filter.ServerID != "" {
		query["server_id"] = filter.ServerID
	}
	if filter.AlertName != "" {
		query["alert_name"] = filter.AlertName
	}
	if filter.Severity != "" {
		query["severity"] = filter.Severity
	}
	if filter.SignalKind != "" {
		query["signal_kind"] = filter.SignalKind
	}
	if rangeQuery := timeRangeQuery("starts_at", filter.From, filter.To); rangeQuery != nil {
		query["starts_at"] = rangeQuery
	}
	return findEpisodesPage(ctx, s.episodes(), query, pageSize, pageToken)
}

// ListServerAlerts 返回指定 Server 的周期。
func (s *MongoStore) ListServerAlerts(ctx context.Context, serverID string, filter ServerAlertFilter, pageSize int32, pageToken string) ([]AlertEpisode, string, error) {
	query := bson.M{"server_id": serverID}
	if serverID == "" {
		// 空 server_id 永远匹配不到任何周期：未映射事件不带 server_id，
		// 因此这里必须显式返回空集合而不是退化为“全表”。
		return []AlertEpisode{}, "", nil
	}
	if filter.State != "" {
		query["state"] = filter.State
	}
	if filter.SignalKind != "" {
		query["signal_kind"] = filter.SignalKind
	}
	if filter.Severity != "" {
		query["severity"] = filter.Severity
	}
	if rangeQuery := timeRangeQuery("starts_at", filter.From, filter.To); rangeQuery != nil {
		query["starts_at"] = rangeQuery
	}
	return findEpisodesPage(ctx, s.episodes(), query, pageSize, pageToken)
}

// UpsertServerMapping 新增或更新一条映射。
//
// 唯一键是 (label_key, label_value)：已存在时更新 server_id / note 并保留
// 原 id 与 created_at，避免映射 id 在轮换目标 Server 时发生漂移。
func (s *MongoStore) UpsertServerMapping(ctx context.Context, mapping ServerMapping) (ServerMapping, error) {
	if err := validateServerMapping(mapping); err != nil {
		return ServerMapping{}, err
	}
	now := s.now().UTC()
	labelKey := normalizeToken(mapping.LabelKey)
	labelValue := strings.TrimSpace(mapping.LabelValue)
	serverID := strings.TrimSpace(mapping.ServerID)

	var updated ServerMapping
	err := s.mappings().FindOneAndUpdate(ctx,
		bson.M{"label_key": labelKey, "label_value": labelValue},
		bson.M{
			"$set": bson.M{
				"server_id":  serverID,
				"note":       mapping.Note,
				"updated_at": now,
			},
			"$setOnInsert": bson.M{
				"id":          mappingID(labelKey, labelValue),
				"label_key":   labelKey,
				"label_value": labelValue,
				"created_at":  now,
			},
		},
		options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After),
	).Decode(&updated)
	if err != nil {
		// upsert 并发命中唯一索引时，改为按唯一键读取已存在记录。
		if mongo.IsDuplicateKeyError(err) {
			var existing ServerMapping
			if findErr := s.mappings().FindOne(ctx, bson.M{"label_key": labelKey, "label_value": labelValue}).Decode(&existing); findErr != nil {
				return ServerMapping{}, fmt.Errorf("reload mapping %s=%s: %w", labelKey, labelValue, findErr)
			}
			return existing, nil
		}
		return ServerMapping{}, fmt.Errorf("upsert mapping %s=%s: %w", labelKey, labelValue, err)
	}
	return updated, nil
}

// ListServerMappings 按 (label_key, label_value) 排序分页返回映射。
func (s *MongoStore) ListServerMappings(ctx context.Context, pageSize int32, pageToken string) ([]ServerMapping, string, error) {
	limit := int64(NormalizePageSize(pageSize))
	skip, err := DecodePageToken(pageToken)
	if err != nil {
		return nil, "", err
	}
	cursor, err := s.mappings().Find(ctx, bson.M{},
		options.Find().
			SetSort(bson.D{{Key: "label_key", Value: 1}, {Key: "label_value", Value: 1}}).
			SetLimit(limit+1).
			SetSkip(skip),
	)
	if err != nil {
		return nil, "", err
	}
	defer cursor.Close(ctx)
	items := make([]ServerMapping, 0, limit)
	var scanned int64
	for cursor.Next(ctx) {
		scanned++
		if scanned > limit {
			return items, EncodePageToken(skip + limit), nil
		}
		var item ServerMapping
		if err := cursor.Decode(&item); err != nil {
			return nil, "", err
		}
		items = append(items, item)
	}
	if err := cursor.Err(); err != nil {
		return nil, "", err
	}
	return items, "", nil
}

// GetServerMapping 按 id 返回映射。
func (s *MongoStore) GetServerMapping(ctx context.Context, id string) (ServerMapping, error) {
	var mapping ServerMapping
	err := s.mappings().FindOne(ctx, bson.M{"id": id}).Decode(&mapping)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return ServerMapping{}, ErrMappingNotFound
	}
	if err != nil {
		return ServerMapping{}, err
	}
	return mapping, nil
}

// DeleteServerMapping 按 id 删除映射。
func (s *MongoStore) DeleteServerMapping(ctx context.Context, id string) error {
	res, err := s.mappings().DeleteOne(ctx, bson.M{"id": id})
	if err != nil {
		return fmt.Errorf("delete mapping %s: %w", id, err)
	}
	if res.DeletedCount == 0 {
		return ErrMappingNotFound
	}
	return nil
}

// LookupServerMapping 按 (label_key, label_value) 精确查找。
func (s *MongoStore) LookupServerMapping(ctx context.Context, labelKey, labelValue string) (string, bool, error) {
	var mapping ServerMapping
	err := s.mappings().FindOne(ctx, bson.M{
		"label_key":   normalizeToken(labelKey),
		"label_value": strings.TrimSpace(labelValue),
	}).Decode(&mapping)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("lookup mapping %s=%s: %w", labelKey, labelValue, err)
	}
	return mapping.ServerID, true, nil
}

// findEventsPage 实现事件集合的分页查询。
func findEventsPage(ctx context.Context, coll *mongo.Collection, query bson.M, pageSize int32, pageToken string) ([]NormalizedAlertEvent, string, error) {
	limit := int64(NormalizePageSize(pageSize))
	skip, err := DecodePageToken(pageToken)
	if err != nil {
		return nil, "", err
	}
	cursor, err := coll.Find(ctx, query,
		options.Find().
			SetSort(bson.D{{Key: "received_at", Value: -1}, {Key: "event_id", Value: -1}}).
			SetLimit(limit+1).
			SetSkip(skip),
	)
	if err != nil {
		return nil, "", err
	}
	defer cursor.Close(ctx)
	items := make([]NormalizedAlertEvent, 0, limit)
	var scanned int64
	for cursor.Next(ctx) {
		scanned++
		if scanned > limit {
			return items, EncodePageToken(skip + limit), nil
		}
		var item NormalizedAlertEvent
		if err := cursor.Decode(&item); err != nil {
			return nil, "", err
		}
		items = append(items, item)
	}
	if err := cursor.Err(); err != nil {
		return nil, "", err
	}
	return items, "", nil
}

// findEpisodesPage 实现周期集合的分页查询。
func findEpisodesPage(ctx context.Context, coll *mongo.Collection, query bson.M, pageSize int32, pageToken string) ([]AlertEpisode, string, error) {
	limit := int64(NormalizePageSize(pageSize))
	skip, err := DecodePageToken(pageToken)
	if err != nil {
		return nil, "", err
	}
	cursor, err := coll.Find(ctx, query,
		options.Find().
			SetSort(bson.D{{Key: "starts_at", Value: -1}, {Key: "episode_id", Value: -1}}).
			SetLimit(limit+1).
			SetSkip(skip),
	)
	if err != nil {
		return nil, "", err
	}
	defer cursor.Close(ctx)
	items := make([]AlertEpisode, 0, limit)
	var scanned int64
	for cursor.Next(ctx) {
		scanned++
		if scanned > limit {
			return items, EncodePageToken(skip + limit), nil
		}
		var stored storedEpisode
		if err := cursor.Decode(&stored); err != nil {
			return nil, "", err
		}
		items = append(items, stored.AlertEpisode)
	}
	if err := cursor.Err(); err != nil {
		return nil, "", err
	}
	return items, "", nil
}

// timeRangeQuery 构造左闭右开的时间区间条件；两端都为空时返回 nil。
func timeRangeQuery(field string, from, to *time.Time) bson.M {
	if from == nil && to == nil {
		return nil
	}
	condition := bson.M{}
	if from != nil {
		condition["$gte"] = normalizeTime(*from)
	}
	if to != nil {
		condition["$lt"] = normalizeTime(*to)
	}
	return condition
}
