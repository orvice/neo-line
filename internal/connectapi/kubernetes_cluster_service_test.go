package connectapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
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

// The KubernetesClusterService acceptance tests.
//
// Every cluster is a local httptest TLS server and every credential a fictional
// marker carried inline. Nothing here reads a real kubeconfig, a host file or an
// environment variable, because the feature has no such path.

// clusterAdminStore is the narrow store the management surface needs: sessions,
// the cluster collection and audit capture.
//
// The cluster collection is a storetest.Memory value handed to the manager
// directly, because the manager takes the narrow cluster interface rather than a
// wide store: it therefore cannot reach any other collection even by mistake. The
// wrapper accessor below exists so the production wiring shape is exercised too.
type clusterAdminStore struct {
	store.Store

	mu       sync.Mutex
	sess     map[string]store.Session
	audits   []store.AuditLog
	clusters *storetest.Memory
}

func newClusterAdminStore(sessions map[string]store.Session) *clusterAdminStore {
	return &clusterAdminStore{
		sess:     sessions,
		clusters: storetest.NewMemory(),
	}
}

func (s *clusterAdminStore) GetSession(_ context.Context, token string) (store.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sess[token]
	if !ok || time.Now().After(session.ExpiresAt) {
		return store.Session{}, store.ErrMcpTokenNotFound
	}
	return session, nil
}

func (s *clusterAdminStore) SaveAuditLog(_ context.Context, entry store.AuditLog) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audits = append(s.audits, entry)
	return nil
}

// KubernetesClusters exposes the cluster collection the way the production wrapper
// does, so the manager reaches it through the same accessor.
func (s *clusterAdminStore) KubernetesClusters() store.KubernetesClusterStore {
	return s.clusters
}

func (s *clusterAdminStore) auditEntries() []store.AuditLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]store.AuditLog(nil), s.audits...)
}

func (s *clusterAdminStore) clearAudits() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audits = nil
}

// clusterAdminEnv is a running Connect API with the management surface wired.
type clusterAdminEnv struct {
	store   *clusterAdminStore
	base    string
	http    *http.Client
	manager *k8s.ClusterManager
}

// newClusterAdminEnv builds the environment. Sessions cover every role the
// admin-only rule must distinguish.
func newClusterAdminEnv(t *testing.T) *clusterAdminEnv {
	t.Helper()
	expires := time.Now().Add(time.Hour)
	st := newClusterAdminStore(map[string]store.Session{
		"admin":    {Token: "admin", UserID: "u-admin", Email: "admin@example.com", Role: store.RoleAdmin, ExpiresAt: expires},
		"operator": {Token: "operator", UserID: "u-op", Email: "op@example.com", Role: k8s.RoleK8sOperator, ExpiresAt: expires},
		"viewer":   {Token: "viewer", UserID: "u-viewer", Email: "viewer@example.com", Role: k8s.RoleK8sViewer, ExpiresAt: expires},
		"iploop":   {Token: "iploop", UserID: "u-ip", Email: "ip@example.com", Role: store.RoleIPRotationViewer, ExpiresAt: expires},
	})

	registry := k8s.NewRegistry()
	manager := k8s.NewClusterManager(st.clusters, registry, st)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	Register(r, st, nil, nil, nil, nil,
		WithKubernetes(k8s.NewService(registry)),
		WithKubernetesClusterManager(manager),
	)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	return &clusterAdminEnv{store: st, base: srv.URL + BasePath, http: srv.Client(), manager: manager}
}

func (e *clusterAdminEnv) client() neolinev1connect.KubernetesClusterServiceClient {
	return neolinev1connect.NewKubernetesClusterServiceClient(e.http, e.base)
}

// clusterTokenServer is a minimal TLS API server that answers /version.
type clusterTokenServer struct {
	*httptest.Server
	mu     sync.Mutex
	tokens []string
	status int
}

