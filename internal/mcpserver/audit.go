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
		if tool.Name == refreshServerIPToolName {
			// A refresh decision is the security-relevant part of the record:
			// an allowed call, a denied read-only caller and a failed
			// observation all land here, and none carries a credential.
			applyIPRefreshAudit(&entry, output, err)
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
	// Alert queries are matched first: "list_server_alerts" contains "server",
	// and attributing it to the server resource would hide which collection was
	// actually read.
	case strings.Contains(toolName, "alert"):
		return "grafana_alert_event"
	// The IP tracking tools are matched before the generic prefixes so a
	// refresh is never misfiled as a plain "server" read.
	case toolName == refreshServerIPToolName:
		return resourceTypeIPRefresh
	case toolName == getServerIPToolName, toolName == listServerIPHistoryToolName:
		return resourceTypeIPHistory
	case strings.HasPrefix(toolName, "ssh"):
		return "ssh"
	// Kubernetes tools are matched before the generic prefixes below. The name
	// deliberately starts with "k8s_" rather than containing "cluster", so it
	// cannot collide with an unrelated future tool name.
	case strings.HasPrefix(toolName, "k8s_"):
		return "kubernetes_cluster"
	// The CloudSigma read-only tools must be classified before the ip_rotation
	// rule below, because precheck_cloudsigma_ip_rotation contains "ip_rotation"
	// and would otherwise be filed under the rotation resource type. The two
	// surfaces are different: this one only reads a supplier, while ip_rotation
	// can submit a rotation. The prefix and the one precheck name are matched
	// explicitly rather than by a loose "cloudsigma" substring, so a future
	// CloudSigma write tool cannot inherit the read-only audit class.
	case strings.HasPrefix(toolName, "get_cloudsigma_"), toolName == "precheck_cloudsigma_ip_rotation":
		return "cloudsigma"
	// The automation policy tools are matched before the generic ip_rotation
	// rule so a policy read is filed under the policy resource rather than the
	// rotation one: they audit a different collection and never touch an
	// operation.
	case toolName == "get_ip_rotation_policy", toolName == "get_ip_rotation_auto_authorization",
		toolName == "list_ip_rotation_approvals", toolName == "list_ip_rotation_policy_decisions",
		toolName == "simulate_ip_rotation_policy":
		return resourceTypeIPRotationPolicy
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
	// EventID and OperationID are listed before the generic identifiers so
	// get_alert_event records the event it looked up and an IP rotation call
	// records the attempt, rather than falling through to an unrelated id.
	for _, name := range []string{"JobID", "EventID", "OperationID", "MonitorID", "ID", "GroupID", "NotifyGroupID", "ServerID"} {
		field := value.FieldByName(name)
		if field.IsValid() && field.Kind() == reflect.String && field.String() != "" {
			return field.String()
		}
	}
	return ""
}

// Tool names whose audits need extra semantics. They are constants so the tool
// registration, the resource-type mapping and the decision metadata cannot drift
// apart.
const (
	getServerIPToolName         = "get_server_ip"
	listServerIPHistoryToolName = "list_server_ip_history"
	refreshServerIPToolName     = "refresh_server_ip"
	// resourceTypeIPRotationPolicy classifies the read-only automation policy
	// tools. It is a distinct resource from "ip_rotation" because a policy read
	// touches the policy collections and never an operation or a provider.
	resourceTypeIPRotationPolicy = "ip_rotation_policy"
)

// applyIPRefreshAudit annotates a refresh_server_ip audit entry with the
// authorization outcome and, separately, the observation outcome.
//
// The two outcomes are independent. Authorization decides whether the caller was
// allowed to try; the observation decides whether the DDNS lookup succeeded. A
// failed lookup keeps the tool's err == nil contract (so the structured result
// still carries the preserved last valid addresses and health=Error), but T3
// requires it to be audited as a failure. So an allowed-but-failed observation is
// recorded with auth_decision="allowed" AND Success=false plus the tracker's error
// summary, which is exactly what the reviewer's B3 asks for.
//
// It reads only the structured tool output, so it never needs the request headers
// and can never capture a credential.
func applyIPRefreshAudit(entry *store.AuditLog, output any, err error) {
	out, ok := output.(refreshServerIPOutput)
	decision := "denied"
	source := refreshGrantSourceNone
	if ok {
		if out.Allowed {
			decision = "allowed"
		}
		if out.AuthGrantSource != "" {
			source = out.AuthGrantSource
		}
	}
	entry.Metadata["auth_decision"] = decision
	entry.Metadata["auth_grant_source"] = source
	if err != nil {
		entry.Metadata["auth_error"] = "recorded"
		return
	}
	// An allowed call whose observation failed is a failed refresh even though
	// the tool returned no error.
	if ok && out.Health == string(store.ServerIPObservationHealthError) {
		entry.Success = false
		entry.Error = out.LastError
		entry.Metadata["observation"] = "failed"
	}
}
