package grafanawebhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/redis/go-redis/v9"
)

// httpHarness 是一套完整的 HTTP 测试装置。
type httpHarness struct {
	handler *Handler
	engine  *gin.Engine
	store   *MemoryStore
	sink    *countingSink
	metrics *Metrics
	audit   *recordingAuditSink
	auth    *Authenticator
	clock   time.Time
}

// recordingAuditSink 记录审计条目供断言。
type recordingAuditSink struct {
	mu      sync.Mutex
	entries []AuditEntry
	err     error
}

func (s *recordingAuditSink) RecordWebhookAudit(_ context.Context, entry AuditEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.entries = append(s.entries, entry)
	return nil
}

func (s *recordingAuditSink) all() []AuditEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]AuditEntry, len(s.entries))
	copy(out, s.entries)
	return out
}

func (s *recordingAuditSink) last() AuditEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.entries) == 0 {
		return AuditEntry{}
	}
	return s.entries[len(s.entries)-1]
}

// harnessOptions 控制测试装置的认证配置。
type harnessOptions struct {
	bearerToken     string
	hmacSecret      string
	timestampWindow time.Duration
	maxBodyBytes    int64
	maxAlerts       int
	rateLimit       int64
	// replay 为 false 时不注入防重放（模拟未配置）。
	noReplay bool
	noLimit  bool
}

// newHTTPHarness 构造一套隔离的 HTTP 测试装置。
//
// 默认配置了 Bearer token 与 HMAC 密钥，并注入真实的内存存储与计数 sink；
// 指标使用独立注册表，避免污染全局状态并让计数断言可靠。
func newHTTPHarness(t *testing.T, opts harnessOptions) *httpHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)

	now := testNow
	store := NewMemoryStore(WithMemoryServers(serverTW1, serverTW2, serverTW3))
	seedNodeMappings(t, store)

	normalizer := NewNormalizer("grafana-main",
		WithClock(fixedClock{t: now}),
		WithMapper(NewMapper(store, store)),
	)
	sink := &countingSink{}
	processor := NewProcessor(store, normalizer,
		WithProcessorClock(fixedClock{t: now}),
		WithProcessorSink(sink),
	)

	registry := prometheus.NewRegistry()
	metrics, err := NewMetrics(registry)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}

	auth := NewAuthenticator(AuthenticatorConfig{
		BearerToken:     opts.bearerToken,
		HMACSecret:      []byte(opts.hmacSecret),
		TimestampWindow: opts.timestampWindow,
	}).WithClock(func() time.Time { return now })

	cfg := HandlerConfig{
		Auth:              auth,
		Processor:         processor,
		Metrics:           metrics,
		Audit:             &recordingAuditSink{},
		MaxBodyBytes:      opts.maxBodyBytes,
		MaxAlertsPerBatch: opts.maxAlerts,
		Clock:             fixedClock{t: now},
	}
	if !opts.noReplay {
		// 默认注入一个总是接受新请求的守卫，避免单元测试依赖 Redis；
		// Redis 相关行为由专门的集成用例覆盖。
		cfg.Replay = &ReplayGuard{client: &alwaysNewRedis{}, window: time.Minute}
	}
	if !opts.noLimit && opts.rateLimit > 0 {
		cfg.Limiter = &RateLimiter{client: &countingRedis{}, limit: opts.rateLimit, window: time.Minute}
	}

	handler := NewHandler(cfg)
	engine := gin.New()
	engine.POST(WebhookPath, handler.Handle)

	return &httpHarness{
		handler: handler,
		engine:  engine,
		store:   store,
		sink:    sink,
		metrics: metrics,
		audit:   cfg.Audit.(*recordingAuditSink),
		auth:    auth,
		clock:   now,
	}
}

// do 发送一次请求。
func (h *httpHarness) do(t *testing.T, body []byte, mutate func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, WebhookPath, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.7:12345"
	if mutate != nil {
		mutate(req)
	}
	recorder := httptest.NewRecorder()
	h.engine.ServeHTTP(recorder, req)
	return recorder
}

// doSigned 发送一次带合法 Bearer + 签名 + 时间戳的请求。
func (h *httpHarness) doSigned(t *testing.T, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	return h.doSignedAt(t, body, h.clock)
}

// doSignedAt 在指定时间生成签名，用于测试超窗。
func (h *httpHarness) doSignedAt(t *testing.T, body []byte, at time.Time) *httptest.ResponseRecorder {
	t.Helper()
	timestamp := fmt.Sprintf("%d", at.Unix())
	signature := h.auth.Sign(body, timestamp)
	return h.do(t, body, func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+h.auth.bearerToken)
		req.Header.Set(HeaderTimestamp, timestamp)
		req.Header.Set(HeaderSignature, "sha256="+signature)
	})
}

