package k8s

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/orvice/neo-line/internal/store"
)

// OperationListClusters is the audit action for cluster listing. It is shared by
// the console RPC and the MCP tool so the two appear as one operation in the
// audit log, distinguished only by their source field.
const OperationListClusters = "list_clusters"

// AuditSink is the narrow audit capability the service needs. store.MongoStore
// implements it, but the service does not depend on the concrete store, so it
// stays testable without MongoDB.
type AuditSink interface {
	SaveAuditLog(ctx context.Context, entry store.AuditLog) error
}

// Service is the Kubernetes domain service. It owns authorization and audit for
// the feature; entrypoints translate protocol messages to its calls and nothing
// more.
type Service struct {
	registry *Registry
	audit    AuditSink
	logger   *slog.Logger
}

// ServiceOption customises the service.
type ServiceOption func(*Service)

// WithAuditSink records operations. Without one, operations still run but leave
// no audit trail; production always supplies the store.
func WithAuditSink(sink AuditSink) ServiceOption {
	return func(s *Service) { s.audit = sink }
}

// WithServiceLogger sets the service logger. Only sentinels and cluster ids are
// ever logged.
func WithServiceLogger(logger *slog.Logger) ServiceOption {
	return func(s *Service) { s.logger = logger }
}

// NewService builds the domain service around a registry. A nil registry is
// allowed: every operation then fails closed with ErrRegistryNotConfigured,
// which keeps the entrypoints mounted but inert when the feature is off.
func NewService(registry *Registry, opts ...ServiceOption) *Service {
	svc := &Service{registry: registry, logger: slog.Default()}
	for _, opt := range opts {
		if opt != nil {
			opt(svc)
		}
	}
	if svc.logger == nil {
		svc.logger = slog.Default()
	}
	return svc
}

// Configured reports whether any cluster is configured.
//
// It is no longer a mount decision: the MCP surface is mounted whenever the
// domain service is wired, because clusters are created from the console while the
// process runs. It remains for callers that need to distinguish "no clusters yet"
// from "clusters exist but none are usable", such as a startup log line or a
// status report.
func (s *Service) Configured() bool {
	return s != nil && s.registry.Configured()
}

// Registry exposes the registry for wiring that needs the clientsets directly
// (later stages build resource services on it).
func (s *Service) Registry() *Registry {
	if s == nil {
		return nil
	}
	return s.registry
}

// ListClusters returns the clusters the principal may use, redacted, and records
// one audit row.
//
// The audit row is written for denied calls too: "who tried to see which
// clusters" is exactly the record an operator needs, and a denial that leaves no
// trace is the gap this feature is meant to close. Audit failures are logged and
// never fail the request — the operation already happened.
func (s *Service) ListClusters(ctx context.Context, p Principal) ([]Info, error) {
	infos, err := s.listClusters(p)
	subject := AuditSubject{Operation: OperationListClusters}
	entry := AuditEntry(p, subject, err == nil, auditErrorSummary(err))
	s.saveAudit(ctx, entry)
	if err != nil {
		return nil, err
	}
	return infos, nil
}

func (s *Service) listClusters(p Principal) ([]Info, error) {
	if !p.Permission.Valid() || p.Permission == PermissionNone {
		// A principal with no Kubernetes permission gets a clear denial rather
		// than an empty list, so a caller can tell "not authorized" from "no
		// clusters configured".
		return nil, ErrPermissionDenied
	}
	if s == nil || s.registry == nil {
		// No registry at all is a wiring failure, not an empty deployment: the
		// composition root always installs one, so reaching here means the feature
		// was never attached. It still fails closed.
		return nil, ErrRegistryNotConfigured
	}
	// A registry with no clusters is the normal state of a fresh deployment. An
	// authorized caller gets an empty list rather than a failed precondition,
	// because "you have not added a cluster yet" is information the console needs
	// in order to show its empty state.
	infos := s.registry.ListVisible(p)
	if infos == nil {
		infos = []Info{}
	}
	return infos, nil
}

// saveAudit persists one entry with a bounded context, so a slow or unavailable
// audit collection cannot stall the request path.
func (s *Service) saveAudit(ctx context.Context, entry store.AuditLog) {
	if s == nil || s.audit == nil {
		return
	}
	if entry.OccurredAt.IsZero() {
		entry.OccurredAt = time.Now().UTC()
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := s.audit.SaveAuditLog(auditCtx, entry); err != nil {
		s.logger.Error("failed to save kubernetes audit log", "action", entry.Action, "error", err.Error())
	}
}

// auditErrorSummary returns the message an audit row should carry for err.
//
// The audit row's error field is persisted in MongoDB and rendered on the audit
// page, so it is held to the same rule as a response: only a controlled sentinel's
// text may appear. An unrecognised error is recorded as a fixed classification
// rather than its message, because that message could carry a request URL, a
// kubeconfig path or a response body.
//
// The order matters. A ConflictError's message is composed here from the sentinel
// plus the current version, both of which are safe, so it is handled before the
// generic sentinel walk.
func auditErrorSummary(err error) string {
	if err == nil {
		return ""
	}
	var conflict *ConflictError
	if errors.As(err, &conflict) {
		return conflict.Error()
	}
	for _, sentinel := range auditableSentinels {
		if errors.Is(err, sentinel) {
			return sentinel.Error()
		}
	}
	return "kubernetes operation failed"
}

// auditableSentinels are the errors whose text may be persisted verbatim.
//
// Every one is a constant with no interpolated value, which is what makes the
// guarantee structural: there is no code path that could build one of these strings
// from an upstream error.
var auditableSentinels = []error{
	ErrClusterIDRequired,
	ErrNamespaceRequired,
	ErrNamespaceNotApplicable,
	ErrClusterUnknown,
	ErrClusterDisabled,
	ErrRegistryNotConfigured,
	ErrPermissionDenied,
	ErrPermissionInvalid,
	ErrClusterIDInvalid,
	ErrClusterIDReserved,
	ErrAuthTypeInvalid,
	ErrAuthTypeConflict,
	ErrKubeconfigTooLarge,
	ErrKubeconfigUnsafe,
	ErrAPIServerInvalid,
	ErrTLSConfigConflict,
	ErrCACertInvalid,
	ErrClientCertInvalid,
	ErrKindUnsupported,
	ErrResourceNotFound,
	ErrContainerNotFound,
	ErrPodLogsUnavailable,
	ErrResourceVersionRequired,
	ErrResourceVersionConflict,
	ErrWriteKindUnsupported,
	ErrContainerNotInWorkload,
	ErrReplicasInvalid,
	ErrScaleDaemonSet,
	ErrIngressRouteInvalid,
	ErrWriteFieldUnchanged,
	ErrClusterAPIUnauthorized,
	ErrClusterAPIForbidden,
	ErrClusterAPIUnavailable,
	ErrClusterAPIRejected,
	ErrKubeconfigInvalid,
	ErrContextNotFound,
	ErrCredentialUnavailable,
	ErrClusterDuplicate,
}

// IsDenied reports whether err is an authorization or targeting failure. Callers
// map it to PermissionDenied or InvalidArgument respectively.
func IsDenied(err error) bool {
	return errors.Is(err, ErrPermissionDenied) ||
		errors.Is(err, ErrClusterUnknown) ||
		errors.Is(err, ErrClusterDisabled)
}
