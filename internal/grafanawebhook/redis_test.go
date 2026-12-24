package grafanawebhook

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
)

// newMiniredisClient 启动一个真实 Redis 协议的临时实例并返回客户端。
//
// 用 miniredis 而不是手写替身，是因为限流与防重放的正确性依赖真实命令语义
// （INCR 的原子递增、SETNX 的首次写入语义、EXPIRE 的键生命周期）。手写替身
// 很容易在“重复请求是否被拒”这类地方自证成功。
func newMiniredisClient(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Ping(t.Context()).Err(); err != nil {
		t.Fatalf("ping miniredis: %v", err)
	}
	return server, client
}

// newRedisHarness 用真实 Redis 语义构造 HTTP 装置。
func newRedisHarness(t *testing.T, opts harnessOptions) (*httpHarness, *miniredis.Miniredis) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	server, client := newMiniredisClient(t)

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
	metrics, err := NewMetrics(prometheus.NewRegistry())
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	auth := NewAuthenticator(AuthenticatorConfig{
		BearerToken:     opts.bearerToken,
		HMACSecret:      []byte(opts.hmacSecret),
		TimestampWindow: opts.timestampWindow,
	}).WithClock(func() time.Time { return now })

	limit := opts.rateLimit
	if limit <= 0 {
		limit = DefaultRateLimitPerMinute
	}
	audit := &recordingAuditSink{}
	handler := NewHandler(HandlerConfig{
		Auth:      auth,
		Replay:    NewReplayGuard(client),
		Limiter:   NewRateLimiter(client, limit, time.Minute),
		Processor: processor,
		Metrics:   metrics,
		Audit:     audit,
		Clock:     fixedClock{t: now},
	})
	engine := gin.New()
	engine.POST(WebhookPath, handler.Handle)
	return &httpHarness{
		handler: handler,
		engine:  engine,
		store:   store,
		sink:    sink,
		metrics: metrics,
		audit:   audit,
		auth:    auth,
		clock:   now,
	}, server
}

// TestRedisReplayGuardRejectsDuplicate 用真实 Redis 验证防重放。
func TestRedisReplayGuardRejectsDuplicate(t *testing.T) {
	_, client := newMiniredisClient(t)
	guard := NewReplayGuard(client)
	ctx := context.Background()

	input := replayKeyInput{Signature: "sig-abc", Timestamp: "1700000000", BodyDigest: "digest"}
	first, err := guard.Check(ctx, input)
	if err != nil {
		t.Fatalf("first Check: %v", err)
	}
	if !first {
		t.Fatal("first Check = false, want true")
	}
	second, err := guard.Check(ctx, input)
	if err != nil {
		t.Fatalf("second Check: %v", err)
	}
	if second {
		t.Fatal("second Check = true, want false (replay must be rejected)")
	}

	// 不同签名必须被视为不同请求（合法的新投递不能被误判为重放）。
	other, err := guard.Check(ctx, replayKeyInput{Signature: "sig-def"})
	if err != nil {
		t.Fatalf("other Check: %v", err)
	}
	if !other {
		t.Fatal("a different signature must not be treated as a replay")
	}
}

// TestRedisReplayGuardUsesIsolatedNamespace 验证键前缀与既有命名空间隔离。
func TestRedisReplayGuardUsesIsolatedNamespace(t *testing.T) {
	server, client := newMiniredisClient(t)
	guard := NewReplayGuard(client)
	if _, err := guard.Check(context.Background(), replayKeyInput{Signature: "sig-ns"}); err != nil {
		t.Fatalf("Check: %v", err)
	}
	keys := server.Keys()
	if len(keys) == 0 {
		t.Fatal("expected at least one replay key")
	}
	for _, key := range keys {
		if !strings.HasPrefix(key, ReplayKeyPrefix) {
			t.Fatalf("key %q does not use the isolated replay prefix %q", key, ReplayKeyPrefix)
		}
		if strings.HasPrefix(key, "neo-line:cert-dist:") || strings.HasPrefix(key, "neo-line:cache:") {
			t.Fatalf("key %q collides with an existing namespace", key)
		}
	}
}

