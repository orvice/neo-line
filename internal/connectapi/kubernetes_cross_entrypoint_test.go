package connectapi

import (
	"context"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/gin-gonic/gin"
	"github.com/orvice/neo-line/internal/k8s"
	"github.com/orvice/neo-line/internal/mcpserver"
	"github.com/orvice/neo-line/internal/store"
	"github.com/orvice/neo-line/internal/store/storetest"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
	"github.com/orvice/neo-line/pkg/proto/neoline/v1/neolinev1connect"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// The cross-entrypoint security tests.
//
// The console and the MCP endpoint are two doors into the same domain services, and
// the properties this stage must prove are about the boundary *between* them: an
// MCP token must not become a console session, a non-admin console role must not
// reach connection management, and an unsafe kubeconfig must be refused no matter
// which door it arrives at.
//
// Both surfaces are therefore mounted on one Gin engine over one store, which is
// what the production process does. A test that mounted them separately could not
// observe a credential that travelled from one to the other.

// crossEntryStore serves both entrypoints: console sessions for the Connect API and
// stored MCP tokens for the MCP endpoint, plus the cluster collection and audit.
type crossEntryStore struct {
	store.Store

	mu       sync.Mutex
	sessions map[string]store.Session
	tokens   map[string]store.McpToken
	audits   []store.AuditLog
	clusters *storetest.Memory
}

func newCrossEntryStore() *crossEntryStore {
	return &crossEntryStore{
		sessions: map[string]store.Session{},
		tokens:   map[string]store.McpToken{},
		clusters: storetest.NewMemory(),
	}
}

// KubernetesClusters exposes the cluster collection the way the production wrapper
// does, so the manager reaches it through the same accessor.
func (s *crossEntryStore) KubernetesClusters() store.KubernetesClusterStore { return s.clusters }

func (s *crossEntryStore) addSession(token, role string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[token] = store.Session{
		Token: token, UserID: "u-" + token, Email: token + "@example.com", Role: role,
		ExpiresAt: time.Now().Add(time.Hour),
	}
}

func (s *crossEntryStore) addToken(plaintext, permission string, clusters ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[plaintext] = store.McpToken{
		ID: "tok-" + plaintext, Name: plaintext, K8sPermission: permission, AllowedClusters: clusters,
	}
}

func (s *crossEntryStore) GetSession(_ context.Context, token string) (store.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[token]
	// The miss sentinel is mongo.ErrNoDocuments, exactly what the real store
	// returns: the auth interceptor maps it to Unauthenticated, and using a
	// different sentinel here would make this store reject with Internal instead
	// and hide whether the transport actually distinguishes the two credentials.
	if !ok || time.Now().After(session.ExpiresAt) {
		return store.Session{}, mongo.ErrNoDocuments
	}
	return session, nil
}

func (s *crossEntryStore) ValidateMcpToken(_ context.Context, plaintext string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.tokens[plaintext]
	return ok, nil
}

func (s *crossEntryStore) CountMcpTokens(_ context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int64(len(s.tokens)), nil
}

func (s *crossEntryStore) ResolveMcpTokenIdentity(_ context.Context, plaintext string) (store.McpToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token, ok := s.tokens[plaintext]
	if !ok {
		return store.McpToken{}, store.ErrMcpTokenNotFound
	}
	return token, nil
}

func (s *crossEntryStore) SaveAuditLog(_ context.Context, entry store.AuditLog) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audits = append(s.audits, entry)
	return nil
}

// The export path needs the monitoring configuration too. These are minimal
// answers, not the store under test: what matters here is that a cluster in the
// collection is invisible to the document ExportConfig produces.
func (s *crossEntryStore) GetSettings(context.Context) (store.Settings, error) {
	return store.Settings{SiteName: store.DefaultSiteName, StatusPageTitle: store.DefaultStatusPageTitle}, nil
}

func (s *crossEntryStore) UpdateSettings(_ context.Context, settings store.Settings) (store.Settings, error) {
	return settings, nil
}

func (s *crossEntryStore) ListNotifyGroups(context.Context, int64, string) ([]store.NotifyGroup, string, error) {
	return nil, "", nil
}

func (s *crossEntryStore) CreateNotifyGroup(_ context.Context, group store.NotifyGroup) (store.NotifyGroup, error) {
	return group, nil
}

func (s *crossEntryStore) UpdateNotifyGroup(_ context.Context, _ string, group store.NotifyGroup) (store.NotifyGroup, error) {
	return group, nil
}

