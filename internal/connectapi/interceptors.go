package connectapi

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/orvice/neo-line/internal/k8s"
	"github.com/orvice/neo-line/internal/store"
	"github.com/orvice/neo-line/pkg/proto/neoline/v1/neolinev1connect"
)

// publicProcedures are reachable without authentication. They mirror the
// unauthenticated surface of the legacy REST API: login, the slim public status
// overview, and the read-only site settings the status page renders.
var publicProcedures = map[string]bool{
	neolinev1connect.AuthServiceLoginProcedure:               true,
	neolinev1connect.StatusServiceGetStatusOverviewProcedure: true,
	neolinev1connect.SettingsServiceGetSettingsProcedure:     true,
}

// optionalAuthProcedures are public procedures that serve richer content to a
// caller who presents a valid session. A caller that sends no credentials gets
// the anonymous view; one that sends credentials which do not resolve to a live
// session is rejected rather than silently downgraded, so clients learn that
// their session ended.
var optionalAuthProcedures = map[string]bool{
	neolinev1connect.StatusServiceGetStatusOverviewProcedure: true,
}

// adminProcedureExempt lists services whose procedures never require the admin
// role even when their method names look mutating (login/logout manage the
// caller's own session).
var adminProcedureExempt = map[string]bool{
	"AuthService": true,
}

// ipRotationPermission separates IP rotation access into view, configure, and
// execute capabilities on the server side. Viewing public server status never
// grants any of these permissions.
type ipRotationPermission string

const (
	ipRotationPermView      ipRotationPermission = "view"
	ipRotationPermConfigure ipRotationPermission = "configure"
	ipRotationPermExecute   ipRotationPermission = "execute"
	ipRotationPermAdmin     ipRotationPermission = "admin"
)

// ipRotationRequiredPermission maps an IP rotation procedure to the permission
// its caller must hold. It covers both rotation services:
//
//   - IPRotationService is the manual rotation surface (view / configure /
//     execute).
//   - IPRotationPolicyService is the automation surface. Its mapping is
//     deliberately exhaustive rather than prefix-based: policy configuration is
//     configure, approving is execute, and the two highest-risk acts — granting
//     an explicit auto-authorization and the global emergency pause — are admin
//     only, because both can cause a rotation with no further human in the loop.
//     The default arm is admin, so a future method is safe by default.
func ipRotationRequiredPermission(procedure string) (ipRotationPermission, bool) {
	service, method := splitProcedure(procedure)
	switch service {
	case "IPRotationService":
		switch method {
		case "GetIPRotationConfig", "GetIPRotationOperation", "ListIPRotationOperations":
			return ipRotationPermView, true
		case "UpsertIPRotationConfig", "DeleteIPRotationConfig", "SetIPRotationCurrentIP":
			return ipRotationPermConfigure, true
		case "PreflightIPRotation", "SubmitIPRotation", "ResolveIPRotationOperation":
			return ipRotationPermExecute, true
		default:
			return ipRotationPermAdmin, true
		}
	case "IPRotationPolicyService":
		switch method {
		// Reads and the read-only preview: any of the three rotation roles may
		// look, and none of them changes anything by looking.
		case "GetIPRotationPolicy", "ListIPRotationPolicies",
			"GetIPRotationGlobalPause", "GetIPRotationAutoAuthorization",
			"ListIPRotationApprovals", "GetIPRotationApproval",
			"ListIPRotationPolicyDecisions", "GetIPRotationPolicyDecision",
			"ListIPRotationPolicyEpisodes", "DryRunIPRotationPolicy":
			return ipRotationPermView, true
		// Policy shape and the per-Server pause: a configurator's job.
		case "UpsertIPRotationPolicy", "DeleteIPRotationPolicy", "PauseIPRotationPolicy":
			return ipRotationPermConfigure, true
		// The human decision that lets a rotation execute: an operator's job.
		case "ApproveIPRotationApproval", "RejectIPRotationApproval":
			return ipRotationPermExecute, true
		// Granting/revoking the standing permission that removes the human from
		// the loop, and the switch that stops every Server at once. Both are
		// admin-only by design (D5), not by fallthrough alone: they are named here
		// so the split is auditable at a glance.
		case "GrantIPRotationAutoAuthorization", "RevokeIPRotationAutoAuthorization",
			"SetIPRotationGlobalPause":
			return ipRotationPermAdmin, true
		default:
			return ipRotationPermAdmin, true
		}
	default:
		return "", false
	}
}

