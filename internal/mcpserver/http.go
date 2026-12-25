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
)

type mcpContextKey string

const (
	mcpContextTokenPrefixKey mcpContextKey = "mcp_token_prefix"
	mcpContextTokenSourceKey mcpContextKey = "mcp_token_source"
	mcpContextTokenIDKey     mcpContextKey = "mcp_token_id"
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
// the IP rotation tools are then not registered. Callers that also want the
// CloudSigma read-only tools use RegisterWithOptions.
func Register(r *gin.Engine, st store.Store, ssh *nlssh.Runner, jobs *sshjob.Manager, ipHistory *iphistory.Manager, ipRotation *executor.Service) {
	RegisterWithOptions(r, st, ssh, jobs, ipHistory, ipRotation, ServerOptions{})
}

// RegisterWithOptions mounts the endpoint with optional capabilities. The zero
// options value behaves exactly like Register.
func RegisterWithOptions(r *gin.Engine, st store.Store, ssh *nlssh.Runner, jobs *sshjob.Manager, ipHistory *iphistory.Manager, ipRotation *executor.Service, opts ServerOptions) {
	server := NewServerWithOptions(st, ssh, jobs, ipHistory, ipRotation, opts)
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
				// Resolve the stored id so per-token authorizations can be
				// checked later. A resolver failure leaves the identity empty,
				// which denies every operation that needs one (fail-closed).
				if id, err := resolveMcpTokenID(c.Request.Context(), st, reqToken); err == nil && id != "" {
					c.Set(contextTokenIDKey, id)
				}
				attachMCPContext(c)
				c.Next()
				return
			}
		}
		if allowAnonymous && envToken == "" && !tokensConfigured(c, st) {
			c.Set(contextTokenSourceKey, "none")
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

// tokenPrefix returns a short display prefix that never reveals the whole
// token: at most maxPrefix characters and never more than half the token.
func tokenPrefix(token string) string {
	const maxPrefix = 12
	n := min(len(token)/2, maxPrefix)
	return token[:n]
}
