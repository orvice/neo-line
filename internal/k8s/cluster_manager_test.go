package k8s

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/store"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"k8s.io/client-go/rest"
)

// The KON-352 domain tests: the credential-preserving merge and the cluster
// manager's lifecycle.

// fakeClusterStore is a minimal ClusterManagerStore backed by a map.
type fakeClusterStore struct {
	mu      sync.Mutex
	records map[string]store.KubernetesCluster
	// touchCalls counts TouchKubernetesClusterVerifiedAt invocations.
	touchCalls int
	// createErr, when set, is returned by CreateKubernetesCluster.
	createErr error
}

func newFakeClusterStore() *fakeClusterStore {
	return &fakeClusterStore{records: map[string]store.KubernetesCluster{}}
}

func (f *fakeClusterStore) ListKubernetesClusters(context.Context, int64, string) ([]store.KubernetesCluster, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.KubernetesCluster, 0, len(f.records))
	for _, record := range f.records {
		out = append(out, record)
	}
	return out, "", nil
}

func (f *fakeClusterStore) GetKubernetesCluster(_ context.Context, id string) (store.KubernetesCluster, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	record, ok := f.records[id]
	if !ok {
		return store.KubernetesCluster{}, mongo.ErrNoDocuments
	}
	return record, nil
}

func (f *fakeClusterStore) CreateKubernetesCluster(_ context.Context, record store.KubernetesCluster) (store.KubernetesCluster, error) {
	if f.createErr != nil {
		return store.KubernetesCluster{}, f.createErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.records[record.ID]; exists {
		return store.KubernetesCluster{}, store.ErrKubernetesClusterIDTaken
	}
	now := time.Now().UTC()
	record.CreatedAt, record.UpdatedAt = now, now
	f.records[record.ID] = record
	return record, nil
}

func (f *fakeClusterStore) UpdateKubernetesCluster(_ context.Context, id string, record store.KubernetesCluster) (store.KubernetesCluster, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.records[id]; !exists {
		return store.KubernetesCluster{}, mongo.ErrNoDocuments
	}
	record.ID = id
	record.UpdatedAt = time.Now().UTC()
	f.records[id] = record
	return record, nil
}

func (f *fakeClusterStore) DeleteKubernetesCluster(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.records[id]; !exists {
		return mongo.ErrNoDocuments
	}
	delete(f.records, id)
	return nil
}

func (f *fakeClusterStore) TouchKubernetesClusterVerifiedAt(_ context.Context, id string, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.touchCalls++
	record, exists := f.records[id]
	if !exists {
		return mongo.ErrNoDocuments
	}
	record.LastVerifiedAt = &at
	f.records[id] = record
	return nil
}

// seed inserts a record directly, bypassing the manager.
func (f *fakeClusterStore) seed(record store.KubernetesCluster) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records[record.ID] = record
}

// get reads a record directly.
func (f *fakeClusterStore) get(id string) (store.KubernetesCluster, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	record, ok := f.records[id]
	return record, ok
}

// probeFunc is a deterministic probe stub.
func probeFunc(err error) func(context.Context, ConnectionSpec) (ProbeResult, error) {
	return func(_ context.Context, spec ConnectionSpec) (ProbeResult, error) {
		if err != nil {
			return ProbeResult{ServerHost: spec.ServerHost, Reason: err}, err
		}
		return ProbeResult{Reachable: true, ServerVersion: "v1.31.0", ServerHost: spec.ServerHost}, nil
	}
}

// managerFor builds a manager over a fresh store and registry, with a stub probe.
func managerFor(t *testing.T, probeErr error) (*ClusterManager, *fakeClusterStore, *Registry) {
	t.Helper()
	st := newFakeClusterStore()
	reg := NewRegistry()
	sink := &captureSink{}
	m := NewClusterManager(st, reg, sink, WithClusterManagerProbe(probeFunc(probeErr)))
	return m, st, reg
}

// tokenInput builds a create submission for the api_server_token type.
func tokenInput(id, name string) ClusterInput {
	return ClusterInput{
		ID: id, Name: name, AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: "https://air.example.test:6443", BearerToken: "MARKER-token",
	}
}

// TestMergeClusterUpdateKeepsCredentialOnEmptyFields proves the "leave it blank to
// keep it" rule for every auth type.
func TestMergeClusterUpdateKeepsCredentialOnEmptyFields(t *testing.T) {
	cases := []struct {
		name     string
		existing store.KubernetesCluster
		update   ClusterInput
		check    func(*testing.T, store.KubernetesCluster)
	}{
		{
			name: "kubeconfig",
			existing: store.KubernetesCluster{
				ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
				Kubeconfig: "MARKER-original-doc", KubeconfigContext: "ctx-a",
			},
			update: ClusterInput{ID: "air", Name: "Renamed", AuthType: store.KubernetesAuthKubeconfig, Enabled: false},
			check: func(t *testing.T, got store.KubernetesCluster) {
				if got.Kubeconfig != "MARKER-original-doc" {
					t.Errorf("kubeconfig = %q, want the original", got.Kubeconfig)
				}
				if got.KubeconfigContext != "ctx-a" {
					t.Errorf("context = %q, want the original", got.KubeconfigContext)
				}
				if got.Name != "Renamed" || got.Enabled {
					t.Errorf("metadata = %+v", got)
				}
			},
		},
		{
			name: "token",
			existing: store.KubernetesCluster{
				ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
				ServerHost: "https://air.example.test", CACert: "MARKER-ca", BearerToken: "MARKER-original-token",
			},
			update: ClusterInput{ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true},
			check: func(t *testing.T, got store.KubernetesCluster) {
				if got.BearerToken != "MARKER-original-token" {
					t.Errorf("token = %q, want the original", got.BearerToken)
				}
				if got.CACert != "MARKER-ca" {
					t.Errorf("ca = %q, want the original", got.CACert)
				}
			},
		},
		{
			name: "mtls",
			existing: store.KubernetesCluster{
				ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerClientCert, Enabled: true,
				ServerHost: "https://air.example.test", ClientCert: "MARKER-cert", ClientKey: "MARKER-key",
			},
			update: ClusterInput{ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerClientCert, Enabled: true},
			check: func(t *testing.T, got store.KubernetesCluster) {
				if got.ClientCert != "MARKER-cert" || got.ClientKey != "MARKER-key" {
					t.Error("the mTLS pair must be preserved")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			merged, rotated, err := MergeClusterUpdate(tc.existing, tc.update)
			if err != nil {
				t.Fatalf("merge: %v", err)
			}
			if rotated {
				t.Error("an empty credential must not report a rotation")
			}
			tc.check(t, merged)
		})
	}
}

// TestMergeClusterUpdateReportsRotation proves a supplied credential reports one,
// including a re-submitted identical value.
func TestMergeClusterUpdateReportsRotation(t *testing.T) {
	existing := store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: "https://air.example.test", BearerToken: "MARKER-token",
	}
	for _, tc := range []struct {
		name   string
		update ClusterInput
	}{
		{name: "new token", update: ClusterInput{ID: "air", AuthType: store.KubernetesAuthAPIServerToken, BearerToken: "MARKER-new"}},
		{name: "same token", update: ClusterInput{ID: "air", AuthType: store.KubernetesAuthAPIServerToken, BearerToken: "MARKER-token"}},
		{name: "new ca", update: ClusterInput{ID: "air", AuthType: store.KubernetesAuthAPIServerToken, CACert: "MARKER-ca"}},
		{name: "insecure toggle", update: ClusterInput{ID: "air", AuthType: store.KubernetesAuthAPIServerToken, InsecureSkipTLSVerify: boolPtr(true)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, rotated, err := MergeClusterUpdate(existing, tc.update)
			if err != nil {
				t.Fatalf("merge: %v", err)
			}
			if !rotated {
				t.Error("a supplied credential must report a rotation")
			}
		})
	}
}