func hasIPRotationPermission(role string, perm ipRotationPermission) bool {
	switch role {
	case store.RoleAdmin:
		return true
	case store.RoleIPRotationViewer:
		return perm == ipRotationPermView
	case store.RoleIPRotationConfigurator:
		return perm == ipRotationPermView || perm == ipRotationPermConfigure
	case store.RoleIPRotationOperator:
		return perm == ipRotationPermView || perm == ipRotationPermExecute
	default:
		return false
	}
}

// kubernetesPermission maps a KubernetesService procedure to the permission its
// caller must hold. It is the console half of the shared model: the same ladder
// the MCP tokens use, so a viewer on the console and a read token over MCP reach
// exactly the same clusters.
//
// The mapping is by method, not by a blanket "admin only" rule, because
// k8s_viewer and k8s_operator are non-admin roles that must still be able to call
// these procedures. Anything unrecognised requires write, so a newly added
// mutating method is safe by default rather than accidentally readable.
func kubernetesPermission(procedure string) (k8s.Permission, bool) {
	service, method := splitProcedure(procedure)
	if service != "KubernetesService" {
		return k8s.PermissionNone, false
	}
	switch method {
	case "ListClusters", "ListResources", "GetResource", "ListResourceEvents", "GetPodLogs":
		return k8s.PermissionRead, true
	case "UpdateWorkloadImage", "ScaleWorkload", "RestartWorkload", "UpdateIngress":
		// The write operations. They are listed explicitly rather than falling
		// through to the default so the read/write split is auditable at a glance;
		// the default still requires write, so a future method is safe by default.
		return k8s.PermissionWrite, true
	default:
		return k8s.PermissionWrite, true
	}
}

// requiresAdmin reports whether a procedure is restricted to admin sessions:
// remote command execution, MCP token management, config import/export (the
// export contains channel secrets), the recorded Grafana alert history, and
// every mutating (Create/Update/Delete) procedure.
//
// GrafanaAlertService is listed by service, not by method, because it is
// entirely admin-only: its four procedures are all reads (List*/Get*), so the
// method-prefix rule below would otherwise leave alert history — including
// per-server incident timing — readable by any signed-in viewer.
//
// IPRotationPolicyService is listed for the same defensive reason: its
// permission matrix lives in ipRotationRequiredPermission and is consulted
// first, so this arm is only a backstop. Without it, a policy write whose method
// name did not start with Create/Update/Delete would fall through to "not admin
// only", which is the wrong direction for a surface that can authorize a
// rotation with no human in the loop.
func requiresAdmin(procedure string) bool {
	service, method := splitProcedure(procedure)
	if adminProcedureExempt[service] {
		return false
	}
	switch service {
	case "SshService", "McpTokenService", "DataService", "CertificateAccessTokenService", "DNSProviderAccountService", "CertificateIssuerService", "ManagedCertificateService", "GrafanaAlertService", "IPRotationService", "IPRotationPolicyService":
		return true
	}
	// Kubernetes access is decided by the shared permission ladder below, not by
	// the admin role: k8s_viewer and k8s_operator are deliberately non-admin. The
	// check must therefore not fall through to the mutating-method prefix rule,
	// which would make every Kubernetes write admin-only.
	if service == "KubernetesService" {
		return false
	}
	// DDNS IP tracking is operational data that is never exposed on the public
	// status page, so the whole service is admin-only rather than just its
	// mutating methods.
	if service == "ServerIPHistoryService" {
		return true
	}
	return strings.HasPrefix(method, "Create") ||
		strings.HasPrefix(method, "Update") ||
		strings.HasPrefix(method, "Delete")
}

// authInterceptor validates the bearer token for non-public procedures,
// attaches the resolved session to the context, and enforces the admin role on
// restricted procedures.
func (s *Service) authInterceptor() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			procedure := req.Spec().Procedure
			authorization := req.Header().Get("Authorization")
			if publicProcedures[procedure] {
				if !optionalAuthProcedures[procedure] || strings.TrimSpace(authorization) == "" {
					return next(ctx, req)
				}
				// Credentials were presented: they must be valid.
			}
			token := bearerToken(authorization)
			if token == "" {
				return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("missing bearer token"))
			}
			session, err := s.store.GetSession(ctx, token)
			if err != nil {
				if store.IsNotFound(err) {
					return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid or expired token"))
				}
				slog.ErrorContext(ctx, "resolve session", "error", err)
				return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
			}
			if perm, isIPRotation := ipRotationRequiredPermission(procedure); isIPRotation {
				if !hasIPRotationPermission(session.Role, perm) {
					return nil, connect.NewError(connect.CodePermissionDenied, errors.New("insufficient ip rotation permission"))
				}
			} else if want, isKubernetes := kubernetesPermission(procedure); isKubernetes {
				// The console half of the shared Kubernetes ladder. A role without a
				// Kubernetes permission is rejected here, before the handler, so the
				// denial is audited by the outer interceptor and never reaches the
				// domain service.
				if !k8s.ConsoleRolePermission(session.Role).Allows(want) {
					return nil, connect.NewError(connect.CodePermissionDenied, errors.New("insufficient kubernetes permission"))
				}
			} else if requiresAdmin(procedure) && session.Role != store.RoleAdmin {
				return nil, connect.NewError(connect.CodePermissionDenied, errors.New("admin role required"))
			}
			return next(withSession(ctx, session), req)
		}
	}
}

