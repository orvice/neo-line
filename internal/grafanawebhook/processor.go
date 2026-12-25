package grafanawebhook

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// Processor 是 Grafana Webhook 的核心入站流水线：
//
//	解析 → 四态分类 → 可信映射 → 脱敏 → 原子落库与状态迁移 → 条件触发 EventSink
//
// 它刻意不包含 HTTP、认证与限流（Stage 3），也不包含 proto / MCP（Stage 4）；
// 这些层只需要把请求体交给 ProcessPayload，再依据返回结果决定响应码。
//
// # fail-closed 语义
//
// 这是本类型最重要的不变量：任何存储层失败都会让 ProcessPayload 返回
// error，并且在返回 error 之前绝不会调用 EventSink。调用方因此可以放心
// 地把“没有 error”当作“已持久化”，把 error 当作“未接收，请重投”。
type Processor struct {
	normalizer *Normalizer
	store      Store
	sink       EventSink
	logger     *slog.Logger
	clock      Clock
}

// ProcessorOption 配置 Processor。
type ProcessorOption func(*Processor)

// WithProcessorClock 注入时钟。
func WithProcessorClock(clock Clock) ProcessorOption {
	return func(p *Processor) {
		if clock != nil {
			p.clock = clock
		}
	}
}

// WithProcessorLogger 注入日志器。
func WithProcessorLogger(logger *slog.Logger) ProcessorOption {
	return func(p *Processor) {
		if logger != nil {
			p.logger = logger
		}
	}
}

// WithProcessorSink 注入通知出口。传 nil 表示只落库不通知（用于灰度或测试）。
func WithProcessorSink(sink EventSink) ProcessorOption {
	return func(p *Processor) {
		p.sink = sink
	}
}

// WithProcessorNormalizer 覆盖默认归一化器。
func WithProcessorNormalizer(normalizer *Normalizer) ProcessorOption {
	return func(p *Processor) {
		if normalizer != nil {
			p.normalizer = normalizer
		}
	}
}

