package grafanawebhook

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 独立集合名。这些名字是运维契约的一部分：Stage 5 的中文文档会直接引用，
// 因此不得随意更改。
const (
	// CollectionEpisodes 按告警周期保存状态快照。
	CollectionEpisodes = "grafana_alert_episodes"
	// CollectionEvents 保存每次被接受的状态迁移的脱敏记录。
	CollectionEvents = "grafana_alert_events"
	// CollectionSeries 按 fingerprint 维护周期水位线，防止跨周期乱序倒退。
	CollectionSeries = "grafana_alert_series"
	// CollectionServerMappings 是显式可信标签映射表。
	CollectionServerMappings = "grafana_server_mappings"
	// CollectionServers 是既有 Server 权威集合，仅用于实查存在性。
	CollectionServers = "servers"
)

// 存储层错误。它们都是稳定哨兵值，便于上层映射为 Connect / HTTP 状态码。
var (
	// ErrEventNotFound 表示查询的事件不存在。
	ErrEventNotFound = errors.New("grafana webhook event not found")
	// ErrEpisodeNotFound 表示查询的告警周期不存在。
	ErrEpisodeNotFound = errors.New("grafana webhook episode not found")
	// ErrMappingNotFound 表示标签映射不存在。
	ErrMappingNotFound = errors.New("grafana server mapping not found")
	// ErrInvalidEvent 表示事件缺少存储必需的字段。
	ErrInvalidEvent = errors.New("grafana webhook event is not persistable")
	// ErrInvalidMapping 表示映射缺少 label_key / label_value / server_id。
	ErrInvalidMapping = errors.New("grafana server mapping is invalid")
	// ErrTooManyConflicts 表示并发争用过多，无法在有限重试内裁决。
	ErrTooManyConflicts = errors.New("grafana webhook store is too contended")
)

// ServerMapping 是 grafana_server_mappings 的一行：把某个标签键值对精确
// 映射到一台 Server。它是可信映射的第二条白名单路径（第一条是
// labels.server_id 直连）。
//
// 映射只表达“标签值 → server_id”的登记关系；目标 Server 是否存在由
// Mapper 在解析时另行实查 servers，因此映射表不缓存 Server 元数据，
// 避免出现“映射有效但 Server 已删”的陈旧副本。
type ServerMapping struct {
	ID         string `bson:"id" json:"id"`
	LabelKey   string `bson:"label_key" json:"label_key"`
	LabelValue string `bson:"label_value" json:"label_value"`
	ServerID   string `bson:"server_id" json:"server_id"`
	// Note 是可选的运维备注，仅记录用途，不参与解析。
	Note      string    `bson:"note,omitempty" json:"note,omitempty"`
	CreatedAt time.Time `bson:"created_at" json:"created_at"`
	UpdatedAt time.Time `bson:"updated_at" json:"updated_at"`
}

// ApplyResult 是存储层对单条事件的裁决结论。
//
// Disposition 由存储层的原子操作决定，是唯一的通知依据：只有
// DispositionCreated 才允许触发 EventSink。Episode 是裁决后的周期快照。
type ApplyResult struct {
	Disposition Disposition
	Episode     AlertEpisode
}

// StateRank 把生命周期状态映射为单调等级：活动态为 1，终态为 2。
//
// 单调性只依赖这一个数值：任何 rank 更小的事件都不允许覆盖 rank 更大的
// 既有状态。因此 resolved 一旦落库，迟到的 firing / no_data /
// collection_error 都不可能让它倒退。活动态之间（firing、no_data、
// collection_error，同为 rank 1）可以互相推进——例如数据恢复后从 no_data
// 转为 firing 是真实的状态变化，必须允许并通知。
func StateRank(state LifecycleState) int {
	if state == StateResolved {
		return 2
	}
	return 1
}

