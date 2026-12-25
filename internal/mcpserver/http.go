package mcpserver

import (
	"context"
	"crypto/subtle"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/iphistory"
	"github.com/orvice/neo-line/internal/iprotation/executor"
	"github.com/orvice/neo-line/internal/k8s"
	nlssh "github.com/orvice/neo-line/internal/ssh"
	"github.com/orvice/neo-line/internal/sshjob"
	"github.com/orvice/neo-line/internal/store"
)

const (
	contextTokenPrefixKey = "mcp_token_prefix"
	contextTokenSourceKey = "mcp_token_source"
	// contextTokenIDKey carries the stored token id, so a tool can check
	// per-token authorizations (server_ip_refresh_grants) without re-reading the
	// secret. It is empty for the static env token and anonymous callers, which
	// have no stored identity and therefore never satisfy a per-token grant.
	contextTokenIDKey = "mcp_token_id"
	// contextTokenNameKey carries the stored token's display name for audit and
	// for the Kubernetes principal. Empty for the static env token and anonymous
	// callers.
	contextTokenNameKey = "mcp_token_name"
	// contextK8sPermissionKey and contextK8sClustersKey carry the resolved
	// Kubernetes authorization of the presented token. They are derived from the
	// stored token at authentication time, never from the request, so a caller
	// cannot ask for a permission it was not granted.
	contextK8sPermissionKey = "mcp_k8s_permission"
	contextK8sClustersKey   = "mcp_k8s_clusters"
)

type mcpContextKey string

const (
	mcpContextTokenPrefixKey mcpContextKey = "mcp_token_prefix"
	mcpContextTokenSourceKey mcpContextKey = "mcp_token_source"
	mcpContextTokenIDKey     mcpContextKey = "mcp_token_id"
	mcpContextTokenNameKey   mcpContextKey = "mcp_token_name"
	mcpContextK8sPermKey     mcpContextKey = "mcp_k8s_permission"
	mcpContextK8sClustersKey mcpContextKey = "mcp_k8s_clusters"
)

// ipRefreshHeaderName carries the independent operational credential that
// authorizes the refresh_server_ip MCP tool. It is deliberately separate from
// the general MCP auth token so a read-only client can never escalate by
// presenting the token it already has.
const ipRefreshHeaderName = "X-IP-Refresh-Token"

// Register mounts the MCP streamable HTTP endpoint on the gin engine at
// /api/mcp. Requests authenticate with a token presented via the Authorization
// bearer header or the X-MCP-Token header. Valid tokens are those stored in the
// mcp_tokens collection, plus the optional static MCP_AUTH_TOKEN env value.
//
// ipHistory may be nil when the DDNS observation worker is disabled; the three
// IP tracking tools are then not registered at all, so a caller cannot mistake a
// missing capability for a permission failure. ipRotation may be nil as well;
// the IP rotation tools are then not registered.
//
// Options are variadic so existing callers are unaffected; they are forwarded to
// NewServer, where WithGrafanaAlertQuery adds the read-only alert tools and
// WithCloudSigma adds the read-only CloudSigma tools. The auth middleware
// applies to those tools exactly as it does to every other one.
func Register(r *gin.Engine, st store.Store, ssh *nlssh.Runner, jobs *sshjob.Manager, ipHistory *iphistory.Manager, ipRotation *executor.Service, opts ...ServerOption) {
	server := NewServer(st, ssh, jobs, ipHistory, ipRotation, opts...)
	// None of the tools use sampling, roots, elicitation or server-initiated
	// notifications, so run stateless with plain JSON responses. This avoids a
	// silent standalone SSE stream (GET) that proxies idle-time out, and avoids
	// in-memory sessions that break across restarts and replicas.
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})

	group := r.Group("/api/mcp")
	group.Use(authRequired(st))
	group.Any("", gin.WrapH(handler))
	group.Any("/*path", gin.WrapH(handler))
}