// auditInterceptor records each call to the audit log and structured logger,
// mirroring the metadata captured by the legacy REST audit middleware. It must
// be the outermost interceptor so that requests rejected by the auth
// interceptor are audited too.
func (s *Service) auditInterceptor() connect.UnaryInterceptorFunc {
	logger := slog.Default().With("component", "audit", "source", "api")
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			start := time.Now()
			ctx, holder := withSessionHolder(ctx)
			res, err := next(ctx, req)

			procedure := req.Spec().Procedure
			entry := store.AuditLog{
				Source:       "api",
				Action:       auditAction(procedure),
				ResourceType: auditResourceType(procedure),
				ResourceID:   auditResourceID(req.Any()),
				Method:       "POST",
				Path:         procedure,
				StatusCode:   auditStatusCode(err),
				Success:      err == nil,
				DurationMS:   time.Since(start).Milliseconds(),
				RemoteIP:     req.Peer().Addr,
				UserAgent:    req.Header().Get("User-Agent"),
				OccurredAt:   start.UTC(),
			}
			if holder.session != nil {
				entry.ActorID = holder.session.UserID
				entry.ActorEmail = holder.session.Email
			}
			if err != nil {
				entry.Error = err.Error()
			}

			logger.Info("api request",
				"action", entry.Action,
				"procedure", procedure,
				"status", entry.StatusCode,
				"success", entry.Success,
				"duration_ms", entry.DurationMS,
				"actor_id", entry.ActorID,
				"resource_type", entry.ResourceType,
				"resource_id", entry.ResourceID,
			)

			auditor, ok := s.store.(interface {
				SaveAuditLog(context.Context, store.AuditLog) error
			})
			if ok && auditor != nil {
				auditCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				if saveErr := auditor.SaveAuditLog(auditCtx, entry); saveErr != nil {
					logger.Error("failed to save api audit log", "error", saveErr.Error())
				}
			}

			return res, err
		}
	}
}

func splitProcedure(procedure string) (service, method string) {
	trimmed := strings.TrimPrefix(procedure, "/")
	slash := strings.LastIndex(trimmed, "/")
	if slash < 0 {
		return "", trimmed
	}
	svc := trimmed[:slash]
	if dot := strings.LastIndex(svc, "."); dot >= 0 {
		svc = svc[dot+1:]
	}
	return svc, trimmed[slash+1:]
}

func auditAction(procedure string) string {
	_, method := splitProcedure(procedure)
	switch {
	case strings.HasPrefix(method, "Create"), method == "Login":
		return "create"
	case strings.HasPrefix(method, "Update"):
		return "update"
	// Upsert replaces a whole configuration, so it is a write, not a read.
	case strings.HasPrefix(method, "Upsert"):
		return "update"
	case strings.HasPrefix(method, "Delete"), method == "Logout":
		return "delete"
	case method == "SubmitIPRotation", method == "ResolveIPRotationOperation":
		return "execute"
	// Deciding an approval is the human act that lets a rotation execute, so it
	// is recorded as an execute rather than as a generic update.
	case method == "ApproveIPRotationApproval", method == "RejectIPRotationApproval":
		return "execute"
	// A preview changes nothing, so it is filed as a preflight, like the manual
	// preflight it mirrors.
	case method == "DryRunIPRotationPolicy":
		return "preflight"
	// A pause is its own act: it stops automation without changing the policy's
	// configured mode, and an operator scanning the audit must be able to tell
	// "paused" from "edited".
	case method == "PauseIPRotationPolicy", method == "SetIPRotationGlobalPause":
		return "pause"
	case method == "PreflightIPRotation":
		return "preflight"
	case method == "UpsertIPRotationConfig", method == "SetIPRotationCurrentIP":
		return "configure"
	case method == "ExportConfig":
		return "export"
	case method == "ImportConfig":
		return "import"
	// DDNS IP tracking actions: a refresh re-observes DNS and a grant change
	// alters authorization, so neither may be recorded as a plain read.
	case method == "RefreshServerIP":
		return "refresh"
	case strings.HasPrefix(method, "Grant"):
		return "grant"
	case strings.HasPrefix(method, "Revoke"):
		return "revoke"
	default:
		return "read"
	}
}

