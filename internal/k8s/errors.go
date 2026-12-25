package k8s

import "errors"

// The errors below are the only failure surface this package exposes. Every one
// of them is a sentinel so callers can map a precise code, and every wrapper
// adds nothing but the cluster id.
//
// Hard rule: a credential, a kubeconfig document or a host path must never
// appear in an error value. client-go's own errors break that rule (they embed
// the kubeconfig path, and sometimes the failing config content), so they are
// translated here and never wrapped or returned.
var (
	// ErrClusterIDRequired reports a request that omitted the explicit cluster
	// target. Every Kubernetes operation must name its cluster.
	ErrClusterIDRequired = errors.New("cluster_id is required")

	// ErrNamespaceRequired reports a namespace-scoped request without a
	// namespace.
	ErrNamespaceRequired = errors.New("namespace is required")

	// ErrClusterUnknown reports a cluster id the deployment does not configure.
	ErrClusterUnknown = errors.New("kubernetes cluster is not configured")

	// ErrClusterDisabled reports a configured cluster that is disabled or whose
	// credentials could not be loaded at startup. It fails closed: there is no
	// fallback to a default kubeconfig or to another cluster's credentials.
	ErrClusterDisabled = errors.New("kubernetes cluster is disabled")

	// ErrKubeconfigUnavailable reports a missing or unreadable credential
	// source. The underlying cause names a path and is deliberately dropped.
	ErrKubeconfigUnavailable = errors.New("kubernetes cluster kubeconfig is unavailable")

	// ErrKubeconfigInvalid reports a credential source that exists but cannot
	// produce a usable REST config.
	ErrKubeconfigInvalid = errors.New("kubernetes cluster kubeconfig is invalid")

	// ErrContextNotFound reports a kubeconfig context that is absent, or an
	// empty current context.
	ErrContextNotFound = errors.New("kubernetes kubeconfig context is not available")

	// ErrCredentialUnavailable reports an environment credential that the
	// deployment did not provide.
	ErrCredentialUnavailable = errors.New("kubernetes cluster credential is unavailable")

	// ErrPermissionDenied reports a caller without the required Kubernetes
	// permission, or one asking for a cluster outside its allowlist. It is also
	// returned for a cluster the caller may not see, so it never becomes an
	// existence oracle.
	ErrPermissionDenied = errors.New("kubernetes cluster access denied")

	// ErrClusterDuplicate reports two configured clusters claiming one id.
	// Ambiguous ownership of an id is a configuration error, not a cluster to
	// skip: whichever won would silently answer for the other.
	ErrClusterDuplicate = errors.New("kubernetes cluster id is duplicated")

	// ErrPermissionInvalid reports an unknown permission value.
	ErrPermissionInvalid = errors.New("kubernetes permission is invalid")
)