// authRequired enforces token auth for the MCP endpoint. A request is allowed
// when its token matches the static MCP_AUTH_TOKEN env value or a token stored
// in MongoDB. Unauthenticated access is refused unless MCP_ALLOW_ANONYMOUS=true
// is set explicitly and no env token or stored token exists (local dev only —
// the MCP endpoint can execute remote SSH commands).
func authRequired(st store.Store) gin.HandlerFunc {
	envToken := os.Getenv("MCP_AUTH_TOKEN")
	allowAnonymous := strings.EqualFold(os.Getenv("MCP_ALLOW_ANONYMOUS"), "true")
	return func(c *gin.Context) {
		reqToken := requestToken(c)
		if envToken != "" && subtle.ConstantTimeCompare([]byte(reqToken), []byte(envToken)) == 1 {
			c.Set(contextTokenSourceKey, "env")
			c.Set(contextTokenPrefixKey, tokenPrefix(reqToken))
			// The static deployment token has no stored record, so it can carry no
			// Kubernetes grant. It therefore defaults to none: granting Kubernetes
			// access requires a stored token an operator explicitly authorized.
			c.Set(contextK8sPermissionKey, string(k8s.PermissionNone))
			attachMCPContext(c)
			c.Next()
			return
		}
		if reqToken != "" && st != nil {
			ok, err := st.ValidateMcpToken(c.Request.Context(), reqToken)
			if err != nil {
				slog.ErrorContext(c.Request.Context(), "validate mcp token", "error", err)
				c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
				return
			}
			if ok {
				c.Set(contextTokenSourceKey, "stored")
				c.Set(contextTokenPrefixKey, tokenPrefix(reqToken))
				// Resolve the stored identity once, at authentication time. The
				// Kubernetes permission and cluster allowlist come from this
				// record, never from the request, so a caller cannot present a
				// valid token and ask for a wider grant. A resolution failure
				// leaves the identity empty, which denies every Kubernetes
				// operation (fail-closed).
				identity, identityErr := resolveMcpTokenIdentity(c.Request.Context(), st, reqToken)
				if identityErr != nil {
					// The historical default is none, and that is exactly what an
					// unresolvable identity must yield.
					c.Set(contextK8sPermissionKey, string(k8s.PermissionNone))
				} else {
					if identity.ID != "" {
						c.Set(contextTokenIDKey, identity.ID)
					}
					if identity.Name != "" {
						c.Set(contextTokenNameKey, identity.Name)
					}
					c.Set(contextK8sPermissionKey, string(k8s.McpTokenPermission(identity.K8sPermission)))
					c.Set(contextK8sClustersKey, identity.AllowedClusters)
				}
				// The token id backs the per-token IP refresh grant. It is resolved
				// through its own narrow capability so a backend that only offers
				// that half keeps working, and the identity above never has to be
				// the sole source of it.
				if _, resolved := c.Get(contextTokenIDKey); !resolved {
					if id, err := resolveMcpTokenID(c.Request.Context(), st, reqToken); err == nil && id != "" {
						c.Set(contextTokenIDKey, id)
					}
				}
				attachMCPContext(c)
				c.Next()
				return
			}
		}
		if allowAnonymous && envToken == "" && !tokensConfigured(c, st) {
			c.Set(contextTokenSourceKey, "none")
			// The static MCP_AUTH_TOKEN and the anonymous local-development path
			// both default to no Kubernetes access: an operator must grant it to a
			// stored token explicitly.
			c.Set(contextK8sPermissionKey, string(k8s.PermissionNone))
			attachMCPContext(c)
			c.Next()
			return
		}
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid or missing MCP auth token"})
	}
}

// tokensConfigured reports whether any MCP token is stored. Errors are treated
// as "configured" so a transient store failure fails closed rather than opening
// the endpoint.
func tokensConfigured(c *gin.Context, st store.Store) bool {
	if st == nil {
		return false
	}
	count, err := st.CountMcpTokens(c.Request.Context())
	if err != nil {
		return true
	}
	return count > 0
}

func requestToken(c *gin.Context) string {
	if header := c.GetHeader("Authorization"); header != "" {
		const prefix = "Bearer "
		if len(header) > len(prefix) && strings.EqualFold(header[:len(prefix)], prefix) {
			return strings.TrimSpace(header[len(prefix):])
		}
	}
	return strings.TrimSpace(c.GetHeader("X-MCP-Token"))
}

func attachMCPContext(c *gin.Context) {
	ctx := c.Request.Context()
	if value, ok := c.Get(contextTokenPrefixKey); ok {
		ctx = context.WithValue(ctx, mcpContextTokenPrefixKey, value)
	}
	if value, ok := c.Get(contextTokenSourceKey); ok {
		ctx = context.WithValue(ctx, mcpContextTokenSourceKey, value)
	}
	if value, ok := c.Get(contextTokenIDKey); ok {
		ctx = context.WithValue(ctx, mcpContextTokenIDKey, value)
	}
	if value, ok := c.Get(contextTokenNameKey); ok {
		ctx = context.WithValue(ctx, mcpContextTokenNameKey, value)
	}
	// The Kubernetes grant is copied as a plain value. It is a permission name and
	// a cluster list, never a secret, so it is safe to carry in the context and
	// safe to read back when building an audit row.
	if value, ok := c.Get(contextK8sPermissionKey); ok {
		ctx = context.WithValue(ctx, mcpContextK8sPermKey, value)
	}
	if value, ok := c.Get(contextK8sClustersKey); ok {
		ctx = context.WithValue(ctx, mcpContextK8sClustersKey, value)
	}
	// The independent refresh credential is deliberately NOT copied into the
	// context: the tool reads it from the request headers and compares it in
	// constant time on use, so no copy of the secret ever outlives the request.
	c.Request = c.Request.WithContext(ctx)
}

// resolveMcpTokenID maps a validated plaintext token to its stored id. It uses
// the narrow optional capability so backends without it simply have no identity.
func resolveMcpTokenID(ctx context.Context, st store.Store, plaintext string) (string, error) {
	resolver, ok := st.(store.McpTokenIDResolver)
	if !ok || resolver == nil {
		return "", nil
	}
	return resolver.ResolveMcpTokenID(ctx, plaintext)
}

// resolveMcpTokenIdentity maps a validated plaintext token to its stored record.
// A backend without the capability yields an empty record, which the caller
// treats as "no Kubernetes grant" — the fail-closed default.
func resolveMcpTokenIdentity(ctx context.Context, st store.Store, plaintext string) (store.McpToken, error) {
	resolver, ok := st.(store.McpTokenIdentityResolver)
	if !ok || resolver == nil {
		return store.McpToken{}, nil
	}
	return resolver.ResolveMcpTokenIdentity(ctx, plaintext)
}

// tokenPrefix returns a short display prefix that never reveals the whole
// token: at most maxPrefix characters and never more than half the token.
func tokenPrefix(token string) string {
	const maxPrefix = 12
	n := min(len(token)/2, maxPrefix)
	return token[:n]
}
