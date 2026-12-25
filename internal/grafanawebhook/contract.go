package grafanawebhook

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// 分页契约与 internal/store 保持一致：page_size 默认 50、上限 200，
// page_token 为不透明游标。本包集中实现，Stage 2 的存储实现与 Stage 4 的
// 只读 RPC/MCP 都必须复用，避免两端语义漂移。
const (
	// DefaultPageSize 是未指定 page_size 时使用的条数。
	DefaultPageSize int32 = 50
	// MaxPageSize 是单页允许的最大条数。
	MaxPageSize int32 = 200
)

// ErrInvalidPageToken 表示调用方传入的 page_token 不是本契约产生的合法游标。
// 其文本与 internal/store 及 internal/connectapi 的现有判定完全一致，
// 便于上层直接映射为 InvalidArgument。
var ErrInvalidPageToken = errors.New("invalid page_token")

// NormalizePageSize 把请求的 page_size 归一到 [DefaultPageSize, MaxPageSize]。
// 非正数按默认值处理，超过上限按上限截断。
func NormalizePageSize(size int32) int32 {
	if size <= 0 {
		return DefaultPageSize
	}
	if size > MaxPageSize {
		return MaxPageSize
	}
	return size
}

// EncodePageToken 把下一页偏移量编码为 page_token。空字符串表示没有下一页。
func EncodePageToken(offset int64) string {
	if offset <= 0 {
		return ""
	}
	return strconv.FormatInt(offset, 10)
}

// DecodePageToken 解析 page_token 为偏移量。空 token 表示第一页。
func DecodePageToken(token string) (int64, error) {
	if token == "" {
		return 0, nil
	}
	offset, err := strconv.ParseInt(token, 10, 64)
	if err != nil || offset < 0 {
		return 0, ErrInvalidPageToken
	}
	return offset, nil
}

// SignalKind 表示告警载荷描述的是哪一种观测结果，与 LifecycleState 正交。
// 消费方必须同时判断两者：只有 metric_alert 才可能代表真实的指标告警。
type SignalKind string

const (
	// SignalMetricAlert 表示 Grafana 指标规则判定超阈值。
	SignalMetricAlert SignalKind = "metric_alert"
	// SignalNoData 表示数据源无数据（Grafana DatasourceNoData 等），
	// 代表观测缺口，绝不代表低流量。
	SignalNoData SignalKind = "no_data"
	// SignalCollectionError 表示采集或求值失败（Grafana DatasourceError 等），
	// 同样代表观测缺口，绝不代表低流量。
	SignalCollectionError SignalKind = "collection_error"
)

// Valid 报告该 signal_kind 是否属于冻结枚举。
func (k SignalKind) Valid() bool {
	switch k {
	case SignalMetricAlert, SignalNoData, SignalCollectionError:
		return true
	default:
		return false
	}
}

// LifecycleState 是告警周期的状态。firing 只能由 metric_alert 产生；
// no_data 与 collection_error 是独立状态，永远不与 firing 合并。
type LifecycleState string

const (
	// StateFiring 表示指标告警正在触发。
	StateFiring LifecycleState = "firing"
	// StateResolved 表示告警周期结束。
	StateResolved LifecycleState = "resolved"
	// StateNoData 表示该周期当前处于无数据状态。
	StateNoData LifecycleState = "no_data"
	// StateCollectionError 表示该周期当前处于采集错误状态。
	StateCollectionError LifecycleState = "collection_error"
)

// Valid 报告该 state 是否属于冻结枚举。
func (s LifecycleState) Valid() bool {
	switch s {
	case StateFiring, StateResolved, StateNoData, StateCollectionError:
		return true
	default:
		return false
	}
}

// Active 报告该状态是否属于“周期未结束”的活动态。Stage 2 的水位线与
// Stage 4 的 list_active_alerts 都以本方法为准。
func (s LifecycleState) Active() bool {
	switch s {
	case StateFiring, StateNoData, StateCollectionError:
		return true
	default:
		return false
	}
}