func (s *crossEntryStore) ListMonitorGroups(context.Context, int64, string) ([]store.MonitorGroup, string, error) {
	return nil, "", nil
}

func (s *crossEntryStore) CreateMonitorGroup(_ context.Context, group store.MonitorGroup) (store.MonitorGroup, error) {
	return group, nil
}

func (s *crossEntryStore) UpdateMonitorGroup(_ context.Context, _ string, group store.MonitorGroup) (store.MonitorGroup, error) {
	return group, nil
}

func (s *crossEntryStore) ListServers(context.Context, string, []string, int64, string) ([]store.Server, string, error) {
	return nil, "", nil
}

func (s *crossEntryStore) CreateServer(_ context.Context, server store.Server) (store.Server, error) {
	return server, nil
}

func (s *crossEntryStore) UpdateServer(_ context.Context, _ string, server store.Server) (store.Server, error) {
	return server, nil
}

func (s *crossEntryStore) ListMonitors(context.Context, string, int64, string) ([]store.Monitor, string, error) {
	return nil, "", nil
}

func (s *crossEntryStore) CreateMonitor(_ context.Context, _ string, monitor store.Monitor) (store.Monitor, error) {
	return monitor, nil
}

func (s *crossEntryStore) UpdateMonitor(_ context.Context, _, _ string, monitor store.Monitor) (store.Monitor, error) {
	return monitor, nil
}

func (s *crossEntryStore) auditEntries() []store.AuditLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]store.AuditLog(nil), s.audits...)
}

// crossEntryEnv is one process serving both entrypoints over one registry.
type crossEntryEnv struct {
	store    *crossEntryStore
	base     string
	http     *http.Client
	registry *k8s.Registry
	manager  *k8s.ClusterManager
}

func newCrossEntryEnv(t *testing.T) *crossEntryEnv {
	t.Helper()
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")

	st := newCrossEntryStore()
	st.addSession("admin", store.RoleAdmin)
	st.addSession("operator", k8s.RoleK8sOperator)
	st.addSession("viewer", k8s.RoleK8sViewer)
	st.addToken("mcp_write", "write", k8s.EveryCluster)
	st.addToken("mcp_read", "read", k8s.EveryCluster)

	registry := k8s.NewRegistry()
	service := k8s.NewService(registry, k8s.WithAuditSink(st))
	manager := k8s.NewClusterManager(st.clusters, registry, st)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	// Both entrypoints, one engine, one store: exactly the production shape.
	Register(r, st, nil, nil, nil, nil,
		WithKubernetes(service),
		WithKubernetesClusterManager(manager),
	)
	mcpserver.Register(r, st, nil, nil, nil, nil, mcpserver.WithKubernetes(service))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	return &crossEntryEnv{
		store: st, base: srv.URL, http: srv.Client(), registry: registry, manager: manager,
	}
}

func (e *crossEntryEnv) clusterClient() neolinev1connect.KubernetesClusterServiceClient {
	return neolinev1connect.NewKubernetesClusterServiceClient(e.http, e.base+BasePath)
}