// Store 是 Stage 2 引入的存储契约：在 Stage 1 冻结的只读 EventQuery 之上，
// 增加索引初始化、原子事件裁决、Server 存在性校验与映射表维护。
//
// 所有写方法必须满足 fail-closed：返回 error 表示“这次投递没有被接受”，
// 调用方绝不允许在 error 非空时声称接收成功或触发 EventSink。
type Store interface {
	EventQuery

	// EnsureIndexes 幂等创建全部集合索引，可重复调用。
	EnsureIndexes(ctx context.Context) error

	// ApplyEvent 原子地裁决一条事件：完成同周期单调性校验、跨周期水位线
	// 校验、语义级幂等去重与周期推进，并返回最终 disposition。
	//
	// 实现必须保证：
	//   - 同一 (episode_id, state) 的并发/重复投递最多只有一次返回
	//     DispositionCreated，其余返回 DispositionDeduplicated；
	//   - 状态永不倒退（resolved 之后不可能回到活动态）；
	//   - 任何底层失败都返回 error，绝不静默降级为成功。
	ApplyEvent(ctx context.Context, event NormalizedAlertEvent) (ApplyResult, error)

	// GetEpisode 返回单个周期快照，不存在时返回 ErrEpisodeNotFound。
	GetEpisode(ctx context.Context, episodeID string) (AlertEpisode, error)

	// ServerExists 实查 servers 集合，满足 Stage 1 的 ServerLookup 契约。
	ServerExists(ctx context.Context, serverID string) (bool, error)

	// UpsertServerMapping 新增或更新一条显式标签映射。
	UpsertServerMapping(ctx context.Context, mapping ServerMapping) (ServerMapping, error)
	// ListServerMappings 分页列出映射，遵循本包分页契约。
	ListServerMappings(ctx context.Context, pageSize int32, pageToken string) ([]ServerMapping, string, error)
	// GetServerMapping 按 id 返回映射，不存在时返回 ErrMappingNotFound。
	GetServerMapping(ctx context.Context, id string) (ServerMapping, error)
	// DeleteServerMapping 按 id 删除映射，不存在时返回 ErrMappingNotFound。
	DeleteServerMapping(ctx context.Context, id string) error
	// LookupServerMapping 满足 Stage 1 的 ServerMappingLookup 契约。
	LookupServerMapping(ctx context.Context, labelKey, labelValue string) (string, bool, error)
}

// 编译期断言：Store 必须同时满足 Stage 1 冻结的两个窄查询契约，
// 这样 Processor 可以直接把它当作 Mapper 的依赖注入。
var (
	_ EventQuery          = Store(nil)
	_ ServerLookup        = Store(nil)
	_ ServerMappingLookup = Store(nil)
)

// storedEpisode 是周期在存储层的完整形态：Stage 1 冻结的 AlertEpisode
// 加上存储层私有的单调性元数据。
//
// AppliedStates 记录该周期已接受过哪些状态，是实现“同一 (episode_id, state)
// 只通知一次”的原子依据；StateRank 是该周期当前状态的单调等级，用于
// 拒绝倒退。
type storedEpisode struct {
	AlertEpisode  `bson:",inline"`
	AppliedStates []LifecycleState `bson:"applied_states" json:"applied_states"`
	StateRank     int              `bson:"state_rank" json:"state_rank"`
}

// hasApplied 报告该周期是否已接受过给定状态。
func (e storedEpisode) hasApplied(state LifecycleState) bool {
	for _, applied := range e.AppliedStates {
		if applied == state {
			return true
		}
	}
	return false
}

// withApplied 返回追加了给定状态的新切片，保持首次出现顺序并去重。
func withApplied(states []LifecycleState, state LifecycleState) []LifecycleState {
	for _, existing := range states {
		if existing == state {
			return states
		}
	}
	out := make([]LifecycleState, len(states), len(states)+1)
	copy(out, states)
	return append(out, state)
}

// seriesWatermark 是 grafana_alert_series 的一行：某个 fingerprint 见过的最新
// 周期起点。它只用于判断“这个事件是否属于已被取代的旧周期”。
type seriesWatermark struct {
	Fingerprint     string         `bson:"fingerprint" json:"fingerprint"`
	LatestStartsAt  time.Time      `bson:"latest_starts_at" json:"latest_starts_at"`
	LatestEpisodeID string         `bson:"latest_episode_id,omitempty" json:"latest_episode_id,omitempty"`
	LatestState     LifecycleState `bson:"latest_state,omitempty" json:"latest_state,omitempty"`
	LatestStateRank int            `bson:"latest_state_rank" json:"latest_state_rank"`
	UpdatedAt       time.Time      `bson:"updated_at" json:"updated_at"`
}

