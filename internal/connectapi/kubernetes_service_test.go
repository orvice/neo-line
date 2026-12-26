package connectapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	clientscheme "k8s.io/client-go/kubernetes/scheme"

	"connectrpc.com/connect"
	"github.com/gin-gonic/gin"
	"github.com/orvice/neo-line/internal/k8s"
	"github.com/orvice/neo-line/internal/store"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
	"github.com/orvice/neo-line/pkg/proto/neoline/v1/neolinev1connect"
)

// consoleK8sStore answers sessions, token management and audit capture. It is a
// narrow fake rather than storetest.Memory so the Kubernetes access fields are
// persisted exactly as the Mongo implementation does.
type consoleK8sStore struct {
	store.Store

	mu     sync.Mutex
	sess   map[string]store.Session
	tokens map[string]store.McpToken // id -> record
	audits []store.AuditLog
	seq    int
}

func newConsoleK8sStore(sessions map[string]store.Session) *consoleK8sStore {
	return &consoleK8sStore{sess: sessions, tokens: map[string]store.McpToken{}}
}

func (s *consoleK8sStore) GetSession(_ context.Context, token string) (store.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sess[token]
	if !ok || time.Now().After(session.ExpiresAt) {
		return store.Session{}, store.ErrMcpTokenNotFound
	}
	return session, nil
}

func (s *consoleK8sStore) SaveAuditLog(_ context.Context, entry store.AuditLog) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audits = append(s.audits, entry)
	return nil
}

func (s *consoleK8sStore) ListMcpTokens(_ context.Context) ([]store.McpToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]store.McpToken, 0, len(s.tokens))
	for _, token := range s.tokens {
		out = append(out, token)
	}
	return out, nil
}

func (s *consoleK8sStore) CreateMcpToken(_ context.Context, name string) (store.McpToken, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	token := store.McpToken{ID: fmt.Sprintf("mcp_id_%d", s.seq), Name: name, Prefix: "mcp_abcd", CreatedAt: time.Now().UTC()}
	s.tokens[token.ID] = token
	return token, "mcp_secret_" + token.ID, nil
}

func (s *consoleK8sStore) DeleteMcpToken(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.tokens[id]; !ok {
		return store.ErrMcpTokenNotFound
	}
	delete(s.tokens, id)
	return nil
}

func (s *consoleK8sStore) UpdateMcpTokenK8sAccess(_ context.Context, id, permission string, clusters []string) (store.McpToken, error) {
	switch permission {
	case "none", "read", "write":
	default:
		return store.McpToken{}, store.ErrMcpTokenK8sPermissionInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	token, ok := s.tokens[id]
	if !ok {
		return store.McpToken{}, store.ErrMcpTokenNotFound
	}
	token.K8sPermission = permission
	token.AllowedClusters = clusters
	s.tokens[id] = token
	return token, nil
}

func (s *consoleK8sStore) auditEntries() []store.AuditLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]store.AuditLog(nil), s.audits...)
}

// clearAudits drops the captured rows, so a test can count only the call it makes
// after setting up state.
func (s *consoleK8sStore) clearAudits() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audits = nil
}

func (s *consoleK8sStore) tokenByID(id string) (store.McpToken, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token, ok := s.tokens[id]
	return token, ok
}

// consoleK8sEnv is a running Connect API over two fake clusters.
type consoleK8sEnv struct {
	store *consoleK8sStore
	base  string
	http  *http.Client
}

// newConsoleK8sEnv builds the environment. Sessions are pre-seeded per role so a
// test can call as admin, k8s_operator, k8s_viewer or an unrelated role.
func newConsoleK8sEnv(t *testing.T) *consoleK8sEnv {
	t.Helper()
	expires := time.Now().Add(time.Hour)
	st := newConsoleK8sStore(map[string]store.Session{
		"admin":      {Token: "admin", UserID: "u-admin", Email: "admin@example.com", Role: store.RoleAdmin, ExpiresAt: expires},
		"operator":   {Token: "operator", UserID: "u-op", Email: "op@example.com", Role: k8s.RoleK8sOperator, ExpiresAt: expires},
		"viewer":     {Token: "viewer", UserID: "u-viewer", Email: "viewer@example.com", Role: k8s.RoleK8sViewer, ExpiresAt: expires},
		"iploop":     {Token: "iploop", UserID: "u-ip", Email: "ip@example.com", Role: store.RoleIPRotationViewer, ExpiresAt: expires},
		"plainadmin": {Token: "plainadmin", UserID: "u-plain", Email: "plain@example.com", Role: store.RoleAdmin, ExpiresAt: expires},
	})

	svc := k8s.NewService(newConsoleRegistry(t), k8s.WithAuditSink(st))

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, st, nil, nil, nil, nil, WithKubernetes(svc))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	return &consoleK8sEnv{store: st, base: srv.URL + BasePath, http: srv.Client()}
}