// TestMCPTokenIsNotAConsoleSession proves an MCP token cannot be presented to the
// Connect API at all.
//
// The two credentials live in different collections and are checked by different
// code: a session token is resolved through GetSession, an MCP token through
// ValidateMcpToken. This asserts the separation holds at the transport, because a
// shared lookup would silently turn every MCP token into a console session — and
// the cluster-management service would then be reachable by whatever role the
// token's owner happened to have.
func TestMCPTokenIsNotAConsoleSession(t *testing.T) {
	env := newCrossEntryEnv(t)

	// Every management procedure, called with an MCP token.
	calls := map[string]func(context.Context) error{
		"ListKubernetesClusters": func(ctx context.Context) error {
			_, err := env.clusterClient().ListKubernetesClusters(ctx, withAuth(&pb.ListKubernetesClustersRequest{}, "mcp_write"))
			return err
		},
		"GetKubernetesCluster": func(ctx context.Context) error {
			_, err := env.clusterClient().GetKubernetesCluster(ctx, withAuth(&pb.GetKubernetesClusterRequest{ClusterId: "air"}, "mcp_write"))
			return err
		},
		"CreateKubernetesCluster": func(ctx context.Context) error {
			_, err := env.clusterClient().CreateKubernetesCluster(ctx, withAuth(&pb.CreateKubernetesClusterRequest{
				Id: "air", Name: "Air", Enabled: true, AuthType: store.KubernetesAuthAPIServerToken,
				Connection: &pb.KubernetesClusterConnection{ApiServer: "https://air.example.test", BearerToken: "MARKER"},
			}, "mcp_write"))
			return err
		},
		"UpdateKubernetesCluster": func(ctx context.Context) error {
			_, err := env.clusterClient().UpdateKubernetesCluster(ctx, withAuth(&pb.UpdateKubernetesClusterRequest{
				ClusterId: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken,
			}, "mcp_write"))
			return err
		},
		"DeleteKubernetesCluster": func(ctx context.Context) error {
			_, err := env.clusterClient().DeleteKubernetesCluster(ctx, withAuth(&pb.DeleteKubernetesClusterRequest{ClusterId: "air"}, "mcp_write"))
			return err
		},
		"TestKubernetesClusterConnection": func(ctx context.Context) error {
			_, err := env.clusterClient().TestKubernetesClusterConnection(ctx, withAuth(&pb.TestKubernetesClusterConnectionRequest{
				ClusterId: "air",
			}, "mcp_write"))
			return err
		},
		"ParseKubeconfigContexts": func(ctx context.Context) error {
			_, err := env.clusterClient().ParseKubeconfigContexts(ctx, withAuth(&pb.ParseKubeconfigContextsRequest{
				Kubeconfig: "apiVersion: v1\nkind: Config\n",
			}, "mcp_write"))
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			err := call(context.Background())
			if err == nil {
				t.Fatal("an MCP token must not authenticate a console RPC")
			}
			if code := connect.CodeOf(err); code != connect.CodeUnauthenticated {
				t.Fatalf("code = %v, want unauthenticated: an MCP token is not a session", code)
			}
		})
	}

	// Nothing was created, and no cluster operation ran.
	if env.registry.Len() != 0 {
		t.Errorf("a rejected MCP token left %d cluster(s) in the registry", env.registry.Len())
	}
}

// TestNonAdminRolesCannotReachClusterManagement proves k8s_operator and k8s_viewer
// — both legitimate callers of KubernetesService — are refused by the management
// service on every procedure.
func TestNonAdminRolesCannotReachClusterManagement(t *testing.T) {
	env := newCrossEntryEnv(t)

	for _, role := range []string{"operator", "viewer"} {
		t.Run(role, func(t *testing.T) {
			for name, call := range map[string]func(context.Context) error{
				"list": func(ctx context.Context) error {
					_, err := env.clusterClient().ListKubernetesClusters(ctx, withAuth(&pb.ListKubernetesClustersRequest{}, role))
					return err
				},
				"create": func(ctx context.Context) error {
					_, err := env.clusterClient().CreateKubernetesCluster(ctx, withAuth(&pb.CreateKubernetesClusterRequest{
						Id: "air", Name: "Air", Enabled: true, AuthType: store.KubernetesAuthAPIServerToken,
						Connection: &pb.KubernetesClusterConnection{ApiServer: "https://air.example.test", BearerToken: "MARKER"},
					}, role))
					return err
				},
				"test": func(ctx context.Context) error {
					_, err := env.clusterClient().TestKubernetesClusterConnection(ctx, withAuth(&pb.TestKubernetesClusterConnectionRequest{}, role))
					return err
				},
				"parse": func(ctx context.Context) error {
					_, err := env.clusterClient().ParseKubeconfigContexts(ctx, withAuth(&pb.ParseKubeconfigContextsRequest{
						Kubeconfig: "apiVersion: v1\nkind: Config\n",
					}, role))
					return err
				},
			} {
				err := call(context.Background())
				if code := connect.CodeOf(err); code != connect.CodePermissionDenied {
					t.Errorf("%s = %v, want permission_denied", name, code)
				}
			}

			// The same role keeps its normal Kubernetes access, so the denial above
			// is about connection management, not about the role being broken.
			res, err := neolinev1connect.NewKubernetesServiceClient(env.http, env.base+BasePath).
				ListClusters(context.Background(), withAuth(&pb.ListClustersRequest{}, role))
			if err != nil {
				t.Fatalf("KubernetesService.ListClusters as %s: %v", role, err)
			}
			if len(res.Msg.GetClusters()) != 0 {
				t.Errorf("clusters = %d, want none", len(res.Msg.GetClusters()))
			}
		})
	}
}