func newClusterTokenServer(t *testing.T) *clusterTokenServer {
	t.Helper()
	s := &clusterTokenServer{}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.tokens = append(s.tokens, r.Header.Get("Authorization"))
		status := s.status
		s.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"kind":"Status","status":"Failure"}`))
			return
		}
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

func (s *clusterTokenServer) caPEM() string {
	cert := s.Certificate()
	if cert == nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
}

func (s *clusterTokenServer) seenTokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.tokens...)
}

func (s *clusterTokenServer) setStatus(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
}

// clusterKubeconfig builds a single-context kubeconfig document for one server.
func clusterKubeconfig(name, serverURL, token, caData string) string {
	return fmt.Sprintf(`apiVersion: v1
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
`, name, serverURL, name, token, caData)
}

// tokenConnection builds the api_server_token connection block.
func tokenConnection(server *clusterTokenServer, token string) *pb.KubernetesClusterConnection {
	return &pb.KubernetesClusterConnection{
		ApiServer:   server.URL,
		CaCert:      server.caPEM(),
		BearerToken: token,
	}
}

// TestClusterAdminCreateTokenCluster covers the full create path for the
// api_server_token type: validation, an online probe, persistence and hot reload.
func TestClusterAdminCreateTokenCluster(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)

	res, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id:         "air",
		Name:       "Air",
		Enabled:    true,
		AuthType:   store.KubernetesAuthAPIServerToken,
		Connection: tokenConnection(server, "MARKER-air-token"),
	}, "admin"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	cluster := res.Msg.GetCluster()
	if cluster.GetId() != "air" || cluster.GetName() != "Air" {
		t.Errorf("cluster = %+v", cluster)
	}
	if cluster.GetAuthType() != store.KubernetesAuthAPIServerToken {
		t.Errorf("auth_type = %q", cluster.GetAuthType())
	}
	if !cluster.GetCredentialConfigured() {
		t.Error("credential_configured must be true")
	}
	if !cluster.GetCaConfigured() {
		t.Error("ca_configured must be true")
	}
	if !cluster.GetAvailable() {
		t.Errorf("available must be true, status_error = %q", cluster.GetStatusError())
	}
	if cluster.GetLastVerifiedAt() == nil {
		t.Error("a create must record last_verified_at")
	}
	// The probe really happened, with the submitted credential.
	if seen := server.seenTokens(); len(seen) == 0 || seen[len(seen)-1] != "Bearer MARKER-air-token" {
		t.Errorf("the probe must present the submitted token, saw %v", seen)
	}

	// Hot reload: the cluster is immediately usable through the shared registry.
	got, err := env.manager.GetCluster(context.Background(), k8s.ConsolePrincipal(adminSession()), "air")
	if err != nil {
		t.Fatalf("get after create: %v", err)
	}
	if !got.Available {
		t.Error("the created cluster must be available immediately")
	}
}

// TestClusterAdminCreateRequiresReachableCluster proves a create whose probe fails
// stores nothing.
func TestClusterAdminCreateRequiresReachableCluster(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	server.setStatus(http.StatusUnauthorized)

	_, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id:         "air",
		Name:       "Air",
		Enabled:    true,
		AuthType:   store.KubernetesAuthAPIServerToken,
		Connection: tokenConnection(server, "MARKER-bad-token"),
	}, "admin"))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("create = %v, want failed_precondition", err)
	}

	// Nothing was stored: the list is empty.
	res, listErr := env.client().ListKubernetesClusters(context.Background(), withAuth(&pb.ListKubernetesClustersRequest{}, "admin"))
	if listErr != nil {
		t.Fatalf("list: %v", listErr)
	}
	if len(res.Msg.GetClusters()) != 0 {
		t.Fatalf("a failed create must store nothing, got %+v", res.Msg.GetClusters())
	}
}

// TestClusterAdminCreateKubeconfig covers the kubeconfig auth type.
func TestClusterAdminCreateKubeconfig(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)

	res, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id:       "air",
		Name:     "Air",
		Enabled:  true,
		AuthType: store.KubernetesAuthKubeconfig,
		Connection: &pb.KubernetesClusterConnection{
			Kubeconfig: clusterKubeconfig("air", server.URL, "MARKER-air-token", server.caPEM()),
		},
	}, "admin"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	cluster := res.Msg.GetCluster()
	if cluster.GetServerHost() != server.URL {
		t.Errorf("server_host = %q, want %q", cluster.GetServerHost(), server.URL)
	}
	if !cluster.GetAvailable() {
		t.Errorf("available must be true, status_error = %q", cluster.GetStatusError())
	}
	if !cluster.GetCredentialConfigured() {
		t.Error("credential_configured must be true")
	}
}

// TestClusterAdminCreateClientCert covers the mTLS auth type.
func TestClusterAdminCreateClientCert(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	cert, key := clusterClientPair(t)

	res, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id:       "mtls",
		Name:     "MTLS",
		Enabled:  true,
		AuthType: store.KubernetesAuthAPIServerClientCert,
		Connection: &pb.KubernetesClusterConnection{
			ApiServer:  server.URL,
			CaCert:     server.caPEM(),
			ClientCert: cert,
			ClientKey:  key,
		},
	}, "admin"))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !res.Msg.GetCluster().GetCredentialConfigured() {
		t.Error("credential_configured must be true")
	}
	if !res.Msg.GetCluster().GetAvailable() {
		t.Errorf("available must be true, status_error = %q", res.Msg.GetCluster().GetStatusError())
	}
}

// TestClusterAdminListIsRedactedAndComplete proves the management list shows every
// stored cluster — including disabled and unusable ones — and carries no credential.
func TestClusterAdminListIsRedactedAndComplete(t *testing.T) {
	env := newClusterAdminEnv(t)
	healthy := newClusterTokenServer(t)
	broken := newClusterTokenServer(t)
	broken.setStatus(http.StatusUnauthorized)

	const token = "MARKER-list-token-DO-NOT-LEAK"
	if _, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id: "healthy", Name: "Healthy", Enabled: true,
		AuthType:   store.KubernetesAuthAPIServerToken,
		Connection: tokenConnection(healthy, token),
	}, "admin")); err != nil {
		t.Fatalf("create healthy: %v", err)
	}

	// A record whose credential no longer works, inserted directly: a create would
	// have refused it, but a cluster can go dark after it was saved.
	if _, err := env.store.clusters.CreateKubernetesCluster(context.Background(), store.KubernetesCluster{
		ID: "dark", Name: "Dark", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: broken.URL, CACert: broken.caPEM(), BearerToken: token,
	}); err != nil {
		t.Fatalf("seed dark: %v", err)
	}
	if _, err := env.store.clusters.CreateKubernetesCluster(context.Background(), store.KubernetesCluster{
		ID: "off", Name: "Off", AuthType: store.KubernetesAuthAPIServerToken, Enabled: false,
		ServerHost: healthy.URL, CACert: healthy.caPEM(), BearerToken: token,
	}); err != nil {
		t.Fatalf("seed off: %v", err)
	}

	res, err := env.client().ListKubernetesClusters(context.Background(), withAuth(&pb.ListKubernetesClustersRequest{}, "admin"))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	byID := map[string]*pb.KubernetesClusterConfig{}
	for _, c := range res.Msg.GetClusters() {
		byID[c.GetId()] = c
	}
	if len(byID) != 3 {
		t.Fatalf("clusters = %d, want all three (management view shows unusable ones)", len(byID))
	}
	if !byID["healthy"].GetAvailable() {
		t.Error("the healthy cluster must be available")
	}
	if byID["off"].GetEnabled() || byID["off"].GetAvailable() {
		t.Error("the disabled cluster must be disabled and unavailable")
	}

	// Zero credential leakage across the whole response.
	rendered := fmt.Sprintf("%+v", res.Msg)
	for _, secret := range []string{token, "Bearer ", "BEGIN CERTIFICATE", healthy.caPEM()} {
		if strings.Contains(rendered, secret) {
			t.Errorf("the list response leaked %q", secret)
		}
	}
}

// TestClusterAdminGetUnknownClusterIsNotFound proves an unknown id answers NotFound
// rather than an empty view.
func TestClusterAdminGetUnknownClusterIsNotFound(t *testing.T) {
	env := newClusterAdminEnv(t)
	_, err := env.client().GetKubernetesCluster(context.Background(), withAuth(&pb.GetKubernetesClusterRequest{ClusterId: "nope"}, "admin"))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("get = %v, want not_found", err)
	}
}

// TestClusterAdminUpdateKeepsCredentialOnEmptyFields proves a metadata-only update
// preserves the stored credential, skips the probe and keeps the verification
// stamp.
func TestClusterAdminUpdateKeepsCredentialOnEmptyFields(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	created := createTokenCluster(t, env, "air", "Air", server, "MARKER-original")
	originalVerified := created.GetLastVerifiedAt().AsTime()

	// The cluster goes dark: a metadata-only update must still succeed.
	server.setStatus(http.StatusUnauthorized)
	server.mu.Lock()
	before := len(server.tokens)
	server.mu.Unlock()

	res, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId: "air",
		Name:      "Air renamed",
		Enabled:   false,
		AuthType:  store.KubernetesAuthAPIServerToken,
		// No credential supplied: keep the stored one.
		Connection: &pb.KubernetesClusterConnection{},
	}, "admin"))
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	cluster := res.Msg.GetCluster()
	if cluster.GetName() != "Air renamed" {
		t.Errorf("name = %q", cluster.GetName())
	}
	if cluster.GetEnabled() {
		t.Error("enabled must be false")
	}
	if !cluster.GetCredentialConfigured() {
		t.Error("a metadata-only update must keep the credential")
	}
	if got := cluster.GetLastVerifiedAt().AsTime(); !got.Equal(originalVerified) {
		t.Errorf("last_verified_at = %v, want the original %v (no probe ran)", got, originalVerified)
	}
	// No probe was attempted, so the dark server saw no new request.
	server.mu.Lock()
	after := len(server.tokens)
	server.mu.Unlock()
	if after != before {
		t.Errorf("a metadata-only update must not probe, saw %d new request(s)", after-before)
	}
}

// TestClusterAdminRotationFailureDoesNotOverwrite is the atomicity test: a failed
// rotation must leave the stored credential and the live client untouched.
func TestClusterAdminRotationFailureDoesNotOverwrite(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-good-token")

	// Make the cluster reject credentials, then try to rotate to a new one.
	server.setStatus(http.StatusUnauthorized)
	_, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId: "air",
		Name:      "Air",
		Enabled:   true,
		AuthType:  store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{
			ApiServer:   server.URL,
			CaCert:      server.caPEM(),
			BearerToken: "MARKER-new-token",
		},
	}, "admin"))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("rotation = %v, want failed_precondition", err)
	}

	// The stored credential is still the original.
	stored, getErr := env.store.clusters.GetKubernetesCluster(context.Background(), "air")
	if getErr != nil {
		t.Fatalf("get stored: %v", getErr)
	}
	if stored.BearerToken != "MARKER-good-token" {
		t.Errorf("stored token = %q, want the original (a failed rotation must not overwrite)", stored.BearerToken)
	}

	// The cluster recovers, and the live client still presents the old credential.
	server.setStatus(0)
	server.mu.Lock()
	server.tokens = nil
	server.mu.Unlock()
	result, testErr := env.manager.TestConnection(context.Background(), adminPrincipal(), "air", k8s.ClusterInput{})
	if testErr != nil {
		t.Fatalf("test after recovery: %v", testErr)
	}
	if !result.Probe.Reachable {
		t.Error("the cluster must be reachable again")
	}
	for _, token := range server.seenTokens() {
		if token != "Bearer MARKER-good-token" {
			t.Errorf("the live client presented %q, want the original credential", token)
		}
	}
}

// TestClusterAdminRotationSuccessReplacesCredential proves a successful rotation
// replaces both the stored credential and the live client.
func TestClusterAdminRotationSuccessReplacesCredential(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-old-token")

	if _, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId: "air",
		Name:      "Air",
		Enabled:   true,
		AuthType:  store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{
			ApiServer:   server.URL,
			CaCert:      server.caPEM(),
			BearerToken: "MARKER-new-token",
		},
	}, "admin")); err != nil {
		t.Fatalf("rotation: %v", err)
	}

	stored, err := env.store.clusters.GetKubernetesCluster(context.Background(), "air")
	if err != nil {
		t.Fatalf("get stored: %v", err)
	}
	if stored.BearerToken != "MARKER-new-token" {
		t.Errorf("stored token = %q, want the rotated one", stored.BearerToken)
	}

	// The live client now presents the new credential.
	server.mu.Lock()
	server.tokens = nil
	server.mu.Unlock()
	if _, err := env.manager.TestConnection(context.Background(), adminPrincipal(), "air", k8s.ClusterInput{}); err != nil {
		t.Fatalf("test after rotation: %v", err)
	}
	seen := server.seenTokens()
	if len(seen) == 0 || seen[len(seen)-1] != "Bearer MARKER-new-token" {
		t.Errorf("the live client presented %v, want the rotated credential", seen)
	}
}

// TestClusterAdminAuthTypeSwitchClearsOldCredential proves switching the auth type
// replaces the credential set rather than layering a second one.
func TestClusterAdminAuthTypeSwitchClearsOldCredential(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-old-token")

	// Switch to kubeconfig.
	res, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId: "air",
		Name:      "Air",
		Enabled:   true,
		AuthType:  store.KubernetesAuthKubeconfig,
		Connection: &pb.KubernetesClusterConnection{
			Kubeconfig: clusterKubeconfig("air", server.URL, "MARKER-kubeconfig-token", server.caPEM()),
		},
	}, "admin"))
	if err != nil {
		t.Fatalf("switch: %v", err)
	}
	if got := res.Msg.GetCluster().GetAuthType(); got != store.KubernetesAuthKubeconfig {
		t.Errorf("auth_type = %q", got)
	}

	stored, err := env.store.clusters.GetKubernetesCluster(context.Background(), "air")
	if err != nil {
		t.Fatalf("get stored: %v", err)
	}
	if stored.BearerToken != "" {
		t.Errorf("the old bearer token must be cleared, got %q", stored.BearerToken)
	}
	if stored.CACert != "" {
		t.Errorf("the old CA must be cleared, got %q", stored.CACert)
	}
	if strings.TrimSpace(stored.Kubeconfig) == "" {
		t.Error("the new kubeconfig must be stored")
	}
}

// TestClusterAdminAuthTypeSwitchRequiresCredential proves a switch without the new
// type's credential is refused and nothing changes.
func TestClusterAdminAuthTypeSwitchRequiresCredential(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-old-token")

	_, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId:  "air",
		Name:       "Air",
		Enabled:    true,
		AuthType:   store.KubernetesAuthKubeconfig,
		Connection: &pb.KubernetesClusterConnection{},
	}, "admin"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("switch without credential = %v, want invalid_argument", err)
	}

	stored, getErr := env.store.clusters.GetKubernetesCluster(context.Background(), "air")
	if getErr != nil {
		t.Fatalf("get stored: %v", getErr)
	}
	if stored.AuthType != store.KubernetesAuthAPIServerToken || stored.BearerToken != "MARKER-old-token" {
		t.Errorf("a refused switch must change nothing, got %+v", stored.AuthType)
	}
}

// TestClusterAdminDeleteIsImmediate proves a delete removes the record and the live
// cluster at once, and leaves an MCP token's allowlist untouched.
func TestClusterAdminDeleteIsImmediate(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-token")

	if _, err := env.client().DeleteKubernetesCluster(context.Background(), withAuth(&pb.DeleteKubernetesClusterRequest{ClusterId: "air"}, "admin")); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := env.store.clusters.GetKubernetesCluster(context.Background(), "air"); !store.IsNotFound(err) {
		t.Errorf("the record must be gone, got %v", err)
	}
	if _, err := env.manager.GetCluster(context.Background(), adminPrincipal(), "air"); !errors.Is(err, k8s.ErrClusterNotFound) {
		t.Errorf("get after delete = %v, want ErrClusterNotFound", err)
	}
	// A second delete is a NotFound, not a silent success.
	if _, err := env.client().DeleteKubernetesCluster(context.Background(), withAuth(&pb.DeleteKubernetesClusterRequest{ClusterId: "air"}, "admin")); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("second delete = %v, want not_found", err)
	}
}

// TestClusterAdminTestConnectionDraft proves a draft probe changes nothing.
func TestClusterAdminTestConnectionDraft(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)

	res, err := env.client().TestKubernetesClusterConnection(context.Background(), withAuth(&pb.TestKubernetesClusterConnectionRequest{
		AuthType:   store.KubernetesAuthAPIServerToken,
		Connection: tokenConnection(server, "MARKER-draft-token"),
	}, "admin"))
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	if !res.Msg.GetReachable() {
		t.Errorf("reachable = false, summary = %q", res.Msg.GetErrorSummary())
	}
	if res.Msg.GetServerVersion() != "v1.31.0" {
		t.Errorf("version = %q", res.Msg.GetServerVersion())
	}
	if res.Msg.GetServerHost() != server.URL {
		t.Errorf("server_host = %q", res.Msg.GetServerHost())
	}
	if res.Msg.GetVerifiedAt() != nil {
		t.Error("a draft probe must not record a verification stamp")
	}
	// Nothing was stored.
	list, listErr := env.client().ListKubernetesClusters(context.Background(), withAuth(&pb.ListKubernetesClustersRequest{}, "admin"))
	if listErr != nil {
		t.Fatalf("list: %v", listErr)
	}
	if len(list.Msg.GetClusters()) != 0 {
		t.Error("a draft probe must not store anything")
	}
}

// TestClusterAdminTestConnectionSavedClusterUpdatesStamp proves a successful probe
// of a stored cluster records last_verified_at.
func TestClusterAdminTestConnectionSavedClusterUpdatesStamp(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-token")

	// Clear the stamp so the update is observable.
	stored, err := env.store.clusters.GetKubernetesCluster(context.Background(), "air")
	if err != nil {
		t.Fatalf("get stored: %v", err)
	}
	stored.LastVerifiedAt = nil
	if _, err := env.store.clusters.UpdateKubernetesCluster(context.Background(), "air", stored); err != nil {
		t.Fatalf("clear stamp: %v", err)
	}

	res, err := env.client().TestKubernetesClusterConnection(context.Background(), withAuth(&pb.TestKubernetesClusterConnectionRequest{ClusterId: "air"}, "admin"))
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	if !res.Msg.GetReachable() {
		t.Fatalf("reachable = false, summary = %q", res.Msg.GetErrorSummary())
	}
	if res.Msg.GetVerifiedAt() == nil {
		t.Fatal("a saved-cluster probe must record a stamp")
	}

	after, err := env.store.clusters.GetKubernetesCluster(context.Background(), "air")
	if err != nil {
		t.Fatalf("get after: %v", err)
	}
	if after.LastVerifiedAt == nil {
		t.Error("last_verified_at must be persisted")
	}
}

// TestClusterAdminTestConnectionEditOverridesCredential proves an edit probe uses
// the supplied credential while falling back to the stored endpoint.
func TestClusterAdminTestConnectionEditOverridesCredential(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-stored-token")

	server.mu.Lock()
	server.tokens = nil
	server.mu.Unlock()

	res, err := env.client().TestKubernetesClusterConnection(context.Background(), withAuth(&pb.TestKubernetesClusterConnectionRequest{
		ClusterId: "air",
		AuthType:  store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{
			// Only the token is supplied; the endpoint and CA fall back.
			BearerToken: "MARKER-override-token",
		},
	}, "admin"))
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	if !res.Msg.GetReachable() {
		t.Fatalf("reachable = false, summary = %q", res.Msg.GetErrorSummary())
	}
	seen := server.seenTokens()
	if len(seen) == 0 || seen[len(seen)-1] != "Bearer MARKER-override-token" {
		t.Errorf("the probe presented %v, want the override token", seen)
	}

	// The override must not have been persisted: a test is not a save.
	stored, err := env.store.clusters.GetKubernetesCluster(context.Background(), "air")
	if err != nil {
		t.Fatalf("get stored: %v", err)
	}
	if stored.BearerToken != "MARKER-stored-token" {
		t.Errorf("stored token = %q, want the original (a test must not save)", stored.BearerToken)
	}
}

// TestClusterAdminTestConnectionReportsUnreachableAsResult proves a failed probe is
// reported as a result, not as an RPC error.
func TestClusterAdminTestConnectionReportsUnreachableAsResult(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	server.setStatus(http.StatusUnauthorized)

	res, err := env.client().TestKubernetesClusterConnection(context.Background(), withAuth(&pb.TestKubernetesClusterConnectionRequest{
		AuthType:   store.KubernetesAuthAPIServerToken,
		Connection: tokenConnection(server, "MARKER-bad"),
	}, "admin"))
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	if res.Msg.GetReachable() {
		t.Error("reachable must be false")
	}
	if res.Msg.GetErrorSummary() == "" {
		t.Error("a failure must carry a controlled summary")
	}
	if strings.Contains(res.Msg.GetErrorSummary(), "MARKER") {
		t.Errorf("the summary leaked the credential: %q", res.Msg.GetErrorSummary())
	}
}

// TestClusterAdminParseKubeconfigContexts proves the preview returns every context
// with its own redacted host.
func TestClusterAdminParseKubeconfigContexts(t *testing.T) {
	env := newClusterAdminEnv(t)
	doc := `apiVersion: v1
