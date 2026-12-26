package grafanawebhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 认证头。它们是本入口对上游 Grafana（或其前置代理）的公开契约。
const (
	// HeaderTimestamp 承载请求签名时间，Unix 秒。
	HeaderTimestamp = "X-Webhook-Timestamp"
	// HeaderSignature 承载 HMAC-SHA256 签名，格式 sha256=<hex> 或裸 hex。
	HeaderSignature = "X-Webhook-Signature"
)

// DefaultTimestampWindow 是签名时间戳允许的时钟偏移，默认 ±5 分钟。
const DefaultTimestampWindow = 5 * time.Minute

// 认证失败原因码。它们是稳定常量：会进入审计日志、失败指标与日志字段，
// 且绝不包含任何密钥或签名原文。
const (
	// ReasonAuthNotConfigured 表示服务端未配置任何密钥，按 fail-closed 拒绝。
	ReasonAuthNotConfigured = "auth_not_configured"
	// ReasonMissingCredentials 表示请求没有提供 Bearer token。
	ReasonMissingCredentials = "missing_credentials"
	// ReasonInvalidToken 表示 Bearer token 不匹配。
	ReasonInvalidToken = "invalid_token"
	// ReasonMissingTimestamp 表示启用签名后缺少时间戳头。
	ReasonMissingTimestamp = "missing_timestamp"
	// ReasonInvalidTimestamp 表示时间戳不是合法的 Unix 秒。
	ReasonInvalidTimestamp = "invalid_timestamp"
	// ReasonTimestampOutOfWindow 表示时间戳超出允许窗口。
	ReasonTimestampOutOfWindow = "timestamp_out_of_window"
	// ReasonMissingSignature 表示启用签名后缺少签名头。
	ReasonMissingSignature = "missing_signature"
	// ReasonInvalidSignature 表示签名不匹配。
	ReasonInvalidSignature = "invalid_signature"
)

// AuthError 描述一次认证拒绝。Reason 是稳定原因码，Stage 用于区分失败指标。
type AuthError struct {
	// Stage 是失败阶段：auth / signature / timestamp。
	Stage string
	// Reason 是稳定原因码。
	Reason string
}

func (e *AuthError) Error() string {
	return fmt.Sprintf("grafana webhook auth rejected: %s (%s)", e.Reason, e.Stage)
}

// 认证失败阶段。
const (
	StageAuth      = "auth"
	StageSignature = "signature"
	StageTimestamp = "timestamp"
)

// AuthenticatorConfig 是入站认证配置。
//
// 安全不变量（已确认决策 1）：
//
//   - Token 为空且未配置 HMAC 时，一切请求都被拒绝（fail-closed），
//     绝不存在匿名放行路径。
//   - 一旦配置了 HMACSecret，签名与时间戳校验就是**强制**的：
//     缺少任一头、超窗或签名不匹配都返回 401，绝不降级为仅校验 Bearer。
//   - 本入口只认自己这一份密钥；Admin session、MCP token 与 nlct_* 证书
//     token 在结构上无法通过，因为它们不是这里的 BearerToken。
type AuthenticatorConfig struct {
	// BearerToken 是上游 Grafana 需要出示的共享密钥。空值表示未配置。
	BearerToken string
	// HMACSecret 启用签名校验。空值表示不启用。
	HMACSecret []byte
	// TimestampWindow 是允许的时间偏移；非正数时使用 DefaultTimestampWindow。
	TimestampWindow time.Duration
}

// Authenticator 校验入站请求的身份与完整性。它不做任何 I/O，可安全并发复用。
type Authenticator struct {
	bearerToken string
	hmacSecret  []byte
	window      time.Duration
	// now 可被测试替换。
	now func() time.Time
}

// NewAuthenticator 构造认证器。
func NewAuthenticator(cfg AuthenticatorConfig) *Authenticator {
	window := cfg.TimestampWindow
	if window <= 0 {
		window = DefaultTimestampWindow
	}
	secret := make([]byte, len(cfg.HMACSecret))
	copy(secret, cfg.HMACSecret)
	return &Authenticator{
		bearerToken: strings.TrimSpace(cfg.BearerToken),
		hmacSecret:  secret,
		window:      window,
		now:         func() time.Time { return time.Now().UTC() },
	}
}