// TestRedisRateLimiterCountsAndBlocks 用真实 Redis 验证固定窗口限流。
func TestRedisRateLimiterCountsAndBlocks(t *testing.T) {
	_, client := newMiniredisClient(t)
	limiter := NewRateLimiter(client, 3, time.Minute)
	ctx := context.Background()

	for i := 1; i <= 3; i++ {
		allowed, err := limiter.Allow(ctx, "203.0.113.9")
		if err != nil {
			t.Fatalf("Allow #%d: %v", i, err)
		}
		if !allowed {
			t.Fatalf("Allow #%d = false, want true", i)
		}
	}
	allowed, err := limiter.Allow(ctx, "203.0.113.9")
	if err != nil {
		t.Fatalf("Allow #4: %v", err)
	}
	if allowed {
		t.Fatal("Allow #4 = true, want false (limit is 3)")
	}

	// 不同来源 IP 有独立配额。
	otherAllowed, err := limiter.Allow(ctx, "198.51.100.1")
	if err != nil {
		t.Fatalf("Allow(other): %v", err)
	}
	if !otherAllowed {
		t.Fatal("a different IP must have its own quota")
	}
}

// TestRedisRateLimiterUsesIsolatedNamespace 验证限流键前缀。
func TestRedisRateLimiterUsesIsolatedNamespace(t *testing.T) {
	server, client := newMiniredisClient(t)
	limiter := NewRateLimiter(client, 5, time.Minute)
	if _, err := limiter.Allow(context.Background(), "203.0.113.9"); err != nil {
		t.Fatalf("Allow: %v", err)
	}
	keys := server.Keys()
	if len(keys) == 0 {
		t.Fatal("expected at least one rate limit key")
	}
	for _, key := range keys {
		if !strings.HasPrefix(key, RateLimitKeyPrefix) {
			t.Fatalf("key %q does not use the isolated rate limit prefix %q", key, RateLimitKeyPrefix)
		}
	}
}

// TestRedisRateLimiterWindowExpiry 验证窗口过后配额恢复。
func TestRedisRateLimiterWindowExpiry(t *testing.T) {
	server, client := newMiniredisClient(t)
	limiter := NewRateLimiter(client, 1, time.Minute)
	ctx := context.Background()

	allowed, err := limiter.Allow(ctx, "203.0.113.11")
	if err != nil || !allowed {
		t.Fatalf("first Allow = (%v,%v), want (true,nil)", allowed, err)
	}
	allowed, err = limiter.Allow(ctx, "203.0.113.11")
	if err != nil {
		t.Fatalf("second Allow: %v", err)
	}
	if allowed {
		t.Fatal("second Allow = true, want false")
	}

	// 快进超过窗口：键过期后配额恢复。
	server.FastForward(2 * time.Minute)
	allowed, err = limiter.Allow(ctx, "203.0.113.11")
	if err != nil {
		t.Fatalf("Allow after expiry: %v", err)
	}
	if !allowed {
		t.Fatal("Allow after the window must be true again")
	}
}

// TestRedisUnavailableFailsClosed 验证 Redis 故障时两个防线都返回
// ErrRedisUnavailable，绝不降级为本地内存或放行。
func TestRedisUnavailableFailsClosed(t *testing.T) {
	server, client := newMiniredisClient(t)
	guard := NewReplayGuard(client)
	limiter := NewRateLimiter(client, 10, time.Minute)
	ctx := context.Background()

	// 先确认正常。
	if _, err := guard.Check(ctx, replayKeyInput{Signature: "sig-1"}); err != nil {
		t.Fatalf("guard before failure: %v", err)
	}
	if _, err := limiter.Allow(ctx, "ip-1"); err != nil {
		t.Fatalf("limiter before failure: %v", err)
	}

	// 关掉 Redis 模拟故障。
	server.Close()

	if _, err := guard.Check(ctx, replayKeyInput{Signature: "sig-2"}); !errors.Is(err, ErrRedisUnavailable) {
		t.Fatalf("guard error = %v, want ErrRedisUnavailable", err)
	}
	if _, err := limiter.Allow(ctx, "ip-2"); !errors.Is(err, ErrRedisUnavailable) {
		t.Fatalf("limiter error = %v, want ErrRedisUnavailable", err)
	}
	if err := guard.HealthCheck(ctx); !errors.Is(err, ErrRedisUnavailable) {
		t.Fatalf("guard health error = %v, want ErrRedisUnavailable", err)
	}
	if err := limiter.HealthCheck(ctx); !errors.Is(err, ErrRedisUnavailable) {
		t.Fatalf("limiter health error = %v, want ErrRedisUnavailable", err)
	}
}

// TestRedisNilClientFailsClosed 验证未注入客户端时同样是 503 语义，
// 而不是“跳过检查”。
func TestRedisNilClientFailsClosed(t *testing.T) {
	ctx := context.Background()
	if _, err := NewReplayGuard(nil).Check(ctx, replayKeyInput{Signature: "x"}); !errors.Is(err, ErrRedisUnavailable) {
		t.Fatalf("nil-client guard error = %v, want ErrRedisUnavailable", err)
	}
	if _, err := NewRateLimiter(nil, 5, time.Minute).Allow(ctx, "ip"); !errors.Is(err, ErrRedisUnavailable) {
		t.Fatalf("nil-client limiter error = %v, want ErrRedisUnavailable", err)
	}
}

