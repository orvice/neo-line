package store

import (
	"context"
	"log/slog"

	"go.mongodb.org/mongo-driver/v2/mongo"
)

// StatusViewVersionKey is the cache counter that versions every cached status
// overview. Cache entries embed the counter value in their key, so bumping it
// retires all cached views (public and signed-in) in one atomic step instead of
// waiting for their TTL to lapse.
const StatusViewVersionKey = "status:overview:version"

// WithStatusViewInvalidation wraps st so every write that can change what the
// status overview shows (servers, monitors, monitor groups, including their
// visibility) bumps StatusViewVersionKey. It is applied once at the composition
// root, so the Connect API, config import and MCP tools all invalidate the
// cache without each having to remember to.
//
// The counter is bumped after the write returns, success or not: a failed
// multi-step write may still have changed data, and an extra bump only costs a
// cache rebuild.
func WithStatusViewInvalidation(st Store) Store {
	if st == nil {
		return nil
	}
	return &statusViewInvalidator{Store: st}
}

type statusViewInvalidator struct {
	Store
}

// SaveAuditLog forwards to the wrapped store. Audit sinks discover it with a
// type assertion on the store (it is not part of the Store interface), which
// the wrapper would otherwise hide.
func (s *statusViewInvalidator) SaveAuditLog(ctx context.Context, entry AuditLog) error {
	if a, ok := s.Store.(interface {
		SaveAuditLog(context.Context, AuditLog) error
	}); ok {
		return a.SaveAuditLog(ctx, entry)
	}
	return nil
}

// ServerIPHistory exposes the narrow DDNS IP tracking store behind the wrapper.
// DDNS tracking is admin-only and never appears on the status page, so it needs
// no cache invalidation of its own.
func (s *statusViewInvalidator) ServerIPHistory() ServerIPHistoryStore {
	ip, ok := s.Store.(ServerIPHistoryStore)
	if !ok {
		return nil
	}
	return ip
}

// IPRotationPolicy exposes the narrow automation policy store behind the
// wrapper. Like ServerIPHistory this capability is discovered by type
// assertion, so without the forward the Connect API and the read-only MCP tools
// would report the whole automation surface as unconfigured in production,
// where every handler is wired through this wrapper.
//
// The forwarded store is the same object, so the write methods it exposes stay
// reachable only to the callers that ask for IPRotationPolicyStore by name: the
// MCP layer is handed a read-only view of it instead.
func (s *statusViewInvalidator) IPRotationPolicy() IPRotationPolicyStore {
	if p, ok := s.Store.(IPRotationPolicyStore); ok {
		return p
	}
	return nil
}

// KubernetesClusters exposes the narrow cluster-connection store behind the
// wrapper. Like IPRotationPolicy this capability is discovered by type assertion,
// so without the forward every cluster-manager call in production would report
// the surface as unconfigured even though the inner store implements it.
//
// No cache invalidation is attached: Kubernetes cluster connections never appear
// on the status overview, so a write here cannot change a cached view.
func (s *statusViewInvalidator) KubernetesClusters() KubernetesClusterStore {
	if k, ok := s.Store.(KubernetesClusterStore); ok {
		return k
	}
	return nil
}

// ResolveMcpTokenID forwards to the wrapped store. Like SaveAuditLog this is an
// optional capability discovered by type assertion rather than part of Store, so
// without this forward the wrapper would hide it and the MCP refresh
// authorization would silently lose its primary path: a stored token granted in
// server_ip_refresh_grants would be denied forever in production, where every
// handler is wired through this wrapper.
func (s *statusViewInvalidator) ResolveMcpTokenID(ctx context.Context, plaintext string) (string, error) {
	if r, ok := s.Store.(McpTokenIDResolver); ok {
		return r.ResolveMcpTokenID(ctx, plaintext)
	}
	return "", mongo.ErrNoDocuments
}

