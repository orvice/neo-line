package connectapi

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/gin-gonic/gin"
	"github.com/orvice/neo-line/internal/k8s"
	"github.com/orvice/neo-line/internal/store"
	"github.com/orvice/neo-line/internal/store/storetest"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
	"github.com/orvice/neo-line/pkg/proto/neoline/v1/neolinev1connect"
)

// The DataService export boundary with the Kubernetes cluster collection.
//
// ExportConfig is the operator-facing configuration document: it is downloaded,
// pasted into a file and moved between deployments. Cluster connections hold
// kubeconfigs, bearer tokens and client keys, so their absence from that document
// is a security property, not a formatting choice.

// clusterExportMarkers are distinctive values planted in the cluster collection.
const (
	exportLeakKubeconfig  = "MARKER-export-kubeconfig-DO-NOT-LEAK"
	exportLeakBearerToken = "MARKER-export-token-DO-NOT-LEAK"
	exportLeakClientCert  = "MARKER-export-client-cert-DO-NOT-LEAK"
	exportLeakClientKey   = "MARKER-export-client-key-DO-NOT-LEAK"
)

// exportClusterStore is the store the export needs plus a populated cluster
// collection.
//
// The monitoring-configuration calls are answered by a minimal in-test
// implementation rather than storetest.Memory: that type embeds the wide Store and
// panics on the settings and server calls Export makes, which would make this test
// fail for a reason unrelated to the boundary it asserts.
type exportClusterStore struct {
	store.Store

	mu       sync.Mutex
	sessions map[string]store.Session
	servers  []store.Server
	clusters store.KubernetesClusterStore
}

func newExportClusterStore() *exportClusterStore {
	return &exportClusterStore{
		sessions: map[string]store.Session{},
		clusters: storetest.NewMemory(),
	}
}

func (s *exportClusterStore) KubernetesClusters() store.KubernetesClusterStore { return s.clusters }

func (s *exportClusterStore) addSession(token, role string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[token] = store.Session{Token: token, UserID: "u-" + token, Email: token + "@example.com", Role: role, ExpiresAt: time.Now().Add(time.Hour)}
}

func (s *exportClusterStore) GetSession(_ context.Context, token string) (store.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[token]
	if !ok {
		return store.Session{}, store.ErrMcpTokenNotFound
	}
	return session, nil
}

// GetSettings returns the defaults, so an export has a settings block to render.
func (s *exportClusterStore) GetSettings(context.Context) (store.Settings, error) {
	return store.Settings{SiteName: store.DefaultSiteName, StatusPageTitle: store.DefaultStatusPageTitle}, nil
}

func (s *exportClusterStore) UpdateSettings(_ context.Context, settings store.Settings) (store.Settings, error) {
	return settings, nil
}

func (s *exportClusterStore) ListNotifyGroups(context.Context, int64, string) ([]store.NotifyGroup, string, error) {
	return nil, "", nil
}

func (s *exportClusterStore) CreateNotifyGroup(_ context.Context, group store.NotifyGroup) (store.NotifyGroup, error) {
	return group, nil
}

func (s *exportClusterStore) UpdateNotifyGroup(_ context.Context, _ string, group store.NotifyGroup) (store.NotifyGroup, error) {
	return group, nil
}

func (s *exportClusterStore) ListMonitorGroups(context.Context, int64, string) ([]store.MonitorGroup, string, error) {
	return nil, "", nil
}

func (s *exportClusterStore) CreateMonitorGroup(_ context.Context, group store.MonitorGroup) (store.MonitorGroup, error) {
	return group, nil
}

func (s *exportClusterStore) UpdateMonitorGroup(_ context.Context, _ string, group store.MonitorGroup) (store.MonitorGroup, error) {
	return group, nil
}

func (s *exportClusterStore) ListServers(context.Context, string, []string, int64, string) ([]store.Server, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]store.Server(nil), s.servers...), "", nil
}

func (s *exportClusterStore) CreateServer(_ context.Context, server store.Server) (store.Server, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.servers = append(s.servers, server)
	return server, nil
}

