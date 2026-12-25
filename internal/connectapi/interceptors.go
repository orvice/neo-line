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
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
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
	// Kubernetes cluster connection management decides which clusters exist at
	// all, so it is strictly admin-only. It is a separate service from
	// KubernetesService precisely so this arm can be structural: the Kubernetes
	// permission ladder below grants k8s_operator and k8s_viewer access to
	// resources, never to the connections themselves.
	case "KubernetesClusterService":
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
			// Attribute the call before any permission check. A denial below is still
			// this person's action, and an audit row that cannot name the actor cannot
			// answer the question it exists for.
			recordSession(ctx, session)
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
			// Every check passed, so the handler runs. Marking it is what tells the
			// audit interceptor that any error from here on already has its own row.
			markHandlerReached(ctx)
			return next(withSession(ctx, session), req)
		}
	}
}

// auditInterceptor records each call to the audit log and structured logger,
// mirroring the metadata captured by the legacy REST audit middleware. It must
// be the outermost interceptor so that requests rejected by the auth
// interceptor are audited too.
//
// KubernetesService is deliberately excluded from the generic row. Its handlers
// call k8s.Service, which writes one complete row per call (cluster, namespace,
// resource, operation, source, result, before/after). A generic row alongside it
// would double-count every console call and, worse, contradict the real one: it has
// no metadata, its resource_id is empty, and ScaleWorkload/RestartWorkload would be
// mislabelled as reads.
//
// The one case the domain service cannot cover is a call the auth interceptor
// rejects before the handler runs — a k8s_viewer attempting a write. That case is
// recorded here, with the target metadata recovered from the request message, so a
// denial still leaves a row naming what was attempted.
func (s *Service) auditInterceptor() connect.UnaryInterceptorFunc {
	logger := slog.Default().With("component", "audit", "source", "api")
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			start := time.Now()
			ctx, holder := withSessionHolder(ctx)
			res, err := next(ctx, req)

			procedure := req.Spec().Procedure
			// A Kubernetes call that reached its handler already wrote its own row, so
			// the interceptor must not write a second one. Two cases still need a row
			// from here:
			//
			//   - a 401, where no handler ran and the generic row is the established
			//     behaviour for every service;
			//   - a permission denial from the auth interceptor, where the handler
			//     never ran but the attempt must still be recorded with its target.
			//
			// The cluster-management surface follows the same rule for the same
			// reason: k8s.ClusterManager writes one complete row per management call.
			if isKubernetesProcedure(procedure) || isKubernetesClusterManagementProcedure(procedure) {
				if connect.CodeOf(err) == connect.CodeUnauthenticated {
					// Fall through to the generic writer below.
				} else {
					if interceptedBeforeHandler(err, holder) {
						writeKubernetesDenialAudit(ctx, s.store, procedure, req, holder)
					}
					logKubernetesInterception(logger, procedure, err, holder)
					return res, err
				}
			}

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
	// Kubernetes write methods. They do not start with Create/Update/Delete, so
	// without this branch ScaleWorkload and RestartWorkload would be recorded as
	// reads — which would make a mutation look like a query on the audit page.
	case method == "ScaleWorkload":
		return "scale"
	case method == "RestartWorkload":
		return "restart"
	case method == "UpdateWorkloadImage", method == "UpdateIngress":
		return "update"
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
	case "KubernetesClusterService":
		// The connection-management surface writes its own row through the
		// manager, with auth type, enabled flag and rotation outcome. Filing it
		// under the same resource type as cluster access keeps one audit filter
		// covering both, while the action name distinguishes them.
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
	// Aborted is the canonical code for a failed concurrency precondition, which is
	// HTTP 409 Conflict. Without this case a Kubernetes resource_version conflict
	// would be recorded as a 500.
	case connect.CodeAborted:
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

// isKubernetesProcedure reports whether a procedure belongs to KubernetesService.
func isKubernetesProcedure(procedure string) bool {
	service, _ := splitProcedure(procedure)
	return service == "KubernetesService"
}

// isKubernetesClusterManagementProcedure reports whether a procedure belongs to
// KubernetesClusterService.
//
// The management surface writes its own audit row inside the domain manager, for
// the same reason KubernetesService does: the row carries the auth type, the
// enabled flag and whether a credential was rotated, none of which the interceptor
// can see. A generic row alongside it would double-count every call and carry none
// of that.
func isKubernetesClusterManagementProcedure(procedure string) bool {
	service, _ := splitProcedure(procedure)
	return service == "KubernetesClusterService"
}

// interceptedBeforeHandler reports whether an error was produced before the
// Kubernetes handler ran.
//
// The handler owns its audit row, so this function decides who writes it. The
// interceptor can only produce two outcomes before the handler: Unauthenticated
// (no valid session) and PermissionDenied (the session's role lacks the required
// Kubernetes permission). Every other error came from the handler and therefore
// already has a row.
// interceptedBeforeHandler reports whether the auth interceptor refused the call
// before the handler ran.
//
// The answer comes from the holder's handlerReached flag, not from the error code.
// Guessing from the code was wrong: a domain denial (an authorised caller naming an
// unknown or disabled cluster) also surfaces as PermissionDenied, but the domain
// service has already written its own row for it. Treating it as an interception
// wrote a second row and broke the one-call-one-row contract.
//
// A 401 keeps the generic outer row, which is the established behaviour for every
// service and needs no target metadata.
func interceptedBeforeHandler(err error, holder *sessionHolder) bool {
	if err == nil || holder == nil {
		return false
	}
	if connect.CodeOf(err) == connect.CodeUnauthenticated {
		return false
	}
	// The handler did not run, so nothing else will record this call.
	return !holder.handlerReached
}

// logKubernetesInterception records the log line for a Kubernetes call whose audit
// row the domain service already wrote. It is a log line only: writing a second row
// is the duplication this whole change removes.
func logKubernetesInterception(logger *slog.Logger, procedure string, err error, holder *sessionHolder) {
	fields := []any{
		"procedure", procedure,
		"success", err == nil,
	}
	if err != nil {
		fields = append(fields, "code", connect.CodeOf(err).String())
	}
	if holder.session != nil {
		fields = append(fields, "actor_id", holder.session.UserID, "actor_email", holder.session.Email)
	}
	logger.Info("api request", fields...)
}

// writeKubernetesDenialAudit writes the single row for a call the interceptor
// rejected before its handler.
//
// The target metadata is recovered from the request message, so the row names the
// cluster, namespace, resource and operation that was attempted. Without this a
// k8s_viewer's write attempt would leave a row saying only that something was
// denied, which is exactly the gap the parent spec closes.
func writeKubernetesDenialAudit(ctx context.Context, st store.Store, procedure string, req connect.AnyRequest, holder *sessionHolder) {
	subject := kubernetesAuditSubject(procedure, req.Any())
	subject.Operation = kubernetesOperation(procedure)

	principal := k8s.Principal{Source: k8s.SourceAPI}
	if holder.session != nil {
		principal = k8s.ConsolePrincipal(*holder.session)
	}
	entry := k8s.AuditEntry(principal, subject, false, k8s.ErrPermissionDenied.Error())
	k8s.MergeAuditMetadata(&entry, map[string]string{k8s.MetadataResult: "rejected"})

	auditor, ok := st.(interface {
		SaveAuditLog(context.Context, store.AuditLog) error
	})
	if !ok || auditor == nil {
		return
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if saveErr := auditor.SaveAuditLog(auditCtx, entry); saveErr != nil {
		slog.ErrorContext(ctx, "failed to save kubernetes denial audit log", "error_class", classifyForLog(saveErr))
	}
}

// kubernetesAuditSubject extracts the target from a Kubernetes request message.
//
// Every write request nests its target in a KubernetesWriteRequestBase; the read
// requests carry the fields directly. Both shapes are handled, so the subject is
// populated whichever call was denied.
//
// The procedure fills the two gaps the message alone cannot: UpdateIngressRequest has
// no kind field (the kind is implied by the RPC), and GetPodLogsRequest names its
// target with GetPodName rather than GetName. Without those defaults a denial row for
// either call would have an empty resource_kind, and the log call an empty
// resource_name — the two fields that make the row useful.
func kubernetesAuditSubject(procedure string, msg any) k8s.AuditSubject {
	subject := k8s.AuditSubject{}

	if target := nestedWriteTarget(msg); target != nil {
		subject.ClusterID = target.GetClusterId()
		subject.Namespace = target.GetNamespace()
		subject.ResourceName = target.GetName()
	}

	// The read requests and the kind field are reachable through the generated
	// getters, which every request message implements.
	type clusterID interface{ GetClusterId() string }
	type namespace interface{ GetNamespace() string }
	type name interface{ GetName() string }
	type kind interface{ GetKind() string }
	// The cluster-management requests identify their target differently: create
	// names the new id directly, and the others name cluster_id.
	type directID interface{ GetId() string }
	if subject.ClusterID == "" {
		if v, ok := msg.(clusterID); ok {
			subject.ClusterID = v.GetClusterId()
		}
	}
	if subject.ClusterID == "" {
		if v, ok := msg.(directID); ok {
			subject.ClusterID = v.GetId()
		}
	}
	if subject.Namespace == "" {
		if v, ok := msg.(namespace); ok {
			subject.Namespace = v.GetNamespace()
		}
	}
	if subject.ResourceName == "" {
		if v, ok := msg.(name); ok {
			subject.ResourceName = v.GetName()
		}
	}
	if v, ok := msg.(kind); ok {
		subject.ResourceKind = v.GetKind()
	}

	// Fill what the message cannot express, keyed by procedure.
	applyProcedureDefaults(procedure, msg, &subject)
	return subject
}

// applyProcedureDefaults fills the target fields a request message does not carry.
//
// Two calls need it: UpdateIngressRequest has no kind field because the kind is the
// RPC itself, and GetPodLogsRequest identifies its target as pod_name.
func applyProcedureDefaults(procedure string, msg any, subject *k8s.AuditSubject) {
	_, method := splitProcedure(procedure)
	switch method {
	case "UpdateIngress":
		if subject.ResourceKind == "" {
			subject.ResourceKind = string(k8s.KindIngress)
		}
	case "GetPodLogs":
		if subject.ResourceKind == "" {
			subject.ResourceKind = string(k8s.KindPod)
		}
		if subject.ResourceName == "" {
			type podName interface{ GetPodName() string }
			if v, ok := msg.(podName); ok {
				subject.ResourceName = v.GetPodName()
			}
		}
	}
}

// writeTargetGetter is the generated getter shape every write request shares.
type writeTargetGetter interface {
	GetTarget() *pb.KubernetesWriteRequestBase
}

// nestedWriteTarget returns the write request's nested target, or nil for a read
// request.
func nestedWriteTarget(msg any) *pb.KubernetesWriteRequestBase {
	if getter, ok := msg.(writeTargetGetter); ok {
		return getter.GetTarget()
	}
	return nil
}

// kubernetesOperation maps a procedure to the audit operation name the domain
// service uses, so a denial and a success of the same call share one vocabulary.
func kubernetesOperation(procedure string) string {
	service, method := splitProcedure(procedure)
	// The cluster-connection management surface has its own operation vocabulary.
	// Without this arm a denial would record the raw PascalCase method name, which
	// the audit page's actionLabels cannot map to a Chinese label, so an operator
	// would see "CreateKubernetesCluster" instead of "创建集群连接".
	if service == "KubernetesClusterService" {
		switch method {
		case "ListKubernetesClusters":
			return k8s.OperationListClustersManagement
		case "GetKubernetesCluster":
			return k8s.OperationGetClusterManagement
		case "CreateKubernetesCluster":
			return k8s.OperationCreateCluster
		case "UpdateKubernetesCluster":
			return k8s.OperationUpdateCluster
		case "DeleteKubernetesCluster":
			return k8s.OperationDeleteCluster
		case "TestKubernetesClusterConnection":
			return k8s.OperationTestCluster
		case "ParseKubeconfigContexts":
			// Parsing is a read-only preview: it stores nothing and contacts no
			// cluster, so it is filed as the read it is.
			return k8s.OperationParseKubeconfigContexts
		}
	}
	switch method {
	case "ListClusters":
		return k8s.OperationListClusters
	case "ListResources":
		return k8s.OperationListResources
	case "GetResource":
		return k8s.OperationGetResource
	case "ListResourceEvents":
		return k8s.OperationListEvents
	case "GetPodLogs":
		return k8s.OperationGetPodLogs
	case "UpdateWorkloadImage":
		return k8s.OperationUpdateWorkloadImage
	case "ScaleWorkload":
		return k8s.OperationScaleWorkload
	case "RestartWorkload":
		return k8s.OperationRestartWorkload
	case "UpdateIngress":
		return k8s.OperationUpdateIngress
	default:
		return method
	}
}
