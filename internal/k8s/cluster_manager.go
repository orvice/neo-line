package k8s

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/orvice/neo-line/internal/store"
)

// This file is the write-side lifecycle of a console-managed cluster connection:
// create, update, delete and test. It is the only place that decides when a
// connection is verified, when a credential is rotated, and when the in-memory
// registry is refreshed.
//
// Two rules shape everything here:
//
//   - A credential is verified before it replaces a working one. A rotation that
//     fails leaves the stored record and the live clientset untouched, so a typo
//     in a new token cannot take a healthy cluster offline.
//   - A metadata change never requires the cluster to be reachable. Disabling a
//     cluster whose endpoint has gone dark is the most common emergency action,
//     and it must not be blocked by a probe that cannot succeed.

// Cluster management audit operations. They are constants so the audit page, the
// tests and the console cannot drift apart.
const (
	OperationCreateCluster = "create_cluster"
	OperationUpdateCluster = "update_cluster"
	OperationDeleteCluster = "delete_cluster"
	OperationTestCluster   = "test_cluster_connection"
	// OperationListClustersManagement is the management-side listing. It is
	// distinct from OperationListClusters, which the resource-access surface uses:
	// the two read different things (every stored connection, including unusable
	// ones, versus the caller's usable clusters), and an audit filter that
	// conflated them could not tell an administrator's inventory from a viewer's
	// cluster picker.
	OperationListClustersManagement = "list_cluster_connections"
	// OperationGetClusterManagement is the single-cluster management read.
	OperationGetClusterManagement = "get_cluster_connection"
	// OperationParseKubeconfigContexts is the kubeconfig context preview. It is a
	// read-only operation: it stores nothing and contacts no cluster.
	OperationParseKubeconfigContexts = "parse_kubeconfig_contexts"
)

// Cluster management audit metadata keys beyond the shared subject fields.
const (
	// MetadataAuthType is the cluster's authentication type.
	MetadataAuthType = "auth_type"
	// MetadataEnabled is the stored enable flag.
	MetadataEnabled = "enabled"
	// MetadataCredentialRotated reports whether the call replaced credential or
	// TLS material. It is how an operator tells a rename from a rotation without
	// reading the credential.
	MetadataCredentialRotated = "credential_rotated"
	// MetadataServerHost is the redacted scheme://host the call targeted.
	MetadataServerHost = "server_host"
)

// ClusterManager errors beyond the connection sentinels.
var (
	// ErrClusterNotFound reports a management operation naming a cluster that is
	// not stored. It is separate from ErrClusterUnknown so the management surface
	// can answer NotFound without claiming the cluster is merely unavailable.
	ErrClusterNotFound = errors.New("kubernetes cluster is not stored")
	// ErrClusterVerificationFailed reports a create or rotation whose online probe
	// failed. The submitted credential was therefore never persisted.
	ErrClusterVerificationFailed = errors.New("kubernetes cluster connection could not be verified")
	// ErrClusterCredentialRequired reports a create that omitted credential
	// material.
	ErrClusterCredentialRequired = errors.New("kubernetes cluster credential is required")
)

// ClusterManagerStore is the persistence surface the manager needs. It is the
// store's narrow cluster interface, so a caller cannot reach any other collection
// through it.
type ClusterManagerStore interface {
	store.KubernetesClusterStore
}

// ClusterManager owns the cluster-connection lifecycle. It is the only writer of
// the kubernetes_clusters collection and the only caller of Registry.Upsert and
// Registry.Remove, which is what keeps the stored state and the live clientsets
// from diverging.
type ClusterManager struct {
	store    ClusterManagerStore
	registry *Registry
	audit    AuditSink
	logger   *slog.Logger
	// now is the clock. It is a field so a test can pin verification stamps.
	now func() time.Time
	// probe is the connectivity check. It is a field so a test can substitute a
	// deterministic answer without standing up an API server.
	probe func(ctx context.Context, spec ConnectionSpec) (ProbeResult, error)
}

// ClusterManagerOption customises the manager.
type ClusterManagerOption func(*ClusterManager)