func (e *consoleK8sEnv) clustersClient() neolinev1connect.KubernetesServiceClient {
	return neolinev1connect.NewKubernetesServiceClient(e.http, e.base)
}

func (e *consoleK8sEnv) tokensClient() neolinev1connect.McpTokenServiceClient {
	return neolinev1connect.NewMcpTokenServiceClient(e.http, e.base)
}

// TestConsoleListClustersAllowsEveryK8sRole proves admin, k8s_operator and
// k8s_viewer can list clusters, and that a role with no Kubernetes permission is
// refused.
func TestConsoleListClustersAllowsEveryK8sRole(t *testing.T) {
	env := newConsoleK8sEnv(t)
	client := env.clustersClient()

	for _, token := range []string{"admin", "operator", "viewer"} {
		res, err := client.ListClusters(context.Background(), withAuth(&pb.ListClustersRequest{}, token))
		if err != nil {
			t.Fatalf("%s: %v", token, err)
		}
		if got := len(res.Msg.GetClusters()); got != 2 {
			t.Errorf("%s saw %d clusters, want 2", token, got)
		}
	}

	// An unrelated role holds no Kubernetes permission.
	_, err := client.ListClusters(context.Background(), withAuth(&pb.ListClustersRequest{}, "iploop"))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("unrelated role: %v, want permission denied", err)
	}
}

// TestConsoleListClustersRequiresAuth proves the endpoint is not anonymously
// reachable.
func TestConsoleListClustersRequiresAuth(t *testing.T) {
	env := newConsoleK8sEnv(t)
	_, err := env.clustersClient().ListClusters(context.Background(), connect.NewRequest(&pb.ListClustersRequest{}))
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anonymous: %v, want unauthenticated", err)
	}
}

// TestConsoleListClustersResponseCarriesNoCredential proves the RPC response has
// no credential, path or kubeconfig content.
func TestConsoleListClustersResponseCarriesNoCredential(t *testing.T) {
	env := newConsoleK8sEnv(t)
	res, err := env.clustersClient().ListClusters(context.Background(), withAuth(&pb.ListClustersRequest{}, "admin"))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	text := fmt.Sprintf("%v", res.Msg)
	for _, cluster := range res.Msg.GetClusters() {
		text += fmt.Sprintf("%+v %v", cluster, cluster)
	}
	for _, secret := range []string{"MARKER-air-token", "MARKER-tiger-token", "kubeconfig", "BEGIN CERTIFICATE", ".kubeconfig"} {
		if strings.Contains(text, secret) {
			t.Errorf("response leaked %q: %s", secret, text)
		}
	}
	// The display host is present, so an operator can tell clusters apart.
	for _, cluster := range res.Msg.GetClusters() {
		if cluster.GetServerHost() == "" {
			t.Errorf("cluster %q has no display host", cluster.GetId())
		}
	}
}

// TestConsoleListClustersIsAudited proves the console call writes one audit row
// with the API source and the session's actor.
func TestConsoleListClustersIsAudited(t *testing.T) {
	env := newConsoleK8sEnv(t)
	if _, err := env.clustersClient().ListClusters(context.Background(), withAuth(&pb.ListClustersRequest{}, "viewer")); err != nil {
		t.Fatalf("list: %v", err)
	}

	var found bool
	for _, entry := range env.store.auditEntries() {
		if entry.Action != k8s.OperationListClusters || !entry.Success {
			continue
		}
		found = true
		if entry.Source != k8s.SourceAPI {
			t.Errorf("audit source = %q, want api", entry.Source)
		}
		if entry.ActorEmail != "viewer@example.com" {
			t.Errorf("audit actor = %q, want the session email", entry.ActorEmail)
		}
		if entry.Metadata[k8s.MetadataPermission] != string(k8s.PermissionRead) {
			t.Errorf("audit permission = %q, want read", entry.Metadata[k8s.MetadataPermission])
		}
	}
	if !found {
		t.Fatal("no successful list_clusters audit row was recorded")
	}
}