// TestMergeClusterUpdateAuthTypeSwitch proves a switch requires the new type's
// credential and clears the old one's fields.
func TestMergeClusterUpdateAuthTypeSwitch(t *testing.T) {
	existing := store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: "https://air.example.test", CACert: "MARKER-old-ca", BearerToken: "MARKER-old-token",
	}

	// Without the new credential the merge is refused.
	if _, _, err := MergeClusterUpdate(existing, ClusterInput{
		ID: "air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
	}); !errors.Is(err, ErrCredentialUnavailable) {
		t.Fatalf("switch without credential = %v, want ErrCredentialUnavailable", err)
	}

	// With it, the old fields are cleared.
	doc := kubeconfigDocFor("air", "https://air.example.test", "MARKER-new-token", "air", "")
	merged, rotated, err := MergeClusterUpdate(existing, ClusterInput{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: doc,
	})
	if err != nil {
		t.Fatalf("switch: %v", err)
	}
	if !rotated {
		t.Error("a switch must report a rotation")
	}
	if merged.AuthType != store.KubernetesAuthKubeconfig {
		t.Errorf("auth_type = %q", merged.AuthType)
	}
	if merged.BearerToken != "" {
		t.Errorf("the old token must be cleared, got %q", merged.BearerToken)
	}
	if merged.CACert != "" {
		t.Errorf("the old CA must be cleared, got %q", merged.CACert)
	}
	if strings.TrimSpace(merged.Kubeconfig) == "" {
		t.Error("the new kubeconfig must be stored")
	}
}

// TestMergeClusterUpdateRejectsHalfClientPair proves an mTLS update cannot supply
// only half the pair.
func TestMergeClusterUpdateRejectsHalfClientPair(t *testing.T) {
	existing := store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerClientCert, Enabled: true,
		ServerHost: "https://air.example.test", ClientCert: "MARKER-cert", ClientKey: "MARKER-key",
	}
	if _, _, err := MergeClusterUpdate(existing, ClusterInput{
		ID: "air", AuthType: store.KubernetesAuthAPIServerClientCert, ClientCert: "MARKER-new-cert",
	}); !errors.Is(err, ErrClientCertInvalid) {
		t.Fatalf("half pair = %v, want ErrClientCertInvalid", err)
	}
}

// TestMergeClusterUpdateRejectsUnknownAuthType proves a bogus type is refused.
func TestMergeClusterUpdateRejectsUnknownAuthType(t *testing.T) {
	existing := store.KubernetesCluster{ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken}
	if _, _, err := MergeClusterUpdate(existing, ClusterInput{ID: "air", AuthType: "bogus"}); !errors.Is(err, ErrAuthTypeInvalid) {
		t.Fatalf("merge = %v, want ErrAuthTypeInvalid", err)
	}
}

// TestMergeClusterUpdateRecomputesServerHost proves the display host follows a
// credential rotation, so the list page never names the previous cluster.
func TestMergeClusterUpdateRecomputesServerHost(t *testing.T) {
	existing := store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: kubeconfigDocFor("air", "https://old.example.test:6443", "MARKER-token", "air", ""),
	}
	merged, _, err := MergeClusterUpdate(existing, ClusterInput{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: kubeconfigDocFor("air", "https://new.example.test:6443", "MARKER-token", "air", ""),
	})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if merged.ServerHost != "https://new.example.test:6443" {
		t.Errorf("server_host = %q, want the new endpoint", merged.ServerHost)
	}
}

// TestManagerCreateVerifiesAndStores proves a create probes first, stamps the
// verification and makes the cluster live.
func TestManagerCreateVerifiesAndStores(t *testing.T) {
	m, st, reg := managerFor(t, nil)
	view, err := m.CreateCluster(context.Background(), adminTestPrincipal(), tokenInput("air", "Air"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !view.Available {
		t.Errorf("available = false, status_error = %q", view.StatusError)
	}
	if view.LastVerifiedAt == nil {
		t.Error("a create must stamp last_verified_at")
	}
	stored, ok := st.get("air")
	if !ok {
		t.Fatal("the record must be stored")
	}
	if stored.LastVerifiedAt == nil {
		t.Error("the stored record must carry the stamp")
	}
	if _, err := reg.Get("air"); err != nil {
		t.Errorf("the cluster must be live immediately: %v", err)
	}
}

// TestManagerCreateProbeFailureStoresNothing proves a failed probe aborts the
// create before the store write.
func TestManagerCreateProbeFailureStoresNothing(t *testing.T) {
	m, st, reg := managerFor(t, ErrClusterAPIUnauthorized)
	_, err := m.CreateCluster(context.Background(), adminTestPrincipal(), tokenInput("air", "Air"))
	if !errors.Is(err, ErrClusterVerificationFailed) {
		t.Fatalf("create = %v, want ErrClusterVerificationFailed", err)
	}
	if !errors.Is(err, ErrClusterAPIUnauthorized) {
		t.Errorf("the probe sentinel must be preserved: %v", err)
	}
	if _, ok := st.get("air"); ok {
		t.Error("a failed create must store nothing")
	}
	if reg.Has("air") {
		t.Error("a failed create must not reach the registry")
	}
}

// TestManagerCreateRejectsMissingCredential proves a create without a credential is
// refused before any probe.
func TestManagerCreateRejectsMissingCredential(t *testing.T) {
	m, _, _ := managerFor(t, nil)
	in := tokenInput("air", "Air")
	in.BearerToken = ""
	_, err := m.CreateCluster(context.Background(), adminTestPrincipal(), in)
	if !errors.Is(err, ErrClusterCredentialRequired) {
		t.Fatalf("create = %v, want ErrClusterCredentialRequired", err)
	}
}

// TestManagerUpdateMetadataOnlySkipsProbe proves a rename or a disable needs no
// probe, so an unreachable cluster can still be turned off.
func TestManagerUpdateMetadataOnlySkipsProbe(t *testing.T) {
	// The probe fails: a metadata-only update must not call it.
	m, st, _ := managerFor(t, ErrClusterAPIUnavailable)
	st.seed(store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: "https://air.example.test", BearerToken: "MARKER-token",
		LastVerifiedAt: verifiedLongAgo(),
	})
	before, _ := st.get("air")

	view, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", ClusterInput{
		ID: "air", Name: "Air renamed", AuthType: store.KubernetesAuthAPIServerToken, Enabled: false,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if view.Name != "Air renamed" || view.Enabled {
		t.Errorf("view = %+v", view)
	}
	stored, _ := st.get("air")
	if stored.BearerToken != "MARKER-token" {
		t.Error("the credential must be preserved")
	}
	if stored.LastVerifiedAt == nil || !stored.LastVerifiedAt.Equal(*before.LastVerifiedAt) {
		t.Error("a metadata-only update must keep the verification stamp")
	}
}

// TestManagerUpdateRotationFailureKeepsOldCredential is the atomicity test at the
// domain layer.
func TestManagerUpdateRotationFailureKeepsOldCredential(t *testing.T) {
	m, st, reg := managerFor(t, nil)
	if _, err := m.CreateCluster(context.Background(), adminTestPrincipal(), tokenInput("air", "Air")); err != nil {
		t.Fatalf("create: %v", err)
	}
	// The live client is built; capture the record so the assertion is about the
	// stored value, not the registry's internals.
	before, _ := st.get("air")

	// Now the probe fails.
	m.probe = probeFunc(ErrClusterAPIUnauthorized)
	in := tokenInput("air", "Air")
	in.BearerToken = "MARKER-rotated-token"
	if _, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", in); !errors.Is(err, ErrClusterVerificationFailed) {
		t.Fatalf("rotation = %v, want ErrClusterVerificationFailed", err)
	}

	after, _ := st.get("air")
	if after.BearerToken != before.BearerToken {
		t.Errorf("stored token = %q, want the original %q", after.BearerToken, before.BearerToken)
	}
	// The live client still resolves: a failed rotation must not break it.
	if _, err := reg.Get("air"); err != nil {
		t.Errorf("the live client must survive a failed rotation: %v", err)
	}
}