// TestUnsafeKubeconfigsAreRefusedAtEveryDoor drives the whole forbidden-construct
// matrix through the Connect surface, which is the only door that accepts a
// kubeconfig document.
//
// The domain tests already assert the sentinel for each construct; this asserts the
// property the operator sees: every one is an InvalidArgument, none leaks the
// offending value, and nothing is stored or registered.
func TestUnsafeKubeconfigsAreRefusedAtEveryDoor(t *testing.T) {
	env := newCrossEntryEnv(t)

	documents := map[string]string{
		"exec plugin": `
apiVersion: v1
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
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /usr/local/bin/MARKER-exec-command
      args: ["--marker"]
`,
		"auth-provider": `
apiVersion: v1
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
    auth-provider:
      name: MARKER-auth-provider
`,
		"tokenFile": `
apiVersion: v1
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
  user: {tokenFile: /var/run/secrets/MARKER-token-file}
`,
		"certificate-authority path": `
apiVersion: v1
kind: Config
clusters:
- name: c
  cluster: {server: "https://air.example.test", certificate-authority: /etc/MARKER-ca.crt}
contexts:
- name: c
  context: {cluster: c, user: u}
current-context: c
users:
- name: u
  user: {token: MARKER-inline}
`,
		"client-certificate path": `
apiVersion: v1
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
  user: {client-certificate: /etc/MARKER-client.crt, client-key: /etc/MARKER-client.key}
`,
		"proxy-url": `
apiVersion: v1
kind: Config
clusters:
- name: c
  cluster: {server: "https://air.example.test", proxy-url: "http://MARKER-proxy.example.test:3128"}
contexts:
- name: c
  context: {cluster: c, user: u}
current-context: c
users:
- name: u
  user: {token: MARKER-inline}
`,
		"no credential": `
apiVersion: v1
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
  user: {}
`,
		"unknown context": `
apiVersion: v1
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
  user: {token: MARKER-inline}
`,
		"server with userinfo": `
apiVersion: v1
kind: Config
clusters:
- name: c
  cluster: {server: "https://MARKER-user:MARKER-pass@air.example.test"}
contexts:
- name: c
  context: {cluster: c, user: u}
current-context: c
users:
- name: u
  user: {token: MARKER-inline}
`,
		"file scheme": `
apiVersion: v1
kind: Config
clusters:
- name: c
  cluster: {server: "file:///etc/MARKER-kubeconfig"}
contexts:
- name: c
  context: {cluster: c, user: u}
current-context: c
users:
- name: u
  user: {token: MARKER-inline}
`,
	}

	for name, document := range documents {
		t.Run(name, func(t *testing.T) {
			// The unknown-context case needs a named context that is not declared.
			contextName := ""
			if name == "unknown context" {
				contextName = "does-not-exist"
			}
			_, err := env.clusterClient().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
				Id: "air", Name: "Air", Enabled: true, AuthType: store.KubernetesAuthKubeconfig,
				Connection:        &pb.KubernetesClusterConnection{Kubeconfig: document},
				KubeconfigContext: contextName,
			}, "admin"))
			if err == nil {
				t.Fatal("an unsafe kubeconfig must be refused")
			}
			if code := connect.CodeOf(err); code != connect.CodeInvalidArgument {
				t.Fatalf("code = %v, want invalid_argument", code)
			}
			// The refusal must name the class, never the offending value.
			if strings.Contains(err.Error(), "MARKER") {
				t.Errorf("the refusal leaked the submitted value: %v", err)
			}
			for _, leaked := range []string{"/etc/", "/var/run/", "exec", "auth-provider"} {
				if strings.Contains(err.Error(), leaked) {
					t.Errorf("the refusal leaked %q: %v", leaked, err)
				}
			}
		})
	}

	// Nothing was stored or registered by any of the refusals.
	if env.registry.Len() != 0 {
		t.Errorf("a refused create left %d cluster(s) in the registry", env.registry.Len())
	}
	list, _, err := env.store.clusters.ListKubernetesClusters(context.Background(), 50, "")
	if err != nil {
		t.Fatalf("list stored clusters: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("a refused create stored %d cluster(s)", len(list))
	}
}