// deliveryDecision 是对一条事件应当如何处理的无副作用裁决结果。
//
// 把它抽成纯函数，是为了让内存实现与 MongoDB 实现在同一套语义下运行：
// 内存实现直接调用它，MongoDB 实现先读快照再调用它，并在 CAS 冲突时
// 重新读取后再次调用。这样两套实现的判定逻辑不可能漂移。
type deliveryDecision struct {
	Disposition Disposition
	// Advance 表示需要推进（或创建）周期文档。
	Advance bool
	// UpdateWatermark 表示允许推进 fingerprint 水位线。旧周期事件即使
	// 关闭了自己的周期，也绝不允许把水位线拉回去。
	UpdateWatermark bool
}

// decideDelivery 依据当前快照裁决一条事件。
//
// 判定顺序固定，且每一步都有明确的安全理由：
//
//  1. 同周期状态倒退 → stale_out_of_order。先判倒退，确保 resolved 之后
//     任何活动态都无法覆盖它。
//  2. 同周期同状态已接受 → deduplicated。这是语义级幂等的唯一依据，
//     也是 Stage 1 交接约束的落点：resolved 的 event_id 含 ends_at，
//     同一周期不同 endsAt 的重复 resolved 必须在这里被去重。
//  3. 跨周期旧事件 → stale_episode。只允许把仍然活动的旧周期关闭为
//     resolved（否则 list_active_alerts 会永久残留幽灵告警），
//     绝不允许复活或推进水位线。
//  4. 其余 → created，推进周期与水位线。
func decideDelivery(episode *storedEpisode, watermark *seriesWatermark, event NormalizedAlertEvent) deliveryDecision {
	newRank := StateRank(event.State)

	if episode != nil {
		// 1. 同周期状态倒退。
		if newRank < episode.StateRank {
			return deliveryDecision{Disposition: DispositionStaleOutOfOrder}
		}
		// 2. 语义级幂等去重。
		if episode.hasApplied(event.State) {
			return deliveryDecision{Disposition: DispositionDeduplicated}
		}
	}

	// 3. 跨周期：事件属于已被取代的旧周期。
	if watermark != nil && event.StartsAt.Before(watermark.LatestStartsAt) {
		closeOldEpisode := episode != nil && event.State == StateResolved && episode.State.Active()
		return deliveryDecision{
			Disposition:     DispositionStaleEpisode,
			Advance:         closeOldEpisode,
			UpdateWatermark: false,
		}
	}

	// 4. 新迁移。
	return deliveryDecision{
		Disposition:     DispositionCreated,
		Advance:         true,
		UpdateWatermark: true,
	}
}

// validatePersistableEvent 校验事件具备落库与去重所需的最小字段集合。
// 缺少任一字段都说明上游装配有误，必须拒绝而不是写入半成品记录。
func validatePersistableEvent(event NormalizedAlertEvent) error {
	switch {
	case event.EventID == "":
		return fmt.Errorf("%w: event_id is required", ErrInvalidEvent)
	case event.DedupKey == "":
		return fmt.Errorf("%w: dedup_key is required", ErrInvalidEvent)
	case event.EpisodeID == "":
		return fmt.Errorf("%w: episode_id is required", ErrInvalidEvent)
	case event.Fingerprint == "":
		return fmt.Errorf("%w: fingerprint is required", ErrInvalidEvent)
	case !event.SignalKind.Valid():
		return fmt.Errorf("%w: signal_kind %q is invalid", ErrInvalidEvent, event.SignalKind)
	case !event.State.Valid():
		return fmt.Errorf("%w: state %q is invalid", ErrInvalidEvent, event.State)
	case event.StartsAt.IsZero():
		return fmt.Errorf("%w: starts_at is required", ErrInvalidEvent)
	}
	return nil
}

// validateServerMapping 校验映射具备唯一键与目标 Server。
func validateServerMapping(mapping ServerMapping) error {
	switch {
	case strings.TrimSpace(mapping.LabelKey) == "":
		return fmt.Errorf("%w: label_key is required", ErrInvalidMapping)
	case strings.TrimSpace(mapping.LabelValue) == "":
		return fmt.Errorf("%w: label_value is required", ErrInvalidMapping)
	case strings.TrimSpace(mapping.ServerID) == "":
		return fmt.Errorf("%w: server_id is required", ErrInvalidMapping)
	}
	return nil
}

