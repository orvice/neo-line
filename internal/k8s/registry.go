package k8s

import (
	"encoding/base64"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"sort"
	"strings"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Cluster is one loaded cluster connection. Its credential material lives only
// in the private restConfig and the clientset built from it; neither is exposed
// by value or by formatting.
type Cluster struct {
	id      string
	name    string
	enabled bool
	// server is the API server with userinfo, path, query and fragment removed,
	// so it is safe to show to an operator.
	server     string
	restConfig *rest.Config
	clientset  kubernetes.Interface
}

// ID returns the cluster's stable identifier.
func (c *Cluster) ID() string { return c.id }

// Name returns the operator-facing display name.
func (c *Cluster) Name() string { return c.name }

// ServerHost returns the display form of the API server: scheme and host only.
// It never contains userinfo, a path, a query or a fragment, so it cannot carry
// a credential embedded in the URL.
func (c *Cluster) ServerHost() string { return c.server }

// Clientset returns the Kubernetes client for this cluster. Each cluster has its
// own, built from its own REST config, so a request for one cluster can never
// be served with another cluster's endpoint or credentials.
func (c *Cluster) Clientset() kubernetes.Interface { return c.clientset }

// RESTConfig returns the cluster's REST config for callers that need a client
// kind the clientset does not expose. The returned value carries credentials:
// callers must not format it or copy it into a response.
func (c *Cluster) RESTConfig() *rest.Config { return c.restConfig }

// Info is the redacted summary of a cluster returned to clients.
type Info struct {
	ID         string
	Name       string
	ServerHost string
}

func (c *Cluster) info() Info {
	return Info{ID: c.id, Name: c.name, ServerHost: c.server}
}

// Registry holds every configured cluster, keyed by id. A cluster whose
// credentials failed to load stays in the registry as unavailable: requests
// against it fail closed with the recorded sentinel instead of falling back to a
// default kubeconfig or to another cluster.
type Registry struct {
	order    []string
	clusters map[string]*Cluster
	// failures holds the sentinel for a cluster whose credentials could not be
	// loaded. It is a sentinel, never the client-go error, which embeds paths.
	failures map[string]error
}

// Option customises loading.
type Option func(*loadOptions)

type loadOptions struct {
	logger *slog.Logger
}

// WithLogger sets where per-cluster load failures are reported. The logger only
// ever receives the cluster id and a sentinel message — never a path or a
// credential.
func WithLogger(logger *slog.Logger) Option {
	return func(o *loadOptions) { o.logger = logger }
}

// Load builds a registry from configuration. Structural problems (a missing id,
// a duplicate id, a cluster declaring two credential sources) are returned as an
// error: the deployment's configuration is wrong and starting with an ambiguous
// cluster would be unsafe.
//
// A cluster that is merely unusable — a disabled cluster, a missing kubeconfig
// file, an unresolvable environment credential — is not an error. It is recorded
// as unavailable so the rest of the service keeps running and requests against
// that cluster fail closed. This mirrors how the other optional capabilities in
// this codebase behave: an unconfigured feature is absent, not fatal.
func Load(cfg KubernetesConfig, opts ...Option) (*Registry, error) {
	o := loadOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	reg := &Registry{
		clusters: make(map[string]*Cluster, len(cfg.Clusters)),
		failures: make(map[string]error, len(cfg.Clusters)),
	}
	for _, clusterCfg := range cfg.Clusters {
		id := strings.TrimSpace(clusterCfg.ID)
		cluster := &Cluster{
			id:      id,
			name:    clusterCfg.DisplayName(),
			enabled: clusterCfg.IsEnabled(),
		}
		reg.order = append(reg.order, id)
		reg.clusters[id] = cluster

		if !cluster.enabled {
			reg.failures[id] = ErrClusterDisabled
			continue
		}
		if err := cluster.connect(clusterCfg); err != nil {
			// Only the sentinel is kept and logged: the underlying client-go
			// error embeds the kubeconfig path and is dropped here for good.
			reg.failures[id] = err
			if o.logger != nil {
				o.logger.Warn("kubernetes cluster unavailable", "cluster_id", id, "reason", err.Error())
			}
			continue
		}
		if o.logger != nil {
			o.logger.Info("kubernetes cluster ready", "cluster_id", id)
		}
	}
	return reg, nil
}

// connect loads exactly the credential source the cluster declares and builds
// that cluster's own REST config and clientset.
func (c *Cluster) connect(cfg ClusterConfig) error {
	src, err := cfg.source()
	if err != nil {
		return err
	}
	restConfig, err := restConfigFor(cfg, src)
	if err != nil {
		return err
	}
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return ErrKubeconfigInvalid
	}
	c.restConfig = restConfig
	c.clientset = clientset
	c.server = displayServer(restConfig.Host)
	return nil
}