kind: Config
clusters:
- name: air
  cluster: {server: "https://air.example.test:6443"}
- name: tiger
  cluster: {server: "https://tiger.example.test:6443"}
contexts:
- name: air-admin
  context: {cluster: air, user: u}
- name: tiger-admin
  context: {cluster: tiger, user: u}
current-context: tiger-admin
users:
- name: u
  user: {token: MARKER-token}
`
	res, err := env.client().ParseKubeconfigContexts(context.Background(), withAuth(&pb.ParseKubeconfigContextsRequest{Kubeconfig: doc}, "admin"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if res.Msg.GetCurrentContext() != "tiger-admin" {
		t.Errorf("current = %q", res.Msg.GetCurrentContext())
	}
	if len(res.Msg.GetContexts()) != 2 {
		t.Fatalf("contexts = %d, want 2", len(res.Msg.GetContexts()))
	}
	byName := map[string]string{}
	for _, c := range res.Msg.GetContexts() {
		byName[c.GetName()] = c.GetServerHost()
	}
	if byName["air-admin"] != "https://air.example.test:6443" {
		t.Errorf("air-admin host = %q", byName["air-admin"])
	}
	if byName["tiger-admin"] != "https://tiger.example.test:6443" {
		t.Errorf("tiger-admin host = %q", byName["tiger-admin"])
	}
}

// TestClusterAdminParseKubeconfigContextsRefusesUnsafe proves the preview applies
// the same safety scan as a save.
func TestClusterAdminParseKubeconfigContextsRefusesUnsafe(t *testing.T) {
	env := newClusterAdminEnv(t)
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
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /bin/sh
`
	_, err := env.client().ParseKubeconfigContexts(context.Background(), withAuth(&pb.ParseKubeconfigContextsRequest{Kubeconfig: doc}, "admin"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("parse = %v, want invalid_argument", err)
	}
	if strings.Contains(err.Error(), "/bin/sh") {
		t.Errorf("the refusal leaked the command: %v", err)
	}
}

