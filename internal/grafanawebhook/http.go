package grafanawebhook

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// WebhookPath 是本入口的挂载路径。
//
// 它落在既有 front/nginx.conf.template 的 ^/(api|ping) 代理规则内，因此
// 无需修改前端或 Nginx 配置。
const WebhookPath = "/api/webhooks/grafana"

// 默认上限。
const (
	// DefaultMaxBodyBytes 是请求体上限，默认 1 MiB。
	DefaultMaxBodyBytes int64 = 1 << 20
	// DefaultMaxAlertsPerBatch 是单批告警条数上限，默认 100。
	DefaultMaxAlertsPerBatch = 100
	// DefaultRateLimitPerMinute 是每来源 IP 每分钟默认配额。
	DefaultRateLimitPerMinute int64 = 120
)

// HandlerConfig 是 HTTP 入口配置。
//
// 所有字段都有安全的零值语义：未配置认证即拒绝、未配置 Redis 即 503。
// 绝不存在“配置缺失就放行”的组合。
type HandlerConfig struct {
	// Auth 是入站认证器。nil 或未配置时拒绝一切请求。
	Auth *Authenticator
	// Replay 是传输级防重放守卫。nil 时按 Redis 不可用处理。
	Replay *ReplayGuard
	// Limiter 是入站限流器。nil 或未启用时跳过限流。
	Limiter *RateLimiter
	// Processor 是 Stage 2 的入站流水线。
	Processor *Processor
	// Metrics 是指标集合；nil 时使用 DefaultMetrics()。
	Metrics *Metrics
	// Audit 是脱敏审计出口；nil 时不写审计。
	Audit AuditSink
	// Logger 是日志器；nil 时使用包默认。
	Logger *slog.Logger
	// MaxBodyBytes 是请求体上限；<=0 时使用 DefaultMaxBodyBytes。
	MaxBodyBytes int64
	// MaxAlertsPerBatch 是单批告警上限；<=0 时使用 DefaultMaxAlertsPerBatch。
	MaxAlertsPerBatch int
	// Clock 供测试注入。
	Clock Clock
}

// Handler 是 POST /api/webhooks/grafana 的处理器。
//
// 安全防线按固定顺序执行，任一步失败即短路返回，且**绝不**在失败后继续
// 读取或写入：
//
//  1. 方法校验           → 405
//  2. 认证（Bearer）      → 401
//  3. 请求体上限读取      → 413
//  4. 签名与时间戳（强制）→ 401
//  5. 传输级防重放        → 401，Redis 故障 → 503
//  6. 限流                → 429，Redis 故障 → 503
//  7. 解析与落库          → 400 / 5xx
//
// 顺序理由：认证放在最前，避免未授权请求消耗读取与 Redis 配额；签名在读取
// 完整请求体之后（签名覆盖 body），但在任何 Redis 写入之前（不让无效签名
// 污染重放键）；防重放在限流之前，使同一请求的重放优先被判为重放而不是
// 简单超限。
type Handler struct {
	config  HandlerConfig
	metrics *Metrics
	logger  *slog.Logger
	clock   Clock
}