// TestManagerUpdateRotationSuccessReplaces proves a successful rotation stores the
// new credential and refreshes the stamp.
func TestManagerUpdateRotationSuccessReplaces(t *testing.T) {
	m, st, _ := managerFor(t, nil)
	created, err := m.CreateCluster(context.Background(), adminTestPrincipal(), tokenInput("air", "Air"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	originalStamp := *created.LastVerifiedAt

	in := tokenInput("air", "Air")
	in.BearerToken = "MARKER-rotated-token"
	if _, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", in); err != nil {
		t.Fatalf("rotation: %v", err)
	}
	stored, _ := st.get("air")
	if stored.BearerToken != "MARKER-rotated-token" {
		t.Errorf("token = %q, want the rotated one", stored.BearerToken)
	}
	if stored.LastVerifiedAt == nil || stored.LastVerifiedAt.Before(originalStamp) {
		t.Error("a rotation must refresh the verification stamp")
	}
}

// TestManagerDeleteRemovesStoreThenRegistry proves the delete order and its effect.
func TestManagerDeleteRemovesStoreThenRegistry(t *testing.T) {
	m, st, reg := managerFor(t, nil)
	if _, err := m.CreateCluster(context.Background(), adminTestPrincipal(), tokenInput("air", "Air")); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := m.DeleteCluster(context.Background(), adminTestPrincipal(), "air"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok := st.get("air"); ok {
		t.Error("the record must be gone")
	}
	if reg.Has("air") {
		t.Error("the registry must be refreshed immediately")
	}
	// A second delete is a NotFound.
	if err := m.DeleteCluster(context.Background(), adminTestPrincipal(), "air"); !errors.Is(err, ErrClusterNotFound) {
		t.Errorf("second delete = %v, want ErrClusterNotFound", err)
	}
}

// TestManagerTestConnectionDraftDoesNotPersist proves a draft probe writes nothing.
func TestManagerTestConnectionDraftDoesNotPersist(t *testing.T) {
	m, st, _ := managerFor(t, nil)
	in := tokenInput("", "")
	result, err := m.TestConnection(context.Background(), adminTestPrincipal(), "", in)
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	if !result.Probe.Reachable {
		t.Error("the draft must be reachable")
	}
	if result.VerifiedAt != nil {
		t.Error("a draft probe must not report a verification stamp")
	}
	if len(st.records) != 0 {
		t.Error("a draft probe must not persist anything")
	}
	if st.touchCalls != 0 {
		t.Error("a draft probe must not touch a record")
	}
}

// TestManagerTestConnectionSavedRecordsStamp proves a saved-cluster probe stamps the
// record.
func TestManagerTestConnectionSavedRecordsStamp(t *testing.T) {
	m, st, _ := managerFor(t, nil)
	if _, err := m.CreateCluster(context.Background(), adminTestPrincipal(), tokenInput("air", "Air")); err != nil {
		t.Fatalf("create: %v", err)
	}
	// Clear the stamp so the update is observable.
	record, _ := st.get("air")
	record.LastVerifiedAt = nil
	st.seed(record)
	st.mu.Lock()
	st.touchCalls = 0
	st.mu.Unlock()

	result, err := m.TestConnection(context.Background(), adminTestPrincipal(), "air", ClusterInput{})
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	if result.VerifiedAt == nil {
		t.Error("a saved-cluster probe must report a stamp")
	}
	if st.touchCalls != 1 {
		t.Errorf("touch calls = %d, want 1", st.touchCalls)
	}
	stored, _ := st.get("air")
	if stored.LastVerifiedAt == nil {
		t.Error("the stamp must be persisted")
	}
}

// TestManagerTestConnectionEditFallsBack proves an edit probe uses the supplied
// credential and the stored endpoint, and persists nothing.
func TestManagerTestConnectionEditFallsBack(t *testing.T) {
	m, st, _ := managerFor(t, nil)
	if _, err := m.CreateCluster(context.Background(), adminTestPrincipal(), tokenInput("air", "Air")); err != nil {
		t.Fatalf("create: %v", err)
	}

	var probedSpec ConnectionSpec
	m.probe = func(_ context.Context, spec ConnectionSpec) (ProbeResult, error) {
		probedSpec = spec
		return ProbeResult{Reachable: true, ServerVersion: "v1.31.0", ServerHost: spec.ServerHost}, nil
	}
	if _, err := m.TestConnection(context.Background(), adminTestPrincipal(), "air", ClusterInput{
		AuthType: store.KubernetesAuthAPIServerToken, BearerToken: "MARKER-override",
	}); err != nil {
		t.Fatalf("test: %v", err)
	}
	if probedSpec.BearerToken != "MARKER-override" {
		t.Errorf("probed token = %q, want the override", probedSpec.BearerToken)
	}
	if probedSpec.ServerHost != "https://air.example.test:6443" {
		t.Errorf("probed host = %q, want the stored endpoint", probedSpec.ServerHost)
	}
	stored, _ := st.get("air")
	if stored.BearerToken != "MARKER-token" {
		t.Error("a test must not persist the override")
	}
}

// TestManagerTestConnectionUnknownCluster proves an unknown id is a NotFound.
func TestManagerTestConnectionUnknownCluster(t *testing.T) {
	m, _, _ := managerFor(t, nil)
	if _, err := m.TestConnection(context.Background(), adminTestPrincipal(), "nope", ClusterInput{}); !errors.Is(err, ErrClusterNotFound) {
		t.Fatalf("test = %v, want ErrClusterNotFound", err)
	}
}

// TestManagerRequiresAdmin proves the domain layer refuses every non-admin
// principal, including an MCP token with write permission.
func TestManagerRequiresAdmin(t *testing.T) {
	m, _, _ := managerFor(t, nil)
	principals := map[string]Principal{
		"k8s_operator": {Source: SourceAPI, Role: RoleK8sOperator, Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}},
		"k8s_viewer":   {Source: SourceAPI, Role: RoleK8sViewer, Permission: PermissionRead, AllowedClusters: []string{EveryCluster}},
		"other role":   {Source: SourceAPI, Role: "viewer", Permission: PermissionNone},
		"mcp write":    {Source: SourceMCP, Role: store.RoleAdmin, Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}},
		"no role":      {Source: SourceAPI, Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}},
	}
	for name, p := range principals {
		t.Run(name, func(t *testing.T) {
			if _, err := m.ListClusters(context.Background(), p); !errors.Is(err, ErrPermissionDenied) {
				t.Errorf("list = %v, want ErrPermissionDenied", err)
			}
			if _, err := m.CreateCluster(context.Background(), p, tokenInput("x", "X")); !errors.Is(err, ErrPermissionDenied) {
				t.Errorf("create = %v, want ErrPermissionDenied", err)
			}
			if err := m.DeleteCluster(context.Background(), p, "air"); !errors.Is(err, ErrPermissionDenied) {
				t.Errorf("delete = %v, want ErrPermissionDenied", err)
			}
			if _, err := m.TestConnection(context.Background(), p, "", tokenInput("", "")); !errors.Is(err, ErrPermissionDenied) {
				t.Errorf("test = %v, want ErrPermissionDenied", err)
			}
		})
	}
}

// TestManagerUnconfiguredFailsClosed proves a manager without a store answers
// precisely instead of panicking.
func TestManagerUnconfiguredFailsClosed(t *testing.T) {
	m := NewClusterManager(nil, nil, nil)
	if m.Configured() {
		t.Error("a nil store must not report configured")
	}
	if _, err := m.ListClusters(context.Background(), adminTestPrincipal()); !errors.Is(err, ErrRegistryNotConfigured) {
		t.Errorf("list = %v", err)
	}
	if _, err := m.CreateCluster(context.Background(), adminTestPrincipal(), tokenInput("air", "Air")); !errors.Is(err, ErrRegistryNotConfigured) {
		t.Errorf("create = %v", err)
	}
	if err := m.DeleteCluster(context.Background(), adminTestPrincipal(), "air"); !errors.Is(err, ErrRegistryNotConfigured) {
		t.Errorf("delete = %v", err)
	}
}