// metricValue 读取某个指标标签组合的计数。
func (h *httpHarness) metricValue(t *testing.T, counter *prometheus.CounterVec, labels ...string) float64 {
	t.Helper()
	metric, err := counter.GetMetricWithLabelValues(labels...)
	if err != nil {
		t.Fatalf("GetMetricWithLabelValues(%v): %v", labels, err)
	}
	return counterValue(t, metric)
}

// counterValue 从 prometheus.Metric 中取出计数值。
//
// 直接用 dto 解码而不引入 prometheus/testutil，避免为断言增加依赖。
func counterValue(t *testing.T, metric prometheus.Metric) float64 {
	t.Helper()
	var dtoMetric dto.Metric
	if err := metric.Write(&dtoMetric); err != nil {
		t.Fatalf("write metric: %v", err)
	}
	if dtoMetric.Counter != nil {
		return dtoMetric.Counter.GetValue()
	}
	if dtoMetric.Gauge != nil {
		return dtoMetric.Gauge.GetValue()
	}
	return 0
}

func TestHTTPAcceptsValidFiring(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token", hmacSecret: "hmac-key"})
	recorder := h.doSigned(t, fixtureBody(t, "firing_server_id.json"))
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", recorder.Code, recorder.Body.String())
	}
	if h.sink.count() != 1 {
		t.Fatalf("sink = %d, want 1", h.sink.count())
	}
	// 指标与审计都要反映成功。
	if got := h.metricValue(t, h.metrics.RequestsTotal, OutcomeAccepted); got != 1 {
		t.Fatalf("requests_total{accepted} = %v, want 1", got)
	}
	entry := h.audit.last()
	if entry.Outcome != OutcomeAccepted || entry.Action != AuditActionAccepted {
		t.Fatalf("audit = %+v, want accepted", entry)
	}
	if entry.PayloadSHA256 == "" {
		t.Fatal("audit must record the payload digest")
	}
}

func TestHTTPRejectsWhenAuthNotConfigured(t *testing.T) {
	// 未配置任何密钥：必须 fail-closed 拒绝，绝不匿名放行。
	h := newHTTPHarness(t, harnessOptions{})
	recorder := h.doSigned(t, fixtureBody(t, "firing_server_id.json"))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", recorder.Code)
	}
	if h.sink.count() != 0 {
		t.Fatalf("sink = %d, want 0", h.sink.count())
	}
	if got := h.metricValue(t, h.metrics.FailuresTotal, FailureStageAuth); got != 1 {
		t.Fatalf("failures_total{auth} = %v, want 1", got)
	}
	if reason := h.audit.last().Reason; reason != ReasonAuthNotConfigured {
		t.Fatalf("audit reason = %q, want %q", reason, ReasonAuthNotConfigured)
	}
}

func TestHTTPRejectsUnauthorizedVariants(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token"})
	body := fixtureBody(t, "firing_server_id.json")

	cases := []struct {
		name   string
		mutate func(*http.Request)
		reason string
	}{
		{
			name:   "missing bearer",
			mutate: func(*http.Request) {},
			reason: ReasonMissingCredentials,
		},
		{
			name: "wrong bearer",
			mutate: func(req *http.Request) {
				req.Header.Set("Authorization", "Bearer wrong-token")
			},
			reason: ReasonInvalidToken,
		},
		{
			// Admin session token 不能通过本入口。
			name: "admin style token",
			mutate: func(req *http.Request) {
				req.Header.Set("Authorization", "Bearer adminsessiontoken")
			},
			reason: ReasonInvalidToken,
		},
		{
			// nlct_* 证书分发 token 不能通过本入口。
			name: "certificate access token",
			mutate: func(req *http.Request) {
				req.Header.Set("Authorization", "Bearer nlct_abcdef123456")
			},
			reason: ReasonInvalidToken,
		},
		{
			// 非 Bearer 形式的 Authorization 头不被接受。
			name: "basic auth scheme",
			mutate: func(req *http.Request) {
				req.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
			},
			reason: ReasonMissingCredentials,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := h.sink.count()
			recorder := h.do(t, body, tc.mutate)
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", recorder.Code)
			}
			if h.sink.count() != before {
				t.Fatal("rejected request must not notify")
			}
			if got := h.audit.last().Reason; got != tc.reason {
				t.Fatalf("reason = %q, want %q", got, tc.reason)
			}
		})
	}
}