// NewProcessor 构造入站流水线。
//
// store 必须非 nil；normalizer 通常由 NewNormalizer 构造，并注入
// 以 Store 为依赖的 Mapper（Store 同时满足 ServerLookup 与
// ServerMappingLookup）。logger 为 nil 时使用包默认日志器。
func NewProcessor(store Store, normalizer *Normalizer, opts ...ProcessorOption) *Processor {
	p := &Processor{
		normalizer: normalizer,
		store:      store,
		logger:     slog.Default().With("component", "grafanawebhook"),
		clock:      realClock{},
	}
	if p.normalizer == nil {
		p.normalizer = NewNormalizer("grafana")
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

// ProcessResult 是一次入站处理的汇总。
//
// Accepted 只统计“已成功落库”的事件，因此它永远不会包含失败条目；
// Failed 统计存储层失败的事件条数——只要 Failed > 0，ProcessPayload 就
// 一定会返回 error，调用方必须据此返回非 2xx。
type ProcessResult struct {
	// Accepted 是成功落库（含幂等去重与乱序判定）的事件条数。
	Accepted int
	// Created 是其中真正推进了状态迁移的条数。
	Created int
	// Deduplicated 是被语义级去重拦下的条数。
	Deduplicated int
	// StaleOutOfOrder 是同周期乱序（状态会倒退）的条数。
	StaleOutOfOrder int
	// StaleEpisode 是跨周期旧事件的条数。
	StaleEpisode int
	// Notified 是实际触发 EventSink 的条数。
	Notified int
	// Rejected 是被解析/分类阶段按条拒绝的告警（数据问题，不是存储故障）。
	Rejected []ParseError
	// Failed 是存储层失败的事件条数。
	Failed int
	// Failures 逐条记录存储失败的事件 id 与原因，便于运维定位。
	Failures []ProcessFailure
	// Events 是本次处理中被接受的事件（含去重与乱序），已带 disposition。
	Events []NormalizedAlertEvent
	// GroupKey / Receiver / TruncatedAlerts 透传自分组载荷。
	GroupKey        string
	Receiver        string
	TruncatedAlerts int
}

// ProcessFailure 描述一条事件的存储失败。
type ProcessFailure struct {
	EventID string
	Reason  string
}

// ErrStoreUnavailable 表示存储层失败导致本次投递未被完整接受。
//
// 它与 ErrNoAcceptableAlerts（数据问题）严格区分：前者要求上游重投，
// 后者重投也不会变好。
var ErrStoreUnavailable = errors.New("grafana webhook store unavailable")

// ProcessPayload 处理一次 Grafana 分组投递。
//
// 返回的 error 有两种来源，调用方必须区别对待：
//
//   - 解析/分类失败（ErrEmptyPayload、ErrInvalidPayload、ErrTooManyAlerts、
//     ErrNoAcceptableAlerts）：载荷本身不可用，重投无意义。
//   - 存储失败（包装 ErrStoreUnavailable）：本次投递未被完整接受，上游
//     应重投；重投会因语义级幂等而不会重复通知。
//
// 无论哪种 error，返回前都不会有“未落库却已通知”的窗口。
func (p *Processor) ProcessPayload(ctx context.Context, body []byte) (ProcessResult, error) {
	payload, err := ParsePayload(body)
	if err != nil {
		return ProcessResult{}, err
	}
	return p.ProcessParsedPayload(ctx, payload, PayloadDigest(body))
}

// ProcessParsedPayload 处理已解析的分组载荷。
//
// 供 HTTP 层复用：入口需要先解析一次做批量上限检查，若再调用
// ProcessPayload 会把同一份 JSON 解析两遍（NB2）。digest 由调用方用
// PayloadDigest 计算，保证与原文一致。
func (p *Processor) ProcessParsedPayload(ctx context.Context, payload Payload, digest string) (ProcessResult, error) {
	if p == nil || p.store == nil {
		return ProcessResult{}, fmt.Errorf("%w: processor is not configured", ErrStoreUnavailable)
	}

	normalizer := p.normalizer
	if normalizer == nil {
		normalizer = NewNormalizer("grafana")
	}
	normalized, err := normalizer.Normalize(ctx, payload, digest)
	result := ProcessResult{
		Rejected:        normalized.Rejected,
		GroupKey:        normalized.GroupKey,
		Receiver:        normalized.Receiver,
		TruncatedAlerts: normalized.TruncatedAlerts,
	}
	if err != nil {
		// 分组内没有任何可接受告警：这是数据问题，直接返回。
		return result, err
	}

	var storeErr error
	for _, event := range normalized.Events {
		outcome, applyErr := p.store.ApplyEvent(ctx, event)
		if applyErr != nil {
			// 严格 fail-closed：不计数为 accepted，不触发 sink。
			result.Failed++
			result.Failures = append(result.Failures, ProcessFailure{
				EventID: event.EventID,
				Reason:  sanitizeFailureReason(applyErr),
			})
			p.logger.ErrorContext(ctx, "grafana webhook apply event failed",
				"event_id", event.EventID,
				"episode_id", event.EpisodeID,
				"error", applyErr,
			)
			storeErr = errors.Join(storeErr, applyErr)
			continue
		}

		event.Disposition = outcome.Disposition
		result.Accepted++
		switch outcome.Disposition {
		case DispositionCreated:
			result.Created++
		case DispositionDeduplicated:
			result.Deduplicated++
		case DispositionStaleOutOfOrder:
			result.StaleOutOfOrder++
		case DispositionStaleEpisode:
			result.StaleEpisode++
		}
		result.Events = append(result.Events, event)

		// 通知只可能在落库成功之后发生，且条件由 ShouldNotify 统一裁决。
		if !event.ShouldNotify() {
			continue
		}
		if p.sink == nil {
			continue
		}
		if notifyErr := p.sink.DeliverEvent(ctx, event); notifyErr != nil {
			// 通知失败不回滚已落库的事件，也不把本次投递标为失败：
			// 事件已持久化，重投会命中去重而不会补发通知。这里记录错误
			// 供 Stage 3 的失败指标与告警使用。
			p.logger.ErrorContext(ctx, "grafana webhook sink delivery failed",
				"event_id", event.EventID,
				"episode_id", event.EpisodeID,
				"error", notifyErr,
			)
			continue
		}
		result.Notified++
	}

	if storeErr != nil {
		return result, fmt.Errorf("%w: %d of %d events failed to persist: %w",
			ErrStoreUnavailable, result.Failed, result.Accepted+result.Failed, storeErr)
	}
	return result, nil
}

// sanitizeFailureReason 把存储错误压缩为可落库的短原因。
//
// 存储错误可能包含连接串、集合名甚至驱动细节，因此这里只保留错误链的
// 最外层文本并截断，避免把基础设施细节写进面向运维的失败记录。
func sanitizeFailureReason(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	// 命中本包定义的哨兵错误时优先使用稳定原因码。
	switch {
	case errors.Is(err, ErrInvalidEvent):
		return "invalid_event"
	case errors.Is(err, ErrTooManyConflicts):
		return "too_many_conflicts"
	case errors.Is(err, ErrInvalidPageToken):
		return "invalid_page_token"
	}
	return truncateRunes(msg, 200)
}

// ProcessResult 的便捷判定。

// OK 报告本次投递是否被完整接受（无存储失败）。
func (r ProcessResult) OK() bool { return r.Failed == 0 }

// Total 返回本次投递涉及的告警总条数（被接受 + 被拒绝 + 存储失败）。
func (r ProcessResult) Total() int { return r.Accepted + len(r.Rejected) + r.Failed }

// Store 返回底层存储，供上层构造只读查询服务。
func (p *Processor) Store() Store {
	if p == nil {
		return nil
	}
	return p.store
}

// Now 返回处理器当前时间，供上层记录一致的接收时间。
func (p *Processor) Now() time.Time {
	if p == nil || p.clock == nil {
		return time.Now().UTC()
	}
	return normalizeTime(p.clock.Now())
}
