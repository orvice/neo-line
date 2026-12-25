package k8s

import (
	"context"
	"fmt"
	"strings"
)

// Read operation names. They are the audit actions, shared by the console RPC and
// the MCP tool so both entrypoints appear as one operation per verb.
const (
	OperationListResources = "list_resources"
	OperationGetResource   = "get_resource"
	OperationListEvents    = "list_resource_events"
	OperationGetPodLogs    = "get_pod_logs"
)

// ListResourcesInput is one list request.
type ListResourcesInput struct {
	ClusterID string
	// Kind is the raw caller-supplied kind; it is parsed and validated here.
	Kind      string
	Namespace string
	PageSize  uint32
	PageToken string
}

// ListResources lists one kind in one cluster.
//
// Authorization, target validation and audit all happen here, so the Connect RPC
// and the MCP tool cannot diverge on who may read what.
func (s *Service) ListResources(ctx context.Context, p Principal, in ListResourcesInput) (Page[ResourceSummary], error) {
	kind, page, err := s.doListResources(ctx, p, in)
	s.auditRead(ctx, p, OperationListResources, AuditSubject{
		ClusterID:    in.ClusterID,
		Namespace:    in.Namespace,
		ResourceKind: string(kind),
		Operation:    OperationListResources,
	}, err, nil)
	if err != nil {
		return Page[ResourceSummary]{}, err
	}
	return page, nil
}

func (s *Service) doListResources(ctx context.Context, p Principal, in ListResourcesInput) (Kind, Page[ResourceSummary], error) {
	kind, cluster, err := s.resolveRead(p, in.ClusterID, in.Kind, in.Namespace)
	if err != nil {
		return "", Page[ResourceSummary]{}, err
	}
	page, err := ListResources(ctx, cluster.Clientset(), kind, in.Namespace, in.PageSize, in.PageToken)
	if err != nil {
		return kind, Page[ResourceSummary]{}, translateClientError(err)
	}
	return kind, page, nil
}

// GetResourceInput is one detail request.
type GetResourceInput struct {
	ClusterID string
	Kind      string
	Namespace string
	Name      string
}

// GetResource returns one resource's detail, including related pods for a
// workload.
func (s *Service) GetResource(ctx context.Context, p Principal, in GetResourceInput) (Resource, error) {
	kind, resource, err := s.doGetResource(ctx, p, in)
	s.auditRead(ctx, p, OperationGetResource, AuditSubject{
		ClusterID:    in.ClusterID,
		Namespace:    in.Namespace,
		ResourceKind: string(kind),
		ResourceName: in.Name,
		Operation:    OperationGetResource,
	}, err, resourceAuditMetadata(resource))
	if err != nil {
		return Resource{}, err
	}
	return resource, nil
}

func (s *Service) doGetResource(ctx context.Context, p Principal, in GetResourceInput) (Kind, Resource, error) {
	kind, cluster, err := s.resolveRead(p, in.ClusterID, in.Kind, in.Namespace)
	if err != nil {
		return "", Resource{}, err
	}
	if strings.TrimSpace(in.Name) == "" {
		return kind, Resource{}, fmt.Errorf("%w: name is required", ErrResourceNotFound)
	}
	resource, err := GetResource(ctx, cluster.Clientset(), kind, in.Namespace, in.Name)
	if err != nil {
		return kind, Resource{}, translateClientError(err)
	}
	return kind, resource, nil
}

// ListEventsInput is one events request.
type ListEventsInput struct {
	ClusterID string
	Kind      string
	Namespace string
	Name      string
	UID       string
	PageSize  uint32
	PageToken string
}

// ListResourceEvents returns the events associated with one resource.
func (s *Service) ListResourceEvents(ctx context.Context, p Principal, in ListEventsInput) (Page[Event], error) {
	kind, page, err := s.doListEvents(ctx, p, in)
	s.auditRead(ctx, p, OperationListEvents, AuditSubject{
		ClusterID:    in.ClusterID,
		Namespace:    in.Namespace,
		ResourceKind: string(kind),
		ResourceName: in.Name,
		Operation:    OperationListEvents,
	}, err, nil)
	if err != nil {
		return Page[Event]{}, err
	}
	return page, nil
}

func (s *Service) doListEvents(ctx context.Context, p Principal, in ListEventsInput) (Kind, Page[Event], error) {
	// A cluster-scoped resource has no namespace of its own, so the events search
	// is cluster-wide. Requiring a namespace here would be wrong, and accepting
	// one would silently narrow the search.
	namespace := in.Namespace
	kind, cluster, err := s.resolveReadAllowClusterScopedNamespace(p, in.ClusterID, in.Kind, namespace)
	if err != nil {
		return "", Page[Event]{}, err
	}
	if strings.TrimSpace(in.Name) == "" {
		return kind, Page[Event]{}, fmt.Errorf("%w: name is required", ErrResourceNotFound)
	}
	page, err := ListResourceEvents(ctx, cluster.Clientset(), kind, namespace, in.Name, in.UID, in.PageSize, in.PageToken)
	if err != nil {
		return kind, Page[Event]{}, translateClientError(err)
	}
	return kind, page, nil
}

// PodLogsInput is one pod log request.
type PodLogsInput struct {
	ClusterID    string
	Namespace    string
	PodName      string
	Container    string
	Previous     bool
	TailLines    uint32
	SinceSeconds int64
}