// TestRedisEndToEndReplayAndRateLimit 在真实 Redis 上跑完整 HTTP 路径。
func TestRedisEndToEndReplayAndRateLimit(t *testing.T) {
	h, _ := newRedisHarness(t, harnessOptions{
		bearerToken:     "s3cret-token",
		hmacSecret:      "hmac-key",
		rateLimit:       100,
		timestampWindow: 5 * time.Minute,
	})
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
	// 同一签名重放 → 401。
	second := h.do(t, body, mutate)
	if second.Code != http.StatusUnauthorized {
		t.Fatalf("replay status = %d, want 401; body=%s", second.Code, second.Body.String())
	}
	if h.sink.count() != 1 {
		t.Fatalf("sink = %d, want 1", h.sink.count())
	}
}

// TestRedisRecoveryAfterOutage 验证 Redis 恢复后入口恢复正常。
func TestRedisRecoveryAfterOutage(t *testing.T) {
	server, client := newMiniredisClient(t)
	guard := NewReplayGuard(client)
	limiter := NewRateLimiter(client, 10, time.Minute)
	ctx := context.Background()

	server.Close()
	if _, err := guard.Check(ctx, replayKeyInput{Signature: "sig-a"}); !errors.Is(err, ErrRedisUnavailable) {
		t.Fatalf("expected unavailable, got %v", err)
	}

	// 在同一端口重启，模拟 Redis 恢复。
	if err := server.Restart(); err != nil {
		t.Fatalf("restart miniredis: %v", err)
	}
	// 重启后客户端需要重新建立连接；go-redis 会自动重连。
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := guard.Check(ctx, replayKeyInput{Signature: "sig-a"})
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("guard did not recover: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := limiter.Allow(ctx, "ip-recovered"); err != nil {
		t.Fatalf("limiter after recovery: %v", err)
	}
}

// TestRedisConcurrentReplayOnlyOnePasses 验证并发重放只有一个通过。
func TestRedisConcurrentReplayOnlyOnePasses(t *testing.T) {
	_, client := newMiniredisClient(t)
	guard := NewReplayGuard(client)
	input := replayKeyInput{Signature: "sig-concurrent"}

	const workers = 16
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make(chan bool, workers)
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, err := guard.Check(context.Background(), input)
			if err != nil {
				errs <- err
				return
			}
			results <- ok
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Check error: %v", err)
	}
	passed := 0
	for ok := range results {
		if ok {
			passed++
		}
	}
	if passed != 1 {
		t.Fatalf("passed = %d, want exactly 1 (SETNX must be atomic)", passed)
	}
}

// TestRedisHealthCheckSucceeds 验证健康检查在正常时返回 nil。
func TestRedisHealthCheckSucceeds(t *testing.T) {
	_, client := newMiniredisClient(t)
	ctx := context.Background()
	if err := NewReplayGuard(client).HealthCheck(ctx); err != nil {
		t.Fatalf("guard health: %v", err)
	}
	if err := NewRateLimiter(client, 5, time.Minute).HealthCheck(ctx); err != nil {
		t.Fatalf("limiter health: %v", err)
	}
}

// TestRedisLimiterDisabledWhenLimitZero 验证 limit<=0 时不限流且不依赖 Redis。
func TestRedisLimiterDisabledWhenLimitZero(t *testing.T) {
	limiter := NewRateLimiter(nil, 0, time.Minute)
	if limiter.Enabled() {
		t.Fatal("limiter with zero limit must be disabled")
	}
	allowed, err := limiter.Allow(context.Background(), "ip")
	if err != nil || !allowed {
		t.Fatalf("Allow = (%v,%v), want (true,nil) when disabled", allowed, err)
	}
}

// TestRedisReplayWindowTracksTimestampWindow 验证重放键存活时间不短于
// 时间戳窗口：否则窗口尾部的重放会漏过。
func TestRedisReplayWindowTracksTimestampWindow(t *testing.T) {
	guard := NewReplayGuard(nil)
	if guard.window < DefaultTimestampWindow {
		t.Fatalf("replay window = %s, want >= %s", guard.window, DefaultTimestampWindow)
	}
	custom := NewReplayGuard(nil, WithReplayWindow(30*time.Minute))
	if custom.window != 30*time.Minute {
		t.Fatalf("custom window = %s, want 30m", custom.window)
	}
}
