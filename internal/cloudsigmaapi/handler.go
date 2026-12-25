// Package cloudsigmaapi exposes the CloudSigma read-only preflight over a
// dedicated admin HTTP/JSON surface.
//
// It is a transport layer and nothing more: every decision about what may be read
// is made by internal/cloudsigma. This package only resolves the caller's session,
// enforces the admin role, resolves the requested server id against the validated
// binding registry, and records a sanitized audit entry.
//
// Design constraints that shape the code here:
//
//   - Only GET is served. Every other method is refused before authentication, so
//     a write attempt cannot even reach the auth path.
//   - The route is a separate group, not a Connect procedure, so this package adds
//     no proto surface and cannot conflict with the IP-rotation branch.
//   - A caller may supply only a server id. The instance uuid, region, credential
//     reference, and API URL all come from the validated binding, never from the
//     request, so no parameter can widen what is readable.
//   - A refused request never reaches the CloudSigma client. Unbound and disabled
//     server ids are answered from local state.
package cloudsigmaapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/orvice/neo-line/internal/cloudsigma"
	"github.com/orvice/neo-line/internal/store"
)

// BasePath is the mount point of the read-only admin surface.
const BasePath = "/api/admin/cloudsigma"

// ResourceType is the audit resource type recorded for every call.
const ResourceType = "cloudsigma"

// Actions are the stable audit action names. They match the MCP tool names so an
// operator can query one action across both surfaces.
const (
	ActionGetServer = "get_cloudsigma_server"
	ActionGetIPInfo = "get_cloudsigma_ip_info"
	ActionPrecheck  = "precheck_cloudsigma_ip_rotation"
)

// sessionGetter is the slice of store.Store the middleware needs. Depending on the
// narrow interface rather than the whole store keeps the handler testable and
// makes the dependency explicit.
type sessionGetter interface {
	GetSession(ctx context.Context, token string) (store.Session, error)
}

// auditSaver is the slice of store.Store that persists audit entries. It is
// type-asserted because SaveAuditLog is not part of the store.Store interface.
type auditSaver interface {
	SaveAuditLog(ctx context.Context, entry store.AuditLog) error
}

// Handler serves the read-only admin endpoints.
type Handler struct {
	sessions sessionGetter
	registry *cloudsigma.Registry
	auditor  auditSaver
	logger   *slog.Logger
	// now allows tests to make audit timestamps deterministic.
	now func() time.Time
}

// NewHandler builds a handler. A nil registry or session getter is a programming
// error: the caller must not mount the routes in that case, and the constructor
// refuses so a misconfigured server cannot silently serve an unauthenticated
// surface.
func NewHandler(sessions sessionGetter, registry *cloudsigma.Registry) (*Handler, error) {
	if sessions == nil {
		return nil, errors.New("cloudsigmaapi: a session store is required")
	}
	if registry == nil {
		return nil, errors.New("cloudsigmaapi: a binding registry is required")
	}
	h := &Handler{
		sessions: sessions,
		registry: registry,
		logger:   slog.Default().With("component", "cloudsigma", "surface", "admin_api"),
		now:      func() time.Time { return time.Now().UTC() },
	}
	if saver, ok := sessions.(auditSaver); ok {
		h.auditor = saver
	}
	return h, nil
}

// Register mounts the read-only admin routes on the engine.
//
// The routes are registered only when the registry has at least one enabled
// binding. When the feature is unconfigured the package adds no route at all, so a
// disabled deployment cannot be probed and there is nothing to authenticate.
func Register(r *gin.Engine, sessions sessionGetter, registry *cloudsigma.Registry) error {
	if registry == nil || !registry.Enabled() {
		return nil
	}
	handler, err := NewHandler(sessions, registry)
	if err != nil {
		return err
	}
	group := r.Group(BasePath)
	group.Use(handler.methodGuard())
	group.Use(handler.requireAdmin())

	// The routes are registered for every method so the method guard can answer a
	// write attempt with 405. A GET-only registration would let gin's router reply
	// 404 before the guard ran, which is a less precise answer and hides the fact
	// that the path exists but is read-only.
	group.Any("/servers/:server_id", handler.getServer)
	group.Any("/servers/:server_id/ip", handler.getIPInfo)
	group.Any("/servers/:server_id/precheck", handler.precheck)
	return nil
}

// methodGuard refuses anything but GET before authentication runs.
//
// Placing it first means a write attempt is rejected without touching the session
// store, and the response is a plain 405 rather than an auth challenge that could
// invite a retry with credentials.
func (h *Handler) methodGuard() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodGet {
			c.Header("Allow", http.MethodGet)
			c.AbortWithStatusJSON(http.StatusMethodNotAllowed, gin.H{
				"error": "the CloudSigma read-only surface accepts only GET",
			})
			return
		}
		c.Next()
	}
}

