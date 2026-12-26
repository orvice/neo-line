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

	// ErrClusterUnknown reports a cluster id that is not stored.
	ErrClusterUnknown = errors.New("kubernetes cluster is not configured")

	// ErrClusterDisabled reports a stored cluster that is disabled or whose
	// credentials could not be built. It fails closed: there is no fallback to a
	// default kubeconfig or to another cluster's credentials.
	ErrClusterDisabled = errors.New("kubernetes cluster is disabled")

	// ErrKubeconfigInvalid reports a credential source that exists but cannot
	// produce a usable REST config.
	ErrKubeconfigInvalid = errors.New("kubernetes cluster kubeconfig is invalid")

	// ErrContextNotFound reports a kubeconfig context that is absent, or an
	// empty current context.
	ErrContextNotFound = errors.New("kubernetes kubeconfig context is not available")

	// ErrCredentialUnavailable reports a cluster whose declared authentication
	// carries no credential at all.
	ErrCredentialUnavailable = errors.New("kubernetes cluster credential is unavailable")

	// ErrPermissionDenied reports a caller without the required Kubernetes
	// permission, or one asking for a cluster outside its allowlist. It is also
	// returned for a cluster the caller may not see, so it never becomes an
	// existence oracle.
	ErrPermissionDenied = errors.New("kubernetes cluster access denied")

	// ErrClusterDuplicate reports two stored clusters claiming one id.
	// Ambiguous ownership of an id is a configuration error, not a cluster to
	// skip: whichever won would silently answer for the other.
	ErrClusterDuplicate = errors.New("kubernetes cluster id is duplicated")

	// ErrPermissionInvalid reports an unknown permission value.
	ErrPermissionInvalid = errors.New("kubernetes permission is invalid")

	// ErrClusterIDInvalid reports a cluster id that is not a valid slug. The id
	// is a URL segment and a token allowlist entry, so its shape is a contract,
	// not a display choice.
	ErrClusterIDInvalid = errors.New("kubernetes cluster id is invalid")

	// ErrClusterIDReserved reports a well-formed id that collides with a value
	// the feature already assigns a meaning to: the EveryCluster wildcard and
	// the console's reserved route segment.
	ErrClusterIDReserved = errors.New("kubernetes cluster id is reserved")

	// ErrAuthTypeInvalid reports a cluster that declares no supported
	// authentication type.
	ErrAuthTypeInvalid = errors.New("kubernetes cluster auth_type is invalid")

	// ErrAuthTypeConflict reports credential fields belonging to a different
	// authentication type than the one declared. Mixing them would leave the
	// server guessing which identity to present.
	ErrAuthTypeConflict = errors.New("kubernetes cluster credential fields do not match its auth_type")

	// ErrKubeconfigTooLarge reports a kubeconfig document above the accepted
	// size. The limit bounds the work a single submitted document can cause.
	ErrKubeconfigTooLarge = errors.New("kubernetes kubeconfig is too large")

	// ErrKubeconfigUnsafe reports a kubeconfig that asks for something this
	// feature refuses on principle: an exec credential plugin, an auth-provider,
	// a token file, or a certificate/key referenced by local path. Each of them
	// would let a submitted document read the server's filesystem or run a
	// command on it, which is the local-file-inclusion and remote-code-execution
	// boundary this feature exists to hold.
	ErrKubeconfigUnsafe = errors.New("kubernetes kubeconfig uses a forbidden construct")

	// ErrAPIServerInvalid reports an API server URL that is not a plain
	// http/https endpoint, or one carrying userinfo.
	ErrAPIServerInvalid = errors.New("kubernetes api_server is invalid")

	// ErrTLSConfigConflict reports a cluster that both supplies a CA bundle and
	// asks to skip verification. The two are contradictory, and silently
	// preferring one would hide a mistake that weakens the connection.
	ErrTLSConfigConflict = errors.New("kubernetes tls configuration is contradictory")

	// ErrCACertInvalid reports a CA bundle that is neither PEM nor base64-encoded
	// PEM, or that contains no valid certificate.
	ErrCACertInvalid = errors.New("kubernetes ca_cert is invalid")

	// ErrClientCertInvalid reports a client certificate/key pair that cannot be
	// parsed or does not match.
	ErrClientCertInvalid = errors.New("kubernetes client certificate is invalid")
)