// TestClusterAdminRejectsEveryNonAdminRole is the structural admin-only test: every
// RPC is refused for every non-admin role, and the denial is audited.
func TestClusterAdminRejectsEveryNonAdminRole(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-token")
	env.store.clearAudits()

	calls := map[string]func(token string) error{
		"ListKubernetesClusters": func(token string) error {
			_, err := env.client().ListKubernetesClusters(context.Background(), withAuth(&pb.ListKubernetesClustersRequest{}, token))
			return err
		},
		"GetKubernetesCluster": func(token string) error {
			_, err := env.client().GetKubernetesCluster(context.Background(), withAuth(&pb.GetKubernetesClusterRequest{ClusterId: "air"}, token))
			return err
		},
		"CreateKubernetesCluster": func(token string) error {
			_, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
				Id: "new", Name: "New", Enabled: true, AuthType: store.KubernetesAuthAPIServerToken,
				Connection: tokenConnection(server, "MARKER-token"),
			}, token))
			return err
		},
		"UpdateKubernetesCluster": func(token string) error {
			_, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
				ClusterId: "air", Name: "Air", Enabled: true, AuthType: store.KubernetesAuthAPIServerToken,
				Connection: &pb.KubernetesClusterConnection{},
			}, token))
			return err
		},
		"DeleteKubernetesCluster": func(token string) error {
			_, err := env.client().DeleteKubernetesCluster(context.Background(), withAuth(&pb.DeleteKubernetesClusterRequest{ClusterId: "air"}, token))
			return err
		},
		"TestKubernetesClusterConnection": func(token string) error {
			_, err := env.client().TestKubernetesClusterConnection(context.Background(), withAuth(&pb.TestKubernetesClusterConnectionRequest{ClusterId: "air"}, token))
			return err
		},
		"ParseKubeconfigContexts": func(token string) error {
			_, err := env.client().ParseKubeconfigContexts(context.Background(), withAuth(&pb.ParseKubeconfigContextsRequest{Kubeconfig: "x"}, token))
			return err
		},
	}

	for _, role := range []string{"operator", "viewer", "iploop"} {
		for name, call := range calls {
			t.Run(role+"/"+name, func(t *testing.T) {
				err := call(role)
				if connect.CodeOf(err) != connect.CodePermissionDenied {
					t.Fatalf("%s as %s = %v, want permission_denied", name, role, err)
				}
			})
		}
	}

	// A missing session is Unauthenticated, not PermissionDenied.
	if _, err := env.client().ListKubernetesClusters(context.Background(), withAuth(&pb.ListKubernetesClustersRequest{}, "")); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Errorf("anonymous list = %v, want unauthenticated", err)
	}

	// Every refused call left a row naming the actor, and none leaked a credential.
	entries := env.store.auditEntries()
	if len(entries) == 0 {
		t.Fatal("a denial must be audited")
	}
	for _, entry := range entries {
		if entry.ResourceType != k8s.ResourceTypeCluster {
			t.Errorf("resource_type = %q, want %q", entry.ResourceType, k8s.ResourceTypeCluster)
		}
		// A 401 has no session to attribute, which is the established behaviour for
		// every service; every other denial must name who attempted it.
		if entry.StatusCode != 401 && entry.ActorEmail == "" {
			t.Errorf("a denial row must name the actor: %+v", entry)
		}
		if strings.Contains(entry.Error, "MARKER") || strings.Contains(entry.Error, "Bearer") {
			t.Errorf("the denial row leaked a credential: %q", entry.Error)
		}
	}
}

// TestClusterAdminServiceIsAdminOnlyInTheInterceptor proves the requiresAdmin arm
// is what refuses a non-admin, independently of the domain manager's own check.
func TestClusterAdminServiceIsAdminOnlyInTheInterceptor(t *testing.T) {
	for _, procedure := range []string{
		"/neoline.v1.KubernetesClusterService/ListKubernetesClusters",
		"/neoline.v1.KubernetesClusterService/CreateKubernetesCluster",
		"/neoline.v1.KubernetesClusterService/ParseKubeconfigContexts",
	} {
		if !requiresAdmin(procedure) {
			t.Errorf("%s must require admin", procedure)
		}
	}
	// The resource-access service stays reachable by non-admin Kubernetes roles.
	if requiresAdmin("/neoline.v1.KubernetesService/ListClusters") {
		t.Error("KubernetesService must not be admin-only")
	}
	if got := auditResourceType("/neoline.v1.KubernetesClusterService/CreateKubernetesCluster"); got != "kubernetes_cluster" {
		t.Errorf("audit resource type = %q, want kubernetes_cluster", got)
	}
}