// requireAdmin authenticates the bearer session and enforces the admin role.
//
// It distinguishes three outcomes, because an operator needs them apart:
// a missing or invalid session is 401, a valid non-admin session is 403, and a
// store failure is 500. A failure to read the session store is never treated as
// "no session", which would turn an outage into a silent denial.
func (h *Handler) requireAdmin() gin.HandlerFunc {
	return func(c *gin.Context) {
		token := bearerToken(c.GetHeader("Authorization"))
		if token == "" {
			h.auditDenied(c, store.Session{}, http.StatusUnauthorized, "missing bearer token")
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing bearer token"})
			return
		}
		session, err := h.sessions.GetSession(c.Request.Context(), token)
		if err != nil {
			if store.IsNotFound(err) {
				h.auditDenied(c, store.Session{}, http.StatusUnauthorized, "invalid or expired token")
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid or expired token"})
				return
			}
			h.logger.ErrorContext(c.Request.Context(), "resolve session", "error", err.Error())
			h.auditDenied(c, store.Session{}, http.StatusInternalServerError, "session lookup failed")
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
			return
		}
		if session.Role != store.RoleAdmin {
			h.auditDenied(c, session, http.StatusForbidden, "admin role required")
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "admin role required"})
			return
		}
		c.Set(string(contextSessionKey), session)
		c.Next()
	}
}

type contextKey string

const contextSessionKey contextKey = "cloudsigma_session"

// sessionFrom reads the authenticated session the middleware attached.
func sessionFrom(c *gin.Context) (store.Session, bool) {
	value, ok := c.Get(string(contextSessionKey))
	if !ok {
		return store.Session{}, false
	}
	session, ok := value.(store.Session)
	return session, ok
}

// getServer serves the sanitized server detail.
func (h *Handler) getServer(c *gin.Context) {
	h.serve(c, ActionGetServer, func(ctx context.Context, service *cloudsigma.ReadOnlyService) (any, error) {
		return service.GetServer(ctx)
	})
}

// getIPInfo serves the sanitized IP and subscription view.
func (h *Handler) getIPInfo(c *gin.Context) {
	h.serve(c, ActionGetIPInfo, func(ctx context.Context, service *cloudsigma.ReadOnlyService) (any, error) {
		return service.GetIPInfo(ctx)
	})
}

// precheck serves the PH1 preflight report.
//
// The report is returned even when the verdict is negative, because the verdict is
// the payload: a caller needs the reasons and the disclaimer, not an error. An
// operational failure is already encoded in the report by the evaluator, so this
// handler returns 200 for every completed evaluation and reserves error statuses
// for authentication, binding, and transport problems.
func (h *Handler) precheck(c *gin.Context) {
	h.serve(c, ActionPrecheck, func(ctx context.Context, service *cloudsigma.ReadOnlyService) (any, error) {
		return service.Preflight(ctx), nil
	})
}

// serve is the shared request path: resolve the binding, call the service, record
// the audit entry, and write the response.
func (h *Handler) serve(c *gin.Context, action string, call func(context.Context, *cloudsigma.ReadOnlyService) (any, error)) {
	start := h.now()
	serverID := strings.TrimSpace(c.Param("server_id"))
	session, _ := sessionFrom(c)

	entry := store.AuditLog{
		Source:       "api",
		ActorID:      session.UserID,
		ActorEmail:   session.Email,
		Action:       action,
		ResourceType: ResourceType,
		ResourceID:   serverID,
		Method:       c.Request.Method,
		Path:         c.Request.URL.Path,
		RemoteIP:     c.ClientIP(),
		UserAgent:    c.Request.UserAgent(),
		OccurredAt:   start,
	}

	if serverID == "" {
		entry.StatusCode = http.StatusBadRequest
		entry.Error = "server_id is required"
		h.saveAudit(entry, start)
		c.JSON(http.StatusBadRequest, gin.H{"error": "server_id is required"})
		return
	}

	// The registry is the only authority on what may be read. An unbound or
	// disabled server id is refused here, before any upstream request.
	service, err := h.registry.Service(serverID)
	if err != nil {
		status := http.StatusNotFound
		message := "no CloudSigma binding for this server"
		switch {
		case errors.Is(err, cloudsigma.ErrBindingsDisabled):
			message = "CloudSigma read-only access is not configured"
		case errors.Is(err, cloudsigma.ErrUnboundInstance):
			message = "no enabled CloudSigma binding for this server"
		}
		entry.StatusCode = status
		entry.Error = message
		h.saveAudit(entry, start)
		c.JSON(status, gin.H{"error": message})
		return
	}

	payload, err := call(c.Request.Context(), service)
	if err != nil {
		status, message := mapServiceError(err)
		entry.StatusCode = status
		entry.Error = message
		h.saveAudit(entry, start)
		c.JSON(status, gin.H{"error": message})
		return
	}

	entry.StatusCode = http.StatusOK
	entry.Success = true
	h.saveAudit(entry, start)
	c.JSON(http.StatusOK, payload)
}