// NewHandler 构造 HTTP 处理器。
func NewHandler(cfg HandlerConfig) *Handler {
	metrics := cfg.Metrics
	if metrics == nil {
		metrics = DefaultMetrics()
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default().With("component", "grafanawebhook")
	}
	clock := cfg.Clock
	if clock == nil {
		clock = realClock{}
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if cfg.MaxAlertsPerBatch <= 0 {
		cfg.MaxAlertsPerBatch = DefaultMaxAlertsPerBatch
	}
	return &Handler{config: cfg, metrics: metrics, logger: logger, clock: clock}
}

// Register 把本入口挂载到给定 Gin 引擎。
//
// 返回错误表示配置不可用（例如缺少 Processor）。它刻意在启动期失败而不是
// 运行期静默降级：一个无法处理请求的入口不应该被挂载。
func Register(r *gin.Engine, cfg HandlerConfig) error {
	if r == nil {
		return errors.New("grafanawebhook: nil gin engine")
	}
	if cfg.Processor == nil {
		return errors.New("grafanawebhook: processor is required")
	}
	handler := NewHandler(cfg)
	r.POST(WebhookPath, handler.Handle)
	return nil
}

// Handle 是 Gin 处理函数。
func (h *Handler) Handle(c *gin.Context) {
	startedAt := h.now()
	recorder := &responseRecorder{status: http.StatusOK}
	h.handle(c, recorder)
	h.finish(c, recorder, startedAt)
}

// handle 执行完整防线；它只负责设置状态码与响应体，审计与指标在 finish 统一处理。
func (h *Handler) handle(c *gin.Context, recorder *responseRecorder) {
	if h.config.Processor == nil {
		h.reject(c, recorder, http.StatusServiceUnavailable, OutcomeStoreError, FailureStageMongo, "processor_unavailable")
		return
	}

	// 1. 只接受 POST：GET 等不应触达业务逻辑。
	if c.Request.Method != http.MethodPost {
		c.Header("Allow", http.MethodPost)
		h.reject(c, recorder, http.StatusMethodNotAllowed, OutcomeBadRequest, FailureStageParse, "method_not_allowed")
		return
	}

	// 2. 认证（第一段）：Bearer token 与签名头是否齐全。
	// 这一步不读 body，因此未授权或明显缺头的请求不会消耗读取与 Redis 配额。
	if err := h.config.Auth.AuthenticateHeaders(c.Request); err != nil {
		h.rejectAuth(c, recorder, err)
		return
	}

	// 3. 读取请求体并强制上限。
	body, tooLarge, err := h.readBody(c)
	if err != nil {
		h.reject(c, recorder, http.StatusBadRequest, OutcomeBadRequest, FailureStageParse, "body_read_error")
		return
	}
	if tooLarge {
		h.reject(c, recorder, http.StatusRequestEntityTooLarge, OutcomeBodyTooLarge, FailureStageBodyLimit, "body_too_large")
		return
	}

	// 4. 认证（第二段）：用真实 body 校验签名与时间戳窗口。
	// 一旦启用签名，这里是强制且不可跳过的最后一道身份校验。
	if err := h.config.Auth.AuthenticateBody(c.Request, body); err != nil {
		h.rejectAuth(c, recorder, err)
		return
	}

	// 5. 传输级防重放。
	//
	// 只在启用签名（即存在受信任的时间戳）时执行。原因：没有时间戳就无法
	// 区分“重放”与“Grafana 因我们返回 5xx 而做的合法重投”——后者的请求体
	// 与首次完全相同，若按摘要判重会把合法重投误杀成 401，反而破坏上游的
	// 重试恢复路径。仅 Bearer 模式下重复投递由 Stage 2 的语义去重
	// （(episode_id, state)）保证不重复通知。
	//
	// 启用 HMAC 时这里是**无条件**调用的：Replay 为 nil 也绝不跳过，
	// 因为 nil 守卫的 Check 会返回 ErrRedisUnavailable → 503。
	// 静默跳过防重放会让一个配置疏漏变成安全洞（B2）。
	// 5. 传输级防重放。
	//
	// 只在启用签名（即存在受信任的时间戳）时执行。原因：没有时间戳就无法
	// 区分“重放”与“Grafana 因我们返回 5xx 而做的合法重投”——后者的请求体
	// 与首次完全相同，若按摘要判重会把合法重投误杀成 401，反而破坏上游的
	// 重试恢复路径。仅 Bearer 模式下重复投递由 Stage 2 的语义去重
	// （(episode_id, state)）保证不重复通知。
	//
	// 启用 HMAC 时这里是**无条件**调用的：Replay 为 nil 也绝不跳过，
	// 因为 nil 守卫的 Check 会返回 ErrRedisUnavailable → 503。
	// 静默跳过防重放会让一个配置疏漏变成安全洞（B2）。
	//
	// bodyDigest 在这里计算一次，后续落库与审计复用同一值：请求体在本函数
	// 内不再变化，重复计算只是浪费。
	bodyDigest := PayloadDigest(body)
	if h.config.Auth.SignatureRequired() {
		allowed, err := h.config.Replay.Check(c.Request.Context(), h.replayInput(c.Request, bodyDigest))
		if err != nil {
			h.reject(c, recorder, http.StatusServiceUnavailable, OutcomeRedisUnavailable, FailureStageReplayRedis, "replay_redis_unavailable")
			return
		}
		if !allowed {
			h.reject(c, recorder, http.StatusUnauthorized, OutcomeReplayRejected, FailureStageReplay, "replay_detected")
			return
		}
	}

	// 6. 限流。Redis 不可用直接 503，绝不降级为本地计数。
	if h.config.Limiter.Enabled() {
		allowed, err := h.config.Limiter.Allow(c.Request.Context(), rateLimitKey(c.ClientIP()))
		if err != nil {
			// Redis 故障：独立标签，便于与正常超限区分告警（B3）。
			h.reject(c, recorder, http.StatusServiceUnavailable, OutcomeRedisUnavailable, FailureStageRateLimitRedis, "ratelimit_redis_unavailable")
			return
		}
		if !allowed {
			c.Header("Retry-After", "60")
			h.reject(c, recorder, http.StatusTooManyRequests, OutcomeRateLimited, FailureStageRateLimit, "rate_limited")
			return
		}
	}

	// 7. 解析一次并做批量上限检查。
	//
	// 解析结果直接传给 ProcessParsedPayload，避免同一份 JSON 被解析两遍（NB2）。
	// ErrTooManyAlerts 与「超过 MaxAlertsPerBatch」都归为 413 / body_limit，
	// 保证 256→257 处不出现 413→400 的状态码翻转（NB2）。
	payload, parseErr := ParsePayload(body)
	if parseErr != nil {
		if errors.Is(parseErr, ErrTooManyAlerts) {
			h.reject(c, recorder, http.StatusRequestEntityTooLarge, OutcomeBodyTooLarge, FailureStageBodyLimit, "too_many_alerts")
			return
		}
		// 其余解析错误交给 ProcessParsedPayload 之外的统一路径：这里直接返回
		// 400，避免为一个已知非法的载荷再走一遍归一化。
		h.reject(c, recorder, http.StatusBadRequest, OutcomeBadRequest, FailureStageParse, parseFailureReason(parseErr))
		return
	}
	if len(payload.Alerts) > h.config.MaxAlertsPerBatch {
		h.reject(c, recorder, http.StatusRequestEntityTooLarge, OutcomeBodyTooLarge, FailureStageBodyLimit, "batch_too_large")
		return
	}

	// 8. 落库。存储失败绝不误报成功。
	result, processErr := h.config.Processor.ProcessParsedPayload(c.Request.Context(), payload, bodyDigest)
	h.recordEventMetrics(result)
	recorder.processResult = &result
	recorder.payloadSHA256 = bodyDigest
	recorder.bodyBytes = len(body)

	if processErr != nil {
		if errors.Is(processErr, ErrStoreUnavailable) {
			h.reject(c, recorder, http.StatusServiceUnavailable, OutcomeStoreError, FailureStageMongo, "store_unavailable")
			return
		}
		// 载荷本身不可用：400，重投无意义。
		h.reject(c, recorder, http.StatusBadRequest, OutcomeBadRequest, FailureStageParse, parseFailureReason(processErr))
		return
	}

	recorder.status = http.StatusAccepted
	c.JSON(http.StatusAccepted, gin.H{
		"status":       "accepted",
		"accepted":     result.Accepted,
		"created":      result.Created,
		"deduplicated": result.Deduplicated,
		"rejected":     len(result.Rejected),
	})
}

// readBody 读取请求体并强制大小上限。
//
// 用 http.MaxBytesReader 让读取在超限时立即失败，而不是先读完整包再判断，
// 这样超大请求不会占用内存。返回 tooLarge 便于区分“超限”与“读取出错”。
func (h *Handler) readBody(c *gin.Context) ([]byte, bool, error) {
	limited := http.MaxBytesReader(c.Writer, c.Request.Body, h.config.MaxBodyBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, true, nil
		}
		return nil, false, err
	}
	return body, false, nil
}

