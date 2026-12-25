package grafanawebhook

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// 本文件是 Review 返工轮次 1 的回归测试集合，逐项锁定 B1–B4 与 NB1。
// 每个用例的注释都标明它对应哪一项缺陷，便于复审时按图索骥。

// ---- B1：等价签名变体不得绕过传输级防重放 ----

// TestReplayKeyNormalizesSignatureVariants 验证同一签名的各种等价书写形式
// 生成同一个重放键。
func TestReplayKeyNormalizesSignatureVariants(t *testing.T) {
	guard := NewReplayGuard(nil)
	const lower = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	const timestamp = "1700000000"

	variants := []string{
		"sha256=" + lower,
		"sha256=" + strings.ToUpper(lower),
		"SHA256=" + strings.ToUpper(lower),
		lower,
		strings.ToUpper(lower),
		" sha256 = " + lower + " ",
		"sha256=" + lower + "\n",
		// 混写：前缀小写、正文大小写混杂。
		"sha256=" + strings.ToUpper(lower[:32]) + lower[32:],
	}
	base := guard.key(replayKeyInput{Signature: variants[0], Timestamp: timestamp})
	for _, variant := range variants[1:] {
		if got := guard.key(replayKeyInput{Signature: variant, Timestamp: timestamp}); got != base {
			t.Fatalf("signature variant %q produced a different replay key (%s != %s)", variant, got, base)
		}
	}

	// 不同时间戳必须产生不同键，否则同签名的不同投递会互相覆盖。
	if other := guard.key(replayKeyInput{Signature: lower, Timestamp: "1700000001"}); other == base {
		t.Fatal("a different timestamp must yield a different replay key")
	}
}

// TestHTTPReplayRejectsEquivalentSignatureVariants 在 HTTP + 真实 Redis 语义
// 上验证：先用一种写法成功，随后所有等价写法重放都必须 401 replay_detected。
func TestHTTPReplayRejectsEquivalentSignatureVariants(t *testing.T) {
	h, _ := newRedisHarness(t, harnessOptions{
		bearerToken:     "s3cret-token",
		hmacSecret:      "hmac-key",
		timestampWindow: 5 * time.Minute,
		rateLimit:       1000,
	})
	body := fixtureBody(t, "firing_server_id.json")
	timestamp := fmt.Sprintf("%d", h.clock.Unix())
	signature := h.auth.Sign(body, timestamp)

	// 首次：标准写法，必须被接受。
	first := h.do(t, body, func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer s3cret-token")
		req.Header.Set(HeaderTimestamp, timestamp)
		req.Header.Set(HeaderSignature, "sha256="+signature)
	})
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status = %d, want 202; body=%s", first.Code, first.Body.String())
	}
	before := h.sink.count()

	// 随后用各种等价写法重放：全部必须被防重放拦下。
	variants := []struct {
		name      string
		signature string
	}{
		{name: "bare hex", signature: signature},
		{name: "uppercase", signature: strings.ToUpper(signature)},
		{name: "prefixed uppercase", signature: "SHA256=" + strings.ToUpper(signature)},
		{name: "spaces around equals", signature: "sha256 = " + signature},
		{name: "trailing space", signature: "sha256=" + signature + " "},
		{name: "mixed case", signature: "sha256=" + strings.ToUpper(signature[:32]) + signature[32:]},
	}
	for _, variant := range variants {
		t.Run(variant.name, func(t *testing.T) {
			recorder := h.do(t, body, func(req *http.Request) {
				req.Header.Set("Authorization", "Bearer s3cret-token")
				req.Header.Set(HeaderTimestamp, timestamp)
				req.Header.Set(HeaderSignature, variant.signature)
			})
			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401 (equivalent signature must not bypass replay protection); body=%s",
					recorder.Code, recorder.Body.String())
			}
			if reason := h.audit.last().Reason; reason != "replay_detected" {
				t.Fatalf("reason = %q, want replay_detected", reason)
			}
		})
	}
	if h.sink.count() != before {
		t.Fatalf("sink = %d, want %d (replays must not notify)", h.sink.count(), before)
	}
}

// ---- B2：自定义时间窗联动 + Replay==nil 必须 fail-closed ----