func TestHTTPRequiresSignatureWhenConfigured(t *testing.T) {
	// 配置了 HMAC：签名与时间戳是强制项，缺一不可，且绝不降级为仅 Bearer。
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token", hmacSecret: "hmac-key"})
	body := fixtureBody(t, "firing_server_id.json")
	bearer := "Bearer s3cret-token"

	cases := []struct {
		name   string
		mutate func(*http.Request)
		stage  string
		reason string
	}{
		{
			name: "missing timestamp and signature",
			mutate: func(req *http.Request) {
				req.Header.Set("Authorization", bearer)
			},
			stage:  FailureStageTimestamp,
			reason: ReasonMissingTimestamp,
		},
		{
			name: "timestamp present signature missing",
			mutate: func(req *http.Request) {
				req.Header.Set("Authorization", bearer)
				req.Header.Set(HeaderTimestamp, fmt.Sprintf("%d", h.clock.Unix()))
			},
			stage:  FailureStageSignature,
			reason: ReasonMissingSignature,
		},
		{
			name: "signature present timestamp missing",
			mutate: func(req *http.Request) {
				req.Header.Set("Authorization", bearer)
				req.Header.Set(HeaderSignature, "sha256=deadbeef")
			},
			stage:  FailureStageTimestamp,
			reason: ReasonMissingTimestamp,
		},
		{
			name: "wrong signature",
			mutate: func(req *http.Request) {
				req.Header.Set("Authorization", bearer)
				req.Header.Set(HeaderTimestamp, fmt.Sprintf("%d", h.clock.Unix()))
				req.Header.Set(HeaderSignature, "sha256=deadbeef")
			},
			stage:  FailureStageSignature,
			reason: ReasonInvalidSignature,
		},
		{
			name: "non numeric timestamp",
			mutate: func(req *http.Request) {
				req.Header.Set("Authorization", bearer)
				req.Header.Set(HeaderTimestamp, "not-a-number")
				req.Header.Set(HeaderSignature, "sha256=deadbeef")
			},
			stage:  FailureStageTimestamp,
			reason: ReasonInvalidTimestamp,
		},
		{
			name: "unknown signature algorithm prefix",
			mutate: func(req *http.Request) {
				req.Header.Set("Authorization", bearer)
				timestamp := fmt.Sprintf("%d", h.clock.Unix())
				req.Header.Set(HeaderTimestamp, timestamp)
				req.Header.Set(HeaderSignature, "sha1="+h.auth.Sign(body, timestamp))
			},
			stage:  FailureStageSignature,
			reason: ReasonInvalidSignature,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := h.sink.count()
			recorder := h.do(t, body, tc.mutate)
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401; body=%s", recorder.Code, recorder.Body.String())
			}
			if h.sink.count() != before {
				t.Fatal("rejected request must not notify")
			}
			entry := h.audit.last()
			if entry.Stage != tc.stage || entry.Reason != tc.reason {
				t.Fatalf("audit = (stage %q, reason %q), want (%q,%q)", entry.Stage, entry.Reason, tc.stage, tc.reason)
			}
		})
	}
}

func TestHTTPRejectsTimestampOutOfWindow(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{
		bearerToken:     "s3cret-token",
		hmacSecret:      "hmac-key",
		timestampWindow: 5 * time.Minute,
	})
	body := fixtureBody(t, "firing_server_id.json")

	cases := []struct {
		name string
		at   time.Time
	}{
		{name: "too old", at: h.clock.Add(-6 * time.Minute)},
		{name: "too far future", at: h.clock.Add(6 * time.Minute)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := h.doSignedAt(t, body, tc.at)
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", recorder.Code)
			}
			entry := h.audit.last()
			if entry.Reason != ReasonTimestampOutOfWindow {
				t.Fatalf("reason = %q, want %q", entry.Reason, ReasonTimestampOutOfWindow)
			}
		})
	}

	// 窗口边界内必须通过，证明窗口不是过严。
	inside := h.doSignedAt(t, body, h.clock.Add(-4*time.Minute))
	if inside.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 inside the window; body=%s", inside.Code, inside.Body.String())
	}
}

func TestHTTPRejectsReplay(t *testing.T) {
	// 用具备真实 SetNX 语义的守卫，验证同一请求第二次被拒。
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token", hmacSecret: "hmac-key"})
	h.handler.config.Replay = NewReplayGuard(&setNXRedis{})
	body := fixtureBody(t, "firing_server_id.json")
	timestamp := fmt.Sprintf("%d", h.clock.Unix())
	signature := h.auth.Sign(body, timestamp)
	mutate := func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer s3cret-token")
		req.Header.Set(HeaderTimestamp, timestamp)
		req.Header.Set(HeaderSignature, "sha256="+signature)
	}

	first := h.do(t, body, mutate)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status = %d, want 202; body=%s", first.Code, first.Body.String())
	}
	second := h.do(t, body, mutate)
	if second.Code != http.StatusUnauthorized {
		t.Fatalf("second status = %d, want 401 (replay); body=%s", second.Code, second.Body.String())
	}
	if got := h.audit.last().Reason; got != "replay_detected" {
		t.Fatalf("reason = %q, want replay_detected", got)
	}
	if h.sink.count() != 1 {
		t.Fatalf("sink = %d, want 1 (replay must not notify again)", h.sink.count())
	}
}