// replayInput 构造防重放键的输入。
//
// Signature 原样传入，由 ReplayGuard.key 负责归一化：归一化必须与认证路径
// 共用同一函数，否则等价书写变体会绕过防重放（B1）。
func (h *Handler) replayInput(req *http.Request, bodyDigest string) replayKeyInput {
	return replayKeyInput{
		Signature:  req.Header.Get(HeaderSignature),
		Timestamp:  req.Header.Get(HeaderTimestamp),
		BodyDigest: bodyDigest,
	}
}

// recordEventMetrics 把已落库事件计入事件指标。
func (h *Handler) recordEventMetrics(result ProcessResult) {
	for _, event := range result.Events {
		h.metrics.RecordEvent(string(event.State), string(event.SignalKind), string(event.Disposition))
	}
}

// reject 记录一次拒绝并写出响应。
func (h *Handler) reject(c *gin.Context, recorder *responseRecorder, status int, outcome, stage, reason string) {
	recorder.status = status
	recorder.outcome = outcome
	recorder.stage = stage
	recorder.reason = reason
	h.metrics.RecordRequest(outcome)
	h.metrics.RecordFailure(stage)
	c.AbortWithStatusJSON(status, gin.H{"status": "rejected", "reason": reason})
}

// rejectAuth 把认证错误映射为 401 并记录对应阶段。
func (h *Handler) rejectAuth(c *gin.Context, recorder *responseRecorder, err error) {
	stage, reason := authFailure(err)
	h.reject(c, recorder, http.StatusUnauthorized, OutcomeUnauthorized, stage, reason)
}