// mapServiceError translates a classified CloudSigma failure into an HTTP status
// and a fixed message. The message never includes the upstream body, the request
// URL, or any credential: the mapping is exhaustive over the classification and
// every branch is a package-owned string.
func mapServiceError(err error) (int, string) {
	switch {
	case errors.Is(err, cloudsigma.ErrUnauthorized):
		return http.StatusBadGateway, "CloudSigma rejected the configured credential"
	case errors.Is(err, cloudsigma.ErrNotFound):
		return http.StatusNotFound, "CloudSigma does not expose this object"
	case errors.Is(err, cloudsigma.ErrUnsupportedEndpoint):
		return http.StatusBadGateway, "CloudSigma does not serve this endpoint for the region"
	case errors.Is(err, cloudsigma.ErrUnconfirmed):
		return http.StatusBadGateway, "CloudSigma could not confirm the requested fact"
	case errors.Is(err, cloudsigma.ErrResourceNotOwned):
		return http.StatusForbidden, "the resource does not belong to the bound instance"
	case errors.Is(err, cloudsigma.ErrMalformedResponse):
		return http.StatusBadGateway, "CloudSigma returned a response that could not be read"
	case errors.Is(err, cloudsigma.ErrResponseTooLarge):
		return http.StatusBadGateway, "CloudSigma returned an oversized response"
	case errors.Is(err, cloudsigma.ErrTimeout):
		return http.StatusGatewayTimeout, "the CloudSigma request timed out"
	case errors.Is(err, cloudsigma.ErrUpstreamError):
		return http.StatusBadGateway, "CloudSigma returned an error"
	case errors.Is(err, cloudsigma.ErrNetwork):
		return http.StatusBadGateway, "the CloudSigma request could not be completed"
	case errors.Is(err, cloudsigma.ErrPolicyViolation):
		return http.StatusInternalServerError, "the read-only guard refused the request"
	case errors.Is(err, cloudsigma.ErrInvalidConfig):
		return http.StatusInternalServerError, "the CloudSigma binding is misconfigured"
	default:
		return http.StatusBadGateway, "the CloudSigma request failed"
	}
}

// auditDenied records a rejected authentication or authorization attempt. The
// resource id is taken from the path so a denied attempt is still attributable.
//
// Both actor fields are recorded when known. A non-admin caller has a real
// session, so writing only the email would leave the audit trail unable to join the
// denial to the account by id.
func (h *Handler) auditDenied(c *gin.Context, session store.Session, status int, message string) {
	now := h.now()
	h.saveAudit(store.AuditLog{
		Source:       "api",
		ActorID:      session.UserID,
		ActorEmail:   session.Email,
		Action:       actionFromPath(c.Request.URL.Path),
		ResourceType: ResourceType,
		ResourceID:   strings.TrimSpace(c.Param("server_id")),
		Method:       c.Request.Method,
		Path:         c.Request.URL.Path,
		StatusCode:   status,
		Success:      false,
		Error:        message,
		RemoteIP:     c.ClientIP(),
		UserAgent:    c.Request.UserAgent(),
		OccurredAt:   now,
	}, now)
}

// saveAudit persists the entry and logs a structured line. A save failure is
// logged and swallowed: an audit outage must not turn a read-only request into an
// error, and the entry carries no secret that would be lost.
func (h *Handler) saveAudit(entry store.AuditLog, start time.Time) {
	entry.DurationMS = h.now().Sub(start).Milliseconds()
	h.logger.Info("cloudsigma admin request",
		"action", entry.Action,
		"resource_id", entry.ResourceID,
		"status", entry.StatusCode,
		"success", entry.Success,
		"duration_ms", entry.DurationMS,
		"actor_id", entry.ActorID,
	)
	if h.auditor == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := h.auditor.SaveAuditLog(ctx, entry); err != nil {
		h.logger.Error("save cloudsigma audit log", "error", err.Error())
	}
}

// actionFromPath names the action of a rejected request without parsing the
// handler, so a denied attempt is still attributable.
func actionFromPath(path string) string {
	switch {
	case strings.HasSuffix(path, "/precheck"):
		return ActionPrecheck
	case strings.HasSuffix(path, "/ip"):
		return ActionGetIPInfo
	default:
		return ActionGetServer
	}
}

// bearerToken extracts the token from an Authorization header.
func bearerToken(header string) string {
	const prefix = "Bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(header[len(prefix):])
}
