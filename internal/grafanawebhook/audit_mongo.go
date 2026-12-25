package grafanawebhook

import (
	"context"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// AuditCollection 是既有审计集合名。本包只追加文档，不改其结构。
const AuditCollection = "audit_logs"

// MongoAuditWriter 把 AuditLogEntry 写入既有 audit_logs 集合。
//
// 它刻意只依赖 *mongo.Database，而不是 internal/store 的完整 Store 接口：
// 后者会扩大与并行分支的冲突面，而审计写入只需要一次 InsertOne。
type MongoAuditWriter struct {
	db *mongo.Database
}

// NewMongoAuditWriter 构造审计写入器。db 为 nil 时所有写入都是空操作。
func NewMongoAuditWriter(db *mongo.Database) *MongoAuditWriter {
	return &MongoAuditWriter{db: db}
}

// SaveAuditLog 实现 AuditWriter。
//
// 写入失败会被原样返回；调用方（Handler）把审计失败当作非致命，因此不会
// 因为审计问题改变对上游的响应。这与既有 audit_logs 写入语义一致。
func (w *MongoAuditWriter) SaveAuditLog(ctx context.Context, entry AuditLogEntry) error {
	if w == nil || w.db == nil {
		return nil
	}
	document := bson.M{
		"source":        entry.Source,
		"action":        entry.Action,
		"resource_type": entry.ResourceType,
		"method":        entry.Method,
		"path":          entry.Path,
		"status_code":   entry.StatusCode,
		"success":       entry.Success,
		"duration_ms":   entry.DurationMS,
		"occurred_at":   entry.OccurredAt,
	}
	if entry.ID == "" {
		document["id"] = "aud_" + uuid.NewString()
	} else {
		document["id"] = entry.ID
	}
	// 只写入非空字段，避免在审计库里留下一堆空字符串。
	for key, value := range map[string]string{
		"token_prefix": entry.TokenPrefix,
		"error":        entry.Error,
		"remote_ip":    entry.RemoteIP,
		"user_agent":   entry.UserAgent,
	} {
		if value != "" {
			document[key] = value
		}
	}
	if len(entry.Metadata) > 0 {
		document["metadata"] = entry.Metadata
	}
	_, err := w.db.Collection(AuditCollection).InsertOne(ctx, document)
	return err
}