// MappingStatus 表示可信 server_id 解析的结果。只有 MappingResolved 的事件
// 可能成为自动化输入；其余状态一律 server_id 为空且仅用于追溯。
type MappingStatus string

const (
	// MappingResolved 表示已通过白名单路径解析并实查到 servers 中的目标。
	MappingResolved MappingStatus = "resolved"
	// MappingUnmapped 表示没有命中任何白名单路径（缺少可用标签或别名未登记）。
	MappingUnmapped MappingStatus = "unmapped"
	// MappingMissingServer 表示映射指向的 server_id 在 servers 中不存在
	// （已被删除或从未创建）。
	MappingMissingServer MappingStatus = "missing_server"
	// MappingAmbiguous 表示多条白名单路径指向不同 Server，无法安全裁决。
	MappingAmbiguous MappingStatus = "ambiguous"
)

// Valid 报告该 mapping_status 是否属于冻结枚举。
func (m MappingStatus) Valid() bool {
	switch m {
	case MappingResolved, MappingUnmapped, MappingMissingServer, MappingAmbiguous:
		return true
	default:
		return false
	}
}

// 映射来源常量，写入事件供审计追溯。
const (
	// MappingSourceLabelServerID 表示直接使用 labels.server_id 并已实查 servers。
	MappingSourceLabelServerID = "label:server_id"
	// MappingSourceTable 表示经 grafana_server_mappings 显式别名表解析。
	MappingSourceTable = "mapping_table"
)

// Disposition 是 Stage 2 在写入后返回的去重结论，决定是否允许通知下游。
type Disposition string

const (
	// DispositionCreated 表示这是一次新的状态迁移，可以进入通知判定。
	DispositionCreated Disposition = "created"
	// DispositionDeduplicated 表示同一 (episode_id, state) 的重复投递，
	// 只递增投递计数，不重复通知。
	DispositionDeduplicated Disposition = "deduplicated"
	// DispositionStaleOutOfOrder 表示同一周期内已到终态后又收到活动态，
	// 属于乱序迟到事件，不得让状态倒退。
	DispositionStaleOutOfOrder Disposition = "stale_out_of_order"
	// DispositionStaleEpisode 表示该事件属于已被更新周期取代的旧周期，
	// 不得回退指纹水位线。
	DispositionStaleEpisode Disposition = "stale_episode"
)

// Valid 报告该 disposition 是否属于冻结枚举。
func (d Disposition) Valid() bool {
	switch d {
	case DispositionCreated, DispositionDeduplicated, DispositionStaleOutOfOrder, DispositionStaleEpisode:
		return true
	default:
		return false
	}
}