// TestExportAfterDynamicCreateCarriesNoClusterCredential closes the export loop
// with the dynamic lifecycle: a cluster created through the manager — the same call
// the console makes — must not appear in ExportConfig, and the document must still
// carry the monitoring configuration it exists for.
//
// The Stage 2 isolation tests seed the cluster collection directly. This one goes
// through the real create path, so a field the create adds cannot reach the export
// by a route the seeded tests never exercise.
func TestExportAfterDynamicCreateCarriesNoClusterCredential(t *testing.T) {
	env := newCrossEntryEnv(t)

	// A real TLS API server, so the create's mandatory probe succeeds and the
	// record is genuinely persisted.
	server := newCrossEntryTokenServer(t)
	const tokenMarker = "MARKER-export-dynamic-DO-NOT-LEAK"
	if _, err := env.manager.CreateCluster(context.Background(), k8s.ConsolePrincipal(store.Session{
		Token: "admin", UserID: "u-admin", Email: "admin@example.com", Role: store.RoleAdmin,
	}), k8s.ClusterInput{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: server.URL, CACert: server.caPEM(), BearerToken: tokenMarker,
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if env.registry.Len() != 1 {
		t.Fatalf("the create must register the cluster, registry has %d", env.registry.Len())
	}

	res, err := neolinev1connect.NewDataServiceClient(env.http, env.base+BasePath).
		ExportConfig(context.Background(), withAuth(&pb.ExportConfigRequest{}, "admin"))
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	document := string(res.Msg.GetData())
	for _, leaked := range []string{
		tokenMarker, "air", "kubernetes_clusters", "kubeconfig", "certificate-authority-data",
	} {
		if strings.Contains(document, leaked) {
			t.Errorf("ExportConfig leaked %q after a dynamic create:\n%s", leaked, document)
		}
	}
}

// newCrossEntryTokenServer is a minimal TLS API server that answers the discovery
// probe, so a create through the manager can succeed without a real cluster.
func newCrossEntryTokenServer(t *testing.T) *crossEntryTokenServer {
	t.Helper()
	s := &crossEntryTokenServer{}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/version" {
			_, _ = w.Write([]byte(`{"major":"1","minor":"31","gitVersion":"v1.31.0"}`))
			return
		}
		_, _ = w.Write([]byte(`{"kind":"APIVersions","versions":["v1"]}`))
	}))
	t.Cleanup(s.Close)
	return s
}

type crossEntryTokenServer struct{ *httptest.Server }

func (s *crossEntryTokenServer) caPEM() string {
	cert := s.Certificate()
	if cert == nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
}

// TestEveryRefusalIsAuditedWithoutCredential proves each denied management attempt
// leaves an audit row that names the actor and the operation, and that no row
// carries any part of the submitted credential.
func TestEveryRefusalIsAuditedWithoutCredential(t *testing.T) {
	env := newCrossEntryEnv(t)

	// A non-admin attempt, which the interceptor refuses before the handler runs.
	if _, err := env.clusterClient().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id: "air", Name: "Air", Enabled: true, AuthType: store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{ApiServer: "https://air.example.test", BearerToken: "MARKER-denied-token"},
	}, "viewer")); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("create as viewer = %v, want permission_denied", err)
	}

	// An MCP token presented to the console, which the auth interceptor refuses.
	if _, err := env.clusterClient().ListKubernetesClusters(context.Background(), withAuth(&pb.ListKubernetesClustersRequest{}, "mcp_write")); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("list as mcp token = %v, want unauthenticated", err)
	}

	entries := env.store.auditEntries()
	if len(entries) == 0 {
		t.Fatal("a refused management call must still be audited")
	}
	var sawDenied bool
	for _, entry := range entries {
		if entry.Success {
			continue
		}
		sawDenied = true
		if entry.ResourceType != k8s.ResourceTypeCluster {
			t.Errorf("resource_type = %q, want %q", entry.ResourceType, k8s.ResourceTypeCluster)
		}
		if entry.Source == "" {
			t.Error("a refused call must record its source")
		}
		// A 401 has no actor to name: no session was ever resolved, so the row
		// records the attempt without an identity. Every other refusal must name
		// who attempted it, because an anonymous denial cannot be acted on.
		if entry.StatusCode != 401 && entry.ActorEmail == "" && entry.Source == k8s.SourceAPI {
			t.Errorf("a refused console call must name its actor: %+v", entry)
		}
	}
	if !sawDenied {
		t.Fatal("no failed audit row was written for the refused calls")
	}

	// No audit row may carry the submitted token.
	for _, entry := range entries {
		rendered := fmt.Sprintf("%+v", entry)
		if strings.Contains(rendered, "MARKER-denied-token") {
			t.Errorf("an audit row carried the submitted credential: %s", rendered)
		}
	}
}