func auditResourceType(procedure string) string {
	service, _ := splitProcedure(procedure)
	switch service {
	case "AuditLogService":
		return "audit_log"
	case "GrafanaAlertService":
		return "grafana_alert_event"
	case "AuthService":
		return "auth"
	case "SettingsService":
		return "settings"
	case "ServerService":
		return "server"
	case "MonitorService":
		return "monitor"
	case "MonitorGroupService":
		return "monitor_group"
	case "NotifyGroupService":
		return "notify_group"
	case "DNSProviderAccountService":
		return "dns_provider_account"
	case "CertificateIssuerService":
		return "certificate_issuer"
	case "ManagedCertificateService":
		return "managed_certificate"
	case "McpTokenService":
		return "mcp_token"
	case "CertificateAccessTokenService":
		return "certificate_access_token"
	case "SshService":
		return "ssh"
	case "IPRotationService":
		return "ip_rotation"
	case "IPRotationPolicyService":
		// Automation state is its own resource: it audits the policy
		// collections, never an operation or a provider, so filing it under
		// ip_rotation would hide which surface an operator touched.
		return "ip_rotation_policy"
	case "DataService":
		return "config"
	case "ServerIPHistoryService":
		return "server_ip_history"
	case "KubernetesService":
		return "kubernetes_cluster"
	default:
		return ""
	}
}

func auditResourceID(msg any) string {
	type monitorID interface{ GetMonitorId() string }
	type id interface{ GetId() string }
	type groupID interface{ GetGroupId() string }
	type notifyGroupID interface{ GetNotifyGroupId() string }
	type dnsProviderAccountID interface{ GetDnsProviderAccountId() string }
	type certificateIssuerID interface{ GetCertificateIssuerId() string }
	type managedCertificateID interface{ GetManagedCertificateId() string }
	type serverID interface{ GetServerId() string }
	type tokenID interface{ GetTokenId() string }
	type grafanaAlertEventID interface{ GetEventId() string }
	// mcpTokenID is the refresh-grant subject: GrantServerIPRefresh and
	// RevokeServerIPRefresh identify their target token this way, so without it
	// those audit rows lose their resource_id.
	type mcpTokenID interface{ GetMcpTokenId() string }
	type operationID interface{ GetOperationId() string }

	if m, ok := msg.(monitorID); ok && m.GetMonitorId() != "" {
		return m.GetMonitorId()
	}
	// IP rotation operations are identified by their operation id when present,
	// so the audit entry points at the attempt rather than only the Server.
	if m, ok := msg.(operationID); ok && m.GetOperationId() != "" {
		return m.GetOperationId()
	}
	if m, ok := msg.(serverID); ok && m.GetServerId() != "" {
		return m.GetServerId()
	}
	if m, ok := msg.(grafanaAlertEventID); ok && m.GetEventId() != "" {
		return m.GetEventId()
	}
	if m, ok := msg.(id); ok && m.GetId() != "" {
		return m.GetId()
	}
	if m, ok := msg.(groupID); ok && m.GetGroupId() != "" {
		return m.GetGroupId()
	}
	if m, ok := msg.(notifyGroupID); ok && m.GetNotifyGroupId() != "" {
		return m.GetNotifyGroupId()
	}
	if m, ok := msg.(dnsProviderAccountID); ok && m.GetDnsProviderAccountId() != "" {
		return m.GetDnsProviderAccountId()
	}
	if m, ok := msg.(certificateIssuerID); ok && m.GetCertificateIssuerId() != "" {
		return m.GetCertificateIssuerId()
	}
	if m, ok := msg.(managedCertificateID); ok && m.GetManagedCertificateId() != "" {
		return m.GetManagedCertificateId()
	}
	if m, ok := msg.(tokenID); ok && m.GetTokenId() != "" {
		return m.GetTokenId()
	}
	if m, ok := msg.(mcpTokenID); ok && m.GetMcpTokenId() != "" {
		return m.GetMcpTokenId()
	}
	return ""
}

func auditStatusCode(err error) int {
	if err == nil {
		return 200
	}
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument:
		return 400
	case connect.CodeUnauthenticated:
		return 401
	case connect.CodePermissionDenied:
		return 403
	case connect.CodeNotFound:
		return 404
	case connect.CodeAlreadyExists:
		return 409
	case connect.CodeFailedPrecondition:
		return 412
	case connect.CodeResourceExhausted:
		return 429
	case connect.CodeUnavailable:
		return 503
	case connect.CodeDeadlineExceeded:
		return 504
	default:
		return 500
	}
}