func TestHTTPRejectsOversizedBody(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token", maxBodyBytes: 1024})
	big := []byte(`{"alerts":[{"status":"firing","labels":{"alertname":"` + strings.Repeat("x", 2048) + `"}}]}`)
	recorder := h.do(t, big, func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer s3cret-token")
	})
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", recorder.Code)
	}
	if got := h.metricValue(t, h.metrics.RequestsTotal, OutcomeBodyTooLarge); got != 1 {
		t.Fatalf("requests_total{body_too_large} = %v, want 1", got)
	}
	if got := h.metricValue(t, h.metrics.FailuresTotal, FailureStageBodyLimit); got != 1 {
		t.Fatalf("failures_total{body_limit} = %v, want 1", got)
	}
}

func TestHTTPRejectsBatchOverLimit(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token", maxAlerts: 2})
	alerts := make([]string, 3)
	for i := range alerts {
		alerts[i] = fmt.Sprintf(`{"status":"firing","labels":{"alertname":"A","server_id":"%s"},"startsAt":"2026-12-24T10:00:00Z","fingerprint":"fp-%d"}`, serverTW1, i)
	}
	body := []byte(`{"status":"firing","alerts":[` + strings.Join(alerts, ",") + `]}`)
	recorder := h.do(t, body, func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer s3cret-token")
	})
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413; body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestHTTPRejectsMalformedPayload(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token"})
	cases := []struct {
		name   string
		body   string
		reason string
	}{
		{name: "invalid json", body: "{", reason: "invalid_payload"},
		{name: "no alerts", body: `{"alerts":[]}`, reason: "invalid_payload"},
		{name: "no acceptable alerts", body: `{"status":"firing","alerts":[{"status":"firing","labels":{"alertname":"A"}}]}`, reason: "no_acceptable_alerts"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := h.do(t, []byte(tc.body), func(req *http.Request) {
				req.Header.Set("Authorization", "Bearer s3cret-token")
			})
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", recorder.Code, recorder.Body.String())
			}
			if got := h.audit.last().Reason; got != tc.reason {
				t.Fatalf("reason = %q, want %q", got, tc.reason)
			}
		})
	}
}

func TestHTTPRejectsWrongMethod(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token"})
	req := httptest.NewRequest(http.MethodGet, WebhookPath, nil)
	recorder := httptest.NewRecorder()
	h.engine.ServeHTTP(recorder, req)
	// Gin 对未注册方法返回 404，这同样是安全的（不触达业务逻辑）。
	if recorder.Code != http.StatusNotFound && recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 404 or 405", recorder.Code)
	}
	if h.sink.count() != 0 {
		t.Fatal("GET must not notify")
	}
}

func TestHTTPRateLimit(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token", rateLimit: 2})
	body := fixtureBody(t, "firing_server_id.json")

	for i := 0; i < 2; i++ {
		recorder := h.do(t, body, func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer s3cret-token")
		})
		if recorder.Code != http.StatusAccepted {
			t.Fatalf("request %d status = %d, want 202", i+1, recorder.Code)
		}
	}
	third := h.do(t, body, func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer s3cret-token")
	})
	if third.Code != http.StatusTooManyRequests {
		t.Fatalf("third status = %d, want 429", third.Code)
	}
	if third.Header().Get("Retry-After") != "60" {
		t.Fatalf("Retry-After = %q, want 60", third.Header().Get("Retry-After"))
	}
	if got := h.metricValue(t, h.metrics.RequestsTotal, OutcomeRateLimited); got != 1 {
		t.Fatalf("requests_total{rate_limited} = %v, want 1", got)
	}
}

// TestHTTPRedisUnavailableReturns503 验证 Redis 不可用时返回 503 且不降级。
func TestHTTPRedisUnavailableReturns503(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := NewMemoryStore(WithMemoryServers(serverTW1))
	normalizer := NewNormalizer("grafana-main",
		WithClock(fixedClock{t: testNow}),
		WithMapper(NewMapper(store, store)),
	)
	sink := &countingSink{}
	processor := NewProcessor(store, normalizer,
		WithProcessorClock(fixedClock{t: testNow}),
		WithProcessorSink(sink),
	)
	metrics, err := NewMetrics(prometheus.NewRegistry())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	// 故障 Redis：所有命令都返回错误。
	brokenRedis := &failingRedis{}
	audit := &recordingAuditSink{}
	handler := NewHandler(HandlerConfig{
		// HMAC enabled so transport-level replay is actually engaged; without a
		// trusted timestamp replay protection is intentionally skipped.
		Auth:      NewAuthenticator(AuthenticatorConfig{BearerToken: "s3cret-token", HMACSecret: []byte("hmac-key")}).WithClock(func() time.Time { return testNow }),
		Replay:    NewReplayGuard(brokenRedis),
		Limiter:   NewRateLimiter(brokenRedis, 100, time.Minute),
		Processor: processor,
		Metrics:   metrics,
		Audit:     audit,
		Clock:     fixedClock{t: testNow},
	})
	engine := gin.New()
	engine.POST(WebhookPath, handler.Handle)

	recorder := httptest.NewRecorder()
	body := fixtureBody(t, "firing_server_id.json")
	req := httptest.NewRequest(http.MethodPost, WebhookPath, strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer s3cret-token")
	timestamp := fmt.Sprintf("%d", testNow.Unix())
	req.Header.Set(HeaderTimestamp, timestamp)
	req.Header.Set(HeaderSignature, "sha256="+handler.config.Auth.Sign(body, timestamp))
	engine.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (Redis unavailable must not degrade)", recorder.Code)
	}
	if sink.count() != 0 {
		t.Fatalf("sink = %d, want 0 (must not process without Redis)", sink.count())
	}
	if got := metrics.RequestsTotal.WithLabelValues(OutcomeRedisUnavailable); got == nil {
		t.Fatal("expected a redis_unavailable outcome series")
	}
	entry := audit.last()
	if entry.Outcome != OutcomeRedisUnavailable {
		t.Fatalf("audit outcome = %q, want %q", entry.Outcome, OutcomeRedisUnavailable)
	}
}