// TestClusterAdminWritesExactlyOneAuditRowPerCall proves the one-call-one-row
// contract for the management surface.
func TestClusterAdminWritesExactlyOneAuditRowPerCall(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-token")

	env.store.clearAudits()
	if _, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId: "air", Name: "Air renamed", Enabled: true,
		AuthType:   store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{},
	}, "admin")); err != nil {
		t.Fatalf("update: %v", err)
	}
	entries := env.store.auditEntries()
	if len(entries) != 1 {
		t.Fatalf("audit rows = %d, want exactly 1", len(entries))
	}
	entry := entries[0]
	if entry.Action != k8s.OperationUpdateCluster {
		t.Errorf("action = %q", entry.Action)
	}
	if entry.ResourceID != "air" {
		t.Errorf("resource_id = %q", entry.ResourceID)
	}
	if entry.Metadata[k8s.MetadataAuthType] != store.KubernetesAuthAPIServerToken {
		t.Errorf("auth_type metadata = %q", entry.Metadata[k8s.MetadataAuthType])
	}
	if entry.Metadata[k8s.MetadataCredentialRotated] != "false" {
		t.Errorf("credential_rotated = %q, want false for a rename", entry.Metadata[k8s.MetadataCredentialRotated])
	}
	if !entry.Success {
		t.Error("the row must record success")
	}
}

// TestClusterAdminAuditRecordsRotation proves a rotation is marked as one.
func TestClusterAdminAuditRecordsRotation(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-old")

	env.store.clearAudits()
	if _, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId: "air", Name: "Air", Enabled: true,
		AuthType: store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{
			ApiServer: server.URL, CaCert: server.caPEM(), BearerToken: "MARKER-new",
		},
	}, "admin")); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	entries := env.store.auditEntries()
	if len(entries) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(entries))
	}
	if entries[0].Metadata[k8s.MetadataCredentialRotated] != "true" {
		t.Errorf("credential_rotated = %q, want true", entries[0].Metadata[k8s.MetadataCredentialRotated])
	}
	if strings.Contains(fmt.Sprintf("%+v", entries[0]), "MARKER") {
		t.Error("the audit row leaked a credential")
	}
}

// TestClusterAdminCreateRejectsInvalidInput covers the field-level guards.
func TestClusterAdminCreateRejectsInvalidInput(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)

	cases := []struct {
		name string
		req  *pb.CreateKubernetesClusterRequest
	}{
		{name: "no id", req: &pb.CreateKubernetesClusterRequest{Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Connection: tokenConnection(server, "t")}},
		{name: "no name", req: &pb.CreateKubernetesClusterRequest{Id: "air", AuthType: store.KubernetesAuthAPIServerToken, Connection: tokenConnection(server, "t")}},
		{name: "no auth type", req: &pb.CreateKubernetesClusterRequest{Id: "air", Name: "Air", Connection: tokenConnection(server, "t")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(tc.req, "admin"))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("create = %v, want invalid_argument", err)
			}
		})
	}

	// A reserved id and a duplicate id are distinct failures.
	for _, tc := range []struct {
		name string
		id   string
	}{
		{name: "wildcard", id: "*"},
		{name: "reserved route", id: k8s.ReservedClusterRouteSegment},
		{name: "uppercase", id: "Air"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
				Id: tc.id, Name: "Air", Enabled: true, AuthType: store.KubernetesAuthAPIServerToken,
				Connection: tokenConnection(server, "MARKER-token"),
			}, "admin"))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("create(%q) = %v, want invalid_argument", tc.id, err)
			}
		})
	}
}

// TestClusterAdminDuplicateIDIsAlreadyExists proves a second create with the same
// id answers AlreadyExists.
func TestClusterAdminDuplicateIDIsAlreadyExists(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-token")

	_, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id: "air", Name: "Again", Enabled: true, AuthType: store.KubernetesAuthAPIServerToken,
		Connection: tokenConnection(server, "MARKER-token"),
	}, "admin"))
	if connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("duplicate create = %v, want already_exists", err)
	}
}

// TestClusterAdminUnsafeKubeconfigIsRefused proves the safety scan runs through the
// Connect surface too, and the refusal leaks nothing.
func TestClusterAdminUnsafeKubeconfigIsRefused(t *testing.T) {
	env := newClusterAdminEnv(t)
	unsafe := `apiVersion: v1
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
    tokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token
`
	_, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id: "air", Name: "Air", Enabled: true, AuthType: store.KubernetesAuthKubeconfig,
		Connection: &pb.KubernetesClusterConnection{Kubeconfig: unsafe},
	}, "admin"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("create = %v, want invalid_argument", err)
	}
	if strings.Contains(err.Error(), "/var/run/secrets") {
		t.Errorf("the refusal leaked the path: %v", err)
	}
}

// TestClusterAdminEmptyRegistryListsEmpty proves an unwired or empty surface answers
// an empty list rather than an error.
func TestClusterAdminEmptyRegistryListsEmpty(t *testing.T) {
	env := newClusterAdminEnv(t)
	res, err := env.client().ListKubernetesClusters(context.Background(), withAuth(&pb.ListKubernetesClustersRequest{}, "admin"))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(res.Msg.GetClusters()) != 0 {
		t.Errorf("clusters = %d, want none", len(res.Msg.GetClusters()))
	}
}

// TestClusterAdminUnwiredManagerFailsClosed proves a deployment without the manager
// answers precisely instead of panicking.
func TestClusterAdminUnwiredManagerFailsClosed(t *testing.T) {
	st := newClusterAdminStore(map[string]store.Session{
		"admin": {Token: "admin", UserID: "u", Email: "a@example.com", Role: store.RoleAdmin, ExpiresAt: time.Now().Add(time.Hour)},
	})
	gin.SetMode(gin.TestMode)
	r := gin.New()
	// No WithKubernetesClusterManager.
	Register(r, st, nil, nil, nil, nil)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	client := neolinev1connect.NewKubernetesClusterServiceClient(srv.Client(), srv.URL+BasePath)
	_, err := client.ListKubernetesClusters(context.Background(), withAuth(&pb.ListKubernetesClustersRequest{}, "admin"))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("unwired list = %v, want failed_precondition", err)
	}
}

// TestClusterAdminCreateUpdatesMCPClusterOptions proves the created cluster is
// immediately visible to the KubernetesService cluster list, which is what the MCP
// page's allowed_clusters options are built from.
func TestClusterAdminCreateUpdatesMCPClusterOptions(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-token")

	res, err := neolinev1connect.NewKubernetesServiceClient(env.http, env.base).
		ListClusters(context.Background(), withAuth(&pb.ListClustersRequest{}, "admin"))
	if err != nil {
		t.Fatalf("k8s list: %v", err)
	}
	if len(res.Msg.GetClusters()) != 1 || res.Msg.GetClusters()[0].GetId() != "air" {
		t.Fatalf("KubernetesService must see the new cluster immediately, got %+v", res.Msg.GetClusters())
	}
}

// --- helpers ---

// adminSession is the session a console admin principal is built from.
func adminSession() store.Session {
	return store.Session{Token: "admin", UserID: "u-admin", Email: "admin@example.com", Role: store.RoleAdmin}
}

// adminPrincipal is the console admin Principal.
func adminPrincipal() k8s.Principal { return k8s.ConsolePrincipal(adminSession()) }

// createTokenCluster creates one api_server_token cluster through the Connect API
// and returns its proto view.
func createTokenCluster(t *testing.T, env *clusterAdminEnv, id, name string, server *clusterTokenServer, token string) *pb.KubernetesClusterConfig {
	t.Helper()
	res, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id: id, Name: name, Enabled: true,
		AuthType:   store.KubernetesAuthAPIServerToken,
		Connection: tokenConnection(server, token),
	}, "admin"))
	if err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
	return res.Msg.GetCluster()
}