// NormalizedAlertEvent 是一条已归一化、已脱敏的 Grafana 告警事件，
// 是 Stage 2 落库、Stage 4 只读查询与下游 ZOO-16 策略消费的唯一形状。
//
// 该结构只包含白名单字段：没有原始请求体、没有请求头、没有 URL query
// 或凭据。payload_sha256 用于在不保存原文的前提下追溯同一次投递。
type NormalizedAlertEvent struct {
	// EventID 由 (episode_id, state) 确定性生成，是幂等去重的主键。
	EventID string `bson:"event_id" json:"event_id"`
	// DedupKey 与 EventID 同源但使用独立前缀，供存储层建唯一索引。
	DedupKey string `bson:"dedup_key" json:"dedup_key"`
	// EpisodeID 由 (source_id, fingerprint, starts_at) 确定性生成，
	// 同一告警周期的 firing 与 resolved 共享该值。
	EpisodeID string `bson:"episode_id" json:"episode_id"`
	// SourceID 是接收端配置的稳定来源标识，参与 episode_id 计算。
	SourceID string `bson:"source_id" json:"source_id"`
	// Fingerprint 优先取 Grafana 提供的指纹；缺失时使用确定性兜底指纹。
	Fingerprint string `bson:"fingerprint" json:"fingerprint"`
	// FingerprintSynthetic 为 true 表示指纹是本地按标签计算的兜底值。
	FingerprintSynthetic bool `bson:"fingerprint_synthetic,omitempty" json:"fingerprint_synthetic,omitempty"`

	GroupKey string `bson:"group_key,omitempty" json:"group_key,omitempty"`
	Receiver string `bson:"receiver,omitempty" json:"receiver,omitempty"`
	RuleUID  string `bson:"rule_uid,omitempty" json:"rule_uid,omitempty"`
	// AlertName 是 Grafana 的 alertname 标签值。
	AlertName string `bson:"alert_name,omitempty" json:"alert_name,omitempty"`
	RuleName  string `bson:"rule_name,omitempty" json:"rule_name,omitempty"`
	Severity  string `bson:"severity,omitempty" json:"severity,omitempty"`

	// SignalKind 与 State 正交，必须同时判断。
	SignalKind SignalKind     `bson:"signal_kind" json:"signal_kind"`
	State      LifecycleState `bson:"state" json:"state"`
	// SignalReason 是脱敏后的分类依据（如 Grafana 的 error 文本片段），
	// 用于解释为什么被判为 no_data / collection_error。
	SignalReason string `bson:"signal_reason,omitempty" json:"signal_reason,omitempty"`

	// StartsAt 是该告警周期的开始时间，恒为 UTC。
	StartsAt time.Time `bson:"starts_at" json:"starts_at"`
	// EndsAt 是周期结束时间；未结束时为 nil（Grafana 的零值时间）。
	EndsAt *time.Time `bson:"ends_at,omitempty" json:"ends_at,omitempty"`
	// ReceivedAt 是接收端首次处理该投递的时间，恒为 UTC。
	ReceivedAt time.Time `bson:"received_at" json:"received_at"`
	// LastSeenAt 是同一事件最近一次重复投递的时间，由 Stage 2 维护。
	LastSeenAt time.Time `bson:"last_seen_at" json:"last_seen_at"`
	// DeliveryCount 是同一事件被投递的次数，由 Stage 2 原子递增。
	DeliveryCount uint32 `bson:"delivery_count" json:"delivery_count"`

	// ServerID 只在 MappingStatus == resolved 时非空，且必然实查过 servers。
	ServerID      string        `bson:"server_id,omitempty" json:"server_id,omitempty"`
	MonitorID     string        `bson:"monitor_id,omitempty" json:"monitor_id,omitempty"`
	MappingStatus MappingStatus `bson:"mapping_status" json:"mapping_status"`
	MappingSource string        `bson:"mapping_source,omitempty" json:"mapping_source,omitempty"`
	// MappingLabelKey / MappingLabelValue 记录命中的白名单标签，便于审计。
	MappingLabelKey   string `bson:"mapping_label_key,omitempty" json:"mapping_label_key,omitempty"`
	MappingLabelValue string `bson:"mapping_label_value,omitempty" json:"mapping_label_value,omitempty"`

	// MatchedLabels 是白名单过滤后的标签，已脱敏。
	MatchedLabels map[string]string `bson:"matched_labels,omitempty" json:"matched_labels,omitempty"`
	// Summary 是截断并脱敏后的摘要，长度上限见 MaxSummaryLength。
	Summary string `bson:"summary,omitempty" json:"summary,omitempty"`
	// Values 只保留纯数值，键为 Grafana 的 refId。
	Values map[string]float64 `bson:"values,omitempty" json:"values,omitempty"`

	// PayloadSHA256 是归一化前的载荷摘要，用于追溯而不保存原文。
	PayloadSHA256 string `bson:"payload_sha256" json:"payload_sha256"`
	// Disposition 由 Stage 2 在写入后填充；解析阶段恒为空。
	Disposition Disposition `bson:"disposition,omitempty" json:"disposition,omitempty"`
}

// IsActionableAlert 是唯一允许触发自动化动作的判定入口。
//
// 只有当告警确实是指标告警（signal_kind == metric_alert）、确实处于
// firing、并且 server_id 已通过白名单实查解析时才返回 true。
// no_data / collection_error 无论载荷如何都不可能满足该条件。
func (e NormalizedAlertEvent) IsActionableAlert() bool {
	return e.State == StateFiring &&
		e.SignalKind == SignalMetricAlert &&
		e.MappingStatus == MappingResolved &&
		e.ServerID != ""
}

