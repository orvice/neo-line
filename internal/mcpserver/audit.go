package mcpserver

import (
	"context"
	"log/slog"
	"reflect"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/store"
)

func addAuditedTool[In, Out any](srv *mcp.Server, tool *mcp.Tool, st store.Store, handler mcp.ToolHandlerFor[In, Out]) {
	wrapped := func(ctx context.Context, req *mcp.CallToolRequest, input In) (*mcp.CallToolResult, Out, error) {
		start := time.Now()
		result, output, err := handler(ctx, req, input)

		entry := store.AuditLog{
			Source:       "mcp",
			TokenPrefix:  contextString(ctx, mcpContextTokenPrefixKey),
			Action:       tool.Name,
			ResourceType: mcpResourceType(tool.Name),
			ResourceID:   resourceID(input),
			Success:      err == nil,
			DurationMS:   time.Since(start).Milliseconds(),
			Metadata:     map[string]string{"token_source": contextString(ctx, mcpContextTokenSourceKey)},
			OccurredAt:   start.UTC(),
		}
		if cmd := commandField(input); cmd != "" {
			entry.Metadata["command"] = cmd
		}
		if err != nil {
			entry.Error = err.Error()
		}
		logMCPAudit(st, entry)
		return result, output, err
	}
	mcp.AddTool(srv, tool, wrapped)
}

func logMCPAudit(st store.Store, entry store.AuditLog) {
	logger := slog.Default().With("component", "audit", "source", "mcp")
	logger.Info("mcp tool call",
		"tool", entry.Action,
		"success", entry.Success,
		"duration_ms", entry.DurationMS,
		"resource_type", entry.ResourceType,
		"resource_id", entry.ResourceID,
		"token_prefix", entry.TokenPrefix,
	)
	if st == nil {
		return
	}
	auditor, ok := st.(interface {
		SaveAuditLog(context.Context, store.AuditLog) error
	})
	if !ok || auditor == nil {
		return
	}
	auditCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := auditor.SaveAuditLog(auditCtx, entry); err != nil {
		logger.Error("failed to save mcp audit log", "error", err.Error())
	}
}

func contextString(ctx context.Context, key mcpContextKey) string {
	value, _ := ctx.Value(key).(string)
	return value
}

func mcpResourceType(toolName string) string {
	switch {
	case strings.HasPrefix(toolName, "ssh"):
		return "ssh"
	// The CloudSigma read-only tools must be classified before the ip_rotation
	// rule below, because precheck_cloudsigma_ip_rotation contains "ip_rotation"
	// and would otherwise be filed under the rotation resource type. The two
	// surfaces are different: this one only reads a supplier, while ip_rotation
	// can submit a rotation. The prefix and the one precheck name are matched
	// explicitly rather than by a loose "cloudsigma" substring, so a future
	// CloudSigma write tool cannot inherit the read-only audit class.
	case strings.HasPrefix(toolName, "get_cloudsigma_"), toolName == "precheck_cloudsigma_ip_rotation":
		return "cloudsigma"
	case strings.Contains(toolName, "ip_rotation"):
		return "ip_rotation"
	case strings.Contains(toolName, "notify_group"):
		return "notify_group"
	case strings.Contains(toolName, "monitor_group"):
		return "monitor_group"
	case strings.Contains(toolName, "monitor"):
		return "monitor"
	case strings.Contains(toolName, "server"):
		return "server"
	case strings.Contains(toolName, "mcp_token"):
		return "mcp_token"
	default:
		return ""
	}
}

// commandField extracts a Command string from the tool input so remote
// executions are reconstructable from the audit log. Truncated to keep audit
// entries bounded.
func commandField(input any) string {
	const maxCommandLen = 500
	value := reflect.ValueOf(input)
	if value.Kind() == reflect.Pointer && !value.IsNil() {
		value = value.Elem()
	}
	if !value.IsValid() || value.Kind() != reflect.Struct {
		return ""
	}
	field := value.FieldByName("Command")
	if !field.IsValid() || field.Kind() != reflect.String {
		return ""
	}
	cmd := field.String()
	if len(cmd) > maxCommandLen {
		cmd = cmd[:maxCommandLen] + "…"
	}
	return cmd
}

func resourceID(input any) string {
	value := reflect.ValueOf(input)
	if !value.IsValid() {
		return ""
	}
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return ""
		}
		value = value.Elem()
	}
	if value.Kind() != reflect.Struct {
		return ""
	}
	for _, name := range []string{"JobID", "OperationID", "MonitorID", "ID", "GroupID", "NotifyGroupID", "ServerID"} {
		field := value.FieldByName(name)
		if field.IsValid() && field.Kind() == reflect.String && field.String() != "" {
			return field.String()
		}
	}
	return ""
}