// clusterClientPair generates a throwaway self-signed client certificate and key,
// both as PEM. The fake API server does not verify them; the test only proves the
// pair parses and matches, which is what the mTLS create path validates.
func clusterClientPair(t *testing.T) (certPEM, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "neo-line-cluster-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}

// The cross-layer contract fixes at the Connect surface: the presence-carrying TLS
// flag and a mutable API server endpoint.
//
// These are the regressions the console integration exposed. Both defects shared a
// symptom — a metadata-only edit could not be probe-free — so both are asserted
// through the same lens: a pure rename or disable must never contact the cluster.

// TestClusterAdminDisableDarkInsecureClusterSkipsProbe is the user-confirmed rule:
// a cluster that skips TLS verification can be disabled while it is unreachable,
// with no probe and with its TLS setting intact.
func TestClusterAdminDisableDarkInsecureClusterSkipsProbe(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	// Create with the opt-out so the record starts at true.
	if _, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id: "air", Name: "Air", Enabled: true,
		AuthType: store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{
			ApiServer:             server.URL,
			InsecureSkipTlsVerify: boolPtr(true),
			BearerToken:           "MARKER-token",
		},
	}, "admin")); err != nil {
		t.Fatalf("create: %v", err)
	}

	// The cluster goes dark. Any probe would now fail.
	server.setStatus(http.StatusUnauthorized)
	server.mu.Lock()
	before := len(server.tokens)
	server.mu.Unlock()

	// A metadata-only update: the TLS field is omitted entirely, which is exactly
	// what the console's enable switch sends.
	res, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId:  "air",
		Name:       "Air",
		Enabled:    false,
		AuthType:   store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{},
	}, "admin"))
	if err != nil {
		t.Fatalf("disable = %v (omitting insecure_skip_tls_verify must skip the probe)", err)
	}
	if res.Msg.GetCluster().GetEnabled() {
		t.Error("enabled must be false")
	}
	if !res.Msg.GetCluster().GetInsecureSkipTlsVerify() {
		t.Error("the stored TLS opt-out must be preserved when the field is omitted")
	}
	server.mu.Lock()
	after := len(server.tokens)
	server.mu.Unlock()
	if after != before {
		t.Errorf("a metadata-only update must not probe, saw %d new request(s)", after-before)
	}
}

// TestClusterAdminFlipInsecureToStrict proves an explicit false is a TLS change: it
// probes, persists on success, and is refused on failure.
func TestClusterAdminFlipInsecureToStrict(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	// The cluster trusts a CA bundle, so strict verification can succeed.
	if _, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id: "air", Name: "Air", Enabled: true,
		AuthType: store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{
			ApiServer:             server.URL,
			InsecureSkipTlsVerify: boolPtr(true),
			BearerToken:           "MARKER-token",
		},
	}, "admin")); err != nil {
		t.Fatalf("create: %v", err)
	}

	// A failing probe must abort the flip.
	server.setStatus(http.StatusUnauthorized)
	_, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId: "air", Name: "Air", Enabled: true,
		AuthType: store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{
			CaCert:                server.caPEM(),
			InsecureSkipTlsVerify: boolPtr(false),
		},
	}, "admin"))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("flip with failing probe = %v, want failed_precondition", err)
	}
	stored, getErr := env.store.clusters.GetKubernetesCluster(context.Background(), "air")
	if getErr != nil {
		t.Fatalf("get stored: %v", getErr)
	}
	if !stored.InsecureSkipTLSVerify {
		t.Error("a failed flip must leave the stored setting alone")
	}

	// A successful probe persists it.
	server.setStatus(0)
	res, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId: "air", Name: "Air", Enabled: true,
		AuthType: store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{
			CaCert:                server.caPEM(),
			InsecureSkipTlsVerify: boolPtr(false),
		},
	}, "admin"))
	if err != nil {
		t.Fatalf("flip: %v", err)
	}
	if res.Msg.GetCluster().GetInsecureSkipTlsVerify() {
		t.Error("the flip must persist")
	}
}

// TestClusterAdminTestConnectionFlipInsecureToStrict proves the edit-mode probe can
// test a flip back to strict verification without saving it.
func TestClusterAdminTestConnectionFlipInsecureToStrict(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	if _, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id: "air", Name: "Air", Enabled: true,
		AuthType: store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{
			ApiServer:             server.URL,
			InsecureSkipTlsVerify: boolPtr(true),
			BearerToken:           "MARKER-token",
		},
	}, "admin")); err != nil {
		t.Fatalf("create: %v", err)
	}

	// An explicit false on the probe reaches the transport as strict verification.
	res, err := env.client().TestKubernetesClusterConnection(context.Background(), withAuth(&pb.TestKubernetesClusterConnectionRequest{
		ClusterId: "air",
		AuthType:  store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{
			CaCert:                server.caPEM(),
			InsecureSkipTlsVerify: boolPtr(false),
		},
	}, "admin"))
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	if !res.Msg.GetReachable() {
		t.Fatalf("reachable = false, summary = %q", res.Msg.GetErrorSummary())
	}
	// A probe must not persist the override.
	stored, getErr := env.store.clusters.GetKubernetesCluster(context.Background(), "air")
	if getErr != nil {
		t.Fatalf("get stored: %v", getErr)
	}
	if !stored.InsecureSkipTLSVerify {
		t.Error("a test must not persist the TLS override")
	}
}

// TestClusterAdminTestConnectionOmitsTLSFlagUsesStored proves an omitted flag falls
// back to the stored setting on an edit probe.
func TestClusterAdminTestConnectionOmitsTLSFlagUsesStored(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	if _, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id: "air", Name: "Air", Enabled: true,
		AuthType: store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{
			ApiServer:             server.URL,
			InsecureSkipTlsVerify: boolPtr(true),
			BearerToken:           "MARKER-token",
		},
	}, "admin")); err != nil {
		t.Fatalf("create: %v", err)
	}

	// No CA and no flag: the stored opt-out must apply, or verification against the
	// self-signed server would fail.
	res, err := env.client().TestKubernetesClusterConnection(context.Background(), withAuth(&pb.TestKubernetesClusterConnectionRequest{
		ClusterId:  "air",
		AuthType:   store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{},
	}, "admin"))
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	if !res.Msg.GetReachable() {
		t.Errorf("reachable = false, summary = %q (an omitted flag must fall back to the stored true)", res.Msg.GetErrorSummary())
	}
}

// TestClusterAdminUpdateServerHost proves the endpoint is editable end to end.
func TestClusterAdminUpdateServerHost(t *testing.T) {
	env := newClusterAdminEnv(t)
	oldServer := newClusterTokenServer(t)
	newServer := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", oldServer, "MARKER-token")

	// A failing probe must not move the endpoint.
	newServer.setStatus(http.StatusUnauthorized)
	_, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId: "air", Name: "Air", Enabled: true,
		AuthType: store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{
			ApiServer: newServer.URL,
			CaCert:    newServer.caPEM(),
		},
	}, "admin"))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("move with failing probe = %v, want failed_precondition", err)
	}
	stale, getErr := env.store.clusters.GetKubernetesCluster(context.Background(), "air")
	if getErr != nil {
		t.Fatalf("get stored: %v", getErr)
	}
	if stale.ServerHost != oldServer.URL {
		t.Errorf("a failed move must keep the old endpoint, got %q", stale.ServerHost)
	}

	// A successful probe moves it.
	newServer.setStatus(0)
	res, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId: "air", Name: "Air", Enabled: true,
		AuthType: store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{
			ApiServer: newServer.URL,
			CaCert:    newServer.caPEM(),
		},
	}, "admin"))
	if err != nil {
		t.Fatalf("move: %v", err)
	}
	if got := res.Msg.GetCluster().GetServerHost(); got != newServer.URL {
		t.Errorf("server_host = %q, want the new endpoint", got)
	}

	// The live client now reaches the new server with the same credential.
	newServer.mu.Lock()
	newServer.tokens = nil
	newServer.mu.Unlock()
	if _, err := env.manager.TestConnection(context.Background(), adminPrincipal(), "air", k8s.ClusterInput{}); err != nil {
		t.Fatalf("test after move: %v", err)
	}
	seen := newServer.seenTokens()
	if len(seen) == 0 || seen[len(seen)-1] != "Bearer MARKER-token" {
		t.Errorf("the moved cluster presented %v on the new server", seen)
	}
}