// WithClock 覆盖时钟，仅供测试使用。
func (a *Authenticator) WithClock(now func() time.Time) *Authenticator {
	if now != nil {
		a.now = now
	}
	return a
}

// Configured 报告是否至少配置了一种密钥。
//
// 未配置时 ServeHTTP 必须拒绝一切请求：这是 fail-closed 的唯一入口判定。
func (a *Authenticator) Configured() bool {
	if a == nil {
		return false
	}
	return a.bearerToken != "" || len(a.hmacSecret) > 0
}

// SignatureRequired 报告是否强制要求签名与时间戳。
func (a *Authenticator) SignatureRequired() bool {
	return a != nil && len(a.hmacSecret) > 0
}

// Authenticate 校验一次请求（含签名）。
//
// body 是已读取的请求体，用于计算 HMAC；调用方必须保证 body 与计算签名时
// 使用的字节完全一致（即不得在读取前做任何变换）。
//
// 它等价于依次调用 AuthenticateHeaders 与 AuthenticateBody。HTTP 层使用
// 分阶段版本，以便在读取大包体之前就拒绝未授权请求。
func (a *Authenticator) Authenticate(req *http.Request, body []byte) error {
	if err := a.AuthenticateHeaders(req); err != nil {
		return err
	}
	return a.AuthenticateBody(req, body)
}

// AuthenticateHeaders 校验认证的第一段：密钥是否配置、Bearer token 是否
// 匹配、启用签名时所需的时间戳与签名头是否齐全。
//
// 它不读取请求体，因此可以在读取包体之前调用，让未授权请求不消耗读取
// 与 Redis 配额。它**不**校验时间窗与签名值本身——那需要 body。
func (a *Authenticator) AuthenticateHeaders(req *http.Request) error {
	if a == nil || !a.Configured() {
		// fail-closed：未配置即拒绝，绝不匿名放行。
		return &AuthError{Stage: StageAuth, Reason: ReasonAuthNotConfigured}
	}

	// 1. Bearer token 常量时间比对。
	if a.bearerToken != "" {
		token := bearerToken(req)
		if token == "" {
			return &AuthError{Stage: StageAuth, Reason: ReasonMissingCredentials}
		}
		if subtle.ConstantTimeCompare([]byte(token), []byte(a.bearerToken)) != 1 {
			return &AuthError{Stage: StageAuth, Reason: ReasonInvalidToken}
		}
	} else if a.SignatureRequired() {
		// 仅配置 HMAC 时也必须出示 Bearer token，避免“只凭签名即可写库”。
		// 这保证两条防线始终同时生效，不会因为漏配 token 而弱化。
		token := bearerToken(req)
		if token == "" {
			return &AuthError{Stage: StageAuth, Reason: ReasonMissingCredentials}
		}
		if subtle.ConstantTimeCompare([]byte(token), []byte(a.hmacSecretAsToken())) != 1 {
			return &AuthError{Stage: StageAuth, Reason: ReasonInvalidToken}
		}
	}

	// 2. 启用签名时，头必须齐全。缺失头在这里就拒绝，不必读 body。
	if !a.SignatureRequired() {
		return nil
	}
	if strings.TrimSpace(req.Header.Get(HeaderTimestamp)) == "" {
		return &AuthError{Stage: StageTimestamp, Reason: ReasonMissingTimestamp}
	}
	if strings.TrimSpace(req.Header.Get(HeaderSignature)) == "" {
		return &AuthError{Stage: StageSignature, Reason: ReasonMissingSignature}
	}
	return nil
}

// AuthenticateBody 校验认证的第二段：时间戳窗口与 HMAC-SHA256 签名。
//
// 启用签名时它是强制且不可跳过的；未启用时直接通过（此时身份已由
// AuthenticateHeaders 的 Bearer 校验确认）。
func (a *Authenticator) AuthenticateBody(req *http.Request, body []byte) error {
	if a == nil || !a.Configured() {
		return &AuthError{Stage: StageAuth, Reason: ReasonAuthNotConfigured}
	}
	if !a.SignatureRequired() {
		return nil
	}
	return a.verifySignature(req, body)
}

