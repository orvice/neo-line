package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/k8s"
	"github.com/orvice/neo-line/internal/store"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// k8sTestStore is the narrow store the Kubernetes MCP tests need: token
// authentication, token identity and audit capture. It carries real token
// records so the permission and cluster allowlist are resolved exactly as they
// are in production.
type k8sTestStore struct {
	store.Store

	mu     sync.Mutex
	tokens map[string]store.McpToken // plaintext -> record
	audits []store.AuditLog
}

func newK8sTestStore() *k8sTestStore {
	return &k8sTestStore{tokens: map[string]store.McpToken{}}
}

// addToken registers a stored token with the given Kubernetes grant.
func (s *k8sTestStore) addToken(plaintext string, token store.McpToken) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[plaintext] = token
}

func (s *k8sTestStore) ValidateMcpToken(_ context.Context, plaintext string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.tokens[plaintext]
	return ok, nil
}

func (s *k8sTestStore) CountMcpTokens(_ context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int64(len(s.tokens)), nil
}

func (s *k8sTestStore) ResolveMcpTokenIdentity(_ context.Context, plaintext string) (store.McpToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token, ok := s.tokens[plaintext]
	if !ok {
		return store.McpToken{}, mongo.ErrNoDocuments
	}
	return token, nil
}

func (s *k8sTestStore) ResolveMcpTokenID(_ context.Context, plaintext string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token, ok := s.tokens[plaintext]
	if !ok {
		return "", mongo.ErrNoDocuments
	}
	return token.ID, nil
}

func (s *k8sTestStore) SaveAuditLog(_ context.Context, entry store.AuditLog) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audits = append(s.audits, entry)
	return nil
}

func (s *k8sTestStore) auditEntries() []store.AuditLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]store.AuditLog(nil), s.audits...)
}

// k8sEnv wires an MCP endpoint backed by a real k8s.Service over a registry of
// two fake clusters.
type k8sEnv struct {
	store *k8sTestStore
	url   string
	svc   *k8s.Service
}

// newK8sEnv builds the environment. The clusters are fake API servers; no test
// touches a real cluster.
func newK8sEnv(t *testing.T) *k8sEnv {
	t.Helper()
	st := newK8sTestStore()

	reg := newTwoClusterRegistry(t)
	svc := k8s.NewService(reg, k8s.WithAuditSink(st))

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, st, nil, nil, nil, nil, WithKubernetes(svc))
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)

	return &k8sEnv{store: st, url: ts.URL + "/api/mcp", svc: svc}
}

// client connects one MCP session with the given bearer token.
func (e *k8sEnv) client(t *testing.T, token string) *mcp.ClientSession {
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

// TestMCPK8sListClustersFiltersByTokenGrant is the core MCP contract test: the
// same endpoint answers differently for a wildcard token, a single-cluster token
// and a token with no Kubernetes permission.
func TestMCPK8sListClustersFiltersByTokenGrant(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)

	env.store.addToken("mcp_wild", store.McpToken{
		ID: "tok_wild", Name: "wild", K8sPermission: "write", AllowedClusters: []string{k8s.EveryCluster},
	})
	env.store.addToken("mcp_single", store.McpToken{
		ID: "tok_single", Name: "single", K8sPermission: "read", AllowedClusters: []string{"air"},
	})
	env.store.addToken("mcp_none", store.McpToken{ID: "tok_none", Name: "none"})

	// A wildcard token sees every usable cluster.
	out, err := callTool(t, env.client(t, "mcp_wild"), listClustersToolName, map[string]any{})
	if err != nil {
		t.Fatalf("wildcard token: %v", err)
	}
	if got := len(clusterIDs(t, out)); got != 2 {
		t.Errorf("wildcard token saw %d clusters, want 2", got)
	}

	// A single-cluster read token sees exactly one.
	out, err = callTool(t, env.client(t, "mcp_single"), listClustersToolName, map[string]any{})
	if err != nil {
		t.Fatalf("single-cluster token: %v", err)
	}
	ids := clusterIDs(t, out)
	if len(ids) != 1 || ids[0] != "air" {
		t.Errorf("single-cluster token saw %v, want [air]", ids)
	}

	// A token with no Kubernetes permission is denied outright rather than
	// receiving an empty list that looks like "no clusters exist".
	if _, err := callTool(t, env.client(t, "mcp_none"), listClustersToolName, map[string]any{}); err == nil {
		t.Fatal("a token without a Kubernetes permission must be denied")
	}

	// Every call, including the denial, is audited with its source.
	entries := env.store.auditEntries()
	if len(entries) < 3 {
		t.Fatalf("audit entries = %d, want at least 3", len(entries))
	}
	var sawDenied bool
	for _, entry := range entries {
		if entry.Action != k8s.OperationListClusters {
			continue
		}
		if entry.Source != k8s.SourceMCP {
			t.Errorf("audit source = %q, want mcp", entry.Source)
		}
		if !entry.Success {
			sawDenied = true
		}
	}
	if !sawDenied {
		t.Error("the denied call must be audited as a failure")
	}
}