// TestManagerListIncludesUnusableClusters proves the management view shows broken
// clusters, unlike the access view.
func TestManagerListIncludesUnusableClusters(t *testing.T) {
	m, st, reg := managerFor(t, nil)
	st.seed(store.KubernetesCluster{
		ID: "off", Name: "Off", AuthType: store.KubernetesAuthAPIServerToken, Enabled: false,
		ServerHost: "https://off.example.test", BearerToken: "MARKER-token",
	})
	st.seed(store.KubernetesCluster{
		ID: "broken", Name: "Broken", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: "not-a-kubeconfig",
	})
	// Both are in the registry as unavailable.
	_ = reg.Upsert(store.KubernetesCluster{ID: "off", Name: "Off", AuthType: store.KubernetesAuthAPIServerToken, Enabled: false})
	_ = reg.Upsert(store.KubernetesCluster{ID: "broken", Name: "Broken", AuthType: store.KubernetesAuthKubeconfig, Enabled: true, Kubeconfig: "not-a-kubeconfig"})

	views, err := m.ListClusters(context.Background(), adminTestPrincipal())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(views) != 2 {
		t.Fatalf("views = %d, want both (management shows unusable clusters)", len(views))
	}
	for _, view := range views {
		if view.Available {
			t.Errorf("%s must not be available", view.ID)
		}
		if view.StatusError == "" {
			t.Errorf("%s must carry a controlled reason", view.ID)
		}
	}
}

// TestManagerAuditNeverCarriesCredential proves a management audit row records the
// typed metadata and nothing else.
func TestManagerAuditNeverCarriesCredential(t *testing.T) {
	st := newFakeClusterStore()
	reg := NewRegistry()
	sink := &captureSink{}
	m := NewClusterManager(st, reg, sink, WithClusterManagerProbe(probeFunc(nil)))

	in := tokenInput("air", "Air")
	in.BearerToken = "MARKER-audit-token-DO-NOT-LEAK"
	if _, err := m.CreateCluster(context.Background(), adminTestPrincipal(), in); err != nil {
		t.Fatalf("create: %v", err)
	}

	entries := sink.entries()
	if len(entries) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(entries))
	}
	entry := entries[0]
	if entry.Action != OperationCreateCluster {
		t.Errorf("action = %q", entry.Action)
	}
	if entry.ResourceType != ResourceTypeCluster {
		t.Errorf("resource_type = %q", entry.ResourceType)
	}
	if entry.ResourceID != "air" {
		t.Errorf("resource_id = %q", entry.ResourceID)
	}
	allowed := map[string]bool{
		MetadataClusterID: true, MetadataNamespace: true, MetadataResourceKind: true,
		MetadataResourceName: true, MetadataOperation: true, MetadataPermission: true,
		MetadataSource: true, MetadataBefore: true, MetadataAfter: true, MetadataResult: true,
		MetadataAuthType: true, MetadataEnabled: true, MetadataCredentialRotated: true, MetadataServerHost: true,
	}
	for k, v := range entry.Metadata {
		if !allowed[k] {
			t.Errorf("unexpected metadata key %q", k)
		}
		if strings.Contains(v, "MARKER") {
			t.Errorf("metadata %q leaked a credential: %q", k, v)
		}
	}
	if strings.Contains(entry.Error, "MARKER") {
		t.Errorf("the audit error leaked a credential: %q", entry.Error)
	}
	if entry.ActorEmail != "admin@example.com" {
		t.Errorf("actor = %q", entry.ActorEmail)
	}
}

// TestManagerAuditRecordsFailure proves a refused operation still leaves a row with
// a controlled reason.
func TestManagerAuditRecordsFailure(t *testing.T) {
	m, _, _ := managerFor(t, ErrClusterAPIUnauthorized)
	sink := m.audit.(*captureSink)
	_, _ = m.CreateCluster(context.Background(), adminTestPrincipal(), tokenInput("air", "Air"))

	entries := sink.entries()
	if len(entries) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(entries))
	}
	if entries[0].Success {
		t.Error("the row must record the failure")
	}
	if entries[0].Error == "" {
		t.Error("the row must carry a controlled reason")
	}
	if strings.Contains(entries[0].Error, "MARKER") {
		t.Errorf("the row leaked a credential: %q", entries[0].Error)
	}
}

// TestManagerAuditRecordsRotationFlag proves a rotation is distinguishable from a
// rename without reading the credential.
func TestManagerAuditRecordsRotationFlag(t *testing.T) {
	m, _, _ := managerFor(t, nil)
	sink := m.audit.(*captureSink)
	if _, err := m.CreateCluster(context.Background(), adminTestPrincipal(), tokenInput("air", "Air")); err != nil {
		t.Fatalf("create: %v", err)
	}

	// A rename is not a rotation.
	if _, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", ClusterInput{
		ID: "air", Name: "Renamed", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
	}); err != nil {
		t.Fatalf("rename: %v", err)
	}
	// A new token is.
	in := tokenInput("air", "Renamed")
	in.BearerToken = "MARKER-new"
	if _, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", in); err != nil {
		t.Fatalf("rotate: %v", err)
	}

	entries := sink.entries()
	if len(entries) != 3 {
		t.Fatalf("audit rows = %d, want 3", len(entries))
	}
	if entries[1].Metadata[MetadataCredentialRotated] != "false" {
		t.Errorf("rename rotated flag = %q, want false", entries[1].Metadata[MetadataCredentialRotated])
	}
	if entries[2].Metadata[MetadataCredentialRotated] != "true" {
		t.Errorf("rotation rotated flag = %q, want true", entries[2].Metadata[MetadataCredentialRotated])
	}
}

// TestSafeErrorTextNeverLeaks proves an unrecognised error becomes a fixed sentence.
func TestSafeErrorTextNeverLeaks(t *testing.T) {
	raw := fmt.Errorf("mongo: connect to %s failed", "MARKER-host")
	if got := SafeErrorText(raw); strings.Contains(got, "MARKER") {
		t.Errorf("SafeErrorText leaked: %q", got)
	}
	if got := SafeErrorText(ErrKubeconfigUnsafe); got != ErrKubeconfigUnsafe.Error() {
		t.Errorf("a sentinel must render verbatim: %q", got)
	}
	if got := SafeErrorText(ErrClusterNotFound); got != ErrClusterNotFound.Error() {
		t.Errorf("a management sentinel must render verbatim: %q", got)
	}
	if got := SafeErrorText(nil); got != "" {
		t.Errorf("nil = %q", got)
	}
}

// adminTestPrincipal is the console admin Principal.
func adminTestPrincipal() Principal {
	return ConsolePrincipal(store.Session{UserID: "u-admin", Email: "admin@example.com", Role: store.RoleAdmin})
}

// verifiedLongAgo returns a verification stamp far enough in the past that a
// refresh is unambiguous, without depending on the package's own timePtr helper
// (which returns nil for a zero time and is meant for Kubernetes conversions).
func verifiedLongAgo() *time.Time {
	at := time.Now().Add(-24 * time.Hour).UTC()
	return &at
}

// boolPtr returns a pointer to v, for the presence-carrying TLS flag.
func boolPtr(v bool) *bool { return &v }

// The cross-layer contract fixes: the presence-carrying TLS flag and a mutable
// API server endpoint.
//
// Both exist because the console's metadata-only edit must stay probe-free. A
// plain proto3 bool cannot express "leave it alone", and an endpoint the merge
// ignored could never be corrected after a cluster moved.

// TestMergeClusterUpdateTLSFlagPresence proves an omitted flag keeps the stored
// setting and is not a rotation, while a stated difference is one.
func TestMergeClusterUpdateTLSFlagPresence(t *testing.T) {
	existing := store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: "https://air.example.test:6443", BearerToken: "MARKER-token",
		InsecureSkipTLSVerify: true,
	}
	cases := []struct {
		name        string
		flag        *bool
		wantValue   bool
		wantRotated bool
	}{
		{name: "omitted keeps true", flag: nil, wantValue: true, wantRotated: false},
		{name: "restated true is not a change", flag: boolPtr(true), wantValue: true, wantRotated: false},
		{name: "explicit false is a change", flag: boolPtr(false), wantValue: false, wantRotated: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			merged, rotated, err := MergeClusterUpdate(existing, ClusterInput{
				ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
				InsecureSkipTLSVerify: tc.flag,
			})
			if err != nil {
				t.Fatalf("merge: %v", err)
			}
			if merged.InsecureSkipTLSVerify != tc.wantValue {
				t.Errorf("insecure_skip_tls_verify = %v, want %v", merged.InsecureSkipTLSVerify, tc.wantValue)
			}
			if rotated != tc.wantRotated {
				t.Errorf("rotated = %v, want %v", rotated, tc.wantRotated)
			}
		})
	}

	// The mirror case: a stored false with the flag omitted stays false.
	storedFalse := existing
	storedFalse.InsecureSkipTLSVerify = false
	merged, rotated, err := MergeClusterUpdate(storedFalse, ClusterInput{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
	})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if merged.InsecureSkipTLSVerify {
		t.Error("an omitted flag must not turn verification off")
	}
	if rotated {
		t.Error("an omitted flag must not be a rotation")
	}
}