// restConfigFor builds one cluster's REST config from its declared source.
//
// Every branch reads only what the cluster itself declares. There is no branch
// that consults KUBECONFIG or ~/.kube/config, which is what guarantees a
// misconfigured cluster fails closed instead of silently borrowing the host's or
// a neighbouring cluster's credentials.
func restConfigFor(cfg ClusterConfig, src credentialSource) (*rest.Config, error) {
	switch src {
	case sourceKubeconfig:
		raw, err := os.ReadFile(cfg.KubeconfigPath)
		if err != nil {
			return nil, ErrKubeconfigUnavailable
		}
		return restConfigFromKubeconfigBytes(raw, cfg.KubeconfigContext)
	case sourceEnv:
		raw := os.Getenv(strings.TrimSpace(cfg.KubeconfigEnv))
		if strings.TrimSpace(raw) == "" {
			return nil, ErrCredentialUnavailable
		}
		return restConfigFromKubeconfigBytes([]byte(raw), cfg.KubeconfigContext)
	case sourceParts:
		return restConfigFromParts(cfg)
	default:
		return nil, ErrKubeconfigUnavailable
	}
}

// restConfigFromKubeconfigBytes parses a kubeconfig document and resolves the
// requested context inside it.
func restConfigFromKubeconfigBytes(raw []byte, contextName string) (*rest.Config, error) {
	apiConfig, err := clientcmd.Load(raw)
	if err != nil {
		return nil, ErrKubeconfigInvalid
	}
	contextName = strings.TrimSpace(contextName)
	if contextName == "" {
		// Falling back to an empty context would produce a client with no
		// authentication, so an absent current-context is an error.
		contextName = apiConfig.CurrentContext
		if contextName == "" {
			return nil, ErrContextNotFound
		}
	}
	if _, ok := apiConfig.Contexts[contextName]; !ok {
		return nil, ErrContextNotFound
	}

	// A DirectClientConfig built from the parsed document has no loading rules at
	// all, so it can only ever see this one document. configAccess is nil, which
	// also disables auth-provider persistence.
	clientConfig := clientcmd.NewNonInteractiveClientConfig(*apiConfig, contextName, &clientcmd.ConfigOverrides{}, nil)
	restConfig, err := clientConfig.ClientConfig()
	if err != nil {
		return nil, ErrKubeconfigInvalid
	}
	if err := checkUsable(restConfig); err != nil {
		return nil, err
	}
	return restConfig, nil
}

// restConfigFromParts assembles a REST config from individually supplied pieces.
func restConfigFromParts(cfg ClusterConfig) (*rest.Config, error) {
	server := strings.TrimSpace(cfg.APIServer)
	if server == "" {
		return nil, ErrKubeconfigInvalid
	}
	parsed, err := url.Parse(server)
	if err != nil || parsed.Host == "" {
		return nil, ErrKubeconfigInvalid
	}
	if parsed.User != nil {
		// Credentials in the URL would end up in errors and audit records.
		return nil, ErrKubeconfigInvalid
	}

	restConfig := &rest.Config{Host: server}

	tokenEnv := strings.TrimSpace(cfg.BearerTokenEnv)
	if tokenEnv == "" {
		return nil, ErrCredentialUnavailable
	}
	token := strings.TrimSpace(os.Getenv(tokenEnv))
	if token == "" {
		return nil, ErrCredentialUnavailable
	}
	restConfig.BearerToken = token

	switch {
	case strings.TrimSpace(cfg.CACertData) != "":
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(cfg.CACertData))
		if err != nil {
			return nil, ErrKubeconfigInvalid
		}
		restConfig.TLSClientConfig.CAData = decoded
	case strings.TrimSpace(cfg.CACertEnv) != "":
		raw := strings.TrimSpace(os.Getenv(strings.TrimSpace(cfg.CACertEnv)))
		if raw == "" {
			return nil, ErrCredentialUnavailable
		}
		decoded, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			return nil, ErrKubeconfigInvalid
		}
		restConfig.TLSClientConfig.CAData = decoded
	case strings.TrimSpace(cfg.CACertPath) != "":
		pem, err := os.ReadFile(cfg.CACertPath)
		if err != nil {
			return nil, ErrKubeconfigUnavailable
		}
		restConfig.TLSClientConfig.CAData = pem
	}

	if err := checkUsable(restConfig); err != nil {
		return nil, err
	}
	return restConfig, nil
}

