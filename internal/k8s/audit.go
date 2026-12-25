package k8s

import (
	"strconv"
	"strings"

	"github.com/orvice/neo-line/internal/store"
)

// Audit resource types. They are constants so the console interceptor, the MCP
// tool wrapper and the tests cannot drift apart.
const (
	// ResourceTypeCluster classifies cluster listing.
	ResourceTypeCluster = "kubernetes_cluster"
)

// AuditMetadata keys. Every key written here is part of the operator-facing
// contract: the audit page renders them, and T3 relies on the before/after pair
// being present to describe a revertible change.
const (
	// MetadataClusterID names the target cluster. It is required for every
	// Kubernetes audit row, because a resource name alone is ambiguous across
	// clusters.
	MetadataClusterID = "cluster_id"
	// MetadataNamespace is the namespace for namespace-scoped operations.
	MetadataNamespace = "namespace"
	// MetadataResourceKind is the Kubernetes kind, e.g. "Deployment".
	MetadataResourceKind = "resource_kind"
	// MetadataResourceName is the object name within the namespace.
	MetadataResourceName = "resource_name"
	// MetadataOperation is the verb the caller requested.
	MetadataOperation = "operation"
	// MetadataPermission is the caller's Kubernetes permission at call time.
	MetadataPermission = "permission"
	// MetadataSource is "api" or "mcp".
	MetadataSource = "source"
	// MetadataBefore / MetadataAfter carry the sanitized field values a mutation
	// changed, so an operator can restore the previous state by hand.
	MetadataBefore = "before"
	MetadataAfter  = "after"
	// MetadataResult summarises the outcome beyond success/failure, e.g.
	// "accepted" versus "observed".
	MetadataResult = "result"
)

// AuditSubject describes one Kubernetes operation for the audit log. It is
// deliberately separate from the raw request: only fields listed here can ever
// reach the log, which is how "no credential, no kubeconfig path" is enforced
// structurally rather than by remembering to redact.
type AuditSubject struct {
	ClusterID    string
	Namespace    string
	ResourceKind string
	ResourceName string
	Operation    string
}

// Metadata renders the subject as audit metadata. Empty fields are omitted so a
// cluster-scoped row does not claim a namespace.
func (s AuditSubject) Metadata() map[string]string {
	out := make(map[string]string, 5)
	if v := strings.TrimSpace(s.ClusterID); v != "" {
		out[MetadataClusterID] = v
	}
	if v := strings.TrimSpace(s.Namespace); v != "" {
		out[MetadataNamespace] = v
	}
	if v := strings.TrimSpace(s.ResourceKind); v != "" {
		out[MetadataResourceKind] = v
	}
	if v := strings.TrimSpace(s.ResourceName); v != "" {
		out[MetadataResourceName] = v
	}
	if v := strings.TrimSpace(s.Operation); v != "" {
		out[MetadataOperation] = v
	}
	return out
}

// AuditEntry builds the audit row for a Kubernetes operation, filling the shared
// identity fields from the principal so the console and MCP entrypoints record
// the same actor and source vocabulary.
//
// The entry is assembled here — not by each entrypoint — so a new Kubernetes
// operation cannot accidentally omit the cluster or record a different actor
// notion than its sibling.
func AuditEntry(p Principal, subject AuditSubject, success bool, errSummary string) store.AuditLog {
	metadata := subject.Metadata()
	metadata[MetadataSource] = p.Source
	if p.Permission.Valid() {
		metadata[MetadataPermission] = string(p.Permission)
	}
	return store.AuditLog{
		Source:       p.Source,
		ActorID:      p.ActorID,
		ActorEmail:   p.ActorEmail,
		TokenPrefix:  p.TokenPrefix,
		Action:       subject.Operation,
		ResourceType: ResourceTypeCluster,
		ResourceID:   strings.TrimSpace(subject.ClusterID),
		Success:      success,
		Error:        errSummary,
		Metadata:     metadata,
	}
}

// MergeAuditMetadata overlays extra key/value pairs onto an entry's metadata,
// skipping empty values. Entrypoint-specific annotations (a tool name, a rollout
// observation) go through this so they cannot overwrite the structural fields
// with an empty string.
func MergeAuditMetadata(entry *store.AuditLog, extra map[string]string) {
	if entry == nil || len(extra) == 0 {
		return
	}
	if entry.Metadata == nil {
		entry.Metadata = make(map[string]string, len(extra))
	}
	for k, v := range extra {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			continue
		}
		entry.Metadata[k] = v
	}
}

// AuditBool formats a boolean for metadata, which is a string map.
func AuditBool(v bool) string { return strconv.FormatBool(v) }

// AuditInt formats an integer for metadata.
func AuditInt(v int64) string { return strconv.FormatInt(v, 10) }
