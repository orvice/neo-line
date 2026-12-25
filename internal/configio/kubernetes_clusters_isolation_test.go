package configio

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/store"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// The configuration export/import boundary with the Kubernetes cluster collection.
//
// Cluster connections hold kubeconfigs, bearer tokens and client keys. They are
// managed from the console and are explicitly out of scope for the configuration
// document, which is a monitoring-configuration interchange format: an operator
// pastes an export into a file, emails it, or commits it. A credential in that
// document would travel with it.

// clusterMarkers are distinctive values planted in the cluster collection. None is
// a real credential; each is a marker so a leak is unambiguous.
const (
	leakKubeconfig  = "MARKER-kubeconfig-DO-NOT-EXPORT"
	leakBearerToken = "MARKER-bearer-token-DO-NOT-EXPORT"
	leakClientCert  = "MARKER-client-cert-DO-NOT-EXPORT"
	leakClientKey   = "MARKER-client-key-DO-NOT-EXPORT"
	leakCACert      = "MARKER-ca-cert-DO-NOT-EXPORT"
)

// TestExportNeverIncludesKubernetesClusterCredentials proves a populated cluster
// collection is invisible to Export.
//
// The check is a substring sweep over the whole rendered document rather than a
// field assertion: it catches a leak introduced by a new struct field or a new
// section, which a field assertion would miss.
func TestExportNeverIncludesKubernetesClusterCredentials(t *testing.T) {
	ctx := context.Background()
	fake := &fakeStore{}
	clusters := &clusterAwareStore{fakeStore: fake}
	for _, record := range []store.KubernetesCluster{
		{
			ID: "kc-air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
			ServerHost: "https://air.example.test:6443", Kubeconfig: leakKubeconfig,
		},
		{
			ID: "kc-token", Name: "Token", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
			ServerHost: "https://token.example.test:6443", BearerToken: leakBearerToken, CACert: leakCACert,
		},
		{
			ID: "kc-mtls", Name: "MTLS", AuthType: store.KubernetesAuthAPIServerClientCert, Enabled: true,
			ServerHost: "https://mtls.example.test:6443", ClientCert: leakClientCert, ClientKey: leakClientKey,
		},
	} {
		if _, err := clusters.CreateKubernetesCluster(ctx, record); err != nil {
			t.Fatalf("seed %s: %v", record.ID, err)
		}
	}

	document, err := Export(ctx, clusters, time.Now())
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	text := string(document)

	// No credential material.
	for _, secret := range []string{leakKubeconfig, leakBearerToken, leakClientCert, leakClientKey, leakCACert, "MARKER"} {
		if strings.Contains(text, secret) {
			t.Errorf("the export leaked %q:\n%s", secret, text)
		}
	}
	// No cluster record at all: not even the redacted metadata, because the
	// document is a monitoring-configuration format and a cluster section would
	// invite an operator to expect it to round-trip.
	for _, marker := range []string{"kc-air", "kc-token", "kc-mtls", "air.example.test", "token.example.test", "mtls.example.test", "kubernetes_clusters", "kubeconfig"} {
		if strings.Contains(text, marker) {
			t.Errorf("the export mentions %q, but cluster connections are not part of the config document:\n%s", marker, text)
		}
	}

	// The document is still a valid config file with the expected shape.
	var decoded File
	if err := json.Unmarshal(document, &decoded); err != nil {
		t.Fatalf("the export is not valid JSON: %v", err)
	}
	if decoded.Version != Version {
		t.Errorf("version = %d, want %d", decoded.Version, Version)
	}
}