// TestHTTPStoreFailureReturns503 验证 MongoDB 失败时返回 5xx 且不误报成功。
func TestHTTPStoreFailureReturns503(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token"})
	h.store.SetFaultHook(func(string) error { return errors.New("mongo down") })

	recorder := h.do(t, fixtureBody(t, "firing_server_id.json"), func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer s3cret-token")
	})
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%s", recorder.Code, recorder.Body.String())
	}
	if h.sink.count() != 0 {
		t.Fatalf("sink = %d, want 0 (never notify on store failure)", h.sink.count())
	}
	if got := h.metricValue(t, h.metrics.RequestsTotal, OutcomeStoreError); got != 1 {
		t.Fatalf("requests_total{store_error} = %v, want 1", got)
	}
	if got := h.metricValue(t, h.metrics.FailuresTotal, FailureStageMongo); got != 1 {
		t.Fatalf("failures_total{mongo} = %v, want 1", got)
	}
	entry := h.audit.last()
	if entry.Outcome != OutcomeStoreError || entry.Action != AuditActionStoreFailed {
		t.Fatalf("audit = %+v, want store_failed", entry)
	}
}

// TestHTTPRecoversAfterStoreFailure 验证故障恢复后的重投：精确通知一次，
// 再次重复投递幂等去重。
func TestHTTPRecoversAfterStoreFailure(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token"})
	body := fixtureBody(t, "firing_server_id.json")
	auth := func(req *http.Request) { req.Header.Set("Authorization", "Bearer s3cret-token") }

	h.store.SetFaultHook(func(string) error { return errors.New("mongo down") })
	if recorder := h.do(t, body, auth); recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("failure status = %d, want 503", recorder.Code)
	}
	if h.sink.count() != 0 {
		t.Fatalf("sink = %d, want 0", h.sink.count())
	}

	// 恢复后重投。
	h.store.SetFaultHook(nil)
	recovered := h.do(t, body, auth)
	if recovered.Code != http.StatusAccepted {
		t.Fatalf("recovery status = %d, want 202; body=%s", recovered.Code, recovered.Body.String())
	}
	if h.sink.count() != 1 {
		t.Fatalf("sink = %d, want exactly 1", h.sink.count())
	}

	// 再次重复投递：幂等去重，不再通知。
	again := h.do(t, body, auth)
	if again.Code != http.StatusAccepted {
		t.Fatalf("repeat status = %d, want 202", again.Code)
	}
	if h.sink.count() != 1 {
		t.Fatalf("sink = %d, want 1 (dedup must not notify again)", h.sink.count())
	}
	var response map[string]any
	if err := json.Unmarshal(again.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response["deduplicated"] != float64(1) {
		t.Fatalf("deduplicated = %v, want 1", response["deduplicated"])
	}
}

// TestHTTPNoDataAndCollectionErrorAreNotLowTraffic 验证无数据与采集错误
// 不会被当作低流量，且不触发通知。
func TestHTTPNoDataAndCollectionErrorAreNotLowTraffic(t *testing.T) {
	cases := []struct {
		fixture string
		state   string
		signal  string
	}{
		{fixture: "no_data_datasource.json", state: string(StateNoData), signal: string(SignalNoData)},
		{fixture: "collection_error_datasource.json", state: string(StateCollectionError), signal: string(SignalCollectionError)},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token"})
			recorder := h.do(t, fixtureBody(t, tc.fixture), func(req *http.Request) {
				req.Header.Set("Authorization", "Bearer s3cret-token")
			})
			if recorder.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202", recorder.Code)
			}
			if h.sink.count() != 0 {
				t.Fatalf("sink = %d, want 0 (no-data must never notify)", h.sink.count())
			}
			if got := h.metricValue(t, h.metrics.EventsTotal, tc.state, tc.signal, string(DispositionCreated)); got != 1 {
				t.Fatalf("events_total{%s,%s,created} = %v, want 1", tc.state, tc.signal, got)
			}
			// 事件必须落库为对应状态，绝不落入 firing。
			active, _, err := h.store.ListActiveAlerts(context.Background(), ActiveAlertFilter{}, 0, "")
			if err != nil {
				t.Fatalf("ListActiveAlerts: %v", err)
			}
			for _, episode := range active {
				if episode.State == StateFiring {
					t.Fatalf("no-data/collection-error stored as firing: %+v", episode)
				}
			}
		})
	}
}

