package k8s

import (
	"strings"

	"github.com/orvice/neo-line/internal/store"
)

// Permission is the Kubernetes access level a principal holds. It is an ordered
// ladder — none < read < write — so a single comparison answers "may this
// principal do that?" for both the console and MCP.
//
// The values are the persisted MCP token values, so a stored token's field needs
// no translation. An empty value is *not* none: an empty value is what a token
// written before this field existed decodes to, and it must be treated as none
// only after an explicit decode step (see McpTokenPermission), never as an
// accidental grant.
type Permission string

const (
	// PermissionNone grants nothing. It is the default for every identity that
	// has not been explicitly authorized.
	PermissionNone Permission = "none"
	// PermissionRead allows listing and reading resources, events and logs.
	PermissionRead Permission = "read"
	// PermissionWrite allows the temporary mutations layered on top of read.
	PermissionWrite Permission = "write"
)

// rank orders the ladder so write implies read.
func (p Permission) rank() int {
	switch p {
	case PermissionRead:
		return 1
	case PermissionWrite:
		return 2
	default:
		return 0
	}
}

// Valid reports whether p is one of the three known values.
func (p Permission) Valid() bool {
	switch p {
	case PermissionNone, PermissionRead, PermissionWrite:
		return true
	default:
		return false
	}
}

// Allows reports whether p satisfies want. none satisfies nothing; write
// satisfies read and write.
func (p Permission) Allows(want Permission) bool {
	if !p.Valid() || !want.Valid() {
		return false
	}
	return p.rank() >= want.rank()
}

// ParsePermission normalises an untrusted string (a request field, an env value,
// a stored document) into a Permission. Anything unrecognised is an error, so a
// typo can never widen access; callers that must fail closed treat the error as
// none.
func ParsePermission(raw string) (Permission, error) {
	p := Permission(strings.ToLower(strings.TrimSpace(raw)))
	if !p.Valid() {
		return PermissionNone, ErrPermissionInvalid
	}
	return p, nil
}

// McpTokenPermission maps a stored MCP token's k8s_permission field to a
// Permission.
//
// This is the fail-closed boundary for historical tokens. A token written before
// the field existed decodes to the empty string, which is *not* none but "never
// authorized"; both map to PermissionNone. Any unrecognised value also maps to
// none rather than being rejected loudly, because a stored value is not a
// request the caller can correct — denying is the only safe answer.
func McpTokenPermission(stored string) Permission {
	p, err := ParsePermission(stored)
	if err != nil {
		return PermissionNone
	}
	return p
}

// Console role names introduced for Kubernetes access. admin keeps its existing
// meaning and implicitly holds write on every cluster.
const (
	// RoleK8sViewer may read every enabled cluster.
	RoleK8sViewer = "k8s_viewer"
	// RoleK8sOperator may read and temporarily mutate every enabled cluster.
	RoleK8sOperator = "k8s_operator"
)

// ConsoleRolePermission maps a console session role to its Kubernetes
// permission. The console roles are not cluster-scoped: an operator or viewer
// sees every enabled cluster, matching how the existing admin and IP rotation
// roles work.
func ConsoleRolePermission(role string) Permission {
	switch role {
	case store.RoleAdmin, RoleK8sOperator:
		return PermissionWrite
	case RoleK8sViewer:
		return PermissionRead
	default:
		return PermissionNone
	}
}

// Principal is the shared identity the console and MCP entrypoints both build.
// Everything a K8s operation may be attributed to lives here, so the
// authorization decision, the audit record and the tool response all read the
// same fields and cannot disagree.
type Principal struct {
	// Source is "api" for a console session and "mcp" for the MCP endpoint. It
	// is the same vocabulary store.AuditLog.Source already uses.
	Source string
	// ActorID and ActorEmail identify the human for a console session. They are
	// empty for an MCP token, which has no user identity.
	ActorID    string
	ActorEmail string
	// TokenName and TokenPrefix identify an MCP token for display. The plaintext
	// secret is never part of a Principal.
	TokenName   string
	TokenPrefix string
	// Role is the console session role. It is empty for an MCP token, which has
	// no role: a token's authority comes from its permission and allowlist, never
	// from a role it could impersonate.
	Role string
	// Permission is the principal's Kubernetes access level.
	Permission Permission
	// AllowedClusters is the explicit cluster allowlist. An empty list means "no
	// clusters" — never "all clusters". The console roles use EveryCluster to say
	// "all enabled clusters" unambiguously, so an empty value can never widen
	// access by accident.
	AllowedClusters []string
}

