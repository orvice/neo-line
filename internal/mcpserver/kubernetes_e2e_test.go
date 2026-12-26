package mcpserver

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/k8s"
	"github.com/orvice/neo-line/internal/store"
	"github.com/orvice/neo-line/internal/store/storetest"
)

// The Stage 3 end-to-end acceptance tests.
//
// Everything below goes through the production entrypoint — the MCP endpoint over a
// real HTTP server — plus the domain services the console and MCP share. A cluster
// is an httptest TLS server serving either a kubeconfig or an api_server
// connection, so a request that reached the wrong cluster, or presented the wrong
// credential, produces a visible difference rather than a passing test.
//
// The scenario each test drives is the one this stage exists for: the process
// starts with zero clusters, an administrator creates clusters while it runs, and
// an MCP session opened before the first create sees them immediately — no
// restart, no re-registration, no reconnect.

// e2eStore is the store the end-to-end surface needs: MCP token authentication,
// audit capture and the cluster collection.
//
// The cluster collection is a storetest.Memory handed to the manager through the
// same accessor production uses, so the wiring shape is exercised rather than
// bypassed.
type e2eStore struct {
	store.Store

	mu       sync.Mutex
	tokens   map[string]store.McpToken
	audits   []store.AuditLog
	clusters *storetest.Memory
}

func newE2EStore() *e2eStore {
	return &e2eStore{tokens: map[string]store.McpToken{}, clusters: storetest.NewMemory()}
}

// KubernetesClusters exposes the cluster collection the way the production
// wrapper does.
func (s *e2eStore) KubernetesClusters() store.KubernetesClusterStore { return s.clusters }

func (s *e2eStore) addToken(plaintext string, token store.McpToken) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[plaintext] = token
}

func (s *e2eStore) ValidateMcpToken(_ context.Context, plaintext string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.tokens[plaintext]
	return ok, nil
}

func (s *e2eStore) CountMcpTokens(_ context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int64(len(s.tokens)), nil
}

func (s *e2eStore) ResolveMcpTokenIdentity(_ context.Context, plaintext string) (store.McpToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token, ok := s.tokens[plaintext]
	if !ok {
		return store.McpToken{}, store.ErrMcpTokenNotFound
	}
	return token, nil
}

func (s *e2eStore) SaveAuditLog(_ context.Context, entry store.AuditLog) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audits = append(s.audits, entry)
	return nil
}

func (s *e2eStore) auditEntries() []store.AuditLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]store.AuditLog(nil), s.audits...)
}

// e2eEnv is a running MCP endpoint plus the console-side objects the same process
// holds: one registry, one domain service, one cluster manager.
type e2eEnv struct {
	store    *e2eStore
	url      string
	registry *k8s.Registry
	service  *k8s.Service
	manager  *k8s.ClusterManager
	// logs captures every structured log line the domain services and the manager
	// emit, so a test can scan them for a credential. It is a real slog handler, not
	// a stub: a line that is logged in production is logged here.
	logs *bytes.Buffer
}

// newE2EEnv starts the process with zero clusters, which is the post-migration
// first-run state.
func newE2EEnv(t *testing.T) *e2eEnv {
	t.Helper()
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	st := newE2EStore()
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	registry := k8s.NewRegistry(k8s.WithLogger(logger))
	service := k8s.NewService(registry, k8s.WithAuditSink(st), k8s.WithServiceLogger(logger))
	manager := k8s.NewClusterManager(st.clusters, registry, st, k8s.WithClusterManagerLogger(logger))

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, st, nil, nil, nil, nil, WithKubernetes(service))
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)

	return &e2eEnv{
		store:    st,
		url:      ts.URL + "/api/mcp",
		registry: registry,
		service:  service,
		manager:  manager,
		logs:     &logBuf,
	}
}

// logText returns everything the domain services and manager logged so far.
func (e *e2eEnv) logText() string {
	return e.logs.String()
}

// client connects one MCP session with the given bearer token.
func (e *e2eEnv) client(t *testing.T, token string) *mcp.ClientSession {
	t.Helper()
	httpClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		req = req.Clone(req.Context())
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		return http.DefaultTransport.RoundTrip(req)
	})}
	mc := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := mc.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: e.url, HTTPClient: httpClient, DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// addToken registers one MCP token.
func (e *e2eEnv) addToken(plaintext, permission string, clusters ...string) {
	e.store.addToken(plaintext, store.McpToken{
		ID: "tok-" + plaintext, Name: plaintext, K8sPermission: permission, AllowedClusters: clusters,
	})
}

// adminPrincipal is the console admin the management calls run as.
func e2eAdminPrincipal() k8s.Principal {
	return k8s.ConsolePrincipal(store.Session{
		Token: "console-admin", UserID: "u-admin", Email: "admin@example.com", Role: store.RoleAdmin,
	})
}

// createTokenCluster creates one api_server_token cluster through the cluster
// manager, which is exactly what the console RPC calls.
func (e *e2eEnv) createTokenCluster(t *testing.T, id, name string, server *fakeK8sServer, token string) {
	t.Helper()
	_, err := e.manager.CreateCluster(context.Background(), e2eAdminPrincipal(), k8s.ClusterInput{
		ID: id, Name: name, AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost:  server.URL,
		CACert:      server.caPEM(),
		BearerToken: token,
	})
	if err != nil {
		t.Fatalf("create token cluster %s: %v", id, err)
	}
}

// createKubeconfigCluster creates one kubeconfig cluster through the manager.
func (e *e2eEnv) createKubeconfigCluster(t *testing.T, id, name string, server *fakeK8sServer, token string) {
	t.Helper()
	_, err := e.manager.CreateCluster(context.Background(), e2eAdminPrincipal(), k8s.ClusterInput{
		ID: id, Name: name, AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: mcpClusterKubeconfig(id, server.URL, token, server.caPEM()),
	})
	if err != nil {
		t.Fatalf("create kubeconfig cluster %s: %v", id, err)
	}
}

// createClientCertCluster creates one mTLS cluster through the manager.
func (e *e2eEnv) createClientCertCluster(t *testing.T, id, name string, server *fakeK8sServer) {
	t.Helper()
	certPEM, keyPEM := e2eClientPair(t)
	_, err := e.manager.CreateCluster(context.Background(), e2eAdminPrincipal(), k8s.ClusterInput{
		ID: id, Name: name, AuthType: store.KubernetesAuthAPIServerClientCert, Enabled: true,
		ServerHost: server.URL,
		CACert:     server.caPEM(),
		ClientCert: certPEM,
		ClientKey:  keyPEM,
	})
	if err != nil {
		t.Fatalf("create mTLS cluster %s: %v", id, err)
	}
}