// normalizeForStore 补齐存储层维护的字段，并把时间统一为 UTC。
//
// DeliveryCount 与 Disposition 由存储层掌管：解析阶段产出的值在这里被
// 重置，避免调用方伪造去重计数或通知结论。
func normalizeForStore(event NormalizedAlertEvent, now time.Time) NormalizedAlertEvent {
	event.StartsAt = normalizeTime(event.StartsAt)
	if event.EndsAt != nil {
		event.EndsAt = timePtrOrNil(*event.EndsAt)
	}
	if event.ReceivedAt.IsZero() {
		event.ReceivedAt = now
	} else {
		event.ReceivedAt = normalizeTime(event.ReceivedAt)
	}
	if event.LastSeenAt.IsZero() {
		event.LastSeenAt = event.ReceivedAt
	} else {
		event.LastSeenAt = normalizeTime(event.LastSeenAt)
	}
	event.DeliveryCount = 1
	event.Disposition = ""
	return event
}

// newEpisodeFromEvent 由事件构造全新的周期快照。
func newEpisodeFromEvent(event NormalizedAlertEvent) storedEpisode {
	return storedEpisode{
		AlertEpisode: AlertEpisode{
			EpisodeID:     event.EpisodeID,
			SourceID:      event.SourceID,
			Fingerprint:   event.Fingerprint,
			GroupKey:      event.GroupKey,
			Receiver:      event.Receiver,
			RuleUID:       event.RuleUID,
			AlertName:     event.AlertName,
			RuleName:      event.RuleName,
			Severity:      event.Severity,
			SignalKind:    event.SignalKind,
			State:         event.State,
			MappingStatus: event.MappingStatus,
			MappingSource: event.MappingSource,
			ServerID:      event.ServerID,
			MonitorID:     event.MonitorID,
			StartsAt:      event.StartsAt,
			EndsAt:        event.EndsAt,
			FirstSeenAt:   event.ReceivedAt,
			LastSeenAt:    event.ReceivedAt,
			DeliveryCount: 1,
			LastEventID:   event.EventID,
			MatchedLabels: event.MatchedLabels,
			Summary:       event.Summary,
		},
		AppliedStates: []LifecycleState{event.State},
		StateRank:     StateRank(event.State),
	}
}

// advanceEpisode 把事件应用到既有周期快照上，返回推进后的快照。
//
// 调用方必须先通过 decideDelivery 确认允许推进；本函数只做字段合并，
// 不重复做单调性判断，避免把安全判断散落在多处。
func advanceEpisode(current storedEpisode, event NormalizedAlertEvent) storedEpisode {
	next := current
	next.State = event.State
	next.SignalKind = event.SignalKind
	next.MappingStatus = event.MappingStatus
	next.MappingSource = event.MappingSource
	next.ServerID = event.ServerID
	next.MonitorID = event.MonitorID
	next.EndsAt = event.EndsAt
	// last_seen_at 只允许单调前进：乱序投递的 received_at 可能早于已记录的
	// 时间，直接赋值会让周期时间线倒退（B4）。
	if event.ReceivedAt.After(next.LastSeenAt) {
		next.LastSeenAt = event.ReceivedAt
	}
	next.DeliveryCount++
	next.LastEventID = event.EventID
	next.AppliedStates = withApplied(next.AppliedStates, event.State)
	if rank := StateRank(event.State); rank > next.StateRank {
		next.StateRank = rank
	}
	// 描述性字段以最新事件为准：规则改名、摘要更新都应反映到周期快照上。
	if event.AlertName != "" {
		next.AlertName = event.AlertName
	}
	if event.RuleName != "" {
		next.RuleName = event.RuleName
	}
	if event.Severity != "" {
		next.Severity = event.Severity
	}
	if len(event.MatchedLabels) > 0 {
		next.MatchedLabels = event.MatchedLabels
	}
	if event.Summary != "" {
		next.Summary = event.Summary
	}
	return next
}