// WithClusterManagerLogger sets where management outcomes are logged. Only
// cluster ids, auth types and sentinels are ever passed to it.
func WithClusterManagerLogger(logger *slog.Logger) ClusterManagerOption {
	return func(m *ClusterManager) {
		if logger != nil {
			m.logger = logger
		}
	}
}

// WithClusterManagerClock replaces the clock, for tests.
func WithClusterManagerClock(now func() time.Time) ClusterManagerOption {
	return func(m *ClusterManager) {
		if now != nil {
			m.now = now
		}
	}
}

// WithClusterManagerProbe replaces the connectivity probe, for tests.
//
// The substitution is confined to the probe: validation, merging, persistence and
// registry refresh all still run, so a test that uses it still exercises the
// lifecycle rather than a mock of it.
func WithClusterManagerProbe(probe func(ctx context.Context, spec ConnectionSpec) (ProbeResult, error)) ClusterManagerOption {
	return func(m *ClusterManager) {
		if probe != nil {
			m.probe = probe
		}
	}
}

// NewClusterManager builds the manager.
//
// A nil store makes every operation fail closed with ErrRegistryNotConfigured
// rather than panicking, so a deployment that never wired the surface answers
// precisely instead of crashing.
func NewClusterManager(st ClusterManagerStore, registry *Registry, audit AuditSink, opts ...ClusterManagerOption) *ClusterManager {
	m := &ClusterManager{
		store:    st,
		registry: registry,
		audit:    audit,
		logger:   slog.Default(),
		now:      func() time.Time { return time.Now().UTC() },
		probe:    ProbeConnection,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

// Configured reports whether the manager can serve requests at all.
func (m *ClusterManager) Configured() bool { return m != nil && m.store != nil }

// ListClusters returns the management view of every stored cluster, including
// disabled and currently unusable ones.
//
// It is separate from Service.ListClusters, which filters by the caller's
// allowlist and omits unusable clusters. The management view is the opposite: an
// administrator needs to see the broken cluster in order to fix it.
func (m *ClusterManager) ListClusters(ctx context.Context, p Principal) ([]ClusterManagementView, error) {
	if err := p.AuthorizeManagement(); err != nil {
		return nil, err
	}
	if !m.Configured() {
		return nil, ErrRegistryNotConfigured
	}
	records, _, err := m.store.ListKubernetesClusters(ctx, maxClusterPage, "")
	if err != nil {
		return nil, err
	}
	views := make([]ClusterManagementView, 0, len(records))
	for _, record := range records {
		views = append(views, m.viewOf(record))
	}
	sortManagementViews(views)
	return views, nil
}

// GetCluster returns the management view of one stored cluster.
func (m *ClusterManager) GetCluster(ctx context.Context, p Principal, id string) (ClusterManagementView, error) {
	if err := p.AuthorizeManagement(); err != nil {
		return ClusterManagementView{}, err
	}
	record, err := m.storedCluster(ctx, id)
	if err != nil {
		return ClusterManagementView{}, err
	}
	return m.viewOf(record), nil
}

// CreateCluster validates, verifies and stores a new cluster, then makes it live.
//
// The order is deliberate: validate the submission, probe the cluster with the
// candidate credentials, and only then persist. A cluster that cannot be reached
// is never stored, which is what stops a typo from becoming a broken row an
// operator has to notice later.
func (m *ClusterManager) CreateCluster(ctx context.Context, p Principal, in ClusterInput) (ClusterManagementView, error) {
	if err := p.AuthorizeManagement(); err != nil {
		m.auditCluster(ctx, p, OperationCreateCluster, "", in, false, err, false)
		return ClusterManagementView{}, err
	}
	if !m.Configured() {
		return ClusterManagementView{}, ErrRegistryNotConfigured
	}
	in.ID = strings.TrimSpace(in.ID)
	if err := ValidateClusterID(in.ID); err != nil {
		m.auditCluster(ctx, p, OperationCreateCluster, in.ID, in, false, err, false)
		return ClusterManagementView{}, err
	}
	// A create needs credential material. The check runs before the connection
	// builder so the answer is "you did not supply a credential" rather than a
	// lower-level field error from a spec that had nothing to build.
	if !clusterInputHasCredential(in) {
		m.auditCluster(ctx, p, OperationCreateCluster, in.ID, in, false, ErrClusterCredentialRequired, false)
		return ClusterManagementView{}, ErrClusterCredentialRequired
	}
	if err := in.Validate(); err != nil {
		m.auditCluster(ctx, p, OperationCreateCluster, in.ID, in, false, err, false)
		return ClusterManagementView{}, err
	}

	record := RecordFromInput(in)
	// A new cluster is probed even when it is created disabled: the point of the
	// check is that the submitted credential works.
	result, err := m.probe(ctx, SpecFromRecord(record))
	if err != nil {
		m.auditCluster(ctx, p, OperationCreateCluster, in.ID, in, false, err, true)
		return ClusterManagementView{}, errors.Join(ErrClusterVerificationFailed, err)
	}
	verifiedAt := MarkVerified(m.now())
	record.LastVerifiedAt = &verifiedAt

	created, err := m.store.CreateKubernetesCluster(ctx, record)
	if err != nil {
		m.auditCluster(ctx, p, OperationCreateCluster, in.ID, in, false, err, true)
		return ClusterManagementView{}, err
	}

	// The registry refresh happens after the store write and its error is not
	// propagated: the record is already persisted, so reporting a failure would
	// tell the caller nothing was created. A cluster whose client cannot be built
	// is kept as unavailable by Upsert, which is the honest state.
	_ = m.registry.Upsert(created)
	m.logCluster(ctx, "kubernetes cluster created", created, result, true)
	m.auditCluster(ctx, p, OperationCreateCluster, created.ID, in, true, nil, true)
	return m.viewOf(created), nil
}

// UpdateCluster applies a metadata change, a rotation or both.
//
// A metadata-only change (name, enabled, and nothing credential-shaped) is
// persisted without a probe, so an unreachable cluster can still be disabled. A
// rotation is verified first and persisted only if the probe succeeds, so a bad
// credential never replaces a working one — neither in MongoDB nor in the live
// registry.
func (m *ClusterManager) UpdateCluster(ctx context.Context, p Principal, id string, in ClusterInput) (ClusterManagementView, error) {
	if err := p.AuthorizeManagement(); err != nil {
		m.auditCluster(ctx, p, OperationUpdateCluster, id, in, false, err, false)
		return ClusterManagementView{}, err
	}
	if !m.Configured() {
		return ClusterManagementView{}, ErrRegistryNotConfigured
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return ClusterManagementView{}, ErrClusterIDRequired
	}
	existing, err := m.storedCluster(ctx, id)
	if err != nil {
		m.auditCluster(ctx, p, OperationUpdateCluster, id, in, false, err, false)
		return ClusterManagementView{}, err
	}

	in.ID = id
	merged, rotated, err := MergeClusterUpdate(existing, in)
	if err != nil {
		m.auditCluster(ctx, p, OperationUpdateCluster, id, in, false, err, false)
		return ClusterManagementView{}, err
	}
	if err := SpecFromRecord(merged).validate(); err != nil {
		m.auditCluster(ctx, p, OperationUpdateCluster, id, in, false, err, false)
		return ClusterManagementView{}, err
	}

	var result ProbeResult
	if rotated {
		// The candidate record is probed before anything is written. A failure here
		// returns without touching the store, so the old credential and the live
		// clientset both survive.
		result, err = m.probe(ctx, SpecFromRecord(merged))
		if err != nil {
			m.auditCluster(ctx, p, OperationUpdateCluster, id, in, false, err, true)
			return ClusterManagementView{}, errors.Join(ErrClusterVerificationFailed, err)
		}
		verifiedAt := MarkVerified(m.now())
		merged.LastVerifiedAt = &verifiedAt
	} else {
		// A metadata-only change keeps the stored verification stamp: nothing about
		// the connection was re-proven, so claiming a fresh one would be a lie.
		merged.LastVerifiedAt = existing.LastVerifiedAt
	}

	updated, err := m.store.UpdateKubernetesCluster(ctx, id, merged)
	if err != nil {
		m.auditCluster(ctx, p, OperationUpdateCluster, id, in, false, err, rotated)
		return ClusterManagementView{}, err
	}
	_ = m.registry.Upsert(updated)
	m.logCluster(ctx, "kubernetes cluster updated", updated, result, rotated)
	m.auditCluster(ctx, p, OperationUpdateCluster, id, in, true, nil, rotated)
	return m.viewOf(updated), nil
}

// DeleteCluster removes a cluster from the store and then from the registry.
//
// The store delete comes first so a failed write cannot leave the registry
// believing a cluster is gone while it is still stored. Removing it from the
// registry afterwards is what makes the deletion take effect immediately: an MCP
// token that still lists the id in allowed_clusters simply finds nothing there,
// and nothing rewrites the token.
func (m *ClusterManager) DeleteCluster(ctx context.Context, p Principal, id string) error {
	if err := p.AuthorizeManagement(); err != nil {
		m.auditCluster(ctx, p, OperationDeleteCluster, id, ClusterInput{}, false, err, false)
		return err
	}
	if !m.Configured() {
		return ErrRegistryNotConfigured
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrClusterIDRequired
	}
	existing, err := m.storedCluster(ctx, id)
	if err != nil {
		m.auditCluster(ctx, p, OperationDeleteCluster, id, ClusterInput{}, false, err, false)
		return err
	}
	// The stored record is handed to the audit writer so the row can name the
	// cluster's real auth type, enabled flag and host. Re-reading it after the
	// delete would fail, leaving every delete row with empty metadata.
	deleted := ClusterInput{
		ID:         existing.ID,
		Name:       existing.Name,
		AuthType:   existing.AuthType,
		Enabled:    existing.Enabled,
		ServerHost: existing.ServerHost,
	}
	if err := m.store.DeleteKubernetesCluster(ctx, id); err != nil {
		err = clusterStoreError(err)
		m.auditCluster(ctx, p, OperationDeleteCluster, id, deleted, false, err, false)
		return err
	}
	m.registry.Remove(id)
	if m.logger != nil {
		m.logger.InfoContext(ctx, "kubernetes cluster deleted",
			"cluster_id", id, "auth_type", existing.AuthType)
	}
	m.auditCluster(ctx, p, OperationDeleteCluster, id, deleted, true, nil, false)
	return nil
}

// TestConnection probes a draft, a stored cluster or an edit, and records the
// verification stamp when the probe targets a stored cluster and succeeds.
//
// The three modes are distinguished by what the caller supplies:
//
//   - no cluster_id: a draft. Nothing is read and nothing is written.
//   - cluster_id with no credential: the stored record is probed as-is.
//   - cluster_id with credential fields: those fields override the stored ones and
//     the rest fall back, so an operator can test a new token without retyping the
//     endpoint.
//
// A successful probe of a stored cluster updates last_verified_at, which is what
// makes the list page's "last verified" column mean something.
func (m *ClusterManager) TestConnection(ctx context.Context, p Principal, id string, in ClusterInput) (ClusterTestResult, error) {
	if err := p.AuthorizeManagement(); err != nil {
		m.auditCluster(ctx, p, OperationTestCluster, id, in, false, err, false)
		return ClusterTestResult{}, err
	}
	if m == nil {
		return ClusterTestResult{}, ErrRegistryNotConfigured
	}
	id = strings.TrimSpace(id)

	spec, persisted, overridden, err := m.testSpec(ctx, id, in)
	if err != nil {
		m.auditCluster(ctx, p, OperationTestCluster, id, in, false, err, false)
		return ClusterTestResult{}, err
	}

	result, probeErr := m.probe(ctx, spec)
	if probeErr != nil {
		// A test never rotates a credential: it reads one, or probes a candidate
		// without saving it. Recording a rotation here would tell the audit page a
		// credential was replaced when nothing was written.
		m.auditCluster(ctx, p, OperationTestCluster, id, in, false, probeErr, false)
		return ClusterTestResult{Probe: result}, probeErr
	}

	// The stamp is only refreshed when the probe tested exactly the stored
	// connection. An edit-mode probe that overrode any connection field tested a
	// candidate the operator has not saved yet, so stamping the stored record would
	// claim the old, possibly broken credential was just verified.
	var verifiedAt *time.Time
	if persisted && !overridden {
		// The write is best-effort for the response: the probe already succeeded, and
		// failing the call because a timestamp could not be written would report the
		// connection as broken when it is not.
		at := MarkVerified(m.now())
		if err := m.store.TouchKubernetesClusterVerifiedAt(ctx, id, at); err != nil {
			if m.logger != nil {
				m.logger.WarnContext(ctx, "failed to record kubernetes cluster verification",
					"cluster_id", id, "error", safeErrorText(clusterStoreError(err)))
			}
		} else {
			verifiedAt = &at
			if refreshed, err := m.store.GetKubernetesCluster(ctx, id); err == nil {
				// Re-upsert so the registry's view stays current. The client is
				// unchanged; only the stamp moved.
				_ = m.registry.Upsert(refreshed)
			}
		}
	}
	m.logCluster(ctx, "kubernetes cluster connection tested",
		store.KubernetesCluster{ID: id, AuthType: spec.AuthType}, result, false)
	m.auditCluster(ctx, p, OperationTestCluster, id, in, true, nil, false)
	return ClusterTestResult{Probe: result, VerifiedAt: verifiedAt}, nil
}

// ClusterTestResult is the outcome of a connection test.
type ClusterTestResult struct {
	Probe ProbeResult
	// VerifiedAt is set only when a stored cluster's successful probe was
	// recorded. A draft probe leaves it nil, because it changed nothing.
	VerifiedAt *time.Time
}

// testSpec resolves which connection a test should probe.
//
// It reports whether the probe targets a stored cluster (persisted) and whether it
// overrode any connection field (overridden). The second flag is what keeps an
// unsaved edit from stamping the stored record: a probe of a candidate the operator
// has not saved proves nothing about the credential currently stored.
func (m *ClusterManager) testSpec(ctx context.Context, id string, in ClusterInput) (spec ConnectionSpec, persisted, overridden bool, err error) {
	if id == "" {
		// Draft: validate and probe exactly what was submitted. A draft has no id
		// or name yet — the operator is still filling the form — so both are
		// defaulted. Failing a probe on a field that is not part of the connection
		// would report a credential problem the operator cannot act on.
		draft := in
		if strings.TrimSpace(draft.ID) == "" {
			draft.ID = draftClusterID
		}
		if strings.TrimSpace(draft.Name) == "" {
			draft.Name = draftClusterID
		}
		if err := draft.Validate(); err != nil {
			return ConnectionSpec{}, false, false, err
		}
		return draft.Spec(), false, false, nil
	}

	if !m.Configured() {
		return ConnectionSpec{}, false, false, ErrRegistryNotConfigured
	}
	existing, err := m.storedCluster(ctx, id)
	if err != nil {
		return ConnectionSpec{}, false, false, err
	}
	merged, rotated, err := MergeClusterUpdate(existing, ClusterInput{
		ID:       id,
		Name:     existing.Name,
		AuthType: firstNonEmpty(in.AuthType, existing.AuthType),
		Enabled:  existing.Enabled,
		// ServerHost is carried through so an edit probe can test a new endpoint
		// before saving it. MergeClusterUpdate treats it like any other field: empty
		// keeps the stored one.
		ServerHost:            in.ServerHost,
		KubeconfigContext:     in.KubeconfigContext,
		InsecureSkipTLSVerify: in.InsecureSkipTLSVerify,
		Kubeconfig:            in.Kubeconfig,
		CACert:                in.CACert,
		BearerToken:           in.BearerToken,
		ClientCert:            in.ClientCert,
		ClientKey:             in.ClientKey,
	})
	if err != nil {
		return ConnectionSpec{}, false, false, err
	}
	// MergeClusterUpdate reports a connection change exactly when the submission
	// overrode something, so its rotation flag doubles as the override signal here.
	return SpecFromRecord(merged), true, rotated, nil
}

// draftClusterID stands in for the id of an unsaved cluster during a draft probe.
// It satisfies the slug rule and is never persisted, so it cannot collide with a
// real cluster.
const draftClusterID = "draft"

// maxClusterPage is the page size the management list uses. The collection holds
// one document per cluster, so a single generous page covers any real deployment
// while still bounding the query.
const maxClusterPage = 200

// ClusterManagementView is the redacted management view of one cluster.
//
// It carries no credential and no server-side path or environment variable name.
// The only credential-derived values are booleans: whether a credential is stored
// and whether a CA bundle is stored.
type ClusterManagementView struct {
	ID                    string
	Name                  string
	AuthType              string
	Enabled               bool
	ServerHost            string
	KubeconfigContext     string
	InsecureSkipTLSVerify bool
	CAConfigured          bool
	CredentialConfigured  bool
	Available             bool
	StatusError           string
	LastVerifiedAt        *time.Time
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// viewOf builds the management view of a stored record, consulting the registry
// for its current availability.
func (m *ClusterManager) viewOf(record store.KubernetesCluster) ClusterManagementView {
	view := ClusterManagementView{
		ID:                    record.ID,
		Name:                  record.Name,
		AuthType:              record.AuthType,
		Enabled:               record.Enabled,
		ServerHost:            record.ServerHost,
		KubeconfigContext:     record.KubeconfigContext,
		InsecureSkipTLSVerify: record.InsecureSkipTLSVerify,
		CAConfigured:          strings.TrimSpace(record.CACert) != "",
		CredentialConfigured:  record.CredentialConfigured(),
		LastVerifiedAt:        record.LastVerifiedAt,
		CreatedAt:             record.CreatedAt,
		UpdatedAt:             record.UpdatedAt,
	}
	if m.registry != nil {
		if status, err := m.registry.Status(record.ID); err == nil {
			view.Available = status.Usable
			if status.Reason != nil {
				view.StatusError = safeErrorText(status.Reason)
			}
			if view.ServerHost == "" {
				view.ServerHost = status.ServerHost
			}
		}
	}
	return view
}

// sortManagementViews orders views by name then id, so the list is stable.
func sortManagementViews(views []ClusterManagementView) {
	for i := 1; i < len(views); i++ {
		for j := i; j > 0; j-- {
			left, right := views[j-1], views[j]
			if left.Name < right.Name || (left.Name == right.Name && left.ID <= right.ID) {
				break
			}
			views[j-1], views[j] = views[j], views[j-1]
		}
	}
}

// storedCluster reads one record, translating a store miss into the management
// sentinel.
func (m *ClusterManager) storedCluster(ctx context.Context, id string) (store.KubernetesCluster, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return store.KubernetesCluster{}, ErrClusterIDRequired
	}
	record, err := m.store.GetKubernetesCluster(ctx, id)
	if err != nil {
		return store.KubernetesCluster{}, clusterStoreError(err)
	}
	return record, nil
}

// clusterInputHasCredential reports whether a create submission supplies any
// credential material.
func clusterInputHasCredential(in ClusterInput) bool {
	return strings.TrimSpace(in.Kubeconfig) != "" ||
		strings.TrimSpace(in.BearerToken) != "" ||
		strings.TrimSpace(in.ClientCert) != "" ||
		strings.TrimSpace(in.ClientKey) != ""
}

// firstNonEmpty returns the first non-blank value.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// clusterStoreError maps a store miss onto the management sentinel.
//
// The store reports a missing document as a driver error, which the Connect layer
// would have to know about. Translating it here keeps that knowledge in one place
// and gives the caller a NotFound it can map precisely.
func clusterStoreError(err error) error {
	if err == nil {
		return nil
	}
	if store.IsNotFound(err) {
		return ErrClusterNotFound
	}
	return err
}

// safeErrorText returns the sentinel text of err, or a fixed sentence for an
// error this package does not recognise.
//
// A store or client-go error can embed a collection name, a host or a submitted
// value, so an unrecognised error is never rendered verbatim.
func safeErrorText(err error) string {
	if err == nil {
		return ""
	}
	for _, sentinel := range auditableSentinels {
		if errors.Is(err, sentinel) {
			return sentinel.Error()
		}
	}
	for _, sentinel := range clusterManagementSentinels {
		if errors.Is(err, sentinel) {
			return sentinel.Error()
		}
	}
	return "kubernetes cluster operation failed"
}

// clusterManagementSentinels are the management-only errors whose text is safe to
// persist and return. They are constants with no interpolation, like the
// connection sentinels, so the guarantee is structural.
var clusterManagementSentinels = []error{
	ErrClusterNotFound,
	ErrClusterVerificationFailed,
	ErrClusterCredentialRequired,
	store.ErrKubernetesClusterIDTaken,
	store.ErrKubernetesClusterIDRequired,
	store.ErrKubernetesClusterNameRequired,
}

// SafeErrorText returns the text of err when it is one of this feature's
// controlled sentinels, and a fixed sentence otherwise.
//
// It is exported so the Connect layer can render a sentinel's own message without
// re-deriving the whitelist. An unrecognised error — a store driver failure, a
// client-go error — becomes the fixed sentence, because its text can carry a
// collection name, a host or a submitted value.
func SafeErrorText(err error) string { return safeErrorText(err) }

// auditCluster writes one management audit row.
//
// The row is built through AuditEntry so its identity fields match every other
// Kubernetes row, and the management-specific metadata is overlaid with
// MergeAuditMetadata. Every value in that overlay is a typed field — an auth type,
// a boolean, a redacted host — never a credential, so a new credential field
// cannot leak by being added to the submission.
func (m *ClusterManager) auditCluster(ctx context.Context, p Principal, operation, clusterID string, in ClusterInput, success bool, cause error, rotated bool) {
	if m == nil || m.audit == nil {
		return
	}
	subject := AuditSubject{ClusterID: clusterID, Operation: operation}
	entry := AuditEntry(p, subject, success, safeErrorText(cause))

	authType := strings.TrimSpace(in.AuthType)
	// The submitted endpoint is redacted through displayServer, never copied. It
	// arrives straight from the request, and a rejected submission is exactly where
	// an attacker puts a credential: a URL carrying userinfo or a query parameter is
	// refused by validation, but the refusal itself writes this row. Copying the raw
	// value would persist the secret into audit_logs and render it on /audit-logs.
	serverHost := displayServer(in.ServerHost)
	// The stored record fills in what the submission left blank — the common case
	// for a metadata-only update, where the caller sends only a name and an enabled
	// flag. The read is skipped when there is no store: an unauthorized call on an
	// unwired manager must still produce its audit row rather than panicking, which
	// is the whole point of the nil-store contract.
	if m.store != nil && clusterID != "" && (authType == "" || serverHost == "") {
		if existing, err := m.store.GetKubernetesCluster(ctx, clusterID); err == nil {
			if authType == "" {
				authType = existing.AuthType
			}
			if serverHost == "" {
				serverHost = displayServer(existing.ServerHost)
			}
		}
	}
	if serverHost == "" {
		// A create has no stored record yet, so the host comes from the submission.
		// It is the redacted display form either way.
		serverHost = in.ServerHostFor()
	}
	MergeAuditMetadata(&entry, map[string]string{
		MetadataAuthType:          authType,
		MetadataEnabled:           AuditBool(in.Enabled),
		MetadataCredentialRotated: AuditBool(rotated),
		MetadataServerHost:        serverHost,
	})

	if entry.OccurredAt.IsZero() {
		entry.OccurredAt = m.now()
	}
	m.saveAudit(ctx, entry)
}

// saveAudit persists one row with a bounded context, so a slow audit collection
// cannot stall a management call.
func (m *ClusterManager) saveAudit(ctx context.Context, entry store.AuditLog) {
	if m == nil || m.audit == nil {
		return
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := m.audit.SaveAuditLog(auditCtx, entry); err != nil && m.logger != nil {
		m.logger.ErrorContext(ctx, "failed to save kubernetes cluster audit log",
			"action", entry.Action, "error", "audit write failed")
	}
}

// logCluster reports a management outcome. Only the cluster id, its auth type and
// the probe's redacted host, version and sentinel are ever passed.
func (m *ClusterManager) logCluster(ctx context.Context, message string, record store.KubernetesCluster, result ProbeResult, rotated bool) {
	if m == nil || m.logger == nil {
		return
	}
	attrs := []any{
		"cluster_id", record.ID,
		"auth_type", record.AuthType,
		"enabled", record.Enabled,
		"credential_rotated", rotated,
	}
	if result.ServerHost != "" {
		attrs = append(attrs, "server_host", result.ServerHost)
	}
	if result.ServerVersion != "" {
		attrs = append(attrs, "server_version", result.ServerVersion)
	}
	if result.Reason != nil {
		attrs = append(attrs, "reason", safeErrorText(result.Reason))
	}
	m.logger.InfoContext(ctx, message, attrs...)
}