// finish 统一写指标与审计。
func (h *Handler) finish(c *gin.Context, recorder *responseRecorder, startedAt time.Time) {
	outcome := recorder.outcome
	if outcome == "" {
		outcome = OutcomeAccepted
	}
	// 成功路径的指标在这里记一次；失败路径已在 reject 里记过。
	if recorder.outcome == "" {
		h.metrics.RecordRequest(outcome)
	}

	entry := AuditEntry{
		Action:     AuditActionRejected,
		Outcome:    outcome,
		Stage:      recorder.stage,
		Reason:     recorder.reason,
		StatusCode: recorder.status,
		RemoteIP:   c.ClientIP(),
		UserAgent:  c.Request.UserAgent(),
		DurationMS: h.now().Sub(startedAt).Milliseconds(),
		OccurredAt: startedAt,
	}
	if outcome == OutcomeAccepted {
		entry.Action = AuditActionAccepted
	}
	if recorder.processResult != nil {
		result := recorder.processResult
		entry.EventCount = result.Total()
		entry.AcceptedCount = result.Accepted
		entry.CreatedCount = result.Created
		entry.Deduplicated = result.Deduplicated
		entry.StaleOutOfOrder = result.StaleOutOfOrder
		entry.StaleEpisode = result.StaleEpisode
		entry.RejectedCount = len(result.Rejected)
		entry.NotifiedCount = result.Notified
	}
	if recorder.outcome == OutcomeStoreError {
		entry.Action = AuditActionStoreFailed
	}
	entry.PayloadSHA256 = recorder.payloadSHA256
	entry.BodyBytes = recorder.bodyBytes

	if h.config.Audit != nil {
		if err := h.config.Audit.RecordWebhookAudit(c.Request.Context(), entry); err != nil {
			// 审计失败不影响请求结论，只记录日志。
			h.logger.ErrorContext(c.Request.Context(), "grafana webhook audit write failed", "error", err)
		}
	}

	if recorder.status >= http.StatusBadRequest {
		h.logger.WarnContext(c.Request.Context(), "grafana webhook request rejected",
			"outcome", outcome,
			"stage", recorder.stage,
			"reason", recorder.reason,
			"status", recorder.status,
			"remote_ip", c.ClientIP(),
		)
	}
}

