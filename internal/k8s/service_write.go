package k8s

import (
	"context"
	"fmt"
	"strings"
)

// Write operation names. They are the audit actions, shared by the console RPC and
// the MCP tool so one verb appears once in the audit log regardless of entrypoint.
const (
	OperationUpdateWorkloadImage = "update_workload_image"
	OperationScaleWorkload       = "scale_workload"
	OperationRestartWorkload     = "restart_workload"
	OperationUpdateIngress       = "update_ingress"
)

// WorkloadWriteOutcome is the full result of a workload write: what was accepted,
// what changed, and what the object looks like now.
type WorkloadWriteOutcome struct {
	// Accepted reports that the API server accepted the write.
	Accepted           bool
	ResourceVersion    string
	Generation         int64
	ObservedGeneration int64
	// Object is the object read back immediately after the write.
	Object Resource
	// Rollout is the workload progress at read-back time. It is what the object
	// looks like now, not a prediction.
	Rollout RolloutStatus
	// Changes lists the fields the write altered.
	Changes []FieldChange
}

// IngressWriteOutcome is the full result of an Ingress write.
type IngressWriteOutcome struct {
	Accepted        bool
	ResourceVersion string
	Generation      int64
	// Object is the Ingress read back, carrying the routing actually stored.
	Object  Resource
	Changes []FieldChange
}

// UpdateWorkloadImage sets one container's image, then reads the workload back.
func (s *Service) UpdateWorkloadImage(ctx context.Context, p Principal, in UpdateWorkloadImageInput) (WorkloadWriteOutcome, error) {
	outcome, err := s.doWorkloadWrite(ctx, p, OperationUpdateWorkloadImage, writeSubject(in.ClusterID, in.Namespace, in.Kind, in.Name), func(cluster *Cluster) (WorkloadWriteResult, error) {
		return UpdateWorkloadImage(ctx, cluster.Clientset(), in)
	})
	if err != nil {
		return WorkloadWriteOutcome{}, err
	}
	return outcome, nil
}

// ScaleWorkload sets a Deployment's or StatefulSet's replica count.
func (s *Service) ScaleWorkload(ctx context.Context, p Principal, in ScaleWorkloadInput) (WorkloadWriteOutcome, error) {
	outcome, err := s.doWorkloadWrite(ctx, p, OperationScaleWorkload, writeSubject(in.ClusterID, in.Namespace, in.Kind, in.Name), func(cluster *Cluster) (WorkloadWriteResult, error) {
		return ScaleWorkload(ctx, cluster.Clientset(), in)
	})
	if err != nil {
		return WorkloadWriteOutcome{}, err
	}
	return outcome, nil
}

// RestartWorkload triggers a rolling restart.
func (s *Service) RestartWorkload(ctx context.Context, p Principal, in RestartWorkloadInput) (WorkloadWriteOutcome, error) {
	outcome, err := s.doWorkloadWrite(ctx, p, OperationRestartWorkload, writeSubject(in.ClusterID, in.Namespace, in.Kind, in.Name), func(cluster *Cluster) (WorkloadWriteResult, error) {
		return RestartWorkload(ctx, cluster.Clientset(), in)
	})
	if err != nil {
		return WorkloadWriteOutcome{}, err
	}
	return outcome, nil
}

// UpdateIngress replaces an Ingress's routing and TLS references.
func (s *Service) UpdateIngress(ctx context.Context, p Principal, in UpdateIngressInput) (IngressWriteOutcome, error) {
	subject := writeSubject(in.ClusterID, in.Namespace, string(KindIngress), in.Name)

	// Authorization first, so a denied caller never reaches the cluster and the
	// audit row records the denial.
	cluster, err := s.registry.ResolveNamespace(p, in.ClusterID, in.Namespace, PermissionWrite)
	if err != nil {
		s.auditWrite(ctx, p, OperationUpdateIngress, subject, err, nil)
		return IngressWriteOutcome{}, err
	}

	result, err := UpdateIngress(ctx, cluster.Clientset(), in)
	s.auditWrite(ctx, p, OperationUpdateIngress, subject, err, result.Changes)
	if err != nil {
		return IngressWriteOutcome{}, err
	}
	return IngressWriteOutcome{
		Accepted:        result.Accepted,
		ResourceVersion: result.ResourceVersion,
		Generation:      result.Generation,
		Object:          result.Object,
		Changes:         result.Changes,
	}, nil
}

// doWorkloadWrite runs one workload mutation with the shared authorization and
// audit wrapper.
//
// Authorization happens before the cluster is touched, so a read-only principal
// produces a denial audit row and no request. The audit row is written for every
// outcome — success, conflict, bad parameter and denial — because "who tried to
// change what, and what happened" is the record an operator needs to recover.
func (s *Service) doWorkloadWrite(ctx context.Context, p Principal, operation string, subject AuditSubject, run func(*Cluster) (WorkloadWriteResult, error)) (WorkloadWriteOutcome, error) {
	cluster, err := s.registry.ResolveNamespace(p, subject.ClusterID, subject.Namespace, PermissionWrite)
	if err != nil {
		s.auditWrite(ctx, p, operation, subject, err, nil)
		return WorkloadWriteOutcome{}, err
	}

	result, err := run(cluster)
	s.auditWrite(ctx, p, operation, subject, err, result.Changes)
	if err != nil {
		return WorkloadWriteOutcome{}, err
	}
	return WorkloadWriteOutcome{
		Accepted:           result.Accepted,
		ResourceVersion:    result.ResourceVersion,
		Generation:         result.Generation,
		ObservedGeneration: result.ObservedGeneration,
		Object:             result.Object,
		Rollout:            result.Rollout,
		Changes:            result.Changes,
	}, nil
}

// writeSubject builds the audit subject for a write.
func writeSubject(clusterID, namespace, kind, name string) AuditSubject {
	return AuditSubject{
		ClusterID:    clusterID,
		Namespace:    namespace,
		ResourceKind: strings.TrimSpace(kind),
		ResourceName: name,
	}
}

// auditWrite records one write attempt.
//
// The before/after pair is rendered from the sanitized FieldChange values the
// response already carries, so the audit row can never hold more than a response
// does. It is written as one joined string per side because the audit metadata is
// a flat string map and a change set is small and ordered.
func (s *Service) auditWrite(ctx context.Context, p Principal, operation string, subject AuditSubject, err error, changes []FieldChange) {
	subject.Operation = operation
	entry := AuditEntry(p, subject, err == nil, auditErrorSummary(err))
	MergeAuditMetadata(&entry, changeMetadata(changes))
	if err != nil {
		MergeAuditMetadata(&entry, map[string]string{MetadataResult: "rejected"})
	} else {
		MergeAuditMetadata(&entry, map[string]string{MetadataResult: "accepted"})
	}
	s.saveAudit(ctx, entry)
}

// changeMetadata renders a change set into the before/after audit fields.
//
// Each field is rendered as "field=value" and joined, so an operator reading the
// row sees exactly which fields moved and to what. An empty change set produces no
// metadata rather than an empty claim.
func changeMetadata(changes []FieldChange) map[string]string {
	if len(changes) == 0 {
		return nil
	}
	before := make([]string, 0, len(changes))
	after := make([]string, 0, len(changes))
	for _, change := range changes {
		before = append(before, fmt.Sprintf("%s=%s", change.Field, change.Before))
		after = append(after, fmt.Sprintf("%s=%s", change.Field, change.After))
	}
	return map[string]string{
		MetadataBefore: strings.Join(before, "; "),
		MetadataAfter:  strings.Join(after, "; "),
	}
}