// TestHTTPUnknownNodeIsRecordedNotNotified 验证未知节点可追溯但不通知。
func TestHTTPUnknownNodeIsRecordedNotNotified(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token"})
	recorder := h.do(t, fixtureBody(t, "unknown_node.json"), func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer s3cret-token")
	})
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", recorder.Code)
	}
	if h.sink.count() != 0 {
		t.Fatalf("sink = %d, want 0 for an unmapped node", h.sink.count())
	}
	if got := h.metricValue(t, h.metrics.EventsTotal, string(StateFiring), string(SignalMetricAlert), string(DispositionCreated)); got != 1 {
		t.Fatalf("events_total{firing,metric_alert,created} = %v, want 1 (recorded)", got)
	}
}

// TestHTTPGroupBatchAndOrdering 验证分组批量与乱序处理。
func TestHTTPGroupBatchAndOrdering(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token"})
	auth := func(req *http.Request) { req.Header.Set("Authorization", "Bearer s3cret-token") }

	recorder := h.do(t, fixtureBody(t, "group_batch_multi_node.json"), auth)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("batch status = %d, want 202; body=%s", recorder.Code, recorder.Body.String())
	}
	// tw1 与 tw2 解析成功会通知；tw3-unknown 未映射不通知。
	if h.sink.count() != 2 {
		t.Fatalf("sink = %d, want 2", h.sink.count())
	}

	// 乱序：先投递较新周期，再投递较旧周期。
	newer := []byte(`{"status":"firing","alerts":[{"status":"firing","labels":{"alertname":"A","server_id":"` + serverTW1 + `"},"startsAt":"2026-12-24T12:00:00Z","fingerprint":"fp-order-http"}]}`)
	older := []byte(`{"status":"firing","alerts":[{"status":"firing","labels":{"alertname":"A","server_id":"` + serverTW1 + `"},"startsAt":"2026-12-24T09:00:00Z","fingerprint":"fp-order-http"}]}`)
	if r := h.do(t, newer, auth); r.Code != http.StatusAccepted {
		t.Fatalf("newer status = %d, want 202", r.Code)
	}
	before := h.sink.count()
	staleRecorder := h.do(t, older, auth)
	if staleRecorder.Code != http.StatusAccepted {
		t.Fatalf("older status = %d, want 202", staleRecorder.Code)
	}
	if h.sink.count() != before {
		t.Fatal("stale episode must not notify")
	}
}

// TestHTTPAuditNeverLeaksSecrets 验证审计记录不含任何密钥或原始载荷。
func TestHTTPAuditNeverLeaksSecrets(t *testing.T) {
	const bearer = "super-secret-bearer-value"
	const hmacKey = "super-secret-hmac-key"
	h := newHTTPHarness(t, harnessOptions{bearerToken: bearer, hmacSecret: hmacKey})

	body := fixtureBody(t, "sensitive_headers.json")
	// 先成功一次，再失败一次，覆盖两类审计路径。
	if recorder := h.doSigned(t, body); recorder.Code != http.StatusAccepted {
		t.Fatalf("accepted status = %d, want 202; body=%s", recorder.Code, recorder.Body.String())
	}
	_ = h.do(t, body, func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer wrong")
	})

	entries := h.audit.all()
	if len(entries) < 2 {
		t.Fatalf("audit entries = %d, want >= 2", len(entries))
	}
	// 审计条目的任何字段都不得出现密钥原文或载荷内容。
	rendered := renderAuditEntries(entries)
	for _, forbidden := range []string{
		bearer, hmacKey,
		"tok_live_abcdef123456", "super-secret-token-value",
		"hunter2", "orgId=1", "Bearer ",
	} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("audit leaked %q: %s", forbidden, rendered)
		}
	}
}

// renderAuditEntries 把审计条目渲染为字符串以便做泄露检查。
func renderAuditEntries(entries []AuditEntry) string {
	var builder strings.Builder
	for _, entry := range entries {
		fmt.Fprintf(&builder, "%+v\n", entry)
	}
	return builder.String()
}

// TestHTTPSuccessIsIdempotentAcrossRepeatedDelivery 验证同一载荷在无签名
// 场景下重复投递返回 202 且只通知一次（由 Stage 2 语义去重保证）。
func TestHTTPRepeatedDeliveryIsDeduplicated(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token", noReplay: true})
	body := fixtureBody(t, "firing_server_id.json")
	auth := func(req *http.Request) { req.Header.Set("Authorization", "Bearer s3cret-token") }

	first := h.do(t, body, auth)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status = %d, want 202", first.Code)
	}
	second := h.do(t, body, auth)
	if second.Code != http.StatusAccepted {
		t.Fatalf("second status = %d, want 202", second.Code)
	}
	if h.sink.count() != 1 {
		t.Fatalf("sink = %d, want 1 (semantic dedup)", h.sink.count())
	}
}