// TestClusterAdminUpdateOmitsServerHostKeepsEndpoint proves an omitted endpoint is
// not a change and does not probe.
func TestClusterAdminUpdateOmitsServerHostKeepsEndpoint(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-token")

	// The cluster goes dark; a rename with no endpoint must still succeed.
	server.setStatus(http.StatusUnauthorized)
	server.mu.Lock()
	before := len(server.tokens)
	server.mu.Unlock()

	res, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId:  "air",
		Name:       "Air renamed",
		Enabled:    true,
		AuthType:   store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{},
	}, "admin"))
	if err != nil {
		t.Fatalf("rename = %v (an omitted endpoint must not probe)", err)
	}
	if got := res.Msg.GetCluster().GetServerHost(); got != server.URL {
		t.Errorf("server_host = %q, want the stored endpoint", got)
	}
	server.mu.Lock()
	after := len(server.tokens)
	server.mu.Unlock()
	if after != before {
		t.Errorf("a rename must not probe, saw %d new request(s)", after-before)
	}
}

// TestClusterAdminUpdateRejectsInvalidServerHost proves a submitted endpoint is
// validated before it can replace a working one.
func TestClusterAdminUpdateRejectsInvalidServerHost(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-token")

	for _, host := range []string{
		"https://user:pass@other.example.test",
		"other.example.test:6443",
		"file:///etc/passwd",
		"https://other.example.test?x=1",
	} {
		t.Run(host, func(t *testing.T) {
			_, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
				ClusterId: "air", Name: "Air", Enabled: true,
				AuthType: store.KubernetesAuthAPIServerToken,
				Connection: &pb.KubernetesClusterConnection{
					ApiServer:   host,
					BearerToken: "MARKER-token",
				},
			}, "admin"))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("update(%q) = %v, want invalid_argument", host, err)
			}
		})
	}
	// The stored endpoint is untouched.
	stored, err := env.store.clusters.GetKubernetesCluster(context.Background(), "air")
	if err != nil {
		t.Fatalf("get stored: %v", err)
	}
	if stored.ServerHost != server.URL {
		t.Errorf("server_host = %q, want the original", stored.ServerHost)
	}
}

// boolPtr returns a pointer to v, for the presence-carrying TLS flag the proto now
// declares as optional.
func boolPtr(v bool) *bool { return &v }

// Review round 1 regressions at the Connect surface.

// TestClusterAdminContextChangeIsProbed is review issue 1 scenario A end to end.
func TestClusterAdminContextChangeIsProbed(t *testing.T) {
	env := newClusterAdminEnv(t)
	first := newClusterTokenServer(t)
	second := newClusterTokenServer(t)
	// One document with two contexts pointing at two servers.
	doc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: first
  cluster: {server: %s, certificate-authority-data: %s}
- name: second
  cluster: {server: %s, certificate-authority-data: %s}
contexts:
- name: first-ctx
  context: {cluster: first, user: u}
- name: second-ctx
  context: {cluster: second, user: u}
current-context: first-ctx
users:
- name: u
  user: {token: MARKER-token}
`, first.URL, first.caPEM(), second.URL, second.caPEM())

	if _, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id: "air", Name: "Air", Enabled: true, AuthType: store.KubernetesAuthKubeconfig,
		Connection:        &pb.KubernetesClusterConnection{Kubeconfig: doc},
		KubeconfigContext: "first-ctx",
	}, "admin")); err != nil {
		t.Fatalf("create: %v", err)
	}

	// An invalid context is refused and nothing is overwritten.
	_, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId: "air", Name: "Air", Enabled: true, AuthType: store.KubernetesAuthKubeconfig,
		Connection:        &pb.KubernetesClusterConnection{},
		KubeconfigContext: "ctx-missing",
	}, "admin"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument && connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("invalid context = %v, want a controlled refusal", err)
	}
	stored, getErr := env.store.clusters.GetKubernetesCluster(context.Background(), "air")
	if getErr != nil {
		t.Fatalf("get stored: %v", getErr)
	}
	if stored.KubeconfigContext != "first-ctx" {
		t.Errorf("context = %q, want the original (a refused change must not persist)", stored.KubeconfigContext)
	}

	// A valid context moves the connection.
	res, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId: "air", Name: "Air", Enabled: true, AuthType: store.KubernetesAuthKubeconfig,
		Connection:        &pb.KubernetesClusterConnection{},
		KubeconfigContext: "second-ctx",
	}, "admin"))
	if err != nil {
		t.Fatalf("valid context: %v", err)
	}
	if got := res.Msg.GetCluster().GetKubeconfigContext(); got != "second-ctx" {
		t.Errorf("context = %q", got)
	}
	if got := res.Msg.GetCluster().GetServerHost(); got != second.URL {
		t.Errorf("server_host = %q, want the second server", got)
	}
}

// TestClusterAdminKubeconfigReplacementResetsContext is review issue 1 scenario B.
func TestClusterAdminKubeconfigReplacementResetsContext(t *testing.T) {
	env := newClusterAdminEnv(t)
	first := newClusterTokenServer(t)
	second := newClusterTokenServer(t)
	oldDoc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: first
  cluster: {server: %s, certificate-authority-data: %s}
- name: second
  cluster: {server: %s, certificate-authority-data: %s}
contexts:
- name: first-ctx
  context: {cluster: first, user: u}
- name: second-ctx
  context: {cluster: second, user: u}
current-context: first-ctx
users:
- name: u
  user: {token: MARKER-token}
`, first.URL, first.caPEM(), second.URL, second.caPEM())

	if _, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id: "air", Name: "Air", Enabled: true, AuthType: store.KubernetesAuthKubeconfig,
		Connection:        &pb.KubernetesClusterConnection{Kubeconfig: oldDoc},
		KubeconfigContext: "first-ctx",
	}, "admin")); err != nil {
		t.Fatalf("create: %v", err)
	}

	// The new document declares only new-ctx; the console sends an empty context
	// because the operator picked "use the document's current-context".
	newDoc := clusterKubeconfig("air", second.URL, "MARKER-new-token", second.caPEM())
	res, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId: "air", Name: "Air", Enabled: true, AuthType: store.KubernetesAuthKubeconfig,
		Connection:        &pb.KubernetesClusterConnection{Kubeconfig: newDoc},
		KubeconfigContext: "",
	}, "admin"))
	if err != nil {
		t.Fatalf("replace = %v (the old context name must not survive)", err)
	}
	if got := res.Msg.GetCluster().GetKubeconfigContext(); got != "" {
		t.Errorf("context = %q, want empty", got)
	}
	if got := res.Msg.GetCluster().GetServerHost(); got != second.URL {
		t.Errorf("server_host = %q, want the new document's endpoint", got)
	}
	if !res.Msg.GetCluster().GetAvailable() {
		t.Errorf("available = false, status_error = %q", res.Msg.GetCluster().GetStatusError())
	}
}

