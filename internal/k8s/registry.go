package k8s

import (
	"errors"
	"log/slog"
	"sort"
	"strings"
	"sync"

	"github.com/orvice/neo-line/internal/store"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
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
// It never contains userinfo, a path, a query or a fragment, so it cannot carry a
// credential embedded in the URL.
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
// credentials failed to build stays in the registry as unavailable: requests
// against it fail closed with the recorded sentinel instead of falling back to a
// default kubeconfig or to another cluster.
//
// It is safe for concurrent use. The console hot-reloads it whenever a cluster is
// created, edited, rotated, enabled, disabled or deleted, while request handlers
// read it on every call, so the map and the order slice are guarded by one
// RWMutex. Reads take the read lock and return already-built values: a *Cluster's
// own fields are immutable after construction, so a handler that resolved a
// cluster can keep using it even if a reload replaces it mid-request. That
// replacement is the desired behaviour — an in-flight request finishes against
// the connection it authorized, and the next one sees the new credentials.
type Registry struct {
	mu    sync.RWMutex
	order []string
	// clusters holds every configured cluster, enabled or not.
	clusters map[string]*Cluster
	// failures holds the sentinel for a cluster that could not be built. It is a
	// sentinel, never the client-go error, which embeds paths.
	failures map[string]error
	// servers holds each cluster's redacted server host even when the cluster
	// could not be built, so an operator can still see where a broken connection
	// points.
	servers map[string]string
	// logger reports per-cluster load outcomes. It is written once at
	// construction and never mutated, so reading it without the lock is safe.
	logger *slog.Logger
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

func newLoadOptions(opts []Option) loadOptions {
	var o loadOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return o
}

// NewRegistry returns an empty, usable registry.
//
// An empty registry is not "unconfigured": it is a deployment that has not added
// a cluster yet, which is the normal state right after the migration from static
// configuration. Service.ListClusters reports an empty list for it rather than a
// failed precondition, so an administrator can add the first cluster from the
// console.
func NewRegistry(opts ...Option) *Registry {
	o := newLoadOptions(opts)
	reg := &Registry{
		clusters: map[string]*Cluster{},
		failures: map[string]error{},
		servers:  map[string]string{},
	}
	reg.logger = o.logger
	return reg
}

// LoadRecords builds a registry from stored cluster records.
//
// Structural problems that make an individual record unusable (a disabled
// cluster, an invalid id, a credential that will not build) are recorded per
// cluster so the rest of the deployment keeps working and requests against that
// cluster fail closed. They are not returned as an error: a single damaged
// document in the database must not stop the service from starting, and the
// operator fixes it from the console rather than by editing a file.
//
// A duplicate id across records cannot happen through the store (the unique index
// forbids it), but it is still detected: the first record wins and the second is
// reported as unavailable rather than silently replacing a live connection.
func LoadRecords(records []store.KubernetesCluster, opts ...Option) *Registry {
	o := newLoadOptions(opts)
	reg := NewRegistry(opts...)
	seen := make(map[string]struct{}, len(records))
	for _, record := range records {
		id := strings.TrimSpace(record.ID)
		if id == "" {
			if o.logger != nil {
				o.logger.Warn("kubernetes cluster record has no id", "reason", ErrClusterIDRequired.Error())
			}
			continue
		}
		if _, dup := seen[id]; dup {
			reg.mu.Lock()
			reg.failures[id] = ErrClusterDuplicate
			reg.mu.Unlock()
			if o.logger != nil {
				o.logger.Warn("kubernetes cluster id is duplicated", "cluster_id", id, "reason", ErrClusterDuplicate.Error())
			}
			continue
		}
		seen[id] = struct{}{}
		reg.upsertRecord(record, o.logger)
	}
	return reg
}

// logger is kept on the registry so a hot upsert can report its outcome the same
// way a load does.

// Upsert adds or replaces one cluster from a stored record and returns the
// sentinel that now describes it (nil when it is usable).
//
// It is the hot-reload primitive: the cluster manager calls it after every write,
// so the console and MCP see a new cluster, a rotated credential, a toggled
// enabled flag or a renamed cluster immediately, without a restart. The returned
// error is the cluster's availability, not a failure of the upsert: a record that
// cannot be built is still stored in the registry as unavailable, which is what
// makes the list page able to show why.
func (r *Registry) Upsert(record store.KubernetesCluster) error {
	if r == nil {
		return ErrRegistryNotConfigured
	}
	return r.upsertRecord(record, r.logger)
}

// upsertRecord does the work of Upsert without a second lock acquisition.
func (r *Registry) upsertRecord(record store.KubernetesCluster, logger *slog.Logger) error {
	id := strings.TrimSpace(record.ID)
	if id == "" {
		return ErrClusterIDRequired
	}
	spec := SpecFromRecord(record)
	spec.ID = id

	cluster := &Cluster{
		id:      id,
		name:    spec.DisplayName(),
		enabled: record.Enabled,
		server:  displayServer(record.ServerHost),
	}

	var failure error
	switch {
	case !record.Enabled:
		failure = ErrClusterDisabled
	default:
		restConfig, err := BuildRESTConfig(spec)
		if err != nil {
			failure = err
			break
		}
		clientset, err := kubernetes.NewForConfig(restConfig)
		if err != nil {
			// NewForConfig's error can embed config fields, so it is replaced.
			failure = ErrKubeconfigInvalid
			break
		}
		cluster.restConfig = restConfig
		cluster.clientset = clientset
		if cluster.server == "" {
			cluster.server = displayServer(restConfig.Host)
		}
	}

	r.mu.Lock()
	if _, exists := r.clusters[id]; !exists {
		r.order = append(r.order, id)
	}
	r.clusters[id] = cluster
	r.servers[id] = cluster.server
	if failure != nil {
		r.failures[id] = failure
	} else {
		delete(r.failures, id)
	}
	r.mu.Unlock()

	if logger != nil {
		if failure != nil {
			logger.Warn("kubernetes cluster unavailable", "cluster_id", id, "reason", failure.Error())
		} else {
			logger.Info("kubernetes cluster ready", "cluster_id", id)
		}
	}
	return failure
}

// Remove drops one cluster from the registry.
//
// The removal is immediate and unconditional: a deleted cluster stops answering
// on the next request, and an MCP token that still lists it in allowed_clusters
// simply finds nothing there. Nothing rewrites the token, which is the decided
// behaviour — a stale grant must not keep a connection alive, and silently
// editing another object's authorization would hide the change.
func (r *Registry) Remove(id string) bool {
	if r == nil {
		return false
	}
	id = strings.TrimSpace(id)
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.clusters[id]; !ok {
		return false
	}
	delete(r.clusters, id)
	delete(r.failures, id)
	delete(r.servers, id)
	for i, existing := range r.order {
		if existing == id {
			r.order = append(r.order[:i], r.order[i+1:]...)
			break
		}
	}
	return true
}

// ClusterStatus is the redacted availability of one cluster.
type ClusterStatus struct {
	ID   string
	Name string
	// ServerHost is the redacted scheme://host, present even when the cluster is
	// unusable so an operator can see where it points.
	ServerHost string
	// Enabled reports the stored flag.
	Enabled bool
	// Usable reports whether a clientset was built, i.e. whether a request
	// against this cluster can be served.
	Usable bool
	// Reason is the controlled sentinel explaining why the cluster is not usable.
	// It is nil for a usable cluster and always a sentinel, never an upstream
	// error.
	Reason error
}

// Status returns the redacted availability of one cluster. An unknown id reports
// ErrClusterUnknown rather than an empty status, so a caller can tell "broken"
// from "never configured".
func (r *Registry) Status(id string) (ClusterStatus, error) {
	if r == nil {
		return ClusterStatus{}, ErrRegistryNotConfigured
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return ClusterStatus{}, ErrClusterIDRequired
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	cluster, ok := r.clusters[id]
	if !ok {
		return ClusterStatus{}, ErrClusterUnknown
	}
	status := ClusterStatus{
		ID:         id,
		Name:       cluster.name,
		ServerHost: r.servers[id],
		Enabled:    cluster.enabled,
		Usable:     cluster.clientset != nil,
	}
	if failure, failed := r.failures[id]; failed {
		status.Reason = failure
	}
	return status, nil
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
	r.mu.RLock()
	defer r.mu.RUnlock()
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
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.clusters[strings.TrimSpace(id)]
	return ok
}

// Configured reports whether any cluster is configured at all.
//
// It is deliberately not a mount decision any more: the Kubernetes surface is
// mounted unconditionally so an administrator can add the first cluster from the
// console. It remains for wiring that needs to distinguish "no clusters yet" from
// "clusters exist but none are usable", such as a startup log line.
func (r *Registry) Configured() bool {
	return r != nil && r.Len() > 0
}

// Len returns the number of configured clusters, enabled or not.
func (r *Registry) Len() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.clusters)
}

// All returns every configured cluster in configuration order. It is for
// internal wiring and tests; responses must go through ListVisible, which
// applies the caller's allowlist.
func (r *Registry) All() []*Cluster {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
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
	r.mu.RLock()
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
	r.mu.RUnlock()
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