// EveryCluster is the wildcard an allowlist uses for "all enabled clusters".
const EveryCluster = "*"

// Principal sources.
const (
	SourceAPI = "api"
	SourceMCP = "mcp"
)

// ConsolePrincipal builds the Principal for a console session. admin, operator
// and viewer all reach every enabled cluster; any other role gets none and no
// clusters, which makes authorization fail closed without a separate role check.
func ConsolePrincipal(session store.Session) Principal {
	perm := ConsoleRolePermission(session.Role)
	p := Principal{
		Source:     SourceAPI,
		ActorID:    session.UserID,
		ActorEmail: session.Email,
		Role:       session.Role,
		Permission: perm,
	}
	if perm != PermissionNone {
		p.AllowedClusters = []string{EveryCluster}
	}
	return p
}

// McpPrincipal builds the Principal for an MCP token. permission is the token's
// stored k8s_permission already mapped through McpTokenPermission, and clusters
// its stored allowlist.
//
// A none token keeps its allowlist for display purposes but can never use it:
// PermissionNone denies everything regardless of the cluster list. This keeps
// the two dimensions independent — widening one must never widen the other.
func McpPrincipal(token McpTokenIdentity, permission Permission, clusters []string) Principal {
	return Principal{
		Source:          SourceMCP,
		TokenName:       token.Name,
		TokenPrefix:     token.Prefix,
		Permission:      permission,
		AllowedClusters: normalizeClusterList(clusters),
	}
}

// McpTokenIdentity is the display identity of an authenticated MCP token. It
// carries no secret.
type McpTokenIdentity struct {
	Name   string
	Prefix string
}

// AnonymousPrincipal is the Principal for an unauthenticated local-development
// caller (MCP_ALLOW_ANONYMOUS). It has no permission and no clusters.
func AnonymousPrincipal() Principal {
	return Principal{Source: SourceMCP, Permission: PermissionNone}
}

// AllowsCluster reports whether the principal may target clusterID at all.
// Permission is checked first: a none principal may see no cluster even when its
// allowlist is the wildcard, so revoking a token's permission cannot leave a
// readable cluster list behind.
func (p Principal) AllowsCluster(clusterID string) bool {
	if !p.Permission.Valid() || p.Permission == PermissionNone {
		return false
	}
	return p.clusterAllowed(clusterID)
}

func (p Principal) clusterAllowed(clusterID string) bool {
	if clusterID == "" {
		return false
	}
	for _, allowed := range p.AllowedClusters {
		if allowed == EveryCluster || allowed == clusterID {
			return true
		}
	}
	return false
}

// Authorize enforces the cluster target and the required permission in one step.
// It returns the sentinel that maps to the caller's status code, and it never
// reveals whether an unreadable cluster exists.
func (p Principal) Authorize(clusterID string, want Permission) error {
	if strings.TrimSpace(clusterID) == "" {
		return ErrClusterIDRequired
	}
	if !p.Permission.Allows(want) {
		return ErrPermissionDenied
	}
	if !p.clusterAllowed(clusterID) {
		return ErrPermissionDenied
	}
	return nil
}

// AuthorizeManagement enforces that the caller may manage cluster connections.
//
// Managing a connection is not a Kubernetes permission: adding, rotating or
// deleting a cluster is an infrastructure change that decides which clusters exist
// at all. It is therefore gated on the console admin role, which is a strictly
// smaller set than k8s_operator, and no MCP token can ever hold it — an MCP caller
// has Source SourceMCP, and the token's permission ladder tops out at write.
//
// The check is duplicated here rather than relying only on the Connect
// interceptor's requiresAdmin arm, because the domain manager is also reachable
// from tests and from any future entrypoint; a role check that lives only in one
// transport is a check a second transport can forget.
func (p Principal) AuthorizeManagement() error {
	if p.Source == SourceMCP {
		return ErrPermissionDenied
	}
	if p.Role != store.RoleAdmin {
		return ErrPermissionDenied
	}
	return nil
}

// normalizeClusterList trims, de-duplicates and drops empty entries. A list that
// becomes empty stays empty, which denies every cluster.
func normalizeClusterList(clusters []string) []string {
	if len(clusters) == 0 {
		return nil
	}
	out := make([]string, 0, len(clusters))
	seen := make(map[string]struct{}, len(clusters))
	for _, c := range clusters {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	return out
}