// GetPodLogs reads one container's log, current or previous run.
func (s *Service) GetPodLogs(ctx context.Context, p Principal, in PodLogsInput) (PodLogs, error) {
	logs, err := s.doGetPodLogs(ctx, p, in)
	subject := AuditSubject{
		ClusterID:    in.ClusterID,
		Namespace:    in.Namespace,
		ResourceKind: string(KindPod),
		ResourceName: in.PodName,
		Operation:    OperationGetPodLogs,
	}
	// The container name and which run was read are the security-relevant part of
	// a log read: they say exactly what data left the cluster. Neither is a
	// credential, so both are safe to record.
	extra := map[string]string{
		"container": in.Container,
		"previous":  AuditBool(in.Previous),
	}
	if err == nil {
		extra["bytes"] = AuditInt(logs.ByteSize)
		extra["truncated"] = AuditBool(logs.Truncated)
	}
	s.auditRead(ctx, p, OperationGetPodLogs, subject, err, extra)
	if err != nil {
		return PodLogs{}, err
	}
	return logs, nil
}

func (s *Service) doGetPodLogs(ctx context.Context, p Principal, in PodLogsInput) (PodLogs, error) {
	if _, err := ParseKind(string(KindPod)); err != nil {
		return PodLogs{}, err
	}
	cluster, err := s.registry.ResolveNamespace(p, in.ClusterID, in.Namespace, PermissionRead)
	if err != nil {
		return PodLogs{}, err
	}
	logs, err := GetPodLogs(ctx, cluster.Clientset(), PodLogRequest{
		Namespace:    in.Namespace,
		PodName:      in.PodName,
		Container:    in.Container,
		Previous:     in.Previous,
		TailLines:    in.TailLines,
		SinceSeconds: in.SinceSeconds,
	})
	if err != nil {
		return PodLogs{}, translateClientError(err)
	}
	return logs, nil
}

// resolveRead validates the kind, the cluster target and the namespace, then
// returns the ready cluster.
//
// The order matters for the error a caller sees: an unsupported kind is a request
// mistake (InvalidArgument) and is reported before the cluster check, while a
// cluster outside the caller's allowlist must not reveal whether it exists.
func (s *Service) resolveRead(p Principal, clusterID, rawKind, namespace string) (Kind, *Cluster, error) {
	kind, err := ParseKind(rawKind)
	if err != nil {
		return "", nil, err
	}
	if kind.Namespaced() {
		cluster, err := s.registry.ResolveNamespace(p, clusterID, namespace, PermissionRead)
		if err != nil {
			return kind, nil, err
		}
		return kind, cluster, nil
	}
	// A cluster-scoped kind must not carry a namespace: silently ignoring one
	// would let a caller believe its read was narrowed to a namespace.
	if strings.TrimSpace(namespace) != "" {
		return kind, nil, fmt.Errorf("%w: %s is cluster-scoped; namespace must be empty", ErrNamespaceNotApplicable, kind)
	}
	cluster, err := s.registry.Resolve(p, clusterID, PermissionRead)
	if err != nil {
		return kind, nil, err
	}
	return kind, cluster, nil
}

// resolveReadAllowClusterScopedNamespace is resolveRead but tolerates a namespace
// for a cluster-scoped kind, because an events lookup may legitimately be
// narrowed to one namespace even when the object itself is cluster-scoped.
func (s *Service) resolveReadAllowClusterScopedNamespace(p Principal, clusterID, rawKind, namespace string) (Kind, *Cluster, error) {
	kind, err := ParseKind(rawKind)
	if err != nil {
		return "", nil, err
	}
	if kind.Namespaced() {
		cluster, err := s.registry.ResolveNamespace(p, clusterID, namespace, PermissionRead)
		if err != nil {
			return kind, nil, err
		}
		return kind, cluster, nil
	}
	cluster, err := s.registry.Resolve(p, clusterID, PermissionRead)
	if err != nil {
		return kind, nil, err
	}
	return kind, cluster, nil
}

// ErrNamespaceNotApplicable reports a namespace supplied for a cluster-scoped
// kind.
var ErrNamespaceNotApplicable = fmt.Errorf("namespace does not apply to a cluster-scoped resource kind")

// auditRead writes the audit row for a read operation.
func (s *Service) auditRead(ctx context.Context, p Principal, operation string, subject AuditSubject, err error, extra map[string]string) {
	subject.Operation = operation
	entry := AuditEntry(p, subject, err == nil, auditErrorSummary(err))
	MergeAuditMetadata(&entry, extra)
	s.saveAudit(ctx, entry)
}

// resourceAuditMetadata records what a detail read resolved to, so an audit row
// shows that a workload drill-down found pods rather than only that it succeeded.
func resourceAuditMetadata(resource Resource) map[string]string {
	if resource.Summary.Kind == "" {
		return nil
	}
	meta := map[string]string{}
	if resource.Summary.UID != "" {
		meta["resource_uid"] = resource.Summary.UID
	}
	if len(resource.RelatedPods) > 0 {
		meta["related_pods"] = AuditInt(int64(len(resource.RelatedPods)))
	}
	return meta
}

// translateClientError maps client-go errors onto this package's sentinels.
//
// client-go's own errors can embed an object body for a validation failure, so
// they are translated rather than returned. The mapping is intentionally coarse:
// callers only need "not found" versus "everything else".
func translateClientError(err error) error {
	if err == nil {
		return nil
	}
	if isNotFound(err) {
		return fmt.Errorf("%w: %s", ErrResourceNotFound, sanitizeAPIMessage(err.Error()))
	}
	return err
}