// TestManagerDisableDarkInsecureClusterSkipsProbe is the regression for the
// user-confirmed rule: a cluster that skips TLS verification can still be disabled
// while it is unreachable, and its TLS setting survives.
func TestManagerDisableDarkInsecureClusterSkipsProbe(t *testing.T) {
	// The probe fails, so any probe attempt would fail the update.
	m, st, _ := managerFor(t, ErrClusterAPIUnavailable)
	st.seed(store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: "https://air.example.test:6443", BearerToken: "MARKER-token",
		InsecureSkipTLSVerify: true,
		LastVerifiedAt:        verifiedLongAgo(),
	})
	before, _ := st.get("air")

	// A metadata-only update: name and enabled, nothing credential-shaped and no
	// TLS flag.
	view, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", ClusterInput{
		ID: "air", Name: "Air renamed", AuthType: store.KubernetesAuthAPIServerToken, Enabled: false,
	})
	if err != nil {
		t.Fatalf("disable: %v (a metadata-only update must not probe)", err)
	}
	if view.Enabled {
		t.Error("enabled must be false")
	}
	if !view.InsecureSkipTLSVerify {
		t.Error("the stored TLS opt-out must be preserved")
	}
	stored, _ := st.get("air")
	if !stored.InsecureSkipTLSVerify {
		t.Error("the stored record must keep insecure_skip_tls_verify=true")
	}
	if stored.LastVerifiedAt == nil || !stored.LastVerifiedAt.Equal(*before.LastVerifiedAt) {
		t.Error("a metadata-only update must not refresh the verification stamp")
	}
}

// TestManagerFlipInsecureToStrict proves an explicit false on a stored true is a TLS
// change: it probes, and it only persists when the probe succeeds.
func TestManagerFlipInsecureToStrict(t *testing.T) {
	// The cluster trusts a CA bundle, so flipping to strict can succeed against the
	// same server.
	server := newFakeAPIServer(t, "air")
	m, st, _ := managerFor(t, nil)
	st.seed(store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: server.URL, CACert: server.caPEM(), BearerToken: "MARKER-token",
		InsecureSkipTLSVerify: true,
	})

	// A probe failure must abort the flip.
	m.probe = probeFunc(ErrClusterAPIUnavailable)
	if _, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", ClusterInput{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		InsecureSkipTLSVerify: boolPtr(false),
	}); !errors.Is(err, ErrClusterVerificationFailed) {
		t.Fatalf("flip with failing probe = %v, want ErrClusterVerificationFailed", err)
	}
	unchanged, _ := st.get("air")
	if !unchanged.InsecureSkipTLSVerify {
		t.Error("a failed flip must leave the stored setting alone")
	}

	// A successful probe persists the flip.
	m.probe = probeFunc(nil)
	view, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", ClusterInput{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		InsecureSkipTLSVerify: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("flip: %v", err)
	}
	if view.InsecureSkipTLSVerify {
		t.Error("the flip must persist")
	}
}

// TestManagerUpdateServerHost proves the API server endpoint is editable: a change
// probes and persists, a failure leaves the old record and the live client alone,
// and an omitted value keeps the stored endpoint.
func TestManagerUpdateServerHost(t *testing.T) {
	oldServer := newFakeAPIServer(t, "air")
	newServer := newFakeAPIServer(t, "air-moved")
	m, st, reg := managerFor(t, nil)
	st.seed(store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: oldServer.URL, CACert: oldServer.caPEM(), BearerToken: "MARKER-token",
	})
	if err := reg.Upsert(mustRecord(st, "air")); err != nil {
		t.Fatalf("seed registry: %v", err)
	}

	// A failing probe must not move the endpoint.
	m.probe = probeFunc(ErrClusterAPIUnavailable)
	if _, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", ClusterInput{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: newServer.URL,
	}); !errors.Is(err, ErrClusterVerificationFailed) {
		t.Fatalf("move with failing probe = %v, want ErrClusterVerificationFailed", err)
	}
	stale, _ := st.get("air")
	if stale.ServerHost != oldServer.URL {
		t.Errorf("a failed move must keep the old endpoint, got %q", stale.ServerHost)
	}
	// The live client still reaches the old server.
	if _, err := reg.Get("air"); err != nil {
		t.Errorf("the live client must survive a failed move: %v", err)
	}

	// A successful probe moves it, with the new CA supplied in the same submission.
	m.probe = probeFunc(nil)
	view, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", ClusterInput{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: newServer.URL, CACert: newServer.caPEM(),
	})
	if err != nil {
		t.Fatalf("move: %v", err)
	}
	if view.ServerHost != newServer.URL {
		t.Errorf("server_host = %q, want the new endpoint", view.ServerHost)
	}
	moved, _ := st.get("air")
	if moved.ServerHost != newServer.URL {
		t.Errorf("the stored endpoint = %q, want the new one", moved.ServerHost)
	}

	// An omitted endpoint keeps the stored one and is not a rotation.
	m.probe = probeFunc(ErrClusterAPIUnavailable)
	if _, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", ClusterInput{
		ID: "air", Name: "Renamed", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
	}); err != nil {
		t.Fatalf("rename after move = %v (an omitted endpoint must not probe)", err)
	}
	kept, _ := st.get("air")
	if kept.ServerHost != newServer.URL {
		t.Errorf("an omitted endpoint must keep the stored one, got %q", kept.ServerHost)
	}
}

// TestMergeClusterUpdateServerHostValidation proves a submitted endpoint is
// validated before it can replace a working one.
func TestMergeClusterUpdateServerHostValidation(t *testing.T) {
	existing := store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: "https://air.example.test:6443", BearerToken: "MARKER-token",
	}
	for _, tc := range []struct {
		name string
		host string
	}{
		{name: "userinfo", host: "https://user:pass@other.example.test"},
		{name: "no scheme", host: "other.example.test:6443"},
		{name: "file scheme", host: "file:///etc/passwd"},
		{name: "query", host: "https://other.example.test?x=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := MergeClusterUpdate(existing, ClusterInput{
				ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken,
				ServerHost: tc.host,
			})
			if !errors.Is(err, ErrAPIServerInvalid) {
				t.Fatalf("merge(%q) = %v, want ErrAPIServerInvalid", tc.host, err)
			}
		})
	}

	// A kubeconfig cluster takes its endpoint from the document, so a submitted one
	// is a conflicting second source.
	kubeconfigExisting := store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: kubeconfigDocFor("air", "https://air.example.test", "MARKER-token", "air", ""),
	}
	if _, _, err := MergeClusterUpdate(kubeconfigExisting, ClusterInput{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig,
		ServerHost: "https://other.example.test",
	}); !errors.Is(err, ErrAuthTypeConflict) {
		t.Fatalf("kubeconfig with endpoint = %v, want ErrAuthTypeConflict", err)
	}
}