// TestExportWithClustersStillExportsMonitoringConfig proves the cluster collection
// being populated does not disturb the monitoring configuration the document does
// carry.
func TestExportWithClustersStillExportsMonitoringConfig(t *testing.T) {
	ctx := context.Background()
	fake := &fakeStore{servers: []store.Server{{ID: "srv-1", Name: "web-1", Host: "10.0.0.1", Enabled: true}}}
	clusters := &clusterAwareStore{fakeStore: fake}
	if _, err := clusters.CreateKubernetesCluster(ctx, store.KubernetesCluster{
		ID: "kc-air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: leakKubeconfig,
	}); err != nil {
		t.Fatalf("seed cluster: %v", err)
	}

	document, err := Export(ctx, clusters, time.Now())
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	var decoded File
	if err := json.Unmarshal(document, &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(decoded.Servers) != 1 || decoded.Servers[0].ID != "srv-1" {
		t.Fatalf("servers = %+v, want the seeded server", decoded.Servers)
	}
	if strings.Contains(string(document), leakKubeconfig) {
		t.Error("the export leaked the kubeconfig")
	}
}

// TestImportRejectsKubernetesClusterSection proves an import document naming a
// cluster section is refused rather than silently ignoring it.
//
// Silently ignoring it would be the dangerous answer: an operator who exports from
// one deployment and imports into another would believe the clusters travelled,
// while nothing was applied and no error explained why.
func TestImportRejectsKubernetesClusterSection(t *testing.T) {
	documents := map[string]string{
		"top-level kubernetes_clusters": `{
			"version": 1,
			"exported_at": "2026-01-01T00:00:00Z",
			"kubernetes_clusters": [{"id": "air", "kubeconfig": "MARKER"}]
		}`,
		"top-level kubernetes": `{
			"version": 1,
			"exported_at": "2026-01-01T00:00:00Z",
			"kubernetes": {"clusters": []}
		}`,
		"cluster inside a server": `{
			"version": 1,
			"exported_at": "2026-01-01T00:00:00Z",
			"servers": [{"id": "s1", "name": "s1", "host": "10.0.0.1", "kubernetes_clusters": []}]
		}`,
	}
	for name, document := range documents {
		t.Run(name, func(t *testing.T) {
			_, err := Import(context.Background(), &clusterAwareStore{fakeStore: &fakeStore{}}, []byte(document), Options{Mode: ModeMerge, DryRun: true})
			if err == nil {
				t.Fatal("an import naming a cluster section must be refused")
			}
			if !strings.Contains(err.Error(), "invalid import input") {
				t.Errorf("error = %v, want an ErrInvalidInput wrapper", err)
			}
		})
	}
}

// TestImportThenExportRoundTripDropsNoMonitoringConfig proves the round trip still
// works with a populated cluster collection: the boundary must not be implemented by
// breaking the existing format.
func TestImportThenExportRoundTripDropsNoMonitoringConfig(t *testing.T) {
	ctx := context.Background()
	clusters := &clusterAwareStore{fakeStore: &fakeStore{}}
	if _, err := clusters.CreateKubernetesCluster(ctx, store.KubernetesCluster{
		ID: "kc-air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		BearerToken: leakBearerToken,
	}); err != nil {
		t.Fatalf("seed cluster: %v", err)
	}

	document := []byte(`{
		"version": 1,
		"exported_at": "2026-01-01T00:00:00Z",
		"settings": {"site_name": "NeoLine", "status_page_title": "Status"},
		"notify_groups": [{"id": "ng-1", "name": "ops", "channels": [{"type": "webhook", "target": "https://example.test/hook"}]}],
		"servers": [{"id": "srv-1", "name": "web-1", "host": "10.0.0.1", "enabled": true}]
	}`)
	report, err := Import(ctx, clusters, document, Options{Mode: ModeUpsert})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if len(report.Errors) != 0 {
		t.Fatalf("import errors = %+v", report.Errors)
	}

	exported, err := Export(ctx, clusters, time.Now())
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	var decoded File
	if err := json.Unmarshal(exported, &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if decoded.Settings == nil || decoded.Settings.SiteName != "NeoLine" {
		t.Errorf("settings = %+v", decoded.Settings)
	}
	if len(decoded.NotifyGroups) != 1 {
		t.Errorf("notify groups = %+v", decoded.NotifyGroups)
	}
	if len(decoded.Servers) != 1 {
		t.Errorf("servers = %+v", decoded.Servers)
	}
	// The cluster is still not exported, and its credential is still not leaked.
	if strings.Contains(string(exported), leakBearerToken) {
		t.Error("the round trip leaked the cluster credential")
	}
	if strings.Contains(string(exported), "kc-air") {
		t.Error("the round trip exported the cluster record")
	}
}

// clusterAwareStore is the configio Store with a Kubernetes cluster collection
// attached.
//
// The wrapper exists because configio.Store is deliberately narrow: the export
// format has no cluster section, so the package never asks for one. Attaching a
// populated collection and proving Export ignores it is the point of these tests,
// and it must be done without widening the interface the package depends on.
type clusterAwareStore struct {
	*fakeStore
	clusters store.KubernetesClusterStore
}

// CreateKubernetesCluster seeds one record, so a test can prove the export ignores
// it. It is not part of configio.Store; only these tests call it.
func (c *clusterAwareStore) CreateKubernetesCluster(ctx context.Context, record store.KubernetesCluster) (store.KubernetesCluster, error) {
	if c.clusters == nil {
		c.clusters = newMemoryClusters()
	}
	return c.clusters.CreateKubernetesCluster(ctx, record)
}

// newMemoryClusters returns a minimal in-test cluster store. It is a local
// implementation rather than storetest.Memory because that type embeds the wide
// store and would panic on the settings and server calls Export makes.
func newMemoryClusters() store.KubernetesClusterStore {
	return &memoryClusters{records: map[string]store.KubernetesCluster{}}
}

type memoryClusters struct {
	records map[string]store.KubernetesCluster
}

func (m *memoryClusters) ListKubernetesClusters(context.Context, int64, string) ([]store.KubernetesCluster, string, error) {
	out := make([]store.KubernetesCluster, 0, len(m.records))
	for _, record := range m.records {
		out = append(out, record)
	}
	return out, "", nil
}

func (m *memoryClusters) GetKubernetesCluster(_ context.Context, id string) (store.KubernetesCluster, error) {
	record, ok := m.records[id]
	if !ok {
		return store.KubernetesCluster{}, mongo.ErrNoDocuments
	}
	return record, nil
}

func (m *memoryClusters) CreateKubernetesCluster(_ context.Context, record store.KubernetesCluster) (store.KubernetesCluster, error) {
	if _, exists := m.records[record.ID]; exists {
		return store.KubernetesCluster{}, store.ErrKubernetesClusterIDTaken
	}
	m.records[record.ID] = record
	return record, nil
}

func (m *memoryClusters) UpdateKubernetesCluster(_ context.Context, id string, record store.KubernetesCluster) (store.KubernetesCluster, error) {
	if _, exists := m.records[id]; !exists {
		return store.KubernetesCluster{}, mongo.ErrNoDocuments
	}
	m.records[id] = record
	return record, nil
}

func (m *memoryClusters) DeleteKubernetesCluster(_ context.Context, id string) error {
	delete(m.records, id)
	return nil
}

func (m *memoryClusters) TouchKubernetesClusterVerifiedAt(context.Context, string, time.Time) error {
	return nil
}