// ShouldNotify 报告该事件是否应触发下游通知。
//
// 规则刻意保持保守：只有 Stage 2 判定为新状态迁移（created）、映射已解析、
// 且信号确为指标告警的 firing / resolved 才通知。no_data 与 collection_error
// 即使结束（resolved）也不通知，因为观测缺口不等于服务恢复；这类事件只用于
// 追溯与人工判断。
func (e NormalizedAlertEvent) ShouldNotify() bool {
	if e.Disposition != DispositionCreated {
		return false
	}
	if e.MappingStatus != MappingResolved || e.ServerID == "" {
		return false
	}
	if e.SignalKind != SignalMetricAlert {
		return false
	}
	return e.State == StateFiring || e.State == StateResolved
}

// AlertEpisode 是一个告警周期的当前快照，是 list_active_alerts 与
// list_server_alerts 的返回单元，也是 Stage 2 单调状态机的载体。
type AlertEpisode struct {
	EpisodeID   string `bson:"episode_id" json:"episode_id"`
	SourceID    string `bson:"source_id" json:"source_id"`
	Fingerprint string `bson:"fingerprint" json:"fingerprint"`
	GroupKey    string `bson:"group_key,omitempty" json:"group_key,omitempty"`
	Receiver    string `bson:"receiver,omitempty" json:"receiver,omitempty"`
	RuleUID     string `bson:"rule_uid,omitempty" json:"rule_uid,omitempty"`
	AlertName   string `bson:"alert_name,omitempty" json:"alert_name,omitempty"`
	RuleName    string `bson:"rule_name,omitempty" json:"rule_name,omitempty"`
	Severity    string `bson:"severity,omitempty" json:"severity,omitempty"`

	SignalKind    SignalKind     `bson:"signal_kind" json:"signal_kind"`
	State         LifecycleState `bson:"state" json:"state"`
	MappingStatus MappingStatus  `bson:"mapping_status" json:"mapping_status"`
	MappingSource string         `bson:"mapping_source,omitempty" json:"mapping_source,omitempty"`

	ServerID  string `bson:"server_id,omitempty" json:"server_id,omitempty"`
	MonitorID string `bson:"monitor_id,omitempty" json:"monitor_id,omitempty"`

	StartsAt time.Time  `bson:"starts_at" json:"starts_at"`
	EndsAt   *time.Time `bson:"ends_at,omitempty" json:"ends_at,omitempty"`
	// FirstSeenAt 是该周期首次被接收的时间。
	FirstSeenAt time.Time `bson:"first_seen_at" json:"first_seen_at"`
	// LastSeenAt 是该周期最近一次收到投递的时间。
	LastSeenAt time.Time `bson:"last_seen_at" json:"last_seen_at"`
	// DeliveryCount 是该周期累计投递次数。
	DeliveryCount uint32 `bson:"delivery_count" json:"delivery_count"`
	// LastEventID 指向该周期最近一次被接受的事件。
	LastEventID string `bson:"last_event_id,omitempty" json:"last_event_id,omitempty"`

	MatchedLabels map[string]string `bson:"matched_labels,omitempty" json:"matched_labels,omitempty"`
	Summary       string            `bson:"summary,omitempty" json:"summary,omitempty"`
}

// Active 报告该周期是否仍未结束。list_active_alerts 只返回活动态。
func (e AlertEpisode) Active() bool { return e.State.Active() }

// IsActionableAlert 与事件版本语义一致：只有已解析的活动指标告警可自动化。
func (e AlertEpisode) IsActionableAlert() bool {
	return e.State == StateFiring &&
		e.SignalKind == SignalMetricAlert &&
		e.MappingStatus == MappingResolved &&
		e.ServerID != ""
}

// AlertEventFilter 是 list_alert_events 的过滤条件，零值表示不过滤。
// 时间区间为左闭右开 [From, To)，作用在 ReceivedAt 上。
type AlertEventFilter struct {
	ServerID      string
	EpisodeID     string
	Fingerprint   string
	AlertName     string
	State         LifecycleState
	SignalKind    SignalKind
	MappingStatus MappingStatus
	From          *time.Time
	To            *time.Time
}