// TestConsoleDeniedK8sCallIsAudited proves the shared audit interceptor records a
// role rejection even though the handler never ran.
func TestConsoleDeniedK8sCallIsAudited(t *testing.T) {
	env := newConsoleK8sEnv(t)
	_, err := env.clustersClient().ListClusters(context.Background(), withAuth(&pb.ListClustersRequest{}, "iploop"))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("unrelated role: %v", err)
	}

	var found bool
	for _, entry := range env.store.auditEntries() {
		if entry.ResourceType != k8s.ResourceTypeCluster {
			continue
		}
		if entry.Success {
			continue
		}
		found = true
	}
	if !found {
		t.Fatal("a denied Kubernetes call must be audited")
	}
}

// TestConsoleK8sPermissionMapping pins the procedure-to-permission mapping,
// including that an unknown method defaults to write rather than read.
func TestConsoleK8sPermissionMapping(t *testing.T) {
	cases := map[string]k8s.Permission{
		"/neoline.v1.KubernetesService/ListClusters": k8s.PermissionRead,
		"/neoline.v1.KubernetesService/GetPod":       k8s.PermissionWrite,
		"/neoline.v1.KubernetesService/":             k8s.PermissionWrite,
	}
	for procedure, want := range cases {
		got, ok := kubernetesPermission(procedure)
		if !ok {
			t.Errorf("%s is not recognised as a Kubernetes procedure", procedure)
			continue
		}
		if got != want {
			t.Errorf("%s requires %q, want %q", procedure, got, want)
		}
	}
	if _, ok := kubernetesPermission("/neoline.v1.ServerService/ListServers"); ok {
		t.Error("a non-Kubernetes procedure must not be treated as one")
	}
}

// TestKubernetesServiceIsNotAdminOnly proves the role gate does not fall back to
// the admin rule, which would make k8s_viewer and k8s_operator unusable.
func TestKubernetesServiceIsNotAdminOnly(t *testing.T) {
	if requiresAdmin(neolinev1connect.KubernetesServiceListClustersProcedure) {
		t.Error("ListClusters must be governed by the Kubernetes ladder, not the admin role")
	}
	// A hypothetical future mutating method must also not become admin-only: the
	// ladder decides, and an operator must be able to call it.
	if requiresAdmin("/neoline.v1.KubernetesService/UpdateDeploymentImage") {
		t.Error("a Kubernetes mutation must be governed by the ladder, not the admin role")
	}
	// The pre-existing admin rules must be unchanged.
	if !requiresAdmin(neolinev1connect.McpTokenServiceCreateMcpTokenProcedure) {
		t.Error("MCP token management must stay admin-only")
	}
	if !requiresAdmin(neolinev1connect.SshServiceExecProcedure) {
		t.Error("SSH execution must stay admin-only")
	}
}

// TestKubernetesAuditResourceType pins the resource type recorded for the
// service.
func TestKubernetesAuditResourceType(t *testing.T) {
	if got := auditResourceType(neolinev1connect.KubernetesServiceListClustersProcedure); got != k8s.ResourceTypeCluster {
		t.Errorf("resource type = %q, want %q", got, k8s.ResourceTypeCluster)
	}
	if got := auditAction(neolinev1connect.KubernetesServiceListClustersProcedure); got != "read" {
		t.Errorf("action = %q, want read", got)
	}
}

// TestConsoleK8sNotConfiguredReportsPrecondition proves a deployment that never
// wired the Kubernetes domain service answers failed_precondition rather than an
// empty list, so a routing or wiring mistake is distinguishable from a deployment
// with no clusters yet.
func TestConsoleK8sNotConfiguredReportsPrecondition(t *testing.T) {
	st := newConsoleK8sStore(map[string]store.Session{
		"admin": {Token: "admin", UserID: "u", Email: "a@example.com", Role: store.RoleAdmin, ExpiresAt: time.Now().Add(time.Hour)},
	})
	gin.SetMode(gin.TestMode)
	r := gin.New()
	// No WithKubernetes: the domain service was never attached.
	Register(r, st, nil, nil, nil, nil)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	_, err := neolinev1connect.NewKubernetesServiceClient(srv.Client(), srv.URL+BasePath).
		ListClusters(context.Background(), withAuth(&pb.ListClustersRequest{}, "admin"))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("unconfigured: %v, want failed_precondition", err)
	}
}

