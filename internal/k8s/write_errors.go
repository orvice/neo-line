package k8s

import (
	"errors"
	"fmt"
)

// Write-path sentinels.
//
// These are separate from the read sentinels because a write's failure tells the
// caller something different: a read that finds nothing is a 404, while a write
// refused for a stale version is a conflict the caller must resolve by re-reading.
// Conflating them would either hide a conflict or make a missing object look like
// a race.
var (
	// ErrWriteKindUnsupported reports a write against a kind this feature does not
	// mutate. Reads cover ten kinds; writes cover four, and the difference is
	// deliberate rather than an omission.
	ErrWriteKindUnsupported = errors.New("kubernetes kind does not support this write")

	// ErrResourceVersionRequired reports a write that omitted resource_version.
	// It is required for every write: a blind write is exactly the silent
	// overwrite this feature must not allow.
	ErrResourceVersionRequired = errors.New("resource_version is required for a kubernetes write")

	// ErrResourceVersionConflict reports a write whose resource_version no longer
	// matches the stored object, or that the API server rejected with 409.
	//
	// The wrapped detail carries the object's current version so a caller can
	// re-read and retry deliberately. Nothing is ever retried automatically.
	ErrResourceVersionConflict = errors.New("kubernetes resource_version conflict")

	// ErrContainerNotInWorkload reports an image update naming a container the
	// workload's pod template does not declare.
	ErrContainerNotInWorkload = errors.New("kubernetes container not found in workload")

	// ErrReplicasInvalid reports a replica count outside the accepted range.
	ErrReplicasInvalid = errors.New("kubernetes replicas value is invalid")

	// ErrScaleDaemonSet reports an attempt to scale a DaemonSet, whose replica
	// count is derived from the node count.
	ErrScaleDaemonSet = errors.New("daemonset replicas are managed by the node count and cannot be scaled")

	// ErrIngressRouteInvalid reports a route that would be rejected by the API
	// server, caught here so the error names the offending field.
	ErrIngressRouteInvalid = errors.New("kubernetes ingress route is invalid")

	// ErrWriteFieldUnchanged reports a write whose requested value already equals
	// the stored value. It is refused rather than sent, so an audit row never
	// claims a change that did not happen and a rollout is never triggered for
	// nothing.
	ErrWriteFieldUnchanged = errors.New("kubernetes write would not change the resource")
)

// Replica limits. A negative count is meaningless and an enormous one would ask
// the scheduler for capacity that cannot exist; both are rejected before the
// request leaves this process.
const (
	// MinReplicas is the smallest accepted replica count.
	MinReplicas int32 = 0
	// MaxReplicas bounds a scale request. It is a guard against a typo turning
	// into thousands of pending pods, not a capacity statement.
	MaxReplicas int32 = 1000
)

// ConflictError is a resource_version conflict with the object's current version
// attached.
//
// It wraps ErrResourceVersionConflict so a caller can test with errors.Is, and it
// carries CurrentVersion so the response can tell an operator what to re-read.
// It deliberately carries no object body: the caller should re-read through the
// normal read path, which applies the annotation filter and audit.
type ConflictError struct {
	// CurrentVersion is the object's resource_version at the time the conflict was
	// detected. Empty when the API server did not report one.
	CurrentVersion string
	// Reason is a short, credential-free explanation.
	Reason string
}

// Error implements error.
func (e *ConflictError) Error() string {
	if e == nil {
		return ErrResourceVersionConflict.Error()
	}
	if e.CurrentVersion != "" {
		return fmt.Sprintf("%s: the resource is now at resource_version %q; re-read it and retry with that version", ErrResourceVersionConflict.Error(), e.CurrentVersion)
	}
	return ErrResourceVersionConflict.Error() + ": " + e.Reason
}

// Unwrap exposes the sentinel for errors.Is.
func (e *ConflictError) Unwrap() error { return ErrResourceVersionConflict }

// Upstream runtime sentinels.
//
// A cluster's API server can fail for reasons that have nothing to do with the
// request: expired credentials, a revoked service account, a network partition, a
// TLS handshake failure. client-go reports those as errors that embed the request
// URL, the kubeconfig path, a token file path or the response body.
//
// ADR-0008 forbids any of that reaching a response, a log line or an audit row, so
// every runtime failure is collapsed onto one of the four sentinels below. They
// describe the class of failure an operator can act on and carry no detail from the
// underlying error.
//
// The distinction matters for diagnosis: "your credential is not accepted" is a
// different fix from "the cluster is unreachable", and neither requires leaking the
// original message.
var (
	// ErrClusterAPIUnauthorized reports that the cluster rejected the configured
	// credential. The operator must fix the deployment's kubeconfig or token.
	ErrClusterAPIUnauthorized = errors.New("kubernetes cluster rejected the configured credential")

	// ErrClusterAPIForbidden reports that the credential is valid but the
	// Kubernetes RBAC of the cluster does not permit this operation.
	ErrClusterAPIForbidden = errors.New("kubernetes cluster denied this operation for the configured credential")

	// ErrClusterAPIUnavailable reports that the cluster could not be reached or did
	// not answer usefully: a network failure, a TLS failure, a timeout, or a
	// server-side error.
	ErrClusterAPIUnavailable = errors.New("kubernetes cluster is unavailable")

	// ErrClusterAPIRejected reports that the cluster refused the request as
	// invalid. It is the catch-all for a 4xx that is not an authentication,
	// authorization or conflict failure.
	ErrClusterAPIRejected = errors.New("kubernetes cluster rejected the request")
)