// hmacSecretAsToken 在只配置 HMAC 时提供 Bearer 比对值。
//
// 它把签名密钥派生为独立的 Bearer 值（加域分隔前缀后取 SHA-256），使同一份
// 密钥不会以两种用途直接复用，也避免把原始密钥写进任何日志。
//
// 前缀字符串保留改名前的拼写：它是派生值的域分隔符，改动会让现有部署的派生
// Bearer 立即失效（上游仍持旧值，本服务却算出新值，结果全量 401）。
func (a *Authenticator) hmacSecretAsToken() string {
	digest := sha256.Sum256(append([]byte("neo-line/grafana-webhook/bearer\x00"), a.hmacSecret...))
	return hex.EncodeToString(digest[:])
}

// verifySignature 校验时间戳窗口与 HMAC-SHA256 签名。
//
// 判定顺序固定：先解析时间戳，再判窗口，最后比对签名。任何一步失败都返回
// 401，不存在“跳过校验继续处理”的分支。头是否齐全已由
// AuthenticateHeaders 保证，这里再做一次防御性判断以防被单独调用。
func (a *Authenticator) verifySignature(req *http.Request, body []byte) error {
	rawTimestamp := strings.TrimSpace(req.Header.Get(HeaderTimestamp))
	if rawTimestamp == "" {
		return &AuthError{Stage: StageTimestamp, Reason: ReasonMissingTimestamp}
	}
	rawSignature := strings.TrimSpace(req.Header.Get(HeaderSignature))
	if rawSignature == "" {
		return &AuthError{Stage: StageSignature, Reason: ReasonMissingSignature}
	}

	seconds, err := strconv.ParseInt(rawTimestamp, 10, 64)
	if err != nil {
		return &AuthError{Stage: StageTimestamp, Reason: ReasonInvalidTimestamp}
	}
	requestTime := time.Unix(seconds, 0).UTC()
	skew := a.now().Sub(requestTime)
	if skew < 0 {
		skew = -skew
	}
	if skew > a.window {
		return &AuthError{Stage: StageTimestamp, Reason: ReasonTimestampOutOfWindow}
	}

	expected := a.Sign(body, rawTimestamp)
	provided := normalizeSignature(rawSignature)
	if subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
		return &AuthError{Stage: StageSignature, Reason: ReasonInvalidSignature}
	}
	return nil
}

// Sign 计算签名：HMAC-SHA256(timestamp + "." + body)，返回小写 hex。
//
// 把时间戳纳入签名范围，使攻击者无法只改时间戳来绕过窗口校验；
// 把 body 纳入范围，使攻击者无法篡改载荷。
func (a *Authenticator) Sign(body []byte, timestamp string) string {
	mac := hmac.New(sha256.New, a.hmacSecret)
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// normalizeSignature 归一化签名格式：接受 "sha256=<hex>" 与裸 hex。
func normalizeSignature(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if idx := strings.IndexByte(trimmed, '='); idx >= 0 {
		// 只接受 sha256 前缀；其他算法前缀一律视为不匹配（返回不可能匹配的值）。
		prefix := strings.ToLower(strings.TrimSpace(trimmed[:idx]))
		if prefix != "sha256" {
			return ""
		}
		trimmed = strings.TrimSpace(trimmed[idx+1:])
	}
	return strings.ToLower(trimmed)
}

// bearerToken 从 Authorization 头提取 Bearer token。
//
// 只接受标准 Bearer 形式；同时支持 X-Webhook-Token 便于无法自定义
// Authorization 头的代理场景，两者的取值都必须与配置的密钥常量时间匹配。
func bearerToken(req *http.Request) string {
	header := strings.TrimSpace(req.Header.Get("Authorization"))
	if header != "" {
		const prefix = "bearer "
		if len(header) > len(prefix) && strings.EqualFold(header[:len(prefix)], prefix) {
			return strings.TrimSpace(header[len(prefix):])
		}
		return ""
	}
	return strings.TrimSpace(req.Header.Get("X-Webhook-Token"))
}

// ErrAuthRejected 是认证拒绝的哨兵包装，便于调用方 errors.Is 判断。
var ErrAuthRejected = errors.New("grafana webhook authentication rejected")

// Unwrap 让 AuthError 能匹配 ErrAuthRejected。
func (e *AuthError) Unwrap() error { return ErrAuthRejected }