// now 返回当前时间。
func (h *Handler) now() time.Time {
	if h.clock == nil {
		return time.Now().UTC()
	}
	return normalizeTime(h.clock.Now())
}

// responseRecorder 记录处理过程中的结论，供 finish 统一落审计。
type responseRecorder struct {
	status        int
	outcome       string
	stage         string
	reason        string
	processResult *ProcessResult
	payloadSHA256 string
	bodyBytes     int
}

// authFailure 从认证错误中提取阶段与原因码。
func authFailure(err error) (string, string) {
	var authErr *AuthError
	if errors.As(err, &authErr) {
		stage := authErr.Stage
		if stage == "" {
			stage = FailureStageAuth
		}
		return stage, authErr.Reason
	}
	return FailureStageAuth, ReasonInvalidToken
}

// parseFailureReason 把解析错误映射为稳定原因码。
func parseFailureReason(err error) string {
	switch {
	case errors.Is(err, ErrEmptyPayload):
		return "empty_payload"
	case errors.Is(err, ErrTooManyAlerts):
		return "too_many_alerts"
	case errors.Is(err, ErrNoAcceptableAlerts):
		return "no_acceptable_alerts"
	case errors.Is(err, ErrInvalidPayload):
		return "invalid_payload"
	default:
		return "invalid_payload"
	}
}

// EnsureMetrics 在注册表上初始化指标并返回，供 main.go 启动期调用。
//
// 启动期显式初始化可以在进程启动时就暴露注册冲突，而不是等到第一次请求。
func EnsureMetrics() error {
	if metrics := DefaultMetrics(); metrics == nil {
		if err := DefaultMetricsError(); err != nil {
			return fmt.Errorf("register grafana webhook metrics: %w", err)
		}
	}
	return nil
}

// NoopEventSink 是不产生任何外部副作用的 EventSink。
//
// Stage 3 在 cmd/server/main.go 中默认挂载它：入口必须能完整落库与去重，
// 但绝不触发换 IP、调用 Provider 或执行任何服务器操作。真正的策略消费
// 由下游 ZOO-16 通过只读查询接口实现。
type NoopEventSink struct{}

// DeliverEvent 实现 EventSink，不做任何事。
func (NoopEventSink) DeliverEvent(context.Context, NormalizedAlertEvent) error { return nil }

// ServiceConfig 是 cmd/server/main.go 构造入口所需的全部依赖。
//
// 它把“从运行时配置到可挂载 Handler”的装配逻辑收在本包内，使 main.go 只需
// 一次调用即可完成接线，符合 AGENTS.md「保持入口精简」的要求。
type ServiceConfig struct {
	// Mongo 是用于 4 个独立集合与 audit_logs 的数据库句柄。
	Mongo *mongo.Database
	// Redis 是限流与防重放使用的客户端；nil 时相关防线返回 503。
	Redis RedisCmdable
	// BearerToken 是上游 Grafana 出示的共享密钥；空值即 fail-closed。
	BearerToken string
	// HMACSecret 启用签名校验；空值表示不启用。
	HMACSecret string
	// TimestampWindow 是签名时间窗；<=0 时使用 DefaultTimestampWindow。
	TimestampWindow time.Duration
	// RateLimitPerMinute 是每来源 IP 的每分钟配额；<=0 时使用默认值。
	RateLimitPerMinute int64
	// MaxBodyBytes 是请求体上限；<=0 时使用默认值。
	MaxBodyBytes int64
	// MaxAlertsPerBatch 是单批告警上限；<=0 时使用默认值。
	MaxAlertsPerBatch int
	// Sink 是事件通知出口；nil 时使用 NoopEventSink（绝不产生副作用）。
	Sink EventSink
	// Logger 是日志器；nil 时使用包默认。
	Logger *slog.Logger
	// Clock 供测试注入。
	Clock Clock
}