// TestClusterAdminAuthTypeSwitchDoesNotInheritInsecureTLS is review issue 2 at the
// Connect surface.
func TestClusterAdminAuthTypeSwitchDoesNotInheritInsecureTLS(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	cert, key := clusterClientPair(t)

	// Start at insecure=true with the token type.
	if _, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id: "air", Name: "Air", Enabled: true, AuthType: store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{
			ApiServer:             server.URL,
			InsecureSkipTlsVerify: boolPtr(true),
			BearerToken:           "MARKER-token",
		},
	}, "admin")); err != nil {
		t.Fatalf("create: %v", err)
	}

	// Switch to mTLS with no TLS flag and no CA. The new connection must verify
	// strictly, so against this self-signed server the probe fails — which is the
	// proof that the old opt-out was not inherited. A successful switch here would
	// mean verification had been silently downgraded.
	_, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId: "air", Name: "Air", Enabled: true, AuthType: store.KubernetesAuthAPIServerClientCert,
		Connection: &pb.KubernetesClusterConnection{ClientCert: cert, ClientKey: key},
	}, "admin"))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("switch with no CA = %v, want failed_precondition (strict verification must apply)", err)
	}
	// The record is unchanged: a failed switch must not persist the new type.
	stored, getErr := env.store.clusters.GetKubernetesCluster(context.Background(), "air")
	if getErr != nil {
		t.Fatalf("get stored: %v", getErr)
	}
	if stored.AuthType != store.KubernetesAuthAPIServerToken {
		t.Errorf("auth_type = %q, want the original after a failed switch", stored.AuthType)
	}
	if !stored.InsecureSkipTLSVerify {
		t.Error("the original record must keep its own TLS setting")
	}

	// A switch that supplies a CA must not be spuriously refused by a conflict with
	// the old opt-out, and it must land with strict verification.
	res, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
		ClusterId: "air", Name: "Air", Enabled: true, AuthType: store.KubernetesAuthAPIServerClientCert,
		Connection: &pb.KubernetesClusterConnection{
			ClientCert: cert,
			ClientKey:  key,
			CaCert:     server.caPEM(),
		},
	}, "admin"))
	if err != nil {
		t.Fatalf("switch with ca_cert = %v, want success", err)
	}
	if !res.Msg.GetCluster().GetCaConfigured() {
		t.Error("ca_configured must be true")
	}
	if res.Msg.GetCluster().GetInsecureSkipTlsVerify() {
		t.Error("a CA-supplied switch must verify strictly, not inherit the old opt-out")
	}
}

// TestClusterAdminTestConnectionAuditIsNotARotation is review issue 3 part 2 at the
// Connect surface: the audit row a test produces says no credential was rotated.
func TestClusterAdminTestConnectionAuditIsNotARotation(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-token")
	env.store.clearAudits()

	if _, err := env.client().TestKubernetesClusterConnection(context.Background(), withAuth(&pb.TestKubernetesClusterConnectionRequest{ClusterId: "air"}, "admin")); err != nil {
		t.Fatalf("test: %v", err)
	}
	entries := env.store.auditEntries()
	if len(entries) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(entries))
	}
	if got := entries[0].Metadata[k8s.MetadataCredentialRotated]; got != "false" {
		t.Errorf("credential_rotated = %q, want false", got)
	}
}

// TestClusterAdminEditProbeDoesNotStampStoredRecord is review issue 3 part 3 at the
// Connect surface.
func TestClusterAdminEditProbeDoesNotStampStoredRecord(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-token")

	// Clear the stamp so a refresh is observable.
	stored, err := env.store.clusters.GetKubernetesCluster(context.Background(), "air")
	if err != nil {
		t.Fatalf("get stored: %v", err)
	}
	stored.LastVerifiedAt = nil
	if _, err := env.store.clusters.UpdateKubernetesCluster(context.Background(), "air", stored); err != nil {
		t.Fatalf("clear stamp: %v", err)
	}

	// An overriding probe tests a candidate, not the stored credential.
	res, err := env.client().TestKubernetesClusterConnection(context.Background(), withAuth(&pb.TestKubernetesClusterConnectionRequest{
		ClusterId:  "air",
		AuthType:   store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{BearerToken: "MARKER-candidate"},
	}, "admin"))
	if err != nil {
		t.Fatalf("test: %v", err)
	}
	if !res.Msg.GetReachable() {
		t.Fatalf("reachable = false, summary = %q", res.Msg.GetErrorSummary())
	}
	if res.Msg.GetVerifiedAt() != nil {
		t.Error("an overriding probe must not report a verification stamp")
	}
	after, getErr := env.store.clusters.GetKubernetesCluster(context.Background(), "air")
	if getErr != nil {
		t.Fatalf("get after: %v", getErr)
	}
	if after.LastVerifiedAt != nil {
		t.Error("an overriding probe must not stamp the stored record")
	}
}

// TestClusterAdminDeleteAuditKeepsMetadata is review issue 3 part 2: the delete row
// names the deleted cluster.
func TestClusterAdminDeleteAuditKeepsMetadata(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	created := createTokenCluster(t, env, "air", "Air", server, "MARKER-token")
	env.store.clearAudits()

	if _, err := env.client().DeleteKubernetesCluster(context.Background(), withAuth(&pb.DeleteKubernetesClusterRequest{ClusterId: "air"}, "admin")); err != nil {
		t.Fatalf("delete: %v", err)
	}
	entries := env.store.auditEntries()
	if len(entries) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(entries))
	}
	entry := entries[0]
	if got := entry.Metadata[k8s.MetadataAuthType]; got != store.KubernetesAuthAPIServerToken {
		t.Errorf("auth_type = %q, want the deleted cluster's type", got)
	}
	if got := entry.Metadata[k8s.MetadataServerHost]; got != created.GetServerHost() {
		t.Errorf("server_host = %q, want %q", got, created.GetServerHost())
	}
	if got := entry.Metadata[k8s.MetadataEnabled]; got != "true" {
		t.Errorf("enabled = %q, want true", got)
	}
}

// TestClusterAdminDenialAuditUsesDomainOperations is review issue 4 part 3: a denied
// management call records a domain action name the audit page can label.
func TestClusterAdminDenialAuditUsesDomainOperations(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)
	createTokenCluster(t, env, "air", "Air", server, "MARKER-token")

	calls := map[string]struct {
		action string
		invoke func() error
	}{
		"CreateKubernetesCluster": {
			action: k8s.OperationCreateCluster,
			invoke: func() error {
				_, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
					Id: "new", Name: "New", Enabled: true, AuthType: store.KubernetesAuthAPIServerToken,
					Connection: tokenConnection(server, "MARKER-token"),
				}, "viewer"))
				return err
			},
		},
		"UpdateKubernetesCluster": {
			action: k8s.OperationUpdateCluster,
			invoke: func() error {
				_, err := env.client().UpdateKubernetesCluster(context.Background(), withAuth(&pb.UpdateKubernetesClusterRequest{
					ClusterId: "air", Name: "Air", Enabled: true, AuthType: store.KubernetesAuthAPIServerToken,
					Connection: &pb.KubernetesClusterConnection{},
				}, "viewer"))
				return err
			},
		},
		"DeleteKubernetesCluster": {
			action: k8s.OperationDeleteCluster,
			invoke: func() error {
				_, err := env.client().DeleteKubernetesCluster(context.Background(), withAuth(&pb.DeleteKubernetesClusterRequest{ClusterId: "air"}, "viewer"))
				return err
			},
		},
		"TestKubernetesClusterConnection": {
			action: k8s.OperationTestCluster,
			invoke: func() error {
				_, err := env.client().TestKubernetesClusterConnection(context.Background(), withAuth(&pb.TestKubernetesClusterConnectionRequest{ClusterId: "air"}, "viewer"))
				return err
			},
		},
	}

	for name, tc := range calls {
		t.Run(name, func(t *testing.T) {
			env.store.clearAudits()
			if err := tc.invoke(); connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatalf("%s as viewer = %v, want permission_denied", name, err)
			}
			entries := env.store.auditEntries()
			if len(entries) != 1 {
				t.Fatalf("audit rows = %d, want 1", len(entries))
			}
			if got := entries[0].Action; got != tc.action {
				t.Errorf("action = %q, want %q (the audit page labels by this name)", got, tc.action)
			}
		})
	}
}

// TestClusterAdminRejectsServerPath proves review issue 4 part 1 through the RPC.
func TestClusterAdminRejectsServerPath(t *testing.T) {
	env := newClusterAdminEnv(t)
	server := newClusterTokenServer(t)

	_, err := env.client().CreateKubernetesCluster(context.Background(), withAuth(&pb.CreateKubernetesClusterRequest{
		Id: "air", Name: "Air", Enabled: true, AuthType: store.KubernetesAuthAPIServerToken,
		Connection: &pb.KubernetesClusterConnection{
			ApiServer:   server.URL + "/subpath",
			BearerToken: "MARKER-token",
		},
	}, "admin"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("create with a path = %v, want invalid_argument", err)
	}
}
