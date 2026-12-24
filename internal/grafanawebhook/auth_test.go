package grafanawebhook

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newAuthRequest 构造一个带指定头的请求。
func newAuthRequest(t *testing.T, headers map[string]string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, WebhookPath, strings.NewReader("{}"))
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	return req
}

func TestAuthenticatorFailClosedWhenUnconfigured(t *testing.T) {
	// 未配置任何密钥：一切请求都被拒绝，且原因是明确的“未配置”。
	cases := []struct {
		name string
		auth *Authenticator
	}{
		{name: "nil authenticator", auth: nil},
		{name: "empty config", auth: NewAuthenticator(AuthenticatorConfig{})},
		{name: "whitespace token", auth: NewAuthenticator(AuthenticatorConfig{BearerToken: "   "})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := newAuthRequest(t, map[string]string{"Authorization": "Bearer anything"})
			err := tc.auth.Authenticate(req, nil)
			if err == nil {
				t.Fatal("unconfigured authenticator must reject")
			}
			stage, reason := authFailure(err)
			if stage != StageAuth || reason != ReasonAuthNotConfigured {
				t.Fatalf("got (%q,%q), want (auth,auth_not_configured)", stage, reason)
			}
		})
	}
}

func TestAuthenticatorBearerOnly(t *testing.T) {
	auth := NewAuthenticator(AuthenticatorConfig{BearerToken: "token-1"})
	req := newAuthRequest(t, map[string]string{"Authorization": "Bearer token-1"})
	if err := auth.Authenticate(req, nil); err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	// 常量时间比对仍是精确匹配：大小写与前缀差异都必须失败。
	for _, header := range []string{"Bearer TOKEN-1", "Bearer token-1 ", "bearer token-2"} {
		req := newAuthRequest(t, map[string]string{"Authorization": header})
		err := auth.Authenticate(req, nil)
		if header == "Bearer token-1 " {
			// 尾部空格由 bearerToken 的 TrimSpace 处理，因此应通过。
			if err != nil {
				t.Fatalf("trailing space should be trimmed, got %v", err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("header %q must be rejected", header)
		}
	}
}

func TestAuthenticatorAcceptsWebhookTokenHeader(t *testing.T) {
	auth := NewAuthenticator(AuthenticatorConfig{BearerToken: "token-1"})
	req := newAuthRequest(t, map[string]string{"X-Webhook-Token": "token-1"})
	if err := auth.Authenticate(req, nil); err != nil {
		t.Fatalf("X-Webhook-Token must be accepted: %v", err)
	}
}

func TestAuthenticatorSignatureMandatory(t *testing.T) {
	now := time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC)
	auth := NewAuthenticator(AuthenticatorConfig{
		BearerToken: "token-1",
		HMACSecret:  []byte("hmac-secret"),
	}).WithClock(func() time.Time { return now })

	body := []byte(`{"alerts":[]}`)
	timestamp := fmt.Sprintf("%d", now.Unix())
	signature := auth.Sign(body, timestamp)

	valid := map[string]string{
		"Authorization": "Bearer token-1",
		HeaderTimestamp: timestamp,
		HeaderSignature: "sha256=" + signature,
	}
	if err := auth.Authenticate(newAuthRequest(t, valid), body); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}

	// 裸 hex 形式也必须被接受（不同 Grafana 版本的格式差异）。
	bare := map[string]string{
		"Authorization": "Bearer token-1",
		HeaderTimestamp: timestamp,
		HeaderSignature: signature,
	}
	if err := auth.Authenticate(newAuthRequest(t, bare), body); err != nil {
		t.Fatalf("bare hex signature rejected: %v", err)
	}

	// 篡改 body 后原签名必须失效。
	if err := auth.Authenticate(newAuthRequest(t, valid), []byte(`{"alerts":[{"x":1}]}`)); err == nil {
		t.Fatal("signature must cover the body")
	}

	// 篡改 timestamp 后原签名必须失效（时间戳在签名范围内）。
	changed := map[string]string{
		"Authorization": "Bearer token-1",
		HeaderTimestamp: fmt.Sprintf("%d", now.Add(time.Minute).Unix()),
		HeaderSignature: "sha256=" + signature,
	}
	err := auth.Authenticate(newAuthRequest(t, changed), body)
	if err == nil {
		t.Fatal("signature must cover the timestamp")
	}
	if _, reason := authFailure(err); reason != ReasonInvalidSignature {
		t.Fatalf("reason = %q, want invalid_signature", reason)
	}
}

func TestAuthenticatorHmacOnlyRequiresBearer(t *testing.T) {
	// 只配置 HMAC 时仍必须出示 Bearer：不能退化为“仅凭签名即可写库”。
	now := time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC)
	auth := NewAuthenticator(AuthenticatorConfig{HMACSecret: []byte("hmac-secret")}).
		WithClock(func() time.Time { return now })
	if !auth.Configured() {
		t.Fatal("HMAC-only config must count as configured")
	}

	body := []byte(`{}`)
	timestamp := fmt.Sprintf("%d", now.Unix())
	signature := auth.Sign(body, timestamp)
	headers := map[string]string{
		HeaderTimestamp: timestamp,
		HeaderSignature: "sha256=" + signature,
	}
	err := auth.Authenticate(newAuthRequest(t, headers), body)
	if err == nil {
		t.Fatal("HMAC-only config must still require a bearer token")
	}
	if _, reason := authFailure(err); reason != ReasonMissingCredentials {
		t.Fatalf("reason = %q, want missing_credentials", reason)
	}

	// 用派生的 Bearer 值（即 HMAC 密钥的域分隔派生值）必须通过。
	headers["Authorization"] = "Bearer " + auth.hmacSecretAsToken()
	if err := auth.Authenticate(newAuthRequest(t, headers), body); err != nil {
		t.Fatalf("derived bearer must be accepted: %v", err)
	}
}

func TestAuthenticatorTimestampWindowBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC)
	auth := NewAuthenticator(AuthenticatorConfig{
		BearerToken:     "token-1",
		HMACSecret:      []byte("hmac-secret"),
		TimestampWindow: 2 * time.Minute,
	}).WithClock(func() time.Time { return now })
	body := []byte(`{}`)

	cases := []struct {
		name      string
		offset    time.Duration
		wantError bool
	}{
		{name: "exactly at window edge past", offset: -2 * time.Minute, wantError: false},
		{name: "just inside past", offset: -119 * time.Second, wantError: false},
		{name: "just outside past", offset: -121 * time.Second, wantError: true},
		{name: "exactly at window edge future", offset: 2 * time.Minute, wantError: false},
		{name: "just outside future", offset: 121 * time.Second, wantError: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			at := now.Add(tc.offset)
			timestamp := fmt.Sprintf("%d", at.Unix())
			signature := auth.Sign(body, timestamp)
			req := newAuthRequest(t, map[string]string{
				"Authorization": "Bearer token-1",
				HeaderTimestamp: timestamp,
				HeaderSignature: "sha256=" + signature,
			})
			err := auth.Authenticate(req, body)
			if tc.wantError && err == nil {
				t.Fatal("expected rejection")
			}
			if !tc.wantError && err != nil {
				t.Fatalf("unexpected rejection: %v", err)
			}
			if tc.wantError {
				if _, reason := authFailure(err); reason != ReasonTimestampOutOfWindow {
					t.Fatalf("reason = %q, want timestamp_out_of_window", reason)
				}
			}
		})
	}
}

func TestAuthenticatorTwoPhaseConsistency(t *testing.T) {
	// 分阶段校验的结果必须与一次性校验完全一致。
	now := time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC)
	auth := NewAuthenticator(AuthenticatorConfig{
		BearerToken: "token-1",
		HMACSecret:  []byte("hmac-secret"),
	}).WithClock(func() time.Time { return now })
	body := []byte(`{"a":1}`)
	timestamp := fmt.Sprintf("%d", now.Unix())
	signature := auth.Sign(body, timestamp)

	headers := map[string]string{
		"Authorization": "Bearer token-1",
		HeaderTimestamp: timestamp,
		HeaderSignature: "sha256=" + signature,
	}
	req := newAuthRequest(t, headers)
	if err := auth.AuthenticateHeaders(req); err != nil {
		t.Fatalf("AuthenticateHeaders: %v", err)
	}
	if err := auth.AuthenticateBody(req, body); err != nil {
		t.Fatalf("AuthenticateBody: %v", err)
	}
	if err := auth.Authenticate(newAuthRequest(t, headers), body); err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
}

func TestAuthErrorMatchesSentinel(t *testing.T) {
	err := &AuthError{Stage: StageAuth, Reason: ReasonInvalidToken}
	if !errors.Is(err, ErrAuthRejected) {
		t.Fatal("AuthError must match ErrAuthRejected")
	}
}

func TestAuthErrorDoesNotLeakSecrets(t *testing.T) {
	// 认证错误的文本里不得出现密钥。
	const bearer = "super-secret-bearer"
	auth := NewAuthenticator(AuthenticatorConfig{BearerToken: bearer})
	req := newAuthRequest(t, map[string]string{"Authorization": "Bearer wrong"})
	err := auth.Authenticate(req, nil)
	if err == nil {
		t.Fatal("expected rejection")
	}
	if strings.Contains(err.Error(), bearer) {
		t.Fatalf("error leaked the bearer token: %v", err)
	}
}

func TestTokenDisplayPrefixIsSafe(t *testing.T) {
	const secret = "super-secret-value"
	prefix := tokenDisplayPrefix(secret)
	if prefix == "" {
		t.Fatal("prefix must not be empty for a configured secret")
	}
	if strings.Contains(secret, prefix) && len(prefix) > 4 {
		t.Fatalf("prefix %q looks like a substring of the secret", prefix)
	}
	if prefix == tokenDisplayPrefix("other-secret") {
		t.Fatal("different secrets must yield different prefixes")
	}
	if tokenDisplayPrefix("") != "" {
		t.Fatal("empty secret must yield an empty prefix")
	}
	// 派生值必须与签名、Bearer 派生值都不同。
	auth := NewAuthenticator(AuthenticatorConfig{HMACSecret: []byte(secret)})
	if prefix == auth.hmacSecretAsToken() {
		t.Fatal("display prefix must differ from the derived bearer value")
	}
	if prefix == auth.Sign([]byte("x"), "1") {
		t.Fatal("display prefix must differ from a signature")
	}
}

func TestNormalizeSignature(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{input: "sha256=ABCDEF", want: "abcdef"},
		{input: "SHA256=abcdef", want: "abcdef"},
		{input: "abcdef", want: "abcdef"},
		{input: " sha256=abcdef ", want: "abcdef"},
		{input: "sha1=abcdef", want: ""},
		{input: "md5=abcdef", want: ""},
	}
	for _, tc := range cases {
		if got := normalizeSignature(tc.input); got != tc.want {
			t.Fatalf("normalizeSignature(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}