// Enabled 报告是否配置了可用密钥。
//
// 未配置时 main.go 应跳过挂载并打印提示：挂载一个必然拒绝一切请求的入口
// 只会让运维误以为功能已开启。注意这与 fail-closed 并不矛盾——fail-closed
// 保证的是“一旦挂载就绝不匿名放行”。
func (c ServiceConfig) Enabled() bool {
	return strings.TrimSpace(c.BearerToken) != "" || strings.TrimSpace(c.HMACSecret) != ""
}

// NewService 依据运行时配置装配出可直接挂载的 Handler。
//
// 返回 error 表示依赖缺失（例如 Mongo 为 nil），属于启动期配置错误。
func NewService(cfg ServiceConfig) (*Handler, error) {
	if cfg.Mongo == nil {
		return nil, errors.New("grafanawebhook: mongo database is required")
	}

	metrics := DefaultMetrics()
	if metrics == nil {
		return nil, fmt.Errorf("grafanawebhook: metrics registration failed: %w", DefaultMetricsError())
	}

	store := NewMongoStore(cfg.Mongo)

	// 计算实际生效的时间窗。NewAuthenticator 在 <=0 时回落到
	// DefaultTimestampWindow，防重放 TTL 必须与之联动，否则调大窗口后
	// 窗口尾部的重放键会提前过期而漏判（B2）。
	effectiveWindow := cfg.TimestampWindow
	if effectiveWindow <= 0 {
		effectiveWindow = DefaultTimestampWindow
	}
	authenticator := NewAuthenticator(AuthenticatorConfig{
		BearerToken:     cfg.BearerToken,
		HMACSecret:      []byte(strings.TrimSpace(cfg.HMACSecret)),
		TimestampWindow: effectiveWindow,
	})

	normalizer := NewNormalizer("grafana",
		WithMapper(NewMapper(store, store)),
	)
	if cfg.Clock != nil {
		normalizer = NewNormalizer("grafana",
			WithMapper(NewMapper(store, store)),
			WithClock(cfg.Clock),
		)
	}

	sink := cfg.Sink
	if sink == nil {
		sink = NoopEventSink{}
	}
	processor := NewProcessor(store, normalizer, WithProcessorSink(sink))
	if cfg.Clock != nil {
		processor = NewProcessor(store, normalizer,
			WithProcessorSink(sink),
			WithProcessorClock(cfg.Clock),
		)
	}

	limit := cfg.RateLimitPerMinute
	if limit <= 0 {
		limit = DefaultRateLimitPerMinute
	}

	// 审计只记录派生前缀，绝不写入密钥原文。
	audit := NewStoreAuditSink(NewMongoAuditWriter(cfg.Mongo), tokenDisplayPrefix(cfg.BearerToken))

	return NewHandler(HandlerConfig{
		Auth: authenticator,
		// 重放键 TTL 跟随实际生效的时间窗 × 2，保证窗口内任意时刻的重放
		// 都还能命中键（B2）。
		Replay:            NewReplayGuard(cfg.Redis, WithReplayWindow(effectiveWindow*2)),
		Limiter:           NewRateLimiter(cfg.Redis, limit, time.Minute),
		Processor:         processor,
		Metrics:           metrics,
		Audit:             audit,
		Logger:            cfg.Logger,
		MaxBodyBytes:      cfg.MaxBodyBytes,
		MaxAlertsPerBatch: cfg.MaxAlertsPerBatch,
		Clock:             cfg.Clock,
	}), nil
}

// EnsureIndexes 为本入口的 4 个集合建索引，供启动期调用。
func EnsureIndexes(ctx context.Context, db *mongo.Database) error {
	if db == nil {
		return errors.New("grafanawebhook: mongo database is required")
	}
	return NewMongoStore(db).EnsureIndexes(ctx)
}
