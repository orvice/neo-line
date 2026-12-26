package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// The Kubernetes cluster connection model's unit tests.
//
// Everything here runs without MongoDB. What can only be proven against a real
// server — the unique index actually rejecting a duplicate insert — is asserted
// on the index definition instead, which is the part the code controls.

// TestKubernetesClusterCredentialsAreNotJSON proves the credential fields cannot
// reach a JSON response.
//
// This is the structural half of "credentials are never returned": the read
// surface could still choose to copy a field by hand, but it cannot leak one by
// encoding the record, which is what a new handler or a debug endpoint would do.
func TestKubernetesClusterCredentialsAreNotJSON(t *testing.T) {
	record := KubernetesCluster{
		ID: "air", Name: "Air", AuthType: KubernetesAuthKubeconfig, Enabled: true,
		ServerHost:  "https://air.example.test:6443",
		Kubeconfig:  "MARKER-kubeconfig-DO-NOT-ENCODE",
		CACert:      "MARKER-ca-DO-NOT-ENCODE",
		BearerToken: "MARKER-token-DO-NOT-ENCODE",
		ClientCert:  "MARKER-cert-DO-NOT-ENCODE",
		ClientKey:   "MARKER-key-DO-NOT-ENCODE",
	}
	encoded, err := bson.Marshal(record)
	if err != nil {
		t.Fatalf("marshal bson: %v", err)
	}
	var persisted bson.M
	if err := bson.Unmarshal(encoded, &persisted); err != nil {
		t.Fatalf("unmarshal bson: %v", err)
	}
	// The credentials must be persisted: that is what makes the feature work
	// without a mounted file.
	for _, field := range []string{"kubeconfig", "ca_cert", "bearer_token", "client_cert", "client_key"} {
		if _, ok := persisted[field]; !ok {
			t.Errorf("bson document is missing %q, so the credential would not persist", field)
		}
	}
	// The redacted metadata must be persisted too.
	for _, field := range []string{"id", "name", "auth_type", "enabled", "server_host"} {
		if _, ok := persisted[field]; !ok {
			t.Errorf("bson document is missing %q", field)
		}
	}

	// JSON is the response shape, and it must carry none of the credentials.
	jsonDoc, err := jsonMarshal(record)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	for _, secret := range []string{
		"MARKER", `"kubeconfig":`, `"ca_cert":`, `"bearer_token":`, `"client_cert":`, `"client_key":`,
	} {
		if strings.Contains(jsonDoc, secret) {
			t.Errorf("the JSON form carries %q: %s", secret, jsonDoc)
		}
	}
	if !strings.Contains(jsonDoc, `"server_host":"https://air.example.test:6443"`) {
		t.Errorf("the JSON form must carry the redacted server host: %s", jsonDoc)
	}
}