// TestHTTPConcurrentDuplicatesNotifyOnce 验证并发重复投递只通知一次。
func TestHTTPConcurrentDuplicatesNotifyOnce(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token", noReplay: true})
	body := fixtureBody(t, "firing_server_id.json")
	const workers = 10
	var wg sync.WaitGroup
	start := make(chan struct{})
	codes := make(chan int, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			recorder := h.do(t, body, func(req *http.Request) {
				req.Header.Set("Authorization", "Bearer s3cret-token")
			})
			codes <- recorder.Code
		}()
	}
	close(start)
	wg.Wait()
	close(codes)
	for code := range codes {
		if code != http.StatusAccepted {
			t.Fatalf("concurrent status = %d, want 202", code)
		}
	}
	if h.sink.count() != 1 {
		t.Fatalf("sink = %d, want exactly 1", h.sink.count())
	}
}

// TestHTTPAuditFailureIsNonFatal 验证审计写入失败不改变请求结论。
func TestHTTPAuditFailureIsNonFatal(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token"})
	h.audit.err = errors.New("audit store down")

	recorder := h.do(t, fixtureBody(t, "firing_server_id.json"), func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer s3cret-token")
	})
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (audit failure must not affect the outcome)", recorder.Code)
	}
}

// TestHTTPWithoutReplayGuardStillWorks 验证未配置防重放时入口仍可用。
func TestHTTPWithoutReplayGuardStillWorks(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token", noReplay: true})
	recorder := h.do(t, fixtureBody(t, "firing_server_id.json"), func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer s3cret-token")
	})
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", recorder.Code)
	}
}

// TestRegisterRequiresProcessor 验证启动期配置校验。
func TestRegisterRequiresProcessor(t *testing.T) {
	engine := gin.New()
	if err := Register(engine, HandlerConfig{}); err == nil {
		t.Fatal("Register must reject a missing processor")
	}
	if err := Register(nil, HandlerConfig{Processor: &Processor{}}); err == nil {
		t.Fatal("Register must reject a nil engine")
	}
}