// TestManagerTestConnectionEditProbesNewEndpoint proves an edit probe can test a
// new endpoint before saving it.
func TestManagerTestConnectionEditProbesNewEndpoint(t *testing.T) {
	oldServer := newFakeAPIServer(t, "air")
	newServer := newFakeAPIServer(t, "air-moved")
	m, st, _ := managerFor(t, nil)
	st.seed(store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: oldServer.URL, CACert: oldServer.caPEM(), BearerToken: "MARKER-token",
	})

	var probedSpec ConnectionSpec
	m.probe = func(_ context.Context, spec ConnectionSpec) (ProbeResult, error) {
		probedSpec = spec
		return ProbeResult{Reachable: true, ServerVersion: "v1.31.0", ServerHost: spec.ServerHost}, nil
	}
	if _, err := m.TestConnection(context.Background(), adminTestPrincipal(), "air", ClusterInput{
		AuthType: store.KubernetesAuthAPIServerToken, ServerHost: newServer.URL,
	}); err != nil {
		t.Fatalf("test: %v", err)
	}
	if probedSpec.ServerHost != newServer.URL {
		t.Errorf("probed endpoint = %q, want the override", probedSpec.ServerHost)
	}
	// The test must not persist the override.
	stored, _ := st.get("air")
	if stored.ServerHost != oldServer.URL {
		t.Errorf("a test must not move the endpoint, got %q", stored.ServerHost)
	}
}

// mustRecord reads a seeded record for a fixture that needs it.
func mustRecord(st *fakeClusterStore, id string) store.KubernetesCluster {
	record, _ := st.get(id)
	return record
}

// Review round 1 regressions.
//
// Four defects found by independent review: a context change that bypassed the
// probe, a TLS setting inherited across an auth-type switch, three audit and
// stamp-lifecycle errors, and two validation gaps.