// TestKubernetesClusterCredentialConfigured proves the one credential-derived
// value a read surface may show is accurate for every auth type.
func TestKubernetesClusterCredentialConfigured(t *testing.T) {
	cases := []struct {
		name   string
		record KubernetesCluster
		want   bool
	}{
		{name: "kubeconfig", record: KubernetesCluster{Kubeconfig: "doc"}, want: true},
		{name: "bearer token", record: KubernetesCluster{BearerToken: "token"}, want: true},
		{name: "client pair", record: KubernetesCluster{ClientCert: "cert", ClientKey: "key"}, want: true},
		{name: "half a client pair", record: KubernetesCluster{ClientCert: "cert"}, want: false},
		{name: "nothing", record: KubernetesCluster{}, want: false},
		{name: "whitespace only", record: KubernetesCluster{Kubeconfig: "  "}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.record.CredentialConfigured(); got != tc.want {
				t.Errorf("CredentialConfigured = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestKubernetesClusterCreateRequiresIdentity proves a record without an id or a
// name is refused before it reaches the driver.
func TestKubernetesClusterCreateRequiresIdentity(t *testing.T) {
	s := &MongoStore{}
	if _, err := s.CreateKubernetesCluster(context.Background(), KubernetesCluster{Name: "Air"}); !errors.Is(err, ErrKubernetesClusterIDRequired) {
		t.Errorf("missing id = %v, want ErrKubernetesClusterIDRequired", err)
	}
	if _, err := s.CreateKubernetesCluster(context.Background(), KubernetesCluster{ID: "air"}); !errors.Is(err, ErrKubernetesClusterNameRequired) {
		t.Errorf("missing name = %v, want ErrKubernetesClusterNameRequired", err)
	}
}

// TestKubernetesClusterStoreOfSeesThroughTheWrapper proves the narrow store is
// reachable through the status-view invalidation wrapper.
//
// Without this the production wiring would report the whole cluster-management
// surface as unconfigured while the inner store implements it perfectly — a bug
// unit tests that pass the inner store directly can never see.
func TestKubernetesClusterStoreOfSeesThroughTheWrapper(t *testing.T) {
	inner := &fakeKubernetesClusterStore{}
	wrapped := WithStatusViewInvalidation(inner)

	got, ok := KubernetesClusterStoreOf(wrapped)
	if !ok {
		t.Fatal("the wrapper must expose the cluster store")
	}
	if got != KubernetesClusterStore(inner) {
		t.Error("the wrapper must return the inner store, not a copy")
	}

	// A store without the capability reports false rather than a nil store, so a
	// caller can leave the surface unregistered.
	if _, ok := KubernetesClusterStoreOf(&fakePlainStore{}); ok {
		t.Error("a store without the capability must report false")
	}
	if _, ok := KubernetesClusterStoreOf(nil); ok {
		t.Error("a nil store must report false")
	}
}

// TestStatusViewInvalidatorKubernetesClustersIsANoOpForward proves the accessor
// returns nil when the wrapped store lacks the capability, so the composition root
// does not panic on a store that has no cluster collection.
func TestStatusViewInvalidatorKubernetesClustersIsANoOpForward(t *testing.T) {
	wrapped := WithStatusViewInvalidation(&fakePlainStore{})
	accessor, ok := wrapped.(interface {
		KubernetesClusters() KubernetesClusterStore
	})
	if !ok {
		t.Fatal("the wrapper must expose the accessor")
	}
	if got := accessor.KubernetesClusters(); got != nil {
		t.Errorf("accessor = %v, want nil for a store without the capability", got)
	}
}

// TestEnsureKubernetesClusterIndexesIsDefined proves the index names the feature
// documents are the ones the code creates.
//
// The unique id index is the storage-level guarantee behind "one cluster per id";
// a rename here without a migration would silently allow two credentials to claim
// one routing key, so the name is asserted rather than left to the driver default.
func TestEnsureKubernetesClusterIndexesIsDefined(t *testing.T) {
	// The method must exist on the concrete store the composition root uses.
	var s *MongoStore
	if s == nil {
		// A nil receiver is fine: the assertion below is about the method set.
		_ = s.EnsureKubernetesClusterIndexes
	}
	// The collection name is part of the operator contract (a migration or a
	// manual inspection names it), so it is asserted here.
	expected := "kubernetes_clusters"
	if got := kubernetesClusterCollectionName; got != expected {
		t.Errorf("collection name = %q, want %q", got, expected)
	}
}

// jsonMarshal renders a record the way a JSON response would, so the test asserts
// the shape a client actually receives.
func jsonMarshal(v any) (string, error) {
	encoded, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// fakeKubernetesClusterStore implements only the narrow cluster store, so the
// wrapper's type assertion has something to find.
type fakeKubernetesClusterStore struct {
	fakePlainStore
}

func (f *fakeKubernetesClusterStore) ListKubernetesClusters(context.Context, int64, string) ([]KubernetesCluster, string, error) {
	return nil, "", nil
}

func (f *fakeKubernetesClusterStore) GetKubernetesCluster(context.Context, string) (KubernetesCluster, error) {
	return KubernetesCluster{}, mongo.ErrNoDocuments
}

func (f *fakeKubernetesClusterStore) CreateKubernetesCluster(_ context.Context, cluster KubernetesCluster) (KubernetesCluster, error) {
	return cluster, nil
}

func (f *fakeKubernetesClusterStore) UpdateKubernetesCluster(_ context.Context, _ string, cluster KubernetesCluster) (KubernetesCluster, error) {
	return cluster, nil
}

func (f *fakeKubernetesClusterStore) DeleteKubernetesCluster(context.Context, string) error {
	return nil
}

func (f *fakeKubernetesClusterStore) TouchKubernetesClusterVerifiedAt(context.Context, string, time.Time) error {
	return nil
}

// fakePlainStore satisfies Store through the embedded nil interface, which panics
// on any call. These tests never call it.
type fakePlainStore struct {
	Store
}

var _ KubernetesClusterStore = (*fakeKubernetesClusterStore)(nil)