// TestReplayWindowFollowsConfiguredTimestampWindow 验证 NewService 把实际生效
// 的时间窗 × 2 传给 ReplayGuard，而不是硬编码默认值。
func TestReplayWindowFollowsConfiguredTimestampWindow(t *testing.T) {
	uri := mongoURI(t)
	db := newTestMongoDatabase(t, uri)

	cases := []struct {
		name    string
		window  time.Duration
		wantTTL time.Duration
	}{
		{name: "default window", window: 0, wantTTL: DefaultTimestampWindow * 2},
		{name: "custom larger window", window: 10 * time.Minute, wantTTL: 20 * time.Minute},
		{name: "custom smaller window", window: time.Minute, wantTTL: 2 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler, err := NewService(ServiceConfig{
				Mongo:           db,
				BearerToken:     "s3cret-token",
				HMACSecret:      "hmac-key",
				TimestampWindow: tc.window,
				Clock:           fixedClock{t: testNow},
			})
			if err != nil {
				t.Fatalf("NewService: %v", err)
			}
			if handler.config.Replay == nil {
				t.Fatal("NewService must always construct a ReplayGuard")
			}
			if got := handler.config.Replay.window; got != tc.wantTTL {
				t.Fatalf("replay TTL = %s, want %s (must track the effective timestamp window)", got, tc.wantTTL)
			}
			// 认证器的窗口也必须与之一致，否则两者会漂移。
			if got := handler.config.Auth.window; got != tc.wantTTL/2 {
				t.Fatalf("auth window = %s, want %s", got, tc.wantTTL/2)
			}
		})
	}
}

// TestHTTPReplayNilFailsClosedWhenSignatureRequired 验证启用 HMAC 但未注入
// ReplayGuard 时返回 503，而不是静默跳过防重放。
func TestHTTPReplayNilFailsClosedWhenSignatureRequired(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token", hmacSecret: "hmac-key"})
	// 显式清空守卫，模拟配置疏漏。
	h.handler.config.Replay = nil

	recorder := h.doSigned(t, fixtureBody(t, "firing_server_id.json"))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (nil replay guard must fail closed); body=%s",
			recorder.Code, recorder.Body.String())
	}
	entry := h.audit.last()
	if entry.Reason != "replay_redis_unavailable" {
		t.Fatalf("reason = %q, want replay_redis_unavailable", entry.Reason)
	}
	if got := h.metricValue(t, h.metrics.FailuresTotal, FailureStageReplayRedis); got != 1 {
		t.Fatalf("failures_total{replay_redis} = %v, want 1", got)
	}
	if h.sink.count() != 0 {
		t.Fatalf("sink = %d, want 0", h.sink.count())
	}
}

// ---- B3：429 与 Redis 503 使用互斥的失败阶段标签 ----

// TestHTTPRateLimitStagesAreDistinct 验证正常超限只递增 ratelimit，
// Redis 故障只递增 ratelimit_redis。
func TestHTTPRateLimitStagesAreDistinct(t *testing.T) {
	t.Run("normal 429 increments ratelimit only", func(t *testing.T) {
		h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token", rateLimit: 1})
		auth := func(req *http.Request) { req.Header.Set("Authorization", "Bearer s3cret-token") }
		body := fixtureBody(t, "firing_server_id.json")

		if r := h.do(t, body, auth); r.Code != http.StatusAccepted {
			t.Fatalf("first status = %d, want 202", r.Code)
		}
		limited := h.do(t, body, auth)
		if limited.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", limited.Code)
		}
		if got := h.metricValue(t, h.metrics.FailuresTotal, FailureStageRateLimit); got != 1 {
			t.Fatalf("failures_total{ratelimit} = %v, want 1", got)
		}
		// 关键：正常超限绝不能污染 Redis 故障标签，否则故障告警会误报。
		if got := h.metricValue(t, h.metrics.FailuresTotal, FailureStageRateLimitRedis); got != 0 {
			t.Fatalf("failures_total{ratelimit_redis} = %v, want 0 on a normal 429", got)
		}
	})

	t.Run("redis failure increments ratelimit_redis only", func(t *testing.T) {
		h, _ := newRedisHarness(t, harnessOptions{bearerToken: "s3cret-token", rateLimit: 1000})
		// 让限流器指向一个必定失败的客户端。
		h.handler.config.Limiter = NewRateLimiter(&failingRedis{}, 1000, time.Minute)

		recorder := h.do(t, fixtureBody(t, "firing_server_id.json"), func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer s3cret-token")
		})
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", recorder.Code)
		}
		if got := h.metricValue(t, h.metrics.FailuresTotal, FailureStageRateLimitRedis); got != 1 {
			t.Fatalf("failures_total{ratelimit_redis} = %v, want 1", got)
		}
		if got := h.metricValue(t, h.metrics.FailuresTotal, FailureStageRateLimit); got != 0 {
			t.Fatalf("failures_total{ratelimit} = %v, want 0 on a Redis failure", got)
		}
	})
}