// episodeQueryFilter 是周期过滤条件，语义与 Stage 1 冻结的
// ActiveAlertFilter / ServerAlertFilter 保持一致。
type episodeQueryFilter struct {
	serverID   string
	alertName  string
	severity   string
	signalKind SignalKind
	state      LifecycleState
	activeOnly bool
	from       *time.Time
	to         *time.Time
}

// matchesEpisode 报告周期是否满足过滤条件。时间区间作用于 StartsAt，左闭右开。
func matchesEpisode(episode AlertEpisode, filter episodeQueryFilter) bool {
	if filter.serverID != "" && episode.ServerID != filter.serverID {
		return false
	}
	if filter.alertName != "" && episode.AlertName != filter.alertName {
		return false
	}
	if filter.severity != "" && episode.Severity != filter.severity {
		return false
	}
	if filter.signalKind != "" && episode.SignalKind != filter.signalKind {
		return false
	}
	if filter.state != "" && episode.State != filter.state {
		return false
	}
	if filter.activeOnly && !episode.State.Active() {
		return false
	}
	if filter.from != nil && episode.StartsAt.Before(*filter.from) {
		return false
	}
	if filter.to != nil && !episode.StartsAt.Before(*filter.to) {
		return false
	}
	return true
}

// eventQueryFilter 是事件过滤条件。
type eventQueryFilter struct {
	serverID      string
	episodeID     string
	fingerprint   string
	alertName     string
	state         LifecycleState
	signalKind    SignalKind
	mappingStatus MappingStatus
	from          *time.Time
	to            *time.Time
}

// matchesEvent 报告事件是否满足过滤条件。时间区间作用于 ReceivedAt，左闭右开。
func matchesEvent(event NormalizedAlertEvent, filter eventQueryFilter) bool {
	if filter.serverID != "" && event.ServerID != filter.serverID {
		return false
	}
	if filter.episodeID != "" && event.EpisodeID != filter.episodeID {
		return false
	}
	if filter.fingerprint != "" && event.Fingerprint != filter.fingerprint {
		return false
	}
	if filter.alertName != "" && event.AlertName != filter.alertName {
		return false
	}
	if filter.state != "" && event.State != filter.state {
		return false
	}
	if filter.signalKind != "" && event.SignalKind != filter.signalKind {
		return false
	}
	if filter.mappingStatus != "" && event.MappingStatus != filter.mappingStatus {
		return false
	}
	if filter.from != nil && event.ReceivedAt.Before(*filter.from) {
		return false
	}
	if filter.to != nil && !event.ReceivedAt.Before(*filter.to) {
		return false
	}
	return true
}

// eventQueryFilterFrom 把对外过滤条件转换为内部过滤条件。
func eventQueryFilterFrom(filter AlertEventFilter) eventQueryFilter {
	return eventQueryFilter{
		serverID:      filter.ServerID,
		episodeID:     filter.EpisodeID,
		fingerprint:   filter.Fingerprint,
		alertName:     filter.AlertName,
		state:         filter.State,
		signalKind:    filter.SignalKind,
		mappingStatus: filter.MappingStatus,
		from:          filter.From,
		to:            filter.To,
	}
}

// activeFilterFrom 把 list_active_alerts 的过滤条件转换为内部条件。
func activeFilterFrom(filter ActiveAlertFilter) episodeQueryFilter {
	return episodeQueryFilter{
		serverID:   filter.ServerID,
		alertName:  filter.AlertName,
		severity:   filter.Severity,
		signalKind: filter.SignalKind,
		activeOnly: true,
		from:       filter.From,
		to:         filter.To,
	}
}

// serverFilterFrom 把 list_server_alerts 的过滤条件转换为内部条件。
func serverFilterFrom(serverID string, filter ServerAlertFilter) episodeQueryFilter {
	return episodeQueryFilter{
		serverID:   serverID,
		severity:   filter.Severity,
		signalKind: filter.SignalKind,
		state:      filter.State,
		from:       filter.From,
		to:         filter.To,
	}
}

// paginateItems 应用本包冻结的分页语义，供内存实现复用。
//
// 语义与 internal/store 一致：pageSize 非正数按 50、超过 200 按 200；
// pageToken 为空表示第一页；非法 token 返回 ErrInvalidPageToken；
// nextPageToken 为空表示没有下一页。
func paginateItems[T any](items []T, pageSize int32, pageToken string) ([]T, string, error) {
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
