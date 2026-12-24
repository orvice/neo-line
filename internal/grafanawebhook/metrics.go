package grafanawebhook

import (
	"sync"

	"butterfly.orx.me/core/observe/otel"
	"github.com/prometheus/client_golang/prometheus"
)

// 指标结果与失败阶段标签值。它们是稳定常量：会出现在 Prometheus 时间序列与
// 告警规则里，因此不得随意改名。
const (
	// OutcomeAccepted 表示请求被完整接受并落库。
	OutcomeAccepted = "accepted"
	// OutcomeUnauthorized 表示认证、签名或时间戳校验失败。
	OutcomeUnauthorized = "unauthorized"
	// OutcomeReplayRejected 表示传输级重放被拒绝。
	OutcomeReplayRejected = "replay_rejected"
	// OutcomeRateLimited 表示触发限流。
	OutcomeRateLimited = "rate_limited"
	// OutcomeBodyTooLarge 表示请求体超过上限。
	OutcomeBodyTooLarge = "body_too_large"
	// OutcomeBadRequest 表示载荷不合法。
	OutcomeBadRequest = "bad_request"
	// OutcomeRedisUnavailable 表示 Redis 不可用导致 503。
	OutcomeRedisUnavailable = "redis_unavailable"
	// OutcomeStoreError 表示存储失败导致 5xx。
	OutcomeStoreError = "store_error"
)

// 失败阶段标签值，对应失败发生在哪一道防线。
//
// 限流刻意拆成两个标签：429 是正常超限（业务预期内），503 是 Redis 故障
// （基础设施异常）。混用同一标签会让“Redis 故障”告警在正常限流时误报（B3）。
const (
	FailureStageAuth      = "auth"
	FailureStageSignature = "signature"
	FailureStageTimestamp = "timestamp"
	FailureStageReplay    = "replay"
	// FailureStageRateLimit 是正常超限（429 Too Many Requests）。
	FailureStageRateLimit = "ratelimit"
	// FailureStageRateLimitRedis 是限流所用 Redis 不可用（503）。
	FailureStageRateLimitRedis = "ratelimit_redis"
	FailureStageReplayRedis    = "replay_redis"
	FailureStageBodyLimit      = "body_limit"
	FailureStageParse          = "parse"
	FailureStageMongo          = "mongo"
)

// Metrics 是 Grafana Webhook 入口的 Prometheus 指标集合。
//
// 它作为显式依赖注入而非包级全局变量，原因有二：一是让测试可以创建隔离的
// 注册表并断言计数；二是避免重复注册到全局 registry 时 panic。生产侧
// 由 DefaultMetrics 提供进程级单例。
type Metrics struct {
	// RequestsTotal 按最终结果统计请求数。
	RequestsTotal *prometheus.CounterVec
	// FailuresTotal 按失败阶段统计失败数，便于定位是哪道防线在拒绝。
	FailuresTotal *prometheus.CounterVec
	// EventsTotal 按状态、信号类型与裁决结论统计已落库事件。
	EventsTotal *prometheus.CounterVec
}

// NewMetrics 在给定注册表上创建并注册指标。
//
// register 为 false 时只创建不注册，便于在已有注册表上复用同一批指标。
func NewMetrics(reg prometheus.Registerer) (*Metrics, error) {
	metrics := &Metrics{
		RequestsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neoline_grafana_webhook_requests_total",
				Help: "Total Grafana webhook requests by final outcome.",
			},
			[]string{"outcome"},
		),
		FailuresTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neoline_grafana_webhook_failures_total",
				Help: "Total Grafana webhook failures by the stage that rejected them.",
			},
			[]string{"stage"},
		),
		EventsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "neoline_grafana_webhook_events_total",
				Help: "Total accepted Grafana alert events by state, signal kind and disposition.",
			},
			[]string{"state", "signal_kind", "disposition"},
		),
	}
	if reg == nil {
		return metrics, nil
	}
	for _, collector := range []prometheus.Collector{
		metrics.RequestsTotal, metrics.FailuresTotal, metrics.EventsTotal,
	} {
		if err := reg.Register(collector); err != nil {
			// 已注册过同一指标（例如多个 handler 共用进程级注册表）时复用
			// 既有实例，避免重复注册导致启动 panic。
			if alreadyRegistered, ok := err.(prometheus.AlreadyRegisteredError); ok {
				switch collector {
				case metrics.RequestsTotal:
					metrics.RequestsTotal = alreadyRegistered.ExistingCollector.(*prometheus.CounterVec)
				case metrics.FailuresTotal:
					metrics.FailuresTotal = alreadyRegistered.ExistingCollector.(*prometheus.CounterVec)
				case metrics.EventsTotal:
					metrics.EventsTotal = alreadyRegistered.ExistingCollector.(*prometheus.CounterVec)
				}
				continue
			}
			return nil, err
		}
	}
	return metrics, nil
}

// RecordRequest 记录一次请求结果。
func (m *Metrics) RecordRequest(outcome string) {
	if m == nil || m.RequestsTotal == nil {
		return
	}
	m.RequestsTotal.WithLabelValues(outcome).Inc()
}

// RecordFailure 记录一次失败阶段。
func (m *Metrics) RecordFailure(stage string) {
	if m == nil || m.FailuresTotal == nil {
		return
	}
	m.FailuresTotal.WithLabelValues(stage).Inc()
}

// RecordEvent 记录一条已落库事件。
func (m *Metrics) RecordEvent(state, signalKind, disposition string) {
	if m == nil || m.EventsTotal == nil {
		return
	}
	m.EventsTotal.WithLabelValues(state, signalKind, disposition).Inc()
}

var (
	defaultMetricsOnce sync.Once
	defaultMetrics     *Metrics
	defaultMetricsErr  error
)

// DefaultMetrics 返回注册到 Butterfly 全局 Prometheus 注册表的进程级指标单例。
//
// 使用 sync.Once 保证即使被多处并发调用也只注册一次；注册失败时返回 nil，
// 调用方（RecordXxx）对 nil 安全，因此不会因为指标问题影响请求处理。
func DefaultMetrics() *Metrics {
	defaultMetricsOnce.Do(func() {
		metrics, err := NewMetrics(otel.PrometheusRegistry())
		if err != nil {
			defaultMetricsErr = err
			return
		}
		defaultMetrics = metrics
	})
	return defaultMetrics
}

// DefaultMetricsError 返回初始化默认指标时的错误（若有）。
func DefaultMetricsError() error { return defaultMetricsErr }