// multiContextKubeconfig builds a document with two contexts pointing at two
// servers, so a context change is observable as a different endpoint.
func multiContextKubeconfig(name, firstURL, secondURL, token string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: first
  cluster: {server: %s, insecure-skip-tls-verify: true}
- name: second
  cluster: {server: %s, insecure-skip-tls-verify: true}
contexts:
- name: first-ctx
  context: {cluster: first, user: u}
- name: second-ctx
  context: {cluster: second, user: u}
current-context: first-ctx
users:
- name: u
  user: {token: %s}
`, firstURL, secondURL, token)
}

// TestMergeClusterUpdateContextChangeForcesRotation is review issue 1 scenario A:
// changing only the context is a connection change.
func TestMergeClusterUpdateContextChangeForcesRotation(t *testing.T) {
	doc := multiContextKubeconfig("air", "https://first.example.test:6443", "https://second.example.test:6443", "MARKER-token")
	existing := store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: doc, KubeconfigContext: "first-ctx",
		ServerHost: "https://first.example.test:6443",
	}

	// A different context is a rotation.
	merged, rotated, err := MergeClusterUpdate(existing, ClusterInput{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		KubeconfigContext: "second-ctx",
	})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if !rotated {
		t.Error("a context change must be a rotation, so the probe runs")
	}
	if merged.KubeconfigContext != "second-ctx" {
		t.Errorf("context = %q, want the new one", merged.KubeconfigContext)
	}
	if merged.ServerHost != "https://second.example.test:6443" {
		t.Errorf("server_host = %q, want the second context's endpoint", merged.ServerHost)
	}

	// The same context is not.
	if _, rotated, err := MergeClusterUpdate(existing, ClusterInput{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		KubeconfigContext: "first-ctx",
	}); err != nil {
		t.Fatalf("merge: %v", err)
	} else if rotated {
		t.Error("restating the same context must not be a rotation")
	}

	// No context supplied at all is not.
	if _, rotated, err := MergeClusterUpdate(existing, ClusterInput{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
	}); err != nil {
		t.Fatalf("merge: %v", err)
	} else if rotated {
		t.Error("omitting the context must not be a rotation")
	}
}

// TestManagerContextChangeProbesAndFailsClosed is review issue 1 scenario A end to
// end: an invalid context is refused without touching the stored record or the live
// client, and a valid one moves the connection.
func TestManagerContextChangeProbesAndFailsClosed(t *testing.T) {
	first := newFakeAPIServer(t, "first")
	second := newFakeAPIServer(t, "second")
	doc := multiContextKubeconfig("air", first.URL, second.URL, "MARKER-token")

	m, st, reg := managerFor(t, nil)
	// The real probe is required here: a stub accepts any spec, so it could not show
	// that an unresolvable context is refused.
	m.probe = ProbeConnection
	st.seed(store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: doc, KubeconfigContext: "first-ctx",
		ServerHost: first.URL,
	})
	if err := reg.Upsert(mustRecord(st, "air")); err != nil {
		t.Fatalf("seed registry: %v", err)
	}
	before, _ := st.get("air")

	// An invalid context is refused by the probe, and nothing is overwritten.
	if _, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", ClusterInput{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		KubeconfigContext: "ctx-missing",
	}); !errors.Is(err, ErrContextNotFound) {
		t.Fatalf("invalid context = %v, want ErrContextNotFound", err)
	}
	unchanged, _ := st.get("air")
	if unchanged.KubeconfigContext != before.KubeconfigContext {
		t.Errorf("a refused context change must not be persisted, got %q", unchanged.KubeconfigContext)
	}
	if _, err := reg.Get("air"); err != nil {
		t.Errorf("the live client must survive a refused context change: %v", err)
	}

	// A valid context moves the connection and stamps it.
	view, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", ClusterInput{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		KubeconfigContext: "second-ctx",
	})
	if err != nil {
		t.Fatalf("valid context: %v", err)
	}
	if view.KubeconfigContext != "second-ctx" {
		t.Errorf("context = %q, want second-ctx", view.KubeconfigContext)
	}
	if view.ServerHost != second.URL {
		t.Errorf("server_host = %q, want the second server", view.ServerHost)
	}
}

// TestManagerKubeconfigReplacementResetsContext is review issue 1 scenario B: a new
// document replaces the context selection rather than inheriting the old name.
func TestManagerKubeconfigReplacementResetsContext(t *testing.T) {
	first := newFakeAPIServer(t, "first")
	second := newFakeAPIServer(t, "second")
	oldDoc := multiContextKubeconfig("air", first.URL, second.URL, "MARKER-token")

	m, st, _ := managerFor(t, nil)
	st.seed(store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: oldDoc, KubeconfigContext: "first-ctx",
		ServerHost: first.URL,
	})

	// The replacement document declares only new-ctx as its current-context.
	newDoc := kubeconfigDocFor("air", second.URL, "MARKER-new-token", "new-ctx", second.caPEM())
	view, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", ClusterInput{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: newDoc,
		// The console sends an empty context when the operator picked "use the
		// document's current-context".
		KubeconfigContext: "",
	})
	if err != nil {
		t.Fatalf("replace: %v (the old context name must not survive)", err)
	}
	if view.KubeconfigContext != "" {
		t.Errorf("context = %q, want empty so the new current-context applies", view.KubeconfigContext)
	}
	if view.ServerHost != second.URL {
		t.Errorf("server_host = %q, want the new document's endpoint", view.ServerHost)
	}
	if !view.Available {
		t.Errorf("available = false, status_error = %q (the new current-context must resolve)", view.StatusError)
	}
}

// TestManagerAuthTypeSwitchDoesNotInheritInsecureTLS is review issue 2: a switch
// must not carry the previous connection's verification opt-out across.
func TestManagerAuthTypeSwitchDoesNotInheritInsecureTLS(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	cert, key := clientPair(t)

	t.Run("without ca_cert the new connection verifies strictly", func(t *testing.T) {
		m, st, _ := managerFor(t, nil)
		st.seed(store.KubernetesCluster{
			ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
			ServerHost: server.URL, BearerToken: "MARKER-token",
			InsecureSkipTLSVerify: true,
		})

		var probed ConnectionSpec
		m.probe = func(_ context.Context, spec ConnectionSpec) (ProbeResult, error) {
			probed = spec
			return ProbeResult{Reachable: true, ServerVersion: "v1.31.0", ServerHost: spec.ServerHost}, nil
		}
		merged, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", ClusterInput{
			ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerClientCert, Enabled: true,
			ClientCert: cert, ClientKey: key,
		})
		if err != nil {
			t.Fatalf("switch: %v", err)
		}
		if probed.InsecureSkipTLSVerify {
			t.Error("the probe must verify strictly: the old opt-out must not be inherited")
		}
		if merged.InsecureSkipTLSVerify {
			t.Error("the stored record must not inherit the old opt-out")
		}
	})

	t.Run("with ca_cert the switch is not spuriously refused", func(t *testing.T) {
		m, st, _ := managerFor(t, nil)
		st.seed(store.KubernetesCluster{
			ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
			ServerHost: server.URL, BearerToken: "MARKER-token",
			InsecureSkipTLSVerify: true,
		})
		m.probe = probeFunc(nil)

		// A CA plus an inherited true would be ErrTLSConfigConflict. The switch must
		// not produce that.
		view, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", ClusterInput{
			ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerClientCert, Enabled: true,
			ClientCert: cert, ClientKey: key, CACert: server.caPEM(),
		})
		if err != nil {
			t.Fatalf("switch with ca_cert = %v, want success", err)
		}
		if view.InsecureSkipTLSVerify {
			t.Error("the record must verify strictly when a CA is supplied")
		}
		if !view.CAConfigured {
			t.Error("ca_configured must be true")
		}
	})
}

// TestManagerAuditSurvivesNilStore is review issue 3 part 1: an unauthorized call on
// an unwired manager must not panic.
func TestManagerAuditSurvivesNilStore(t *testing.T) {
	sink := &captureSink{}
	m := NewClusterManager(nil, nil, sink)
	// A non-admin principal is rejected before Configured() is consulted, which is
	// exactly the path that used to dereference the nil store.
	notAdmin := Principal{Source: SourceAPI, Role: RoleK8sViewer, Permission: PermissionRead}

	// None of these may panic.
	if _, err := m.UpdateCluster(context.Background(), notAdmin, "air", ClusterInput{}); !errors.Is(err, ErrPermissionDenied) {
		t.Errorf("update = %v, want ErrPermissionDenied", err)
	}
	if err := m.DeleteCluster(context.Background(), notAdmin, "air"); !errors.Is(err, ErrPermissionDenied) {
		t.Errorf("delete = %v, want ErrPermissionDenied", err)
	}
	if _, err := m.TestConnection(context.Background(), notAdmin, "air", ClusterInput{}); !errors.Is(err, ErrPermissionDenied) {
		t.Errorf("test = %v, want ErrPermissionDenied", err)
	}
	// The denials were still audited.
	if got := len(sink.entries()); got == 0 {
		t.Error("a denial on an unwired manager must still be audited")
	}
}

// TestManagerTestConnectionAuditReportsNoRotation is review issue 3 part 2: a test
// never rotates a credential.
func TestManagerTestConnectionAuditReportsNoRotation(t *testing.T) {
	m, _, _ := managerFor(t, nil)
	sink := m.audit.(*captureSink)
	if _, err := m.CreateCluster(context.Background(), adminTestPrincipal(), tokenInput("air", "Air")); err != nil {
		t.Fatalf("create: %v", err)
	}
	sink.stored = nil

	if _, err := m.TestConnection(context.Background(), adminTestPrincipal(), "air", ClusterInput{}); err != nil {
		t.Fatalf("test: %v", err)
	}
	entries := sink.entries()
	if len(entries) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(entries))
	}
	if got := entries[0].Metadata[MetadataCredentialRotated]; got != "false" {
		t.Errorf("credential_rotated = %q, want false (a test never rotates)", got)
	}
}

// TestManagerEditProbeDoesNotStampStoredRecord is review issue 3 part 3: an edit
// probe of an unsaved candidate must not claim the stored credential was verified.
func TestManagerEditProbeDoesNotStampStoredRecord(t *testing.T) {
	m, st, _ := managerFor(t, nil)
	if _, err := m.CreateCluster(context.Background(), adminTestPrincipal(), tokenInput("air", "Air")); err != nil {
		t.Fatalf("create: %v", err)
	}
	// Clear the stamp so a refresh would be visible.
	record, _ := st.get("air")
	record.LastVerifiedAt = nil
	st.seed(record)
	st.mu.Lock()
	st.touchCalls = 0
	st.mu.Unlock()

	// An edit probe that overrides the credential tests a candidate, not the stored
	// record.
	result, err := m.TestConnection(context.Background(), adminTestPrincipal(), "air", ClusterInput{
		AuthType: store.KubernetesAuthAPIServerToken, BearerToken: "MARKER-candidate-token",
	})
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	if !result.Probe.Reachable {
		t.Error("the candidate must be reachable")
	}
	if result.VerifiedAt != nil {
		t.Error("an overriding probe must not report a verification stamp")
	}
	if st.touchCalls != 0 {
		t.Errorf("touch calls = %d, want 0 (the stored record was not tested)", st.touchCalls)
	}
	stored, _ := st.get("air")
	if stored.LastVerifiedAt != nil {
		t.Error("an overriding probe must not stamp the stored record")
	}

	// A probe with no overrides does stamp it.
	st.mu.Lock()
	st.touchCalls = 0
	st.mu.Unlock()
	result, err = m.TestConnection(context.Background(), adminTestPrincipal(), "air", ClusterInput{})
	if err != nil {
		t.Fatalf("plain test: %v", err)
	}
	if result.VerifiedAt == nil {
		t.Error("a plain probe must report a stamp")
	}
	if st.touchCalls != 1 {
		t.Errorf("touch calls = %d, want 1", st.touchCalls)
	}
}

// TestManagerDeleteAuditKeepsMetadata is review issue 3 part 2: the delete row names
// the deleted cluster rather than an empty record.
func TestManagerDeleteAuditKeepsMetadata(t *testing.T) {
	m, _, _ := managerFor(t, nil)
	sink := m.audit.(*captureSink)
	created, err := m.CreateCluster(context.Background(), adminTestPrincipal(), tokenInput("air", "Air"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	sink.stored = nil

	if err := m.DeleteCluster(context.Background(), adminTestPrincipal(), "air"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	entries := sink.entries()
	if len(entries) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(entries))
	}
	entry := entries[0]
	if entry.Action != OperationDeleteCluster {
		t.Errorf("action = %q", entry.Action)
	}
	if got := entry.Metadata[MetadataAuthType]; got != store.KubernetesAuthAPIServerToken {
		t.Errorf("auth_type = %q, want the deleted cluster's type", got)
	}
	if got := entry.Metadata[MetadataServerHost]; got != created.ServerHost {
		t.Errorf("server_host = %q, want %q", got, created.ServerHost)
	}
	if got := entry.Metadata[MetadataEnabled]; got != "true" {
		t.Errorf("enabled = %q, want true (the record was enabled)", got)
	}
}

// TestAPIServerRejectsNonRootPath is review issue 4 part 1.
func TestAPIServerRejectsNonRootPath(t *testing.T) {
	for _, host := range []string{
		"https://air.example.test:6443/subpath",
		"https://air.example.test:6443/k8s/clusters/c-1",
	} {
		if _, err := BuildRESTConfig(ConnectionSpec{
			ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
			ServerHost: host, BearerToken: "MARKER-token",
		}); !errors.Is(err, ErrAPIServerInvalid) {
			t.Errorf("build(%q) = %v, want ErrAPIServerInvalid", host, err)
		}
	}
	// A bare root path is still accepted: it is the same endpoint written explicitly.
	if _, err := BuildRESTConfig(ConnectionSpec{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: "https://air.example.test:6443/", BearerToken: "MARKER-token",
	}); err != nil {
		t.Errorf("a root path must be accepted: %v", err)
	}
}

// TestKubeconfigRejectsImpersonateUID is review issue 4 part 2.
func TestKubeconfigRejectsImpersonateUID(t *testing.T) {
	doc := `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster: {server: "https://air.example.test"}
contexts:
- name: c
  context: {cluster: c, user: u}
current-context: c
users:
- name: u
  user:
    token: MARKER-token
    as-uid: "1000"
`
	_, err := BuildRESTConfig(ConnectionSpec{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: doc,
	})
	if !errors.Is(err, ErrKubeconfigUnsafe) {
		t.Fatalf("build = %v, want ErrKubeconfigUnsafe for as-uid", err)
	}
}

// TestKubeconfigRejectsSingleSidedClientCert is review issue 4 part 2: a certificate
// without its key is refused before any request.
func TestKubeconfigRejectsSingleSidedClientCert(t *testing.T) {
	cert, _ := clientPair(t)
	// clientcmd only reads inline data through the *-data fields, so the document is
	// written as base64.
	encoded := base64Std(cert)
	doc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: c
  cluster: {server: "https://air.example.test", insecure-skip-tls-verify: true}
contexts:
- name: c
  context: {cluster: c, user: u}
current-context: c
users:
- name: u
  user:
    client-certificate-data: %s
`, encoded)
	_, err := BuildRESTConfig(ConnectionSpec{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: doc,
	})
	// Either sentinel is acceptable here: the point is that the document is refused
	// before a request is attempted. clientcmd itself rejects an unmatched pair, and
	// checkUsable refuses it too when it is reached — see
	// TestCheckUsableRequiresBothHalvesOfAClientPair.
	if err == nil {
		t.Fatal("a certificate without its key must be refused")
	}
	if !errors.Is(err, ErrCredentialUnavailable) && !errors.Is(err, ErrKubeconfigInvalid) {
		t.Fatalf("build = %v, want a controlled sentinel", err)
	}
}