// checkUsable rejects a REST config that could not authenticate or that has no
// endpoint. An unauthenticated client is refused rather than allowed to try:
// some clusters accept anonymous requests, and silently succeeding that way is
// exactly the "missing credential" case this feature must fail closed on.
func checkUsable(cfg *rest.Config) error {
	if cfg == nil || strings.TrimSpace(cfg.Host) == "" {
		return ErrKubeconfigInvalid
	}
	hasAuth := cfg.BearerToken != "" ||
		cfg.BearerTokenFile != "" ||
		cfg.Username != "" ||
		len(cfg.CertData) > 0 ||
		cfg.CertFile != "" ||
		cfg.ExecProvider != nil ||
		cfg.AuthProvider != nil
	if !hasAuth {
		return ErrCredentialUnavailable
	}
	return nil
}

// displayServer reduces an API server URL to scheme://host, dropping userinfo,
// path, query and fragment so a credential or internal path cannot ride along
// into a response, log line or audit row.
func displayServer(host string) string {
	parsed, err := url.Parse(strings.TrimSpace(host))
	if err != nil || parsed.Host == "" {
		return ""
	}
	out := url.URL{Scheme: parsed.Scheme, Host: parsed.Host}
	return out.String()
}

// ErrRegistryNotConfigured is returned by accessors on a nil registry.
//
// It is a standalone sentinel rather than a wrapper around ErrClusterDisabled:
// "the feature is off" and "this cluster is off" map to different status codes,
// and a wrapped error would match the per-cluster branch first and be reported as
// a permission problem.
var ErrRegistryNotConfigured = errors.New("kubernetes is not configured")

// Get returns the cluster for id, or the sentinel explaining why it cannot be
// used. A disabled or unusable cluster reports its own sentinel, never a
// neighbour's credentials.
func (r *Registry) Get(id string) (*Cluster, error) {
	if r == nil {
		return nil, ErrRegistryNotConfigured
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, ErrClusterIDRequired
	}
	cluster, ok := r.clusters[id]
	if !ok {
		return nil, ErrClusterUnknown
	}
	if err, failed := r.failures[id]; failed {
		return nil, err
	}
	return cluster, nil
}

// Has reports whether id is configured, regardless of whether it is usable.
func (r *Registry) Has(id string) bool {
	if r == nil {
		return false
	}
	_, ok := r.clusters[strings.TrimSpace(id)]
	return ok
}

// Configured reports whether any cluster is configured at all. Callers use it to
// decide whether to mount the Kubernetes surface, the same way the SSH and
// CloudSigma features are mounted only when configured.
func (r *Registry) Configured() bool {
	return r != nil && len(r.clusters) > 0
}

// Len returns the number of configured clusters, enabled or not.
func (r *Registry) Len() int {
	if r == nil {
		return 0
	}
	return len(r.clusters)
}

// All returns every configured cluster in configuration order. It is for
// internal wiring and tests; responses must go through ListVisible, which
// applies the caller's allowlist.
func (r *Registry) All() []*Cluster {
	if r == nil {
		return nil
	}
	out := make([]*Cluster, 0, len(r.clusters))
	for _, id := range r.order {
		out = append(out, r.clusters[id])
	}
	return out
}

// ListVisible returns the redacted summaries of the clusters this principal may
// use, sorted by display name then id so the response is stable.
//
// Filtering is by the caller's allowlist, and an unusable cluster is omitted:
// advertising a cluster that would then fail is worse than not listing it. The
// summaries carry no credential and no kubeconfig path.
func (r *Registry) ListVisible(p Principal) []Info {
	if r == nil {
		return nil
	}
	out := make([]Info, 0, len(r.clusters))
	for _, id := range r.order {
		if _, failed := r.failures[id]; failed {
			continue
		}
		if !p.AllowsCluster(id) {
			continue
		}
		out = append(out, r.clusters[id].info())
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Resolve authorizes the caller for clusterID at the required permission and
// returns the ready cluster. It is the single entrypoint every Kubernetes
// operation in this feature goes through, so the console and MCP cannot diverge
// on who may reach which cluster.
func (r *Registry) Resolve(p Principal, clusterID string, want Permission) (*Cluster, error) {
	if err := p.Authorize(clusterID, want); err != nil {
		return nil, err
	}
	return r.Get(clusterID)
}

// ResolveNamespace additionally enforces that a namespace-scoped operation names
// a namespace. It is separate from Resolve because cluster-scoped resources
// (nodes, for example) must not be forced to invent one.
func (r *Registry) ResolveNamespace(p Principal, clusterID, namespace string, want Permission) (*Cluster, error) {
	cluster, err := r.Resolve(p, clusterID, want)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(namespace) == "" {
		return nil, ErrNamespaceRequired
	}
	return cluster, nil
}