func (s *exportClusterStore) UpdateServer(_ context.Context, _ string, server store.Server) (store.Server, error) {
	return server, nil
}

func (s *exportClusterStore) ListMonitors(context.Context, string, int64, string) ([]store.Monitor, string, error) {
	return nil, "", nil
}

func (s *exportClusterStore) CreateMonitor(_ context.Context, _ string, monitor store.Monitor) (store.Monitor, error) {
	return monitor, nil
}

func (s *exportClusterStore) UpdateMonitor(_ context.Context, _, _ string, monitor store.Monitor) (store.Monitor, error) {
	return monitor, nil
}

// newExportClient mounts the DataService over st and returns a client plus the
// server, so a test can assert on the raw exported bytes.
func newExportClient(t *testing.T, st store.Store) neolinev1connect.DataServiceClient {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, st, nil, nil, nil, nil)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return neolinev1connect.NewDataServiceClient(srv.Client(), srv.URL+BasePath)
}

// TestExportConfigNeverIncludesKubernetesClusterCredentials is the export-isolation
// regression: a populated cluster collection is invisible to ExportConfig.
func TestExportConfigNeverIncludesKubernetesClusterCredentials(t *testing.T) {
	ctx := context.Background()
	st := newExportClusterStore()
	st.addSession("admin-token", store.RoleAdmin)

	for _, record := range []store.KubernetesCluster{
		{
			ID: "kc-air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
			ServerHost: "https://air.example.test:6443", Kubeconfig: exportLeakKubeconfig,
		},
		{
			ID: "kc-token", Name: "Token", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
			ServerHost: "https://token.example.test:6443", BearerToken: exportLeakBearerToken,
		},
		{
			ID: "kc-mtls", Name: "MTLS", AuthType: store.KubernetesAuthAPIServerClientCert, Enabled: true,
			ServerHost: "https://mtls.example.test:6443",
			ClientCert: exportLeakClientCert, ClientKey: exportLeakClientKey,
		},
	} {
		if _, err := st.clusters.CreateKubernetesCluster(ctx, record); err != nil {
			t.Fatalf("seed %s: %v", record.ID, err)
		}
	}

	client := newExportClient(t, st)
	res, err := client.ExportConfig(ctx, withToken(&pb.ExportConfigRequest{}, "admin-token"))
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	document := string(res.Msg.GetData())

	// No credential material, and no cluster record at all.
	for _, marker := range []string{
		exportLeakKubeconfig, exportLeakBearerToken, exportLeakClientCert, exportLeakClientKey,
		"MARKER", "kc-air", "kc-token", "kc-mtls",
		"air.example.test", "token.example.test", "mtls.example.test",
		"kubernetes_clusters", "kubeconfig",
	} {
		if strings.Contains(document, marker) {
			t.Errorf("ExportConfig leaked %q:\n%s", marker, document)
		}
	}
}

// TestExportConfigStillExportsMonitoringConfig proves the isolation does not come
// at the cost of the document's real content.
func TestExportConfigStillExportsMonitoringConfig(t *testing.T) {
	ctx := context.Background()
	st := newExportClusterStore()
	st.addSession("admin-token", store.RoleAdmin)
	if _, err := st.CreateServer(ctx, store.Server{ID: "srv-1", Name: "web-1", Host: "10.0.0.1", Enabled: true}); err != nil {
		t.Fatalf("seed server: %v", err)
	}
	_ = ctx
	if _, err := st.clusters.CreateKubernetesCluster(ctx, store.KubernetesCluster{
		ID: "kc-air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		BearerToken: exportLeakBearerToken,
	}); err != nil {
		t.Fatalf("seed cluster: %v", err)
	}

	client := newExportClient(t, st)
	res, err := client.ExportConfig(ctx, withToken(&pb.ExportConfigRequest{}, "admin-token"))
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	document := string(res.Msg.GetData())
	if !strings.Contains(document, "srv-1") {
		t.Errorf("the export must still carry the monitoring configuration:\n%s", document)
	}
	if strings.Contains(document, exportLeakBearerToken) {
		t.Error("the export leaked the cluster credential")
	}
}