// ---- B4：last_seen_at 单调不倒退 + events 计数更新 ----

// runLastSeenMonotonicContract 是 B4 的核心回归，Memory 与 MongoDB 共用。
func runLastSeenMonotonicContract(t *testing.T, newStore storeFactory) {
	t.Helper()
	ctx := context.Background()

	t.Run("late firing after resolved keeps the newest last_seen_at", func(t *testing.T) {
		s := newStore(t)
		t0 := testNow
		t1 := t0.Add(10 * time.Minute)
		t2 := t0.Add(20 * time.Minute)

		firing := mustEventAt(t, "firing", serverTW1, t0, "fp-b4-monotonic")
		firing.ReceivedAt = t0
		firing.LastSeenAt = t0
		if _, err := s.ApplyEvent(ctx, firing); err != nil {
			t.Fatalf("ApplyEvent(firing T0): %v", err)
		}

		resolved := mustResolvedEvent(t, firing, t1)
		resolved.ReceivedAt = t1
		resolved.LastSeenAt = t1
		if _, err := s.ApplyEvent(ctx, resolved); err != nil {
			t.Fatalf("ApplyEvent(resolved T1): %v", err)
		}

		// 迟到的同周期 firing，投递时间 T2 晚于 resolved 的 T1。
		late := firing
		late.ReceivedAt = t2
		late.LastSeenAt = t2
		result, err := s.ApplyEvent(ctx, late)
		if err != nil {
			t.Fatalf("ApplyEvent(late firing T2): %v", err)
		}
		if result.Disposition != DispositionStaleOutOfOrder {
			t.Fatalf("disposition = %q, want stale_out_of_order", result.Disposition)
		}
		if result.Episode.State != StateResolved {
			t.Fatalf("state = %q, want resolved (must not regress)", result.Episode.State)
		}
		// 核心断言：last_seen_at 必须是 T2，不能倒退回 T0。
		if !result.Episode.LastSeenAt.Equal(t2) {
			t.Fatalf("result last_seen_at = %s, want %s", result.Episode.LastSeenAt, t2)
		}
		episode, err := s.GetEpisode(ctx, firing.EpisodeID)
		if err != nil {
			t.Fatalf("GetEpisode: %v", err)
		}
		if !episode.LastSeenAt.Equal(t2) {
			t.Fatalf("persisted last_seen_at = %s, want %s (must not regress)", episode.LastSeenAt, t2)
		}
	})

	t.Run("duplicate delivery increments event counters", func(t *testing.T) {
		s := newStore(t)
		t0 := testNow
		t1 := t0.Add(5 * time.Minute)

		firing := mustEventAt(t, "firing", serverTW1, t0, "fp-b4-event-count")
		firing.ReceivedAt = t0
		firing.LastSeenAt = t0
		if _, err := s.ApplyEvent(ctx, firing); err != nil {
			t.Fatalf("ApplyEvent(firing T0): %v", err)
		}

		// 同一事件（同 episode_id + state → 同 event_id）在 T1 重复投递。
		replay := firing
		replay.ReceivedAt = t1
		replay.LastSeenAt = t1
		result, err := s.ApplyEvent(ctx, replay)
		if err != nil {
			t.Fatalf("ApplyEvent(firing T1): %v", err)
		}
		if result.Disposition != DispositionDeduplicated {
			t.Fatalf("disposition = %q, want deduplicated", result.Disposition)
		}

		// 核心断言：事件文档的 delivery_count 与 last_seen_at 必须按契约更新。
		stored, err := s.GetAlertEvent(ctx, firing.EventID)
		if err != nil {
			t.Fatalf("GetAlertEvent: %v", err)
		}
		if stored.DeliveryCount != 2 {
			t.Fatalf("event delivery_count = %d, want 2", stored.DeliveryCount)
		}
		if !stored.LastSeenAt.Equal(t1) {
			t.Fatalf("event last_seen_at = %s, want %s", stored.LastSeenAt, t1)
		}
	})

	t.Run("older delivery time does not rewind last_seen_at", func(t *testing.T) {
		// 反向场景：先到达晚时间，再到达早时间，仍不得倒退。
		s := newStore(t)
		t0 := testNow
		late := t0.Add(30 * time.Minute)

		firing := mustEventAt(t, "firing", serverTW1, t0, "fp-b4-reverse")
		firing.ReceivedAt = late
		firing.LastSeenAt = late
		if _, err := s.ApplyEvent(ctx, firing); err != nil {
			t.Fatalf("ApplyEvent: %v", err)
		}
		replay := firing
		replay.ReceivedAt = t0 // 更早
		replay.LastSeenAt = t0
		if _, err := s.ApplyEvent(ctx, replay); err != nil {
			t.Fatalf("ApplyEvent(earlier): %v", err)
		}
		episode, err := s.GetEpisode(ctx, firing.EpisodeID)
		if err != nil {
			t.Fatalf("GetEpisode: %v", err)
		}
		if !episode.LastSeenAt.Equal(late) {
			t.Fatalf("last_seen_at = %s, want %s (an earlier delivery must not rewind it)", episode.LastSeenAt, late)
		}
	})
}