// TestConsoleK8sEmptyRegistryListsEmpty proves the post-migration empty state: an
// installed registry with no clusters answers an empty list, which is what the
// console's empty state and the "add your first cluster" guidance are built on.
//
// Before the migration from config.yaml this case answered failed_precondition,
// because a deployment with no static clusters meant the feature was off. Now zero
// clusters is the normal starting state, so the answer had to change.
func TestConsoleK8sEmptyRegistryListsEmpty(t *testing.T) {
	st := newConsoleK8sStore(map[string]store.Session{
		"admin":  {Token: "admin", UserID: "u", Email: "a@example.com", Role: store.RoleAdmin, ExpiresAt: time.Now().Add(time.Hour)},
		"iploop": {Token: "iploop", UserID: "u-ip", Email: "ip@example.com", Role: store.RoleIPRotationViewer, ExpiresAt: time.Now().Add(time.Hour)},
	})
	gin.SetMode(gin.TestMode)
	r := gin.New()
	// An installed but empty registry: the feature is on, nothing is configured.
	Register(r, st, nil, nil, nil, nil, WithKubernetes(k8s.NewService(k8s.NewRegistry())))
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	res, err := neolinev1connect.NewKubernetesServiceClient(srv.Client(), srv.URL+BasePath).
		ListClusters(context.Background(), withAuth(&pb.ListClustersRequest{}, "admin"))
	if err != nil {
		t.Fatalf("empty registry: %v, want an empty list", err)
	}
	if got := len(res.Msg.GetClusters()); got != 0 {
		t.Fatalf("clusters = %d, want 0", got)
	}
	// A role with no Kubernetes permission is still denied: an empty deployment
	// must not turn a denial into a success.
	if _, err := neolinev1connect.NewKubernetesServiceClient(srv.Client(), srv.URL+BasePath).
		ListClusters(context.Background(), withAuth(&pb.ListClustersRequest{}, "iploop")); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("unrelated role: %v, want permission_denied", err)
	}
}