// ActiveAlertFilter 是 list_active_alerts 的过滤条件。
// 时间区间作用在 StartsAt 上，只匹配活动态周期。
type ActiveAlertFilter struct {
	ServerID   string
	AlertName  string
	Severity   string
	SignalKind SignalKind
	From       *time.Time
	To         *time.Time
}

// ServerAlertFilter 是 list_server_alerts 的过滤条件。
// 时间区间作用在 StartsAt 上，可包含已结束周期。
type ServerAlertFilter struct {
	State      LifecycleState
	SignalKind SignalKind
	Severity   string
	From       *time.Time
	To         *time.Time
}

// EventQuery 是冻结的只读查询契约，由 Stage 2 实现，被 Stage 4 的
// 只读 Admin Connect RPC 与 MCP 工具直接复用，同时服务下游 ZOO-16。
//
// 四个方法分别对应四个对外只读能力：list_alert_events、get_alert_event、
// list_active_alerts、list_server_alerts。分页参数与返回值遵循本包
// NormalizePageSize / DecodePageToken / EncodePageToken 的约定：
// pageSize 非正数按 50 处理、超过 200 按 200 处理；pageToken 为空表示第一页；
// nextPageToken 为空表示没有下一页；非法 pageToken 必须返回 ErrInvalidPageToken。
//
// 实现约束（Stage 2 必须遵守）：
//   - 只读方法不得修改任何状态，也不得触发通知。
//   - GetAlertEvent 在事件不存在时返回包装了 store.IsNotFound 语义的错误，
//     由上层映射为 NotFound。
//   - 返回的事件与周期必须已脱敏，不得补齐原始载荷。
type EventQuery interface {
	ListAlertEvents(ctx context.Context, filter AlertEventFilter, pageSize int32, pageToken string) ([]NormalizedAlertEvent, string, error)
	GetAlertEvent(ctx context.Context, eventID string) (NormalizedAlertEvent, error)
	ListActiveAlerts(ctx context.Context, filter ActiveAlertFilter, pageSize int32, pageToken string) ([]AlertEpisode, string, error)
	ListServerAlerts(ctx context.Context, serverID string, filter ServerAlertFilter, pageSize int32, pageToken string) ([]AlertEpisode, string, error)
}

// EventSink 是 Stage 2 在判定事件为 DispositionCreated 且 ShouldNotify() 为真
// 时调用的下游出口。实现方负责幂等与重试，且不得因为通知失败而回滚事件落库。
type EventSink interface {
	DeliverEvent(ctx context.Context, event NormalizedAlertEvent) error
}

// ServerLookup 是可信映射所需的窄只读接口：只回答 servers 中是否存在该 id。
// 由 internal/store 适配实现，避免本包依赖具体存储。
type ServerLookup interface {
	ServerExists(ctx context.Context, serverID string) (bool, error)
}

// ServerMappingLookup 是 grafana_server_mappings 显式别名表的窄只读接口。
// 返回 (serverID, found, error)；同一 (labelKey, labelValue) 若登记了多条
// 不同 server_id，实现方应返回错误或由本包判定为 ambiguous。
type ServerMappingLookup interface {
	LookupServerMapping(ctx context.Context, labelKey, labelValue string) (serverID string, found bool, err error)
}

// ParseError 描述单个告警条目被拒绝的原因，绝不包含原始载荷。
type ParseError struct {
	// Index 是该告警在 alerts[] 中的下标。
	Index int
	// Reason 是稳定的机器可读原因码。
	Reason string
}

func (e ParseError) Error() string {
	return fmt.Sprintf("grafana webhook alert[%d] rejected: %s", e.Index, e.Reason)
}

// 稳定的拒绝原因码。它们会进入日志与指标，因此必须保持常量。
const (
	ReasonMissingStartsAt = "missing_starts_at"
	ReasonMissingIdentity = "missing_identity"
	ReasonInvalidStatus   = "invalid_status"
)