// TestLastSeenMonotonicMemory 在内存实现上跑 B4 契约。
func TestLastSeenMonotonicMemory(t *testing.T) {
	runLastSeenMonotonicContract(t, func(t *testing.T) Store {
		return NewMemoryStore(WithMemoryServers(serverTW1, serverTW2, serverTW3))
	})
}

// TestLastSeenMonotonicMongo 在真实 MongoDB 上跑 B4 契约。
func TestLastSeenMonotonicMongo(t *testing.T) {
	uri := mongoURI(t)
	runLastSeenMonotonicContract(t, func(t *testing.T) Store {
		return newTestMongoStore(t, uri)
	})
}

// ---- NB1：并发首次建水位线遇 DuplicateKeyError 必须推进 ----

// TestConcurrentWatermarkCreationAdvances 验证同一 fingerprint 的新旧周期并发
// 到达时，水位线最终停在较新的周期，不会因为 E11000 静默停留在旧值。
func TestConcurrentWatermarkCreationAdvances(t *testing.T) {
	uri := mongoURI(t)
	store := newTestMongoStore(t, uri)
	ctx := context.Background()

	const fingerprint = "fp-nb1-watermark"
	older := mustEventAt(t, "firing", serverTW1, testNow, fingerprint)
	newer := mustEventAt(t, "firing", serverTW1, testNow.Add(time.Hour), fingerprint)

	// 并发提交：无论谁先到，水位线都必须推进到较新的周期。
	start := make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		<-start
		_, err := store.ApplyEvent(ctx, newer)
		errs <- err
	}()
	go func() {
		<-start
		_, err := store.ApplyEvent(ctx, older)
		errs <- err
	}()
	close(start)
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent ApplyEvent: %v", err)
		}
	}

	watermark, ok, err := store.loadWatermark(ctx, fingerprint)
	if err != nil {
		t.Fatalf("loadWatermark: %v", err)
	}
	if !ok {
		t.Fatal("watermark must exist after both events were applied")
	}
	if !watermark.LatestStartsAt.Equal(newer.StartsAt) {
		t.Fatalf("watermark latest_starts_at = %s, want %s (the newer cycle)",
			watermark.LatestStartsAt, newer.StartsAt)
	}
}