// ResolveMcpTokenIdentity forwards the token-identity capability for the same
// reason as ResolveMcpTokenID: the Kubernetes authorization layer discovers it by
// type assertion on the store it is handed, and in production that store is this
// wrapper. Without the forward every MCP caller would resolve to no identity and
// the whole Kubernetes surface would deny, so it is asserted at compile time
// below.
func (s *statusViewInvalidator) ResolveMcpTokenIdentity(ctx context.Context, plaintext string) (McpToken, error) {
	if r, ok := s.Store.(McpTokenIdentityResolver); ok {
		return r.ResolveMcpTokenIdentity(ctx, plaintext)
	}
	return McpToken{}, mongo.ErrNoDocuments
}

// The wrapper must keep every optional capability the Connect API and MCP layers
// rely on; a missing forward here is invisible to unit tests that pass the inner
// store directly, so it is asserted at compile time.
var (
	_ McpTokenIDResolver       = (*statusViewInvalidator)(nil)
	_ McpTokenIdentityResolver = (*statusViewInvalidator)(nil)
	// The automation policy store is reached through IPRotationPolicyStoreOf,
	// which needs this accessor to see through the wrapper.
	_ interface {
		IPRotationPolicy() IPRotationPolicyStore
	} = (*statusViewInvalidator)(nil)
	// The cluster-connection store is reached through KubernetesClusterStoreOf,
	// which needs this accessor for the same reason.
	_ interface {
		KubernetesClusters() KubernetesClusterStore
	} = (*statusViewInvalidator)(nil)
)

func (s *statusViewInvalidator) invalidate(ctx context.Context) {
	// Detach from request cancellation: the write already happened, so the
	// invalidation must not be skipped because the caller went away.
	if _, err := s.Store.CacheIncr(context.WithoutCancel(ctx), StatusViewVersionKey); err != nil {
		slog.WarnContext(ctx, "status overview cache invalidation failed", "error", err)
	}
}

func (s *statusViewInvalidator) CreateServer(ctx context.Context, server Server) (Server, error) {
	out, err := s.Store.CreateServer(ctx, server)
	s.invalidate(ctx)
	return out, err
}

func (s *statusViewInvalidator) UpdateServer(ctx context.Context, id string, server Server) (Server, error) {
	out, err := s.Store.UpdateServer(ctx, id, server)
	s.invalidate(ctx)
	return out, err
}

func (s *statusViewInvalidator) DeleteServer(ctx context.Context, id string) error {
	err := s.Store.DeleteServer(ctx, id)
	s.invalidate(ctx)
	return err
}

func (s *statusViewInvalidator) CreateMonitor(ctx context.Context, serverID string, monitor Monitor) (Monitor, error) {
	out, err := s.Store.CreateMonitor(ctx, serverID, monitor)
	s.invalidate(ctx)
	return out, err
}

func (s *statusViewInvalidator) UpdateMonitor(ctx context.Context, serverID, monitorID string, monitor Monitor) (Monitor, error) {
	out, err := s.Store.UpdateMonitor(ctx, serverID, monitorID, monitor)
	s.invalidate(ctx)
	return out, err
}

func (s *statusViewInvalidator) DeleteMonitor(ctx context.Context, serverID, monitorID string) error {
	err := s.Store.DeleteMonitor(ctx, serverID, monitorID)
	s.invalidate(ctx)
	return err
}

func (s *statusViewInvalidator) CreateMonitorGroup(ctx context.Context, group MonitorGroup) (MonitorGroup, error) {
	out, err := s.Store.CreateMonitorGroup(ctx, group)
	s.invalidate(ctx)
	return out, err
}

func (s *statusViewInvalidator) UpdateMonitorGroup(ctx context.Context, id string, group MonitorGroup) (MonitorGroup, error) {
	out, err := s.Store.UpdateMonitorGroup(ctx, id, group)
	s.invalidate(ctx)
	return out, err
}

func (s *statusViewInvalidator) DeleteMonitorGroup(ctx context.Context, id string) error {
	err := s.Store.DeleteMonitorGroup(ctx, id)
	s.invalidate(ctx)
	return err
}