// TestMCPK8sHistoricalTokenDefaultsToNone proves a token document written before
// the Kubernetes fields existed grants nothing.
func TestMCPK8sHistoricalTokenDefaultsToNone(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)

	// A record with no Kubernetes fields at all: exactly what a legacy document
	// decodes to.
	env.store.addToken("mcp_legacy", store.McpToken{ID: "tok_legacy", Name: "legacy"})

	if _, err := callTool(t, env.client(t, "mcp_legacy"), listClustersToolName, map[string]any{}); err == nil {
		t.Fatal("a historical token must default to no Kubernetes access")
	}
}

// TestMCPK8sStaticTokenDefaultsToNone proves the deployment-wide MCP_AUTH_TOKEN
// carries no Kubernetes access, so a static token cannot become a cluster-wide
// credential by accident.
func TestMCPK8sStaticTokenDefaultsToNone(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "static-deployment-token")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)

	if _, err := callTool(t, env.client(t, "static-deployment-token"), listClustersToolName, map[string]any{}); err == nil {
		t.Fatal("the static MCP_AUTH_TOKEN must default to no Kubernetes access")
	}
}

// TestMCPK8sWriteTokenCanReadClusters proves the ladder: a write token satisfies
// a read requirement.
func TestMCPK8sWriteTokenCanReadClusters(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	env.store.addToken("mcp_write", store.McpToken{
		ID: "tok_write", Name: "writer", K8sPermission: "write", AllowedClusters: []string{"tiger"},
	})
	out, err := callTool(t, env.client(t, "mcp_write"), listClustersToolName, map[string]any{})
	if err != nil {
		t.Fatalf("write token: %v", err)
	}
	if ids := clusterIDs(t, out); len(ids) != 1 || ids[0] != "tiger" {
		t.Errorf("write token saw %v, want [tiger]", ids)
	}
}