// TestWatermarkRetriesOnDuplicateKey 直接验证 advanceWatermarkCAS 在既有水位线
// 更旧时能把其推进，覆盖 NB1 的退化路径。
func TestWatermarkRetriesOnDuplicateKey(t *testing.T) {
	uri := mongoURI(t)
	store := newTestMongoStore(t, uri)
	ctx := context.Background()

	const fingerprint = "fp-nb1-direct"
	older := mustEventAt(t, "firing", serverTW1, testNow, fingerprint)
	if _, err := store.ApplyEvent(ctx, older); err != nil {
		t.Fatalf("ApplyEvent(older): %v", err)
	}
	// 手工把水位线改回更旧的时间，模拟「并发创建者写入了旧值」。
	if _, err := store.series().UpdateOne(ctx,
		map[string]any{"fingerprint": fingerprint},
		map[string]any{"$set": map[string]any{"latest_starts_at": testNow.Add(-time.Hour)}},
	); err != nil {
		t.Fatalf("rewind watermark: %v", err)
	}

	newer := mustEventAt(t, "firing", serverTW1, testNow.Add(time.Hour), fingerprint)
	if _, err := store.ApplyEvent(ctx, newer); err != nil {
		t.Fatalf("ApplyEvent(newer): %v", err)
	}
	watermark, _, err := store.loadWatermark(ctx, fingerprint)
	if err != nil {
		t.Fatalf("loadWatermark: %v", err)
	}
	if !watermark.LatestStartsAt.Equal(newer.StartsAt) {
		t.Fatalf("watermark = %s, want %s", watermark.LatestStartsAt, newer.StartsAt)
	}
}

// ---- NB2：批量上限状态码不再翻转 ----

// TestHTTPBatchLimitStatusIsConsistent 验证 101 条与 300 条都返回 413，
// 不再在 256 处从 413 翻转为 400。
func TestHTTPBatchLimitStatusIsConsistent(t *testing.T) {
	h := newHTTPHarness(t, harnessOptions{bearerToken: "s3cret-token", maxAlerts: 100})
	auth := func(req *http.Request) { req.Header.Set("Authorization", "Bearer s3cret-token") }

	build := func(count int) []byte {
		alerts := make([]string, count)
		for i := range alerts {
			alerts[i] = fmt.Sprintf(
				`{"status":"firing","labels":{"alertname":"A","server_id":"%s"},"startsAt":"2026-12-24T10:00:00Z","fingerprint":"fp-batch-%d"}`,
				serverTW1, i)
		}
		return []byte(`{"status":"firing","alerts":[` + strings.Join(alerts, ",") + `]}`)
	}

	cases := []struct {
		name  string
		count int
	}{
		{name: "just over the batch cap", count: 101},
		{name: "over the hard payload cap", count: maxPayloadAlerts + 44},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := h.do(t, build(tc.count), auth)
			if recorder.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("%d alerts: status = %d, want 413 (must not flip to 400)", tc.count, recorder.Code)
			}
			if got := h.metricValue(t, h.metrics.FailuresTotal, FailureStageBodyLimit); got < 1 {
				t.Fatalf("failures_total{body_limit} = %v, want >= 1", got)
			}
		})
	}
}

// ---- NB4：ListServerAlerts 空 serverID 时先校验 pageToken ----

// TestListServerAlertsValidatesPageTokenFirst 验证空 serverID 与非法 token 时
// 返回 token 错误而非静默空集合，与 MemoryStore 行为一致。
func TestListServerAlertsValidatesPageTokenFirst(t *testing.T) {
	run := func(t *testing.T, s Store) {
		t.Helper()
		if _, _, err := s.ListServerAlerts(context.Background(), "", ServerAlertFilter{}, 0, "not-a-token"); !errors.Is(err, ErrInvalidPageToken) {
			t.Fatalf("error = %v, want ErrInvalidPageToken", err)
		}
	}
	t.Run("memory", func(t *testing.T) {
		run(t, NewMemoryStore(WithMemoryServers(serverTW1)))
	})
	t.Run("mongo", func(t *testing.T) {
		run(t, newTestMongoStore(t, mongoURI(t)))
	})
}