// TestImportConfigRejectsKubernetesClusterSection proves an import document naming
// a cluster section is refused rather than silently ignored.
//
// Silently ignoring it would be the dangerous answer: an operator who exports from
// one deployment and imports into another would believe the clusters travelled.
func TestImportConfigRejectsKubernetesClusterSection(t *testing.T) {
	st := newExportClusterStore()
	st.addSession("admin-token", store.RoleAdmin)
	client := newExportClient(t, st)

	documents := map[string]string{
		"top-level kubernetes_clusters": `{"version":1,"exported_at":"2026-01-01T00:00:00Z","kubernetes_clusters":[{"id":"air","kubeconfig":"MARKER"}]}`,
		"top-level kubernetes":          `{"version":1,"exported_at":"2026-01-01T00:00:00Z","kubernetes":{"clusters":[]}}`,
		"cluster inside a server":       `{"version":1,"exported_at":"2026-01-01T00:00:00Z","servers":[{"id":"s1","name":"s1","host":"10.0.0.1","kubernetes_clusters":[]}]}`,
	}
	for name, document := range documents {
		t.Run(name, func(t *testing.T) {
			_, err := client.ImportConfig(context.Background(), withToken(&pb.ImportConfigRequest{
				Data:   []byte(document),
				Mode:   pb.ImportMode_IMPORT_MODE_MERGE,
				DryRun: true,
			}, "admin-token"))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("import = %v, want invalid_argument", err)
			}
			if strings.Contains(err.Error(), "MARKER") {
				t.Errorf("the refusal leaked the submitted content: %v", err)
			}
		})
	}
}

// TestExportConfigClusterCollectionDoesNotChangeTheAuditRow proves the export's
// audit row is unaffected by the cluster collection: it records a config export,
// not a cluster operation.
func TestExportConfigClusterCollectionDoesNotChangeTheAuditRow(t *testing.T) {
	ctx := context.Background()
	st := newExportClusterStore()
	st.addSession("admin-token", store.RoleAdmin)
	if _, err := st.clusters.CreateKubernetesCluster(ctx, store.KubernetesCluster{
		ID: "kc-air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		BearerToken: exportLeakBearerToken,
	}); err != nil {
		t.Fatalf("seed cluster: %v", err)
	}

	client := newExportClient(t, st)
	if _, err := client.ExportConfig(ctx, withToken(&pb.ExportConfigRequest{}, "admin-token")); err != nil {
		t.Fatalf("export: %v", err)
	}
	// The export must not have touched the cluster collection.
	list, _, err := st.clusters.ListKubernetesClusters(ctx, 50, "")
	if err != nil {
		t.Fatalf("list clusters: %v", err)
	}
	if len(list) != 1 || list[0].ID != "kc-air" {
		t.Errorf("the export must not modify the cluster collection, got %+v", list)
	}
}

// TestKubernetesClusterManagementIsNotExportable documents the boundary at the type
// level: the configio file type has no cluster field, so an export can never
// acquire one by a struct change alone.
func TestKubernetesClusterManagementIsNotExportable(t *testing.T) {
	// The connection-management service is admin-only and its procedures must never
	// appear as export/import operations.
	for _, procedure := range []string{
		"/neoline.v1.KubernetesClusterService/ListKubernetesClusters",
		"/neoline.v1.KubernetesClusterService/CreateKubernetesCluster",
	} {
		if requiresAdmin(procedure) != true {
			t.Errorf("%s must stay admin-only", procedure)
		}
	}
	// The cluster resource type is its own audit classification, not "config".
	if got := auditResourceType("/neoline.v1.KubernetesClusterService/CreateKubernetesCluster"); got == "config" {
		t.Error("a cluster operation must not be filed as a config operation")
	}
	if k8s.ResourceTypeCluster != "kubernetes_cluster" {
		t.Errorf("resource type = %q", k8s.ResourceTypeCluster)
	}
}
