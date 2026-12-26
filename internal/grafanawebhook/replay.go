package grafanawebhook

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Redis 键前缀。它们与 internal/store 的 neo-line:cache: / neo-line:cert-dist:
// 完全隔离，避免不同业务域互相覆盖计数。
//
// 前缀保留改名前的拼写：改动会丢弃现有防重放窗口与限流计数，滚动升级期间新旧
// 副本也会各用一套命名空间，等于把配额翻倍。
const (
	// ReplayKeyPrefix 是传输级防重放命名空间。
	ReplayKeyPrefix = "neo-line:grafana-webhook:replay:"
	// RateLimitKeyPrefix 是入站限流命名空间。
	RateLimitKeyPrefix = "neo-line:grafana-webhook:rl:"
)

// RedisCmdable 是本包需要的 Redis 能力子集。
//
// 只声明用到的命令，好处是测试可以直接注入 *redis.Client（含 miniredis
// 提供的真实 Redis 协议服务），而生产侧传入 bfredis.Client 即可——
// bfredis.Client 是 *redis.Client 的类型别名，因此天然满足本接口。
type RedisCmdable interface {
	SetNX(ctx context.Context, key string, value any, expiration time.Duration) *redis.BoolCmd
	Incr(ctx context.Context, key string) *redis.IntCmd
	Expire(ctx context.Context, key string, expiration time.Duration) *redis.BoolCmd
	Del(ctx context.Context, keys ...string) *redis.IntCmd
	Ping(ctx context.Context) *redis.StatusCmd
}

// 编译期断言：真实客户端满足本包的窄接口。
var _ RedisCmdable = (*redis.Client)(nil)

// ErrRedisUnavailable 表示 Redis 不可用。
//
// 这是本包最重要的 fail-closed 语义载体：限流与防重放都**不会**在 Redis
// 故障时降级为本地内存或直接放行，而是统一返回该错误，由 HTTP 层映射为
// 503 Service Unavailable，让上游 Grafana 按其重试策略重投。
var ErrRedisUnavailable = errors.New("grafana webhook redis unavailable")

// ReplayGuard 基于 Redis 实现传输级防重放。
//
// 语义要点：它只拒绝**同一签名/请求摘要**在窗口内的重复提交（传输层重放），
// 与 Stage 2 的语义级去重是两件事。合法的 Grafana 周期重投会带上新的
// 时间戳（因而签名不同），不会被这里拦下；同一条告警真正重复的判定交给
// Stage 2 的 (episode_id, state) 去重。
type ReplayGuard struct {
	client RedisCmdable
	// window 是重放键的存活时间；应不小于时间戳窗口，否则窗口尾部的
	// 重放会漏过。
	window time.Duration
}

// replayKeyInput 是生成重放键所需的输入。
type replayKeyInput struct {
	// Signature 是请求携带（或服务端计算）的签名摘要。
	Signature string
	// Timestamp 是请求时间戳原文。
	Timestamp string
	// BodyDigest 是请求体的 SHA-256。
	BodyDigest string
}

// ReplayGuardOption 配置 ReplayGuard。
type ReplayGuardOption func(*ReplayGuard)

// WithReplayWindow 设置重放键存活时间。
func WithReplayWindow(window time.Duration) ReplayGuardOption {
	return func(g *ReplayGuard) {
		if window > 0 {
			g.window = window
		}
	}
}

// NewReplayGuard 构造防重放守卫。
//
// client 为 nil 时 Check 一律返回 ErrRedisUnavailable —— 未配置 Redis 即视为
// 不可用，而不是“跳过防重放”。
func NewReplayGuard(client RedisCmdable, opts ...ReplayGuardOption) *ReplayGuard {
	g := &ReplayGuard{client: client, window: DefaultTimestampWindow * 2}
	for _, opt := range opts {
		if opt != nil {
			opt(g)
		}
	}
	return g
}

// Check 判断该请求是否已被见过。
//
// 返回 (true, nil) 表示这是新请求（可以继续处理）；(false, nil) 表示窗口内
// 已存在同一请求，属于重放；(_, ErrRedisUnavailable) 表示 Redis 不可用，
// 调用方必须返回 503 且**不得**继续处理。
//
// 实现用 SetNX 保证原子性：只有第一个到达的请求能写入成功，因此并发重放
// 只可能有一个通过。
func (g *ReplayGuard) Check(ctx context.Context, input replayKeyInput) (bool, error) {
	if g == nil || g.client == nil {
		return false, ErrRedisUnavailable
	}
	key := ReplayKeyPrefix + g.key(input)
	ok, err := g.client.SetNX(ctx, key, "1", g.window).Result()
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrRedisUnavailable, err)
	}
	if !ok {
		return false, nil
	}
	return true, nil
}