// TestCheckUsableRequiresBothHalvesOfAClientPair is review issue 4 part 2 at the
// unit level: a config carrying a certificate and no key is not "usable".
func TestCheckUsableRequiresBothHalvesOfAClientPair(t *testing.T) {
	certOnly := &rest.Config{Host: "https://air.example.test"}
	certOnly.CertData = []byte("MARKER-cert")
	if err := checkUsable(certOnly); !errors.Is(err, ErrCredentialUnavailable) {
		t.Errorf("cert without key = %v, want ErrCredentialUnavailable", err)
	}

	keyOnly := &rest.Config{Host: "https://air.example.test"}
	keyOnly.KeyData = []byte("MARKER-key")
	if err := checkUsable(keyOnly); !errors.Is(err, ErrCredentialUnavailable) {
		t.Errorf("key without cert = %v, want ErrCredentialUnavailable", err)
	}

	both := &rest.Config{Host: "https://air.example.test"}
	both.CertData = []byte("MARKER-cert")
	both.KeyData = []byte("MARKER-key")
	if err := checkUsable(both); err != nil {
		t.Errorf("a complete pair = %v, want nil", err)
	}
}

// TestKubeconfigRejectsExtensions is review issue 4 part 2: top-level and context
// extensions are refused.
func TestKubeconfigRejectsExtensions(t *testing.T) {
	base := `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster: {server: "https://air.example.test"}
contexts:
- name: c
  context: {cluster: c, user: u}
current-context: c
users:
- name: u
  user: {token: MARKER-token}
%s
`
	cases := map[string]string{
		"top-level extension": "\nextensions:\n- name: plugin\n  extension: {x: 1}",
		"context extension":   "",
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			doc := fmt.Sprintf(base, extra)
			if name == "context extension" {
				doc = `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster: {server: "https://air.example.test"}
contexts:
- name: c
  context:
    cluster: c
    user: u
    extensions:
    - name: plugin
      extension: {x: 1}
current-context: c
users:
- name: u
  user: {token: MARKER-token}
`
			}
			if _, err := BuildRESTConfig(ConnectionSpec{
				ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
				Kubeconfig: doc,
			}); !errors.Is(err, ErrKubeconfigUnsafe) {
				t.Errorf("build = %v, want ErrKubeconfigUnsafe", err)
			}
		})
	}
}

// base64Std encodes a PEM document the way a kubeconfig's *-data field expects.
func base64Std(pemText string) string { return base64.StdEncoding.EncodeToString([]byte(pemText)) }

// TestManagerAuditRedactsRejectedServerHost is the review round 2 regression.
//
// A rejected submission is exactly where a credential gets planted: an operator or
// attacker who puts userinfo or a query parameter into api_server has the request
// refused, and the refusal writes the audit row. Copying the raw value would
// persist the secret into audit_logs and render it on /audit-logs, so every path
// into MetadataServerHost must go through displayServer.
func TestManagerAuditRedactsRejectedServerHost(t *testing.T) {
	const (
		userinfoSecret = "MARKER-userinfo-secret"
		querySecret    = "MARKER-query-secret"
		wantHost       = "https://air.example.test:6443"
	)
	poisoned := "https://user:" + userinfoSecret + "@air.example.test:6443/p?token=" + querySecret

	t.Run("create", func(t *testing.T) {
		m, _, _ := managerFor(t, nil)
		sink := m.audit.(*captureSink)
		in := tokenInput("air", "Air")
		in.ServerHost = poisoned
		if _, err := m.CreateCluster(context.Background(), adminTestPrincipal(), in); !errors.Is(err, ErrAPIServerInvalid) {
			t.Fatalf("create = %v, want ErrAPIServerInvalid", err)
		}
		assertRedactedAuditHost(t, sink, OperationCreateCluster, wantHost, userinfoSecret, querySecret)
	})

	t.Run("update", func(t *testing.T) {
		m, st, _ := managerFor(t, nil)
		sink := m.audit.(*captureSink)
		st.seed(store.KubernetesCluster{
			ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
			ServerHost: wantHost, BearerToken: "MARKER-token",
		})
		if _, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", ClusterInput{
			ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, ServerHost: poisoned,
		}); !errors.Is(err, ErrAPIServerInvalid) {
			t.Fatalf("update = %v, want ErrAPIServerInvalid", err)
		}
		assertRedactedAuditHost(t, sink, OperationUpdateCluster, wantHost, userinfoSecret, querySecret)
	})

	t.Run("test connection", func(t *testing.T) {
		m, st, _ := managerFor(t, nil)
		sink := m.audit.(*captureSink)
		st.seed(store.KubernetesCluster{
			ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
			ServerHost: wantHost, BearerToken: "MARKER-token",
		})
		if _, err := m.TestConnection(context.Background(), adminTestPrincipal(), "air", ClusterInput{
			AuthType: store.KubernetesAuthAPIServerToken, ServerHost: poisoned,
		}); !errors.Is(err, ErrAPIServerInvalid) {
			t.Fatalf("test = %v, want ErrAPIServerInvalid", err)
		}
		assertRedactedAuditHost(t, sink, OperationTestCluster, wantHost, userinfoSecret, querySecret)
	})

	// The stored record's host is redacted too: a legacy row written before this
	// fix could carry a credential, and reading it back must not re-publish it.
	t.Run("stored record with a credential", func(t *testing.T) {
		m, st, _ := managerFor(t, nil)
		sink := m.audit.(*captureSink)
		st.seed(store.KubernetesCluster{
			ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
			ServerHost: poisoned, BearerToken: "MARKER-token",
		})
		// A metadata-only update is audited from the stored record.
		if _, err := m.UpdateCluster(context.Background(), adminTestPrincipal(), "air", ClusterInput{
			ID: "air", Name: "Renamed", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		}); err != nil {
			t.Fatalf("update: %v", err)
		}
		assertRedactedAuditHost(t, sink, OperationUpdateCluster, wantHost, userinfoSecret, querySecret)
	})
}

// assertRedactedAuditHost proves the audit row for operation names only the redacted
// host and carries no fragment of the submitted credential.
func assertRedactedAuditHost(t *testing.T, sink *captureSink, operation, wantHost string, secrets ...string) {
	t.Helper()
	entries := sink.entries()
	if len(entries) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(entries))
	}
	entry := entries[0]
	if entry.Action != operation {
		t.Errorf("action = %q, want %q", entry.Action, operation)
	}
	if got := entry.Metadata[MetadataServerHost]; got != wantHost {
		t.Errorf("metadata server_host = %q, want %q", got, wantHost)
	}
	rendered := fmt.Sprintf("%+v", entry)
	for _, secret := range append([]string{"MARKER", "user:", "@air.example.test:6443/p", "token="}, secrets...) {
		if strings.Contains(rendered, secret) {
			t.Errorf("the audit row leaked %q: %s", secret, rendered)
		}
	}
}
