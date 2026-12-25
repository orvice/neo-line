package grafanawebhook

import (
	"context"
	"strings"
	"time"
)

// AuditSource 是写入 audit_logs 的 source 值。运维与 Stage 5 文档会引用它。
const AuditSource = "grafana_webhook"

// 审计动作名。它们是稳定常量，用于按动作筛选审计记录。
const (
	AuditActionAccepted    = "webhook.accepted"
	AuditActionRejected    = "webhook.rejected"
	AuditActionStoreFailed = "webhook.store_failed"
)

// AuditEntry 是本入口要写入 audit_logs 的脱敏记录。
//
// 它刻意不包含任何 Header 原文、Bearer token、HMAC 签名或原始请求体：
// 只允许出现计数、状态、原因码与请求体摘要。这样即使审计库被读取，
// 也不会泄露可用于伪造请求的材料。
type AuditEntry struct {
	Action string
	// Outcome 是最终结果码，与指标 outcome 标签一致。
	Outcome string
	// Stage 是失败阶段；成功时为空。
	Stage string
	// Reason 是稳定原因码；成功时为空。
	Reason string
	// StatusCode 是返回给上游的 HTTP 状态码。
	StatusCode int
	// EventCount / Accepted / Deduplicated 等是批量摘要计数。
	EventCount      int
	AcceptedCount   int
	CreatedCount    int
	Deduplicated    int
	StaleOutOfOrder int
	StaleEpisode    int
	RejectedCount   int
	NotifiedCount   int
	// PayloadSHA256 是请求体摘要，用于在不保存原文的前提下追溯同一次投递。
	PayloadSHA256 string
	// BodyBytes 是请求体字节数。
	BodyBytes  int
	RemoteIP   string
	UserAgent  string
	DurationMS int64
	OccurredAt time.Time
}

// AuditSink 接收脱敏审计记录。
//
// 实现方应把写入失败当作非致命（审计不应影响请求结论），本包也不会因为
// 审计写入失败而改变 HTTP 响应。Stage 3 提供 StoreAuditSink 适配
// internal/store 的 audit_logs 集合。
type AuditSink interface {
	RecordWebhookAudit(ctx context.Context, entry AuditEntry) error
}

// AuditSinkFunc 让普通函数满足 AuditSink，便于测试与轻量接入。
type AuditSinkFunc func(ctx context.Context, entry AuditEntry) error

// RecordWebhookAudit 实现 AuditSink。
func (f AuditSinkFunc) RecordWebhookAudit(ctx context.Context, entry AuditEntry) error {
	if f == nil {
		return nil
	}
	return f(ctx, entry)
}

// AuditWriter 是写 audit_logs 所需的最小存储能力。
//
// 只声明一个方法，使本包不必依赖 internal/store 的完整 Store 接口
// （后者会与并行分支产生冲突面）。
type AuditWriter interface {
	SaveAuditLog(ctx context.Context, entry AuditLogEntry) error
}

// AuditLogEntry 是写入 audit_logs 的文档形状。
//
// 它与 internal/store.AuditLog 字段一一对应；单独定义是为了让本包不 import
// internal/store，由 StoreAuditSink 负责转换。
type AuditLogEntry struct {
	ID           string
	Source       string
	TokenPrefix  string
	Action       string
	ResourceType string
	ResourceID   string
	Method       string
	Path         string
	StatusCode   int
	Success      bool
	Error        string
	DurationMS   int64
	RemoteIP     string
	UserAgent    string
	Metadata     map[string]string
	OccurredAt   time.Time
}

// StoreAuditSink 把 AuditEntry 转换为 audit_logs 文档并写入。
//
// 脱敏在这里统一收口：Metadata 只放计数、状态与原因码；Error 只放原因码；
// TokenPrefix 只放派生的短前缀（绝不放密钥本身）。
type StoreAuditSink struct {
	writer AuditWriter
	// tokenPrefix 是 Bearer 密钥的显示用前缀，由调用方在构造时算好。
	tokenPrefix string
}

// NewStoreAuditSink 构造审计写入器。
//
// tokenPrefix 必须是**派生的短前缀**（例如密钥 SHA-256 的前 8 位），
// 绝不能是密钥原文；本函数不再二次校验，但调用方必须遵守。
func NewStoreAuditSink(writer AuditWriter, tokenPrefix string) *StoreAuditSink {
	return &StoreAuditSink{writer: writer, tokenPrefix: truncateRunes(tokenPrefix, 16)}
}

// RecordWebhookAudit 实现 AuditSink。
func (s *StoreAuditSink) RecordWebhookAudit(ctx context.Context, entry AuditEntry) error {
	if s == nil || s.writer == nil {
		return nil
	}
	metadata := map[string]string{
		"outcome":      entry.Outcome,
		"event_count":  intToDecimal(int64(entry.EventCount)),
		"accepted":     intToDecimal(int64(entry.AcceptedCount)),
		"created":      intToDecimal(int64(entry.CreatedCount)),
		"deduplicated": intToDecimal(int64(entry.Deduplicated)),
		"body_bytes":   intToDecimal(int64(entry.BodyBytes)),
	}
	if entry.Stage != "" {
		metadata["stage"] = entry.Stage
	}
	if entry.Reason != "" {
		metadata["reason"] = entry.Reason
	}
	if entry.PayloadSHA256 != "" {
		metadata["payload_sha256"] = entry.PayloadSHA256
	}
	if entry.RejectedCount > 0 {
		metadata["rejected"] = intToDecimal(int64(entry.RejectedCount))
	}
	if entry.NotifiedCount > 0 {
		metadata["notified"] = intToDecimal(int64(entry.NotifiedCount))
	}
	if entry.StaleOutOfOrder > 0 {
		metadata["stale_out_of_order"] = intToDecimal(int64(entry.StaleOutOfOrder))
	}
	if entry.StaleEpisode > 0 {
		metadata["stale_episode"] = intToDecimal(int64(entry.StaleEpisode))
	}

	document := AuditLogEntry{
		Source:       AuditSource,
		TokenPrefix:  s.tokenPrefix,
		Action:       entry.Action,
		ResourceType: "grafana_webhook",
		Method:       "POST",
		Path:         WebhookPath,
		StatusCode:   entry.StatusCode,
		Success:      entry.Outcome == OutcomeAccepted,
		DurationMS:   entry.DurationMS,
		RemoteIP:     entry.RemoteIP,
		UserAgent:    truncateRunes(entry.UserAgent, 256),
		Metadata:     metadata,
		OccurredAt:   entry.OccurredAt,
	}
	if entry.Reason != "" {
		// 只写稳定原因码，绝不写原始错误文本：后者可能带密钥片段。
		document.Error = entry.Reason
	}
	return s.writer.SaveAuditLog(ctx, document)
}

// tokenDisplayPrefix 由密钥派生一个安全的显示用前缀。
//
// 它使用独立的域分隔前缀做 SHA-256，因此与签名、Bearer 比对值都不相同，
// 即使泄露也无法用于伪造请求。
func tokenDisplayPrefix(secret string) string {
	trimmed := strings.TrimSpace(secret)
	if trimmed == "" {
		return ""
	}
	return digest("token-prefix", trimmed)[:8]
}