// TestRegisterMountsPath 验证注册后路径可访问。
func TestRegisterMountsPath(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token"})
	engine := gin.New()
	cfg := HandlerConfig{
		Auth:      h.auth,
		Processor: h.handler.config.Processor,
		Metrics:   h.metrics,
		Audit:     h.audit,
		Clock:     fixedClock{t: testNow},
	}
	if err := Register(engine, cfg); err != nil {
		t.Fatalf("Register: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, WebhookPath, strings.NewReader(string(fixtureBody(t, "firing_server_id.json"))))
	req.Header.Set("Authorization", "Bearer s3cret-token")
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", recorder.Code, recorder.Body.String())
	}
}

// ---- 测试用 Redis 替身 ----
//
// 这些替身用真实 redis 命令的 NewXxxResult 构造器产生结果，因此不需要
// 引入新的测试依赖；真实 Redis 协议的行为由 miniredis 集成用例覆盖。

// alwaysNewRedis 总是把 SetNX 视为首次写入，用于不依赖 Redis 的用例。
type alwaysNewRedis struct{}

func (alwaysNewRedis) SetNX(context.Context, string, any, time.Duration) *redis.BoolCmd {
	return redis.NewBoolResult(true, nil)
}
func (alwaysNewRedis) Incr(context.Context, string) *redis.IntCmd { return redis.NewIntResult(1, nil) }
func (alwaysNewRedis) Expire(context.Context, string, time.Duration) *redis.BoolCmd {
	return redis.NewBoolResult(true, nil)
}
func (alwaysNewRedis) Del(context.Context, ...string) *redis.IntCmd {
	return redis.NewIntResult(0, nil)
}
func (alwaysNewRedis) Ping(context.Context) *redis.StatusCmd {
	return redis.NewStatusResult("PONG", nil)
}

// setNXRedis 实现真实的 SetNX 语义（键已存在时返回 false），
// 用于验证防重放而不依赖外部 Redis。
type setNXRedis struct {
	mu   sync.Mutex
	keys map[string]struct{}
}

func (r *setNXRedis) SetNX(_ context.Context, key string, _ any, _ time.Duration) *redis.BoolCmd {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.keys == nil {
		r.keys = make(map[string]struct{})
	}
	if _, exists := r.keys[key]; exists {
		return redis.NewBoolResult(false, nil)
	}
	r.keys[key] = struct{}{}
	return redis.NewBoolResult(true, nil)
}
func (r *setNXRedis) Incr(context.Context, string) *redis.IntCmd { return redis.NewIntResult(1, nil) }
func (r *setNXRedis) Expire(context.Context, string, time.Duration) *redis.BoolCmd {
	return redis.NewBoolResult(true, nil)
}
func (r *setNXRedis) Del(context.Context, ...string) *redis.IntCmd { return redis.NewIntResult(0, nil) }
func (r *setNXRedis) Ping(context.Context) *redis.StatusCmd {
	return redis.NewStatusResult("PONG", nil)
}

// countingRedis 实现固定窗口限流语义，用于不依赖真实 Redis 的限流用例。
type countingRedis struct {
	mu     sync.Mutex
	counts map[string]int64
}

func (c *countingRedis) SetNX(context.Context, string, any, time.Duration) *redis.BoolCmd {
	return redis.NewBoolResult(true, nil)
}
func (c *countingRedis) Incr(_ context.Context, key string) *redis.IntCmd {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.counts == nil {
		c.counts = make(map[string]int64)
	}
	c.counts[key]++
	return redis.NewIntResult(c.counts[key], nil)
}
func (c *countingRedis) Expire(context.Context, string, time.Duration) *redis.BoolCmd {
	return redis.NewBoolResult(true, nil)
}
func (c *countingRedis) Del(context.Context, ...string) *redis.IntCmd {
	return redis.NewIntResult(0, nil)
}
func (c *countingRedis) Ping(context.Context) *redis.StatusCmd {
	return redis.NewStatusResult("PONG", nil)
}

// failingRedis 让所有命令都失败，模拟 Redis 不可用。
type failingRedis struct{}

func (failingRedis) SetNX(context.Context, string, any, time.Duration) *redis.BoolCmd {
	return redis.NewBoolResult(false, errors.New("redis down"))
}
func (failingRedis) Incr(context.Context, string) *redis.IntCmd {
	return redis.NewIntResult(0, errors.New("redis down"))
}
func (failingRedis) Expire(context.Context, string, time.Duration) *redis.BoolCmd {
	return redis.NewBoolResult(false, errors.New("redis down"))
}
func (failingRedis) Del(context.Context, ...string) *redis.IntCmd {
	return redis.NewIntResult(0, errors.New("redis down"))
}
func (failingRedis) Ping(context.Context) *redis.StatusCmd {
	return redis.NewStatusResult("", errors.New("redis down"))
}

// TestHTTPBearerOnlySkipsTransportReplay 验证仅 Bearer 模式不做传输级防重放。
//
// 理由：没有受信任的时间戳就无法区分“重放”与“Grafana 因 5xx 做的合法重投”。
// 若按请求体摘要判重，合法的重投会被误杀成 401，破坏上游恢复路径。此模式下
// 重复通知由 Stage 2 的语义去重保证。
func TestHTTPBearerOnlySkipsTransportReplay(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token"})
	// 装一个“永远认为是重放”的守卫：若被调用，请求会 401。
	h.handler.config.Replay = NewReplayGuard(&setNXRedis{})
	auth := func(req *http.Request) { req.Header.Set("Authorization", "Bearer s3cret-token") }
	body := fixtureBody(t, "firing_server_id.json")

	first := h.do(t, body, auth)
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status = %d, want 202", first.Code)
	}
	// 同一 body 再投一次：必须仍被接受（不被误判为重放），且语义去重不重复通知。
	second := h.do(t, body, auth)
	if second.Code != http.StatusAccepted {
		t.Fatalf("second status = %d, want 202 (bearer-only must not reject a legitimate retry); body=%s",
			second.Code, second.Body.String())
	}
	if h.sink.count() != 1 {
		t.Fatalf("sink = %d, want 1 (semantic dedup)", h.sink.count())
	}
}

// TestHTTPLegitRetryAfterStoreFailureIsNotReplay 验证签名模式下，Grafana 因
// 5xx 重投（新时间戳、同 body）不会被误判为重放。
func TestHTTPLegitRetryAfterStoreFailureIsNotReplay(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{
		bearerToken:     "s3cret-token",
		hmacSecret:      "hmac-key",
		timestampWindow: 5 * time.Minute,
	})
	h.handler.config.Replay = NewReplayGuard(&setNXRedis{})
	body := fixtureBody(t, "firing_server_id.json")

	// 首次：存储故障 → 503。
	h.store.SetFaultHook(func(string) error { return errors.New("mongo down") })
	if recorder := h.doSignedAt(t, body, h.clock); recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("failure status = %d, want 503", recorder.Code)
	}
	h.store.SetFaultHook(nil)

	// 重投：新时间戳（偏移 1 秒 → 不同签名）必须被接受。
	retry := h.doSignedAt(t, body, h.clock.Add(time.Second))
	if retry.Code != http.StatusAccepted {
		t.Fatalf("retry status = %d, want 202 (a legitimate retry must not be treated as replay); body=%s",
			retry.Code, retry.Body.String())
	}
	if h.sink.count() != 1 {
		t.Fatalf("sink = %d, want 1", h.sink.count())
	}
}