// TestMCPK8sToolsMountWithoutClusters proves the post-migration default: a wired
// Kubernetes service registers all nine k8s_* tools even when no cluster exists
// yet, and k8s_list_clusters answers an empty list rather than an error.
//
// Before the migration the tools were registered only when a static cluster
// existed. Now the first cluster is created from the Web console while the
// process runs, so hiding the tools until a restart would make a cluster an
// administrator just added invisible to every MCP client.
func TestMCPK8sToolsMountWithoutClusters(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	st := newK8sTestStore()
	st.addToken("mcp_any", store.McpToken{ID: "tok", Name: "any", K8sPermission: "write", AllowedClusters: []string{k8s.EveryCluster}})

	env := newK8sEnvWithService(t, st, k8s.NewService(k8s.NewRegistry()))
	session := env.client(t, "mcp_any")

	// Every existing resource tool is mounted, and nothing else is: a
	// cluster-connection or credential-management tool must never appear on the
	// MCP surface, and this exact-set assertion is what keeps one from slipping in.
	listed, err := session.ListTools(t.Context(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	mounted := make(map[string]bool, len(listed.Tools))
	for _, tool := range listed.Tools {
		if strings.HasPrefix(tool.Name, "k8s_") {
			mounted[tool.Name] = true
		}
	}
	want := []string{
		listClustersToolName,
		listResourcesToolName, getResourceToolName, listEventsToolName, getPodLogsToolName,
		updateWorkloadImageToolName, scaleWorkloadToolName, restartWorkloadToolName, updateIngressToolName,
	}
	if len(mounted) != len(want) {
		t.Errorf("mounted %d k8s_ tools, want exactly %d: %v", len(mounted), len(want), mounted)
	}
	for _, name := range want {
		if !mounted[name] {
			t.Errorf("%s must be registered even with no cluster configured", name)
		}
	}

	// An authorized token gets an empty list, not an error: "you have not added a
	// cluster yet" is information the caller can act on.
	out, err := callTool(t, session, listClustersToolName, map[string]any{})
	if err != nil {
		t.Fatalf("list clusters without a cluster: %v", err)
	}
	if ids := clusterIDs(t, out); len(ids) != 0 {
		t.Errorf("clusters = %v, want an empty list", ids)
	}

	// A resource tool on a cluster that does not exist fails closed with the same
	// permission sentence as any other denial, so an empty deployment is not an
	// existence oracle either.
	if _, err := callTool(t, session, listResourcesToolName, map[string]any{
		"cluster_id": "air", "kind": "Pod", "namespace": "prod",
	}); err == nil {
		t.Fatal("a resource call naming a cluster that does not exist must be denied")
	}
}

// TestMCPK8sToolsAbsentWhenServiceUnwired proves a deployment that never wired the
// domain service registers no Kubernetes tool at all: an absent capability must
// not look like a permission problem.
func TestMCPK8sToolsAbsentWhenServiceUnwired(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	st := newK8sTestStore()
	st.addToken("mcp_any", store.McpToken{ID: "tok", Name: "any", K8sPermission: "write", AllowedClusters: []string{k8s.EveryCluster}})

	env := newK8sEnvWithService(t, st, nil)
	session := env.client(t, "mcp_any")
	for _, tool := range []string{
		listClustersToolName,
		listResourcesToolName, getResourceToolName, listEventsToolName, getPodLogsToolName,
		updateWorkloadImageToolName, scaleWorkloadToolName, restartWorkloadToolName, updateIngressToolName,
	} {
		if _, err := callTool(t, session, tool, map[string]any{}); err == nil {
			t.Errorf("%s must not be registered when the Kubernetes service is unwired", tool)
		}
	}
}

// newK8sEnvWithService mounts the MCP endpoint over st with the given Kubernetes
// service. A nil service is a deployment that never wired the feature; an empty
// registry is a deployment that wired it but has not added a cluster yet.
func newK8sEnvWithService(t *testing.T, st *k8sTestStore, svc *k8s.Service) *k8sEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	var opts []ServerOption
	if svc != nil {
		opts = append(opts, WithKubernetes(svc))
	}
	Register(r, st, nil, nil, nil, nil, opts...)
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	return &k8sEnv{store: st, url: ts.URL + "/api/mcp", svc: svc}
}

// TestMCPK8sResponseCarriesNoCredential proves the tool response has no
// credential, kubeconfig path or kubeconfig content.
func TestMCPK8sResponseCarriesNoCredential(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	env.store.addToken("mcp_wild", store.McpToken{
		ID: "tok_wild", Name: "wild", K8sPermission: "read", AllowedClusters: []string{k8s.EveryCluster},
	})

	out, err := callTool(t, env.client(t, "mcp_wild"), listClustersToolName, map[string]any{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	text := string(raw)
	for _, secret := range []string{"MARKER-air-token", "MARKER-tiger-token", "kubeconfig", "BEGIN CERTIFICATE", "air.kubeconfig", "tiger.kubeconfig"} {
		if strings.Contains(text, secret) {
			t.Errorf("tool response leaked %q: %s", secret, text)
		}
	}
}

// TestMCPK8sAuditCarriesClusterAndSource proves the audit row for a successful
// listing names the source, permission and the operation.
func TestMCPK8sAuditCarriesClusterAndSource(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	env.store.addToken("mcp_read", store.McpToken{
		ID: "tok_read", Name: "reader", K8sPermission: "read", AllowedClusters: []string{"air"},
	})

	if _, err := callTool(t, env.client(t, "mcp_read"), listClustersToolName, map[string]any{}); err != nil {
		t.Fatalf("list: %v", err)
	}

	var found bool
	for _, entry := range env.store.auditEntries() {
		if entry.Action != k8s.OperationListClusters || !entry.Success {
			continue
		}
		found = true
		if entry.Source != k8s.SourceMCP {
			t.Errorf("source = %q", entry.Source)
		}
		if entry.Metadata[k8s.MetadataSource] != k8s.SourceMCP {
			t.Errorf("metadata source = %q", entry.Metadata[k8s.MetadataSource])
		}
		if entry.Metadata[k8s.MetadataPermission] != string(k8s.PermissionRead) {
			t.Errorf("metadata permission = %q", entry.Metadata[k8s.MetadataPermission])
		}
		if entry.Metadata[k8s.MetadataOperation] != k8s.OperationListClusters {
			t.Errorf("metadata operation = %q", entry.Metadata[k8s.MetadataOperation])
		}
		if entry.TokenPrefix == "" {
			t.Error("an MCP audit row must carry the token prefix")
		}
	}
	if !found {
		t.Fatal("no successful list_clusters audit row was recorded")
	}
}

// TestMCPK8sPrincipalIgnoresRequestArguments proves a caller cannot widen its
// grant through tool arguments. The tool takes no arguments at all — the schema
// rejects any extra property — and the principal is built from the stored token
// only, so there is no argument path to a wider grant.
func TestMCPK8sPrincipalIgnoresRequestArguments(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	env.store.addToken("mcp_single", store.McpToken{
		ID: "tok_single", Name: "single", K8sPermission: "read", AllowedClusters: []string{"air"},
	})
	session := env.client(t, "mcp_single")

	// Passing a cluster argument is rejected by the tool schema, so a caller
	// cannot even attempt to target a cluster outside its allowlist.
	if _, err := callTool(t, session, listClustersToolName, map[string]any{"cluster_id": "tiger"}); err == nil {
		t.Fatal("the tool must reject an unexpected cluster_id argument")
	}

	// The same session's normal call still returns only the granted cluster.
	out, err := callTool(t, session, listClustersToolName, map[string]any{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if ids := clusterIDs(t, out); len(ids) != 1 || ids[0] != "air" {
		t.Errorf("response = %v, want only the granted cluster air", ids)
	}
}

// TestMCPK8sPrincipalFromContext pins the context-to-Principal mapping, including
// that a missing permission value yields none.
func TestMCPK8sPrincipalFromContext(t *testing.T) {
	ctx := context.Background()
	p := mcpK8sPrincipal(ctx)
	if p.Permission != k8s.PermissionNone || len(p.AllowedClusters) != 0 || p.Source != k8s.SourceMCP {
		t.Errorf("empty context principal = %+v", p)
	}

	ctx = context.WithValue(ctx, mcpContextK8sPermKey, "write")
	ctx = context.WithValue(ctx, mcpContextK8sClustersKey, []string{"air", "tiger"})
	ctx = context.WithValue(ctx, mcpContextTokenPrefixKey, "mcp_abcd")
	ctx = context.WithValue(ctx, mcpContextTokenNameKey, "deploy")
	p = mcpK8sPrincipal(ctx)
	if p.Permission != k8s.PermissionWrite {
		t.Errorf("permission = %q", p.Permission)
	}
	if len(p.AllowedClusters) != 2 || !p.AllowsCluster("air") || !p.AllowsCluster("tiger") {
		t.Errorf("clusters = %v", p.AllowedClusters)
	}
	if p.TokenPrefix != "mcp_abcd" || p.TokenName != "deploy" {
		t.Errorf("identity = %+v", p)
	}

	// An unrecognised stored value maps to none rather than to a grant.
	ctx = context.WithValue(context.Background(), mcpContextK8sPermKey, "superuser")
	if p := mcpK8sPrincipal(ctx); p.Permission != k8s.PermissionNone {
		t.Errorf("unknown permission = %q, want none", p.Permission)
	}
}

// TestMapK8sErrorHidesDetails proves the MCP error text is a stable sentence and
// never the underlying cause.
func TestMapK8sErrorHidesDetails(t *testing.T) {
	cases := map[error]string{
		k8s.ErrPermissionDenied:      "permission denied: this token may not access Kubernetes clusters",
		k8s.ErrRegistryNotConfigured: "kubernetes is not configured",
		k8s.ErrClusterIDRequired:     "cluster_id is required",
		k8s.ErrNamespaceRequired:     "namespace is required",
		// Unknown and disabled clusters answer with the same permission sentence as
		// Connect, so neither surface becomes an existence oracle.
		k8s.ErrClusterUnknown:  "permission denied: this token may not access Kubernetes clusters",
		k8s.ErrClusterDisabled: "permission denied: this token may not access Kubernetes clusters",
		// Upstream runtime failures are classified, never quoted.
		k8s.ErrClusterAPIUnauthorized: "kubernetes cluster rejected the configured credential",
		k8s.ErrClusterAPIForbidden:    "kubernetes cluster denied this operation for the configured credential",
		k8s.ErrClusterAPIUnavailable:  "kubernetes cluster is unavailable",
		k8s.ErrClusterAPIRejected:     "kubernetes cluster rejected the request",
	}
	for in, want := range cases {
		if got := mapK8sError(in).Error(); got != want {
			t.Errorf("map %v = %q, want %q", in, got, want)
		}
	}
	// An unmapped error becomes a fixed sentence. This is the B3 rule: the default
	// branch must never echo the original error, which could carry a request URL or
	// a submitted credential.
	if got := mapK8sError(k8s.ErrKubeconfigUnsafe).Error(); got != "kubernetes request failed" {
		t.Errorf("unmapped = %q, want the fixed fallback sentence", got)
	}
	// Even an error that embeds a path is reduced to that sentence.
	leaky := fmt.Errorf("open /etc/neo-line/kubeconfig/air: %w", k8s.ErrKubeconfigUnsafe)
	if got := mapK8sError(leaky).Error(); strings.Contains(got, "/etc/neo-line") {
		t.Errorf("the default branch leaked a path: %q", got)
	}
	// A wrapped sentinel is recognised.
	if got := mapK8sError(errors.Join(errors.New("x"), k8s.ErrPermissionDenied)).Error(); got != cases[k8s.ErrPermissionDenied] {
		t.Errorf("wrapped = %q", got)
	}
}

// clusterIDs extracts the cluster ids from a tool result.
func clusterIDs(t *testing.T, out map[string]any) []string {
	t.Helper()
	raw, ok := out["clusters"]
	if !ok {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		t.Fatalf("clusters is %T, want a list", raw)
	}
	ids := make([]string, 0, len(list))
	for _, item := range list {
		entry, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("cluster entry is %T", item)
		}
		id, _ := entry["id"].(string)
		ids = append(ids, id)
	}
	return ids
}