// key 生成重放键。
//
// 安全关键：签名必须先经 normalizeSignature 归一化再入键，否则同一签名的
// 等价书写形式（裸 hex、大写/混写、`=` 两侧空白、`sha256=` 前缀有无）会各自
// 生成不同 Redis key，攻击者只需改写签名头即可绕过传输级防重放。
// 时间戳同样纳入键，保证「同签名 + 不同时间」不会互相覆盖。
func (g *ReplayGuard) key(input replayKeyInput) string {
	signature := normalizeSignature(input.Signature)
	timestamp := strings.TrimSpace(input.Timestamp)
	if signature != "" {
		return digest("sig", signature, timestamp)
	}
	return digest("ts", timestamp, input.BodyDigest)
}

// RateLimiter 是基于 Redis 的固定窗口限流器。
//
// 与 internal/store 的证书分发限流刻意分离：不同命名空间、不同客户端实例、
// 不同故障语义（本入口要求 fail-closed，而证书分发是 fail-open）。
type RateLimiter struct {
	client RedisCmdable
	// limit 是窗口内允许的请求数；<=0 表示不限流。
	limit int64
	// window 是计数窗口。
	window time.Duration
}

// NewRateLimiter 构造限流器。
//
// client 为 nil 且 limit>0 时，Allow 一律返回 ErrRedisUnavailable：
// 未配置 Redis 不能成为放行的理由。
func NewRateLimiter(client RedisCmdable, limit int64, window time.Duration) *RateLimiter {
	if window <= 0 {
		window = time.Minute
	}
	return &RateLimiter{client: client, limit: limit, window: window}
}

// Enabled 报告是否启用限流。
func (l *RateLimiter) Enabled() bool { return l != nil && l.limit > 0 }

// Allow 判断该 key 是否仍在配额内。
//
// 返回 (true, nil) 表示放行；(false, nil) 表示超限，应返回 429；
// (_, ErrRedisUnavailable) 表示 Redis 不可用，应返回 503 且不降级为本地计数。
func (l *RateLimiter) Allow(ctx context.Context, key string) (bool, error) {
	if !l.Enabled() {
		return true, nil
	}
	if l.client == nil {
		return false, ErrRedisUnavailable
	}
	fullKey := RateLimitKeyPrefix + key
	count, err := l.client.Incr(ctx, fullKey).Result()
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrRedisUnavailable, err)
	}
	if count == 1 {
		// 第一次计数时设置过期；后续请求不再续期，形成固定窗口。
		if err := l.client.Expire(ctx, fullKey, l.window).Err(); err != nil {
			// 过期设置失败意味着计数可能永不过期，必须如实报错而不是
			// 悄悄留下一个永久计数器把上游锁死。
			return false, fmt.Errorf("%w: %v", ErrRedisUnavailable, err)
		}
	}
	return count <= l.limit, nil
}

// HealthCheck 探测 Redis 是否可用，供健康检查与测试使用。
func (g *ReplayGuard) HealthCheck(ctx context.Context) error {
	if g == nil || g.client == nil {
		return ErrRedisUnavailable
	}
	if err := g.client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("%w: %v", ErrRedisUnavailable, err)
	}
	return nil
}

// HealthCheck 探测限流器所用 Redis 是否可用。
func (l *RateLimiter) HealthCheck(ctx context.Context) error {
	if l == nil || l.client == nil {
		return ErrRedisUnavailable
	}
	if err := l.client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("%w: %v", ErrRedisUnavailable, err)
	}
	return nil
}

// rateLimitKey 生成限流键。默认按来源 IP，避免单个上游刷爆全部配额。
func rateLimitKey(remoteIP string) string {
	if strings.TrimSpace(remoteIP) == "" {
		return "unknown"
	}
	return strings.TrimSpace(remoteIP)
}

// intToDecimal 把计数转成十进制字符串，供审计元数据使用。
func intToDecimal(value int64) string {
	return strconv.FormatInt(value, 10)
}