// TestCreateMcpTokenAppliesK8sGrant proves the grant is validated and stored.
func TestCreateMcpTokenAppliesK8sGrant(t *testing.T) {
	env := newConsoleK8sEnv(t)
	res, err := env.tokensClient().CreateMcpToken(context.Background(), withAuth(&pb.CreateMcpTokenRequest{
		Name:            "ci-deploy",
		K8SPermission:   "write",
		AllowedClusters: []string{"air", " air ", "tiger"},
	}, "plainadmin"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	token := res.Msg.GetToken()
	if token.GetK8SPermission() != "write" {
		t.Errorf("permission = %q", token.GetK8SPermission())
	}
	if got := token.GetAllowedClusters(); len(got) != 2 {
		t.Errorf("clusters = %v, want air and tiger", got)
	}
	if res.Msg.GetSecret() == "" {
		t.Error("the plaintext secret must be returned once")
	}
	stored, ok := env.store.tokenByID(token.GetId())
	if !ok || stored.K8sPermission != "write" {
		t.Errorf("stored token = %+v", stored)
	}
}

// TestCreateMcpTokenDefaultsToNone proves omitting the grant leaves the token at
// none, so the fail-closed default survives the create path.
func TestCreateMcpTokenDefaultsToNone(t *testing.T) {
	env := newConsoleK8sEnv(t)
	res, err := env.tokensClient().CreateMcpToken(context.Background(), withAuth(&pb.CreateMcpTokenRequest{Name: "plain"}, "plainadmin"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := res.Msg.GetToken().GetK8SPermission(); got != "none" {
		t.Errorf("permission = %q, want none", got)
	}
}

// TestCreateMcpTokenRejectsInvalidGrant proves an invalid permission is refused
// before a token exists, so a rejected value cannot leave a stray token behind.
func TestCreateMcpTokenRejectsInvalidGrant(t *testing.T) {
	env := newConsoleK8sEnv(t)
	_, err := env.tokensClient().CreateMcpToken(context.Background(), withAuth(&pb.CreateMcpTokenRequest{
		Name:          "bad",
		K8SPermission: "superuser",
	}, "plainadmin"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid permission: %v, want invalid argument", err)
	}
	if tokens, _ := env.store.ListMcpTokens(context.Background()); len(tokens) != 0 {
		t.Errorf("a rejected create must not persist a token, got %d", len(tokens))
	}
}

// TestCreateMcpTokenRejectsPermissionWithoutCluster proves a read/write grant with
// no cluster is refused: it would be inert and misleading.
func TestCreateMcpTokenRejectsPermissionWithoutCluster(t *testing.T) {
	env := newConsoleK8sEnv(t)
	_, err := env.tokensClient().CreateMcpToken(context.Background(), withAuth(&pb.CreateMcpTokenRequest{
		Name:          "inert",
		K8SPermission: "read",
	}, "plainadmin"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("permission without cluster: %v, want invalid argument", err)
	}
}

// TestUpdateMcpTokenK8sAccess proves the grant can be changed and that an invalid
// value is refused.
func TestUpdateMcpTokenK8sAccess(t *testing.T) {
	env := newConsoleK8sEnv(t)
	created, err := env.tokensClient().CreateMcpToken(context.Background(), withAuth(&pb.CreateMcpTokenRequest{Name: "rotate"}, "plainadmin"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := created.Msg.GetToken().GetId()

	res, err := env.tokensClient().UpdateMcpTokenK8SAccess(context.Background(), withAuth(&pb.UpdateMcpTokenK8SAccessRequest{
		TokenId:         id,
		K8SPermission:   "read",
		AllowedClusters: []string{"tiger"},
	}, "plainadmin"))
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if got := res.Msg.GetToken().GetK8SPermission(); got != "read" {
		t.Errorf("permission = %q", got)
	}
	if got := res.Msg.GetToken().GetAllowedClusters(); len(got) != 1 || got[0] != "tiger" {
		t.Errorf("clusters = %v", got)
	}

	// Downgrading to none clears the cluster list's effect and is allowed without
	// naming clusters.
	res, err = env.tokensClient().UpdateMcpTokenK8SAccess(context.Background(), withAuth(&pb.UpdateMcpTokenK8SAccessRequest{
		TokenId:       id,
		K8SPermission: "none",
	}, "plainadmin"))
	if err != nil {
		t.Fatalf("downgrade: %v", err)
	}
	if got := res.Msg.GetToken().GetK8SPermission(); got != "none" {
		t.Errorf("permission after downgrade = %q", got)
	}

	// An invalid value is refused.
	_, err = env.tokensClient().UpdateMcpTokenK8SAccess(context.Background(), withAuth(&pb.UpdateMcpTokenK8SAccessRequest{
		TokenId:       id,
		K8SPermission: "root",
	}, "plainadmin"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid update: %v, want invalid argument", err)
	}
}

// TestUpdateMcpTokenK8sAccessRequiresAdmin proves a Kubernetes viewer cannot
// widen its own token's access through the token API.
func TestUpdateMcpTokenK8sAccessRequiresAdmin(t *testing.T) {
	env := newConsoleK8sEnv(t)
	_, err := env.tokensClient().UpdateMcpTokenK8SAccess(context.Background(), withAuth(&pb.UpdateMcpTokenK8SAccessRequest{
		TokenId:       "mcp_id_1",
		K8SPermission: "write",
	}, "viewer"))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer update: %v, want permission denied", err)
	}
}

// TestListMcpTokensReportsHistoricalDefaultAsNone proves a token stored without
// the field is reported as none, so the token list matches what the endpoint
// actually allows.
func TestListMcpTokensReportsHistoricalDefaultAsNone(t *testing.T) {
	env := newConsoleK8sEnv(t)
	// A legacy record: no Kubernetes fields at all.
	env.store.tokens["legacy"] = store.McpToken{ID: "legacy", Name: "legacy", Prefix: "mcp_legacy"}

	res, err := env.tokensClient().ListMcpTokens(context.Background(), withAuth(&pb.ListMcpTokensRequest{}, "plainadmin"))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(res.Msg.GetTokens()) != 1 {
		t.Fatalf("tokens = %d, want 1", len(res.Msg.GetTokens()))
	}
	if got := res.Msg.GetTokens()[0].GetK8SPermission(); got != "none" {
		t.Errorf("historical token permission = %q, want none", got)
	}
}

// newConsoleRegistry builds a registry with two clusters, each on its own fake
// API server with its own inline kubeconfig and token.
func newConsoleRegistry(t *testing.T) *k8s.Registry {
	t.Helper()
	air := newConsoleFakeServerNamed(t, "air")
	tiger := newConsoleFakeServerNamed(t, "tiger")

	reg := k8s.LoadRecords([]store.KubernetesCluster{
		consoleClusterRecord("air", "Air", air.URL, "MARKER-air-token", air.caPEM()),
		consoleClusterRecord("tiger", "Tiger", tiger.URL, "MARKER-tiger-token", tiger.caPEM()),
	})
	return reg
}

// consoleClusterRecord builds one stored cluster record carrying an inline
// kubeconfig document.
//
// The credential is inline because the feature no longer accepts a file path or an
// environment variable: a fixture that needed one would be exercising a capability
// the code deliberately does not have.
func consoleClusterRecord(id, name, serverURL, token, caData string) store.KubernetesCluster {
	return store.KubernetesCluster{
		ID:         id,
		Name:       name,
		AuthType:   store.KubernetesAuthKubeconfig,
		Enabled:    true,
		ServerHost: serverURL,
		Kubeconfig: fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: %[1]s
  cluster: {server: %[2]s, certificate-authority-data: %[5]s}
contexts:
- name: %[1]s
  context: {cluster: %[1]s, user: %[1]s-user}
current-context: %[1]s
users:
- name: %[1]s-user
  user: {token: %[4]s}
`, id, serverURL, id, token, caData),
	}
}

type consoleFakeServer struct {
	*httptest.Server
	name string

	mu      sync.Mutex
	objects map[string]string
	logs    map[string]string
}

func newConsoleFakeServer(t *testing.T) *consoleFakeServer {
	t.Helper()
	return newConsoleFakeServerNamed(t, "air")
}

// newConsoleFakeServerNamed builds a fake Kubernetes API that serves the ten kinds
// with content tagged by the cluster name, so a cross-cluster mix-up is visible in
// the data. It also applies PUTs with the resourceVersion precondition, so the write
// tests exercise the real client path.
func newConsoleFakeServerNamed(t *testing.T, name string) *consoleFakeServer {
	t.Helper()
	s := &consoleFakeServer{name: name, objects: map[string]string{}, logs: map[string]string{}}
	populateConsoleCluster(s)
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		body, hasBody := s.objects[r.URL.Path]
		logBody, hasLog := s.logs[consoleLogKey(r.URL.Path, r.URL.Query().Get("previous"))]
		s.mu.Unlock()

		if r.Method == http.MethodPut {
			s.handlePut(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/log") && hasLog {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(logBody))
			return
		}
		if hasBody {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
	}))
	t.Cleanup(s.Close)
	return s
}

// handlePut applies an update with the resourceVersion precondition, mirroring the
// domain package's fake. client-go negotiates protobuf, so the body is decoded and
// re-encoded with the scheme the client uses.
func (s *consoleFakeServer) handlePut(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeConsoleStatus(w, r, http.StatusBadRequest, "BadRequest", "unreadable body")
		return
	}
	contentType := r.Header.Get("Content-Type")

	s.mu.Lock()
	storedRaw, hasStored := s.objects[r.URL.Path]
	s.mu.Unlock()

	if !hasStored {
		writeConsoleStatus(w, r, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
		return
	}

	storedVersion := consoleStoredVersion(storedRaw)
	incomingVersion := consoleSubmittedVersion(raw)
	if incomingVersion != storedVersion {
		writeConsoleStatus(w, r, http.StatusConflict, "Conflict",
			"Operation cannot be fulfilled on the resource: the object has been modified; please apply your changes to the latest version and try again")
		return
	}

	next := consoleNextVersion(storedVersion)
	encoded, err := consoleRewriteVersion(raw, contentType, next)
	if err != nil {
		writeConsoleStatus(w, r, http.StatusInternalServerError, "InternalError", "cannot rewrite the submitted object")
		return
	}
	// Store as JSON so a later GET can serve it regardless of the write encoding.
	storedJSON, err := consoleRewriteVersion(raw, "application/json", next)
	if err != nil {
		writeConsoleStatus(w, r, http.StatusInternalServerError, "InternalError", "cannot store the submitted object")
		return
	}

	s.mu.Lock()
	s.objects[r.URL.Path] = string(storedJSON)
	s.mu.Unlock()

	w.Header().Set("Content-Type", contentType)
	_, _ = w.Write(encoded)
}

// consoleStoredVersion reads the version from a stored JSON object.
func consoleStoredVersion(storedRaw string) string {
	var stored map[string]any
	if err := json.Unmarshal([]byte(storedRaw), &stored); err != nil {
		return ""
	}
	meta, _ := stored["metadata"].(map[string]any)
	version, _ := meta["resourceVersion"].(string)
	return version
}

// consoleSubmittedVersion reads the version from a submitted body.
func consoleSubmittedVersion(raw []byte) string {
	obj, _, err := consoleCodecs.UniversalDeserializer().Decode(raw, nil, nil)
	if err != nil {
		return ""
	}
	meta, ok := obj.(metav1.Object)
	if !ok {
		return ""
	}
	return meta.GetResourceVersion()
}

// consoleRewriteVersion re-encodes the submitted object with a new version.
func consoleRewriteVersion(raw []byte, outputContentType, version string) ([]byte, error) {
	obj, _, err := consoleCodecs.UniversalDeserializer().Decode(raw, nil, nil)
	if err != nil {
		return nil, err
	}
	meta, ok := obj.(metav1.Object)
	if !ok {
		return nil, errNoMetadata
	}
	meta.SetResourceVersion(version)
	runtimeObj, ok := obj.(runtime.Object)
	if !ok {
		return nil, errNoMetadata
	}
	info, ok := runtime.SerializerInfoForMediaType(consoleCodecs.SupportedMediaTypes(), outputContentType)
	if !ok {
		return nil, errNoMetadata
	}
	var buf bytes.Buffer
	if err := info.Serializer.Encode(runtimeObj, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// consoleNextVersion produces a version that differs from the current one.
func consoleNextVersion(current string) string {
	var n int64
	for _, r := range current {
		if r < '0' || r > '9' {
			return current + "-next"
		}
		n = n*10 + int64(r-'0')
	}
	if n == 0 {
		return "101"
	}
	return strconv.FormatInt(n+1, 10)
}

// writeConsoleStatus writes a Status in the encoding that matches the request.
func writeConsoleStatus(w http.ResponseWriter, r *http.Request, code int, reason, message string) {
	status := &metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
		Status:   metav1.StatusFailure,
		Message:  message,
		Reason:   metav1.StatusReason(reason),
		Code:     int32(code),
	}
	if strings.Contains(r.Header.Get("Content-Type"), "protobuf") {
		info, ok := runtime.SerializerInfoForMediaType(consoleCodecs.SupportedMediaTypes(), "application/vnd.kubernetes.protobuf")
		if ok {
			var buf bytes.Buffer
			if err := info.Serializer.Encode(status, &buf); err == nil {
				w.Header().Set("Content-Type", "application/vnd.kubernetes.protobuf")
				w.WriteHeader(code)
				_, _ = w.Write(buf.Bytes())
				return
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(status)
}

// consoleLogKey identifies one log stream.
func consoleLogKey(path, previous string) string {
	if previous == "true" {
		return path + "|previous"
	}
	return path + "|current"
}

// addObject registers a canned JSON response.
func (s *consoleFakeServer) addObject(path string, obj any) {
	raw, err := json.Marshal(obj)
	if err != nil {
		panic(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[path] = string(raw)
}

// addLog registers a canned log body.
func (s *consoleFakeServer) addLog(path, previous, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs[consoleLogKey(path, previous)] = body
}

func (s *consoleFakeServer) caPEM() string {
	cert := s.Certificate()
	if cert == nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
}

// consoleCodecs decodes and encodes the objects the console fixture serves.
var consoleCodecs = serializer.NewCodecFactory(clientscheme.Scheme)

// errNoMetadata reports an object that could not be handled.
var errNoMetadata = errors.New("object has no metadata or no serializer is available")
