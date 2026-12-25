package k8s

import (
	"context"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/orvice/neo-line/internal/store"
)

// Test doubles and helpers for the multi-cluster isolation tests.
//
// Everything here is a local httptest.Server standing in for a Kubernetes API
// server, and every kubeconfig is a temporary file holding a fictional token.
// No test reads ~/.kube/config, touches a real cluster, or contains a real
// credential.

// fakeAPIServer is a minimal Kubernetes API endpoint. It records the bearer token
// each request presented so a test can prove which credential was used, and it
// answers the one endpoint the clientset needs at construction and the one used
// to exercise a live call.
//
// It serves TLS because client-go only attaches credentials to a TLS transport:
// an http:// endpoint would silently produce an anonymous client, which is not
// the shape a real cluster connection has. Each server therefore also publishes
// its own CA, so a test kubeconfig can trust exactly that one server.
type fakeAPIServer struct {
	*httptest.Server
	name string

	mu     sync.Mutex
	tokens []string
	paths  []string
	// status, when non-zero, is returned instead of a normal response so error
	// handling can be exercised.
	status int
}

func newFakeAPIServer(t *testing.T, name string) *fakeAPIServer {
	t.Helper()
	s := &fakeAPIServer{name: name}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.tokens = append(s.tokens, r.Header.Get("Authorization"))
		s.paths = append(s.paths, r.URL.Path)
		status := s.status
		s.mu.Unlock()

		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"kind":"Status","status":"Failure","code":` + fmt.Sprint(status) + `}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/version":
			_, _ = w.Write([]byte(`{"major":"1","minor":"31","gitVersion":"v1.31.0"}`))
		case strings.HasPrefix(r.URL.Path, "/api"):
			_, _ = w.Write([]byte(`{"kind":"APIVersions","versions":["v1"]}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// caPEM returns the base64-encoded CA bundle that trusts exactly this server.
func (s *fakeAPIServer) caPEM() string {
	cert := s.Certificate()
	if cert == nil {
		return ""
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	return base64.StdEncoding.EncodeToString(pemBytes)
}

// seenTokens returns a copy of the bearer tokens this server has received.
func (s *fakeAPIServer) seenTokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.tokens...)
}

// seenPaths returns the request paths this server has received.
func (s *fakeAPIServer) seenPaths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.paths...)
}

func (s *fakeAPIServer) setStatus(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
}

// writeKubeconfig writes a dedicated kubeconfig for one cluster and returns its
// path. The document is fictional: the token is a marker the fake API server
// echoes back so the test can attribute each request to a credential. The CA is
// the server's own certificate, so the client verifies exactly that server.
func writeKubeconfig(t *testing.T, dir, clusterName, serverURL, token, contextName string, caData string) string {
	t.Helper()
	doc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: %[1]s
  cluster:
    server: %[2]s
    certificate-authority-data: %[5]s
contexts:
- name: %[3]s
  context:
    cluster: %[1]s
    user: %[1]s-user
current-context: %[3]s
users:
- name: %[1]s-user
  user:
    token: %[4]s
`, clusterName, serverURL, contextName, token, caData)
	path := filepath.Join(dir, clusterName+".kubeconfig")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	return path
}

// tempDir returns a per-test temporary directory.
func tempDir(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

// versionOf performs one live call against the cluster's clientset so a test can
// prove which API server and credential the cluster actually uses.
func versionOf(t *testing.T, c *Cluster) error {
	t.Helper()
	_, err := c.Clientset().Discovery().ServerVersion()
	return err
}

// TestClustersUseIndependentKubeconfigs is the core isolation test: two clusters
// configured with their own kubeconfig files reach their own API servers with
// their own credentials, and neither ever presents the other's token.
func TestClustersUseIndependentKubeconfigs(t *testing.T) {
	dir := tempDir(t)
	airServer := newFakeAPIServer(t, "air")
	tigerServer := newFakeAPIServer(t, "tiger")

	airPath := writeKubeconfig(t, dir, "air", airServer.URL, "air-token-AAA", "air-ctx", airServer.caPEM())
	tigerPath := writeKubeconfig(t, dir, "tiger", tigerServer.URL, "tiger-token-BBB", "tiger-ctx", tigerServer.caPEM())

	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", Name: "Air", KubeconfigPath: airPath},
		{ID: "tiger", Name: "Tiger", KubeconfigPath: tigerPath},
	}})
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}

	air, err := reg.Get("air")
	if err != nil {
		t.Fatalf("get air: %v", err)
	}
	tiger, err := reg.Get("tiger")
	if err != nil {
		t.Fatalf("get tiger: %v", err)
	}

	if err := versionOf(t, air); err != nil {
		t.Fatalf("air server version: %v", err)
	}
	if err := versionOf(t, tiger); err != nil {
		t.Fatalf("tiger server version: %v", err)
	}

	airTokens := airServer.seenTokens()
	tigerTokens := tigerServer.seenTokens()
	if len(airTokens) == 0 || len(tigerTokens) == 0 {
		t.Fatalf("both API servers must have been called, air=%d tiger=%d", len(airTokens), len(tigerTokens))
	}
	for _, token := range airTokens {
		if token != "Bearer air-token-AAA" {
			t.Errorf("air server received %q, want only its own credential", token)
		}
	}
	for _, token := range tigerTokens {
		if token != "Bearer tiger-token-BBB" {
			t.Errorf("tiger server received %q, want only its own credential", token)
		}
	}
}

// TestKubeconfigContextSelectsContext proves a per-cluster kubeconfig_context
// chooses which context (and therefore which API server and credential) inside a
// shared kubeconfig document is used.
func TestKubeconfigContextSelectsContext(t *testing.T) {
	dir := tempDir(t)
	airServer := newFakeAPIServer(t, "air")
	tigerServer := newFakeAPIServer(t, "tiger")

	// One kubeconfig document declaring both clusters, with air as the current
	// context. Selecting tiger by name must reach tiger's server with tiger's
	// token, not the file's default.
	doc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: air
  cluster:
    server: %[1]s
    certificate-authority-data: %[3]s
- name: tiger
  cluster:
    server: %[2]s
    certificate-authority-data: %[4]s
contexts:
- name: air
  context: {cluster: air, user: air-user}
- name: tiger
  context: {cluster: tiger, user: tiger-user}
current-context: air
users:
- name: air-user
  user: {token: air-token-AAA}
- name: tiger-user
  user: {token: tiger-token-BBB}
`, airServer.URL, tigerServer.URL, airServer.caPEM(), tigerServer.caPEM())
	path := filepath.Join(dir, "shared.kubeconfig")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}

	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", KubeconfigPath: path, KubeconfigContext: "air"},
		{ID: "tiger", KubeconfigPath: path, KubeconfigContext: "tiger"},
	}})
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}

	air, err := reg.Get("air")
	if err != nil {
		t.Fatalf("get air: %v", err)
	}
	tiger, err := reg.Get("tiger")
	if err != nil {
		t.Fatalf("get tiger: %v", err)
	}
	if err := versionOf(t, air); err != nil {
		t.Fatalf("air: %v", err)
	}
	if err := versionOf(t, tiger); err != nil {
		t.Fatalf("tiger: %v", err)
	}

	if got := air.ServerHost(); got != airServer.URL {
		t.Errorf("air server host = %q, want %q", got, airServer.URL)
	}
	if got := tiger.ServerHost(); got != tigerServer.URL {
		t.Errorf("tiger server host = %q, want %q", got, tigerServer.URL)
	}
	for _, token := range airServer.seenTokens() {
		if token != "Bearer air-token-AAA" {
			t.Errorf("air server received %q", token)
		}
	}
	for _, token := range tigerServer.seenTokens() {
		if token != "Bearer tiger-token-BBB" {
			t.Errorf("tiger server received %q", token)
		}
	}
}

// TestMissingKubeconfigFailsClosed covers a path that does not exist. The cluster
// must be recorded as unavailable with a sentinel that names no path, and the
// request must not fall back to the host's ~/.kube/config.
func TestMissingKubeconfigFailsClosed(t *testing.T) {
	// A host default kubeconfig exists and is valid, which is exactly the trap:
	// a fallback would make the broken cluster look healthy.
	home := tempDir(t)
	hostServer := newFakeAPIServer(t, "host")
	writeKubeconfig(t, home, "host", hostServer.URL, "host-token", "host", hostServer.caPEM())
	t.Setenv("HOME", home)
	t.Setenv("KUBECONFIG", filepath.Join(home, "host.kubeconfig"))

	missing := filepath.Join(tempDir(t), "does-not-exist.kubeconfig")
	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", KubeconfigPath: missing},
	}})
	if err != nil {
		t.Fatalf("a missing kubeconfig must not fail startup: %v", err)
	}

	_, err = reg.Get("air")
	if !errors.Is(err, ErrKubeconfigUnavailable) {
		t.Fatalf("get air: %v, want ErrKubeconfigUnavailable", err)
	}
	if strings.Contains(err.Error(), missing) {
		t.Errorf("error must not name the kubeconfig path: %v", err)
	}
	if strings.Contains(err.Error(), home) {
		t.Errorf("error must not name the home directory: %v", err)
	}
	if got := hostServer.seenTokens(); len(got) != 0 {
		t.Errorf("the host default kubeconfig must never be contacted, saw %v", got)
	}
	if got := reg.ListVisible(Principal{Source: SourceAPI, Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}}); len(got) != 0 {
		t.Errorf("an unusable cluster must not be advertised, got %+v", got)
	}
}

// TestMissingContextFailsClosed covers a kubeconfig that exists but does not
// declare the requested context.
func TestMissingContextFailsClosed(t *testing.T) {
	dir := tempDir(t)
	server := newFakeAPIServer(t, "air")
	path := writeKubeconfig(t, dir, "air", server.URL, "air-token", "air-ctx", server.caPEM())

	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", KubeconfigPath: path, KubeconfigContext: "absent"},
	}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, err := reg.Get("air"); !errors.Is(err, ErrContextNotFound) {
		t.Fatalf("get: %v, want ErrContextNotFound", err)
	}
	if got := server.seenTokens(); len(got) != 0 {
		t.Errorf("no request may be attempted with an unresolved context, saw %v", got)
	}
}

// TestKubeconfigWithoutCurrentContextFailsClosed covers a document with contexts
// but no current-context and no explicit selection.
func TestKubeconfigWithoutCurrentContextFailsClosed(t *testing.T) {
	dir := tempDir(t)
	server := newFakeAPIServer(t, "air")
	doc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: air
  cluster: {server: %s, certificate-authority-data: %s}
contexts:
- name: air-ctx
  context: {cluster: air, user: air-user}
users:
- name: air-user
  user: {token: air-token}
`, server.URL, server.caPEM())
	path := filepath.Join(dir, "no-current.kubeconfig")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{{ID: "air", KubeconfigPath: path}}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, err := reg.Get("air"); !errors.Is(err, ErrContextNotFound) {
		t.Fatalf("get: %v, want ErrContextNotFound", err)
	}
}

// TestKubeconfigWithoutCredentialFailsClosed covers a context that names no user
// credential. An anonymous client must be refused rather than allowed to try.
func TestKubeconfigWithoutCredentialFailsClosed(t *testing.T) {
	dir := tempDir(t)
	server := newFakeAPIServer(t, "air")
	doc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: air
  cluster: {server: %s, certificate-authority-data: %s}
contexts:
- name: air-ctx
  context: {cluster: air, user: air-user}
current-context: air-ctx
users:
- name: air-user
  user: {}
`, server.URL, server.caPEM())
	path := filepath.Join(dir, "no-cred.kubeconfig")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{{ID: "air", KubeconfigPath: path}}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, err := reg.Get("air"); !errors.Is(err, ErrCredentialUnavailable) {
		t.Fatalf("get: %v, want ErrCredentialUnavailable", err)
	}
	if got := server.seenTokens(); len(got) != 0 {
		t.Errorf("no request may be attempted without a credential, saw %v", got)
	}
}

// TestMalformedKubeconfigFailsClosed covers a document that is not a kubeconfig
// at all.
func TestMalformedKubeconfigFailsClosed(t *testing.T) {
	dir := tempDir(t)
	path := filepath.Join(dir, "garbage.kubeconfig")
	if err := os.WriteFile(path, []byte("this is not: [valid kubeconfig"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{{ID: "air", KubeconfigPath: path}}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	_, err = reg.Get("air")
	if !errors.Is(err, ErrKubeconfigInvalid) {
		t.Fatalf("get: %v, want ErrKubeconfigInvalid", err)
	}
	if strings.Contains(err.Error(), path) {
		t.Errorf("error must not name the kubeconfig path: %v", err)
	}
}

// TestDisabledClusterFailsClosed covers an explicitly disabled cluster: its
// credentials are never loaded, so no request can reach its server.
func TestDisabledClusterFailsClosed(t *testing.T) {
	dir := tempDir(t)
	server := newFakeAPIServer(t, "air")
	path := writeKubeconfig(t, dir, "air", server.URL, "air-token", "air-ctx", server.caPEM())
	disabled := false

	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", KubeconfigPath: path, Enabled: &disabled},
	}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, err := reg.Get("air"); !errors.Is(err, ErrClusterDisabled) {
		t.Fatalf("get: %v, want ErrClusterDisabled", err)
	}
	if got := server.seenTokens(); len(got) != 0 {
		t.Errorf("a disabled cluster must never be contacted, saw %v", got)
	}
}

// TestEnvironmentKubeconfigIsIsolated covers the kubeconfig_env source: two
// clusters read two different environment values and stay isolated.
func TestEnvironmentKubeconfigIsIsolated(t *testing.T) {
	airServer := newFakeAPIServer(t, "air")
	tigerServer := newFakeAPIServer(t, "tiger")

	t.Setenv("TEST_K8S_AIR_KUBECONFIG", kubeconfigDoc(airServer.URL, "air-token", airServer.caPEM()))
	t.Setenv("TEST_K8S_TIGER_KUBECONFIG", kubeconfigDoc(tigerServer.URL, "tiger-token", tigerServer.caPEM()))

	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", KubeconfigEnv: "TEST_K8S_AIR_KUBECONFIG"},
		{ID: "tiger", KubeconfigEnv: "TEST_K8S_TIGER_KUBECONFIG"},
	}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	air, err := reg.Get("air")
	if err != nil {
		t.Fatalf("get air: %v", err)
	}
	tiger, err := reg.Get("tiger")
	if err != nil {
		t.Fatalf("get tiger: %v", err)
	}
	if err := versionOf(t, air); err != nil {
		t.Fatalf("air: %v", err)
	}
	if err := versionOf(t, tiger); err != nil {
		t.Fatalf("tiger: %v", err)
	}
	for _, token := range airServer.seenTokens() {
		if token != "Bearer air-token" {
			t.Errorf("air server received %q", token)
		}
	}
	for _, token := range tigerServer.seenTokens() {
		if token != "Bearer tiger-token" {
			t.Errorf("tiger server received %q", token)
		}
	}
}

// TestUnsetEnvironmentKubeconfigFailsClosed covers a kubeconfig_env that names an
// unset variable.
func TestUnsetEnvironmentKubeconfigFailsClosed(t *testing.T) {
	t.Setenv("TEST_K8S_ABSENT_KUBECONFIG", "")
	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", KubeconfigEnv: "TEST_K8S_ABSENT_KUBECONFIG"},
	}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, err := reg.Get("air"); !errors.Is(err, ErrCredentialUnavailable) {
		t.Fatalf("get: %v, want ErrCredentialUnavailable", err)
	}
}

// TestAPIServerPartsAreIsolated covers the api_server + ca_cert + bearer_token_env
// source: two clusters assemble their credentials from separate environment
// values and reach separate servers.
func TestAPIServerPartsAreIsolated(t *testing.T) {
	airServer := newFakeAPIServer(t, "air")
	tigerServer := newFakeAPIServer(t, "tiger")

	t.Setenv("TEST_K8S_AIR_TOKEN", "air-token")
	t.Setenv("TEST_K8S_TIGER_TOKEN", "tiger-token")
	// Each cluster trusts exactly its own server's CA, so a credential wired to
	// the wrong endpoint would also fail TLS verification.
	t.Setenv("TEST_K8S_AIR_CA", airServer.caPEM())
	t.Setenv("TEST_K8S_TIGER_CA", tigerServer.caPEM())

	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", APIServer: airServer.URL, CACertEnv: "TEST_K8S_AIR_CA", BearerTokenEnv: "TEST_K8S_AIR_TOKEN"},
		{ID: "tiger", APIServer: tigerServer.URL, CACertEnv: "TEST_K8S_TIGER_CA", BearerTokenEnv: "TEST_K8S_TIGER_TOKEN"},
	}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	air, err := reg.Get("air")
	if err != nil {
		t.Fatalf("get air: %v", err)
	}
	tiger, err := reg.Get("tiger")
	if err != nil {
		t.Fatalf("get tiger: %v", err)
	}
	if err := versionOf(t, air); err != nil {
		t.Fatalf("air: %v", err)
	}
	if err := versionOf(t, tiger); err != nil {
		t.Fatalf("tiger: %v", err)
	}
	for _, token := range airServer.seenTokens() {
		if token != "Bearer air-token" {
			t.Errorf("air server received %q", token)
		}
	}
	for _, token := range tigerServer.seenTokens() {
		if token != "Bearer tiger-token" {
			t.Errorf("tiger server received %q", token)
		}
	}
}

// TestAPIServerPartsWithoutTokenFailsClosed covers the missing bearer token.
func TestAPIServerPartsWithoutTokenFailsClosed(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	t.Setenv("TEST_K8S_EMPTY_TOKEN", "")
	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", APIServer: server.URL, BearerTokenEnv: "TEST_K8S_EMPTY_TOKEN"},
	}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, err := reg.Get("air"); !errors.Is(err, ErrCredentialUnavailable) {
		t.Fatalf("get: %v, want ErrCredentialUnavailable", err)
	}
	if got := server.seenTokens(); len(got) != 0 {
		t.Errorf("no request may be attempted without a token, saw %v", got)
	}
}

// TestAPIServerPartsRejectURLUserinfo covers a server URL carrying credentials.
func TestAPIServerPartsRejectURLUserinfo(t *testing.T) {
	t.Setenv("TEST_K8S_TOKEN", "token")
	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", APIServer: "https://user:pass@air.example.test", BearerTokenEnv: "TEST_K8S_TOKEN"},
	}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, err := reg.Get("air"); !errors.Is(err, ErrKubeconfigInvalid) {
		t.Fatalf("get: %v, want ErrKubeconfigInvalid", err)
	}
}

// TestDuplicateClusterIDIsRejected covers two clusters claiming one id.
func TestDuplicateClusterIDIsRejected(t *testing.T) {
	_, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", KubeconfigEnv: "ANY"},
		{ID: "air", KubeconfigEnv: "OTHER"},
	}})
	if !errors.Is(err, ErrClusterDuplicate) {
		t.Fatalf("load: %v, want ErrClusterDuplicate", err)
	}
}

// TestClusterWithoutCredentialSourceIsRejected covers a cluster that names no
// source at all. Startup must fail rather than quietly having no credential.
func TestClusterWithoutCredentialSourceIsRejected(t *testing.T) {
	_, err := Load(KubernetesConfig{Clusters: []ClusterConfig{{ID: "air"}}})
	if !errors.Is(err, ErrKubeconfigUnavailable) {
		t.Fatalf("load: %v, want ErrKubeconfigUnavailable", err)
	}
}

// TestClusterWithTwoCredentialSourcesIsRejected covers ambiguity: a cluster that
// sets both a path and an api_server must be refused, not silently resolved.
func TestClusterWithTwoCredentialSourcesIsRejected(t *testing.T) {
	_, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", KubeconfigPath: "/tmp/a", APIServer: "https://air.example.test", BearerTokenEnv: "TOKEN"},
	}})
	if !errors.Is(err, ErrKubeconfigInvalid) {
		t.Fatalf("load: %v, want ErrKubeconfigInvalid", err)
	}
}

// TestUnknownClusterIsReported covers a request naming a cluster that is not
// configured.
func TestUnknownClusterIsReported(t *testing.T) {
	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{{ID: "air", KubeconfigEnv: "ANY"}}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, err := reg.Get("nope"); !errors.Is(err, ErrClusterUnknown) {
		t.Fatalf("get: %v, want ErrClusterUnknown", err)
	}
	if _, err := reg.Get(""); !errors.Is(err, ErrClusterIDRequired) {
		t.Fatalf("get empty: %v, want ErrClusterIDRequired", err)
	}
}

// TestNoCredentialsLeakFromRegistry proves the loaded cluster's public surface
// carries no token, no kubeconfig path and no kubeconfig document.
func TestNoCredentialsLeakFromRegistry(t *testing.T) {
	dir := tempDir(t)
	server := newFakeAPIServer(t, "air")
	const token = "super-secret-air-token"
	path := writeKubeconfig(t, dir, "air", server.URL, token, "air-ctx", server.caPEM())

	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{{ID: "air", Name: "Air", KubeconfigPath: path}}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	cluster, err := reg.Get("air")
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	// The redacted summary is what every response is built from.
	info := cluster.info()
	rendered := fmt.Sprintf("%+v %v %s", info, info, info.ServerHost)
	for _, secret := range []string{token, path, dir} {
		if strings.Contains(rendered, secret) {
			t.Errorf("cluster summary leaked %q: %s", secret, rendered)
		}
	}

	// The registry listing is the same data, so it must be clean too.
	for _, listed := range reg.ListVisible(Principal{Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}}) {
		text := fmt.Sprintf("%+v %v", listed, listed)
		for _, secret := range []string{token, path, dir} {
			if strings.Contains(text, secret) {
				t.Errorf("listed cluster leaked %q: %s", secret, text)
			}
		}
	}

	// The REST config is not part of any redacted view, but its display server
	// must still drop a credential embedded in the URL.
	withUserinfo := displayServer("https://user:pass@air.example.test/prefix?x=1#frag")
	if strings.Contains(withUserinfo, "user") || strings.Contains(withUserinfo, "pass") {
		t.Errorf("display server kept URL userinfo: %s", withUserinfo)
	}
	if withUserinfo != "https://air.example.test" {
		t.Errorf("display server = %q, want scheme and host only", withUserinfo)
	}
}

// kubeconfigDoc builds a single-context kubeconfig document for the
// environment-variable tests.
func kubeconfigDoc(serverURL, token, caData string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: c
  cluster: {server: %s, certificate-authority-data: %s}
contexts:
- name: c
  context: {cluster: c, user: u}
current-context: c
users:
- name: u
  user: {token: %s}
`, serverURL, caData, token)
}

// TestRegistryNilIsSafe proves every accessor tolerates a nil registry, so a
// deployment with the feature off cannot panic.
func TestRegistryNilIsSafe(t *testing.T) {
	var reg *Registry
	if reg.Configured() {
		t.Error("a nil registry is not configured")
	}
	if got := reg.Len(); got != 0 {
		t.Errorf("nil registry len = %d", got)
	}
	if got := reg.All(); got != nil {
		t.Errorf("nil registry all = %v", got)
	}
	if got := reg.ListVisible(Principal{Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}}); got != nil {
		t.Errorf("nil registry list = %v", got)
	}
	if _, err := reg.Get("air"); !errors.Is(err, ErrRegistryNotConfigured) {
		t.Errorf("nil registry get: %v", err)
	}
	if _, err := reg.Resolve(Principal{Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}}, "air", PermissionRead); !errors.Is(err, ErrRegistryNotConfigured) {
		t.Errorf("nil registry resolve: %v", err)
	}
}

// TestLoadRecordsSentinelOnly proves a client-go failure is translated, not
// wrapped: the stored reason is the sentinel and carries no path.
func TestLoadRecordsSentinelOnly(t *testing.T) {
	dir := tempDir(t)
	path := filepath.Join(dir, "bad.kubeconfig")
	if err := os.WriteFile(path, []byte("apiVersion: v1\nkind: Config\ncurrent-context: nope\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{{ID: "air", KubeconfigPath: path}}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	_, getErr := reg.Get("air")
	if getErr == nil {
		t.Fatal("expected a failure")
	}
	if strings.Contains(getErr.Error(), dir) {
		t.Errorf("recorded failure leaked the directory: %v", getErr)
	}
}

// TestListVisibleFiltersByAllowlist proves the response is filtered by the
// caller's cluster allowlist and by usability.
func TestListVisibleFiltersByAllowlist(t *testing.T) {
	dir := tempDir(t)
	airServer := newFakeAPIServer(t, "air")
	tigerServer := newFakeAPIServer(t, "tiger")
	airPath := writeKubeconfig(t, dir, "air", airServer.URL, "air-token", "air-ctx", airServer.caPEM())
	tigerPath := writeKubeconfig(t, dir, "tiger", tigerServer.URL, "tiger-token", "tiger-ctx", tigerServer.caPEM())

	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", Name: "Air", KubeconfigPath: airPath},
		{ID: "tiger", Name: "Tiger", KubeconfigPath: tigerPath},
	}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	onlyTiger := Principal{Source: SourceMCP, Permission: PermissionRead, AllowedClusters: []string{"tiger"}}
	got := reg.ListVisible(onlyTiger)
	if len(got) != 1 || got[0].ID != "tiger" {
		t.Fatalf("allowlisted list = %+v, want only tiger", got)
	}

	all := Principal{Source: SourceAPI, Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}}
	if got := reg.ListVisible(all); len(got) != 2 {
		t.Fatalf("wildcard list = %+v, want both clusters", got)
	}

	none := Principal{Source: SourceMCP, Permission: PermissionNone, AllowedClusters: []string{EveryCluster}}
	if got := reg.ListVisible(none); len(got) != 0 {
		t.Fatalf("a none principal must see no clusters, got %+v", got)
	}
}

// TestResolveEnforcesPermissionAndNamespace covers the two shared target checks.
func TestResolveEnforcesPermissionAndNamespace(t *testing.T) {
	dir := tempDir(t)
	server := newFakeAPIServer(t, "air")
	path := writeKubeconfig(t, dir, "air", server.URL, "air-token", "air-ctx", server.caPEM())
	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{{ID: "air", KubeconfigPath: path}}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	readOnly := Principal{Source: SourceMCP, Permission: PermissionRead, AllowedClusters: []string{"air"}}
	if _, err := reg.Resolve(readOnly, "air", PermissionRead); err != nil {
		t.Fatalf("read should be allowed: %v", err)
	}
	if _, err := reg.Resolve(readOnly, "air", PermissionWrite); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("write by a read principal: %v, want ErrPermissionDenied", err)
	}
	if _, err := reg.Resolve(readOnly, "", PermissionRead); !errors.Is(err, ErrClusterIDRequired) {
		t.Fatalf("empty cluster: %v, want ErrClusterIDRequired", err)
	}
	if _, err := reg.ResolveNamespace(readOnly, "air", "", PermissionRead); !errors.Is(err, ErrNamespaceRequired) {
		t.Fatalf("empty namespace: %v, want ErrNamespaceRequired", err)
	}
	if _, err := reg.ResolveNamespace(readOnly, "air", "default", PermissionRead); err != nil {
		t.Fatalf("namespaced read should be allowed: %v", err)
	}
}

// TestServiceListClustersAuditsBothOutcomes proves the shared service records one
// audit row per call, including denials, with the source and cluster metadata.
func TestServiceListClustersAuditsBothOutcomes(t *testing.T) {
	dir := tempDir(t)
	airServer := newFakeAPIServer(t, "air")
	tigerServer := newFakeAPIServer(t, "tiger")
	airPath := writeKubeconfig(t, dir, "air", airServer.URL, "air-token", "air-ctx", airServer.caPEM())
	tigerPath := writeKubeconfig(t, dir, "tiger", tigerServer.URL, "tiger-token", "tiger-ctx", tigerServer.caPEM())
	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", KubeconfigPath: airPath},
		{ID: "tiger", KubeconfigPath: tigerPath},
	}})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	sink := &captureSink{}
	svc := NewService(reg, WithAuditSink(sink))

	allowed := Principal{Source: SourceMCP, Permission: PermissionRead, AllowedClusters: []string{"air"}, TokenPrefix: "mcp_abcd"}
	infos, err := svc.ListClusters(context.Background(), allowed)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(infos) != 1 || infos[0].ID != "air" {
		t.Fatalf("infos = %+v, want only air", infos)
	}

	denied := Principal{Source: SourceAPI, Permission: PermissionNone}
	if _, err := svc.ListClusters(context.Background(), denied); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("denied list: %v, want ErrPermissionDenied", err)
	}

	entries := sink.entries()
	if len(entries) != 2 {
		t.Fatalf("audit entries = %d, want 2 (one allowed, one denied)", len(entries))
	}
	if !entries[0].Success || entries[0].Source != SourceMCP || entries[0].Action != OperationListClusters {
		t.Errorf("allowed entry = %+v", entries[0])
	}
	if entries[0].Metadata[MetadataSource] != SourceMCP || entries[0].Metadata[MetadataPermission] != string(PermissionRead) {
		t.Errorf("allowed entry metadata = %+v", entries[0].Metadata)
	}
	if entries[0].TokenPrefix != "mcp_abcd" {
		t.Errorf("allowed entry token prefix = %q", entries[0].TokenPrefix)
	}
	if entries[1].Success || entries[1].Source != SourceAPI {
		t.Errorf("denied entry = %+v", entries[1])
	}
}

// TestServiceListClustersWithoutClusters proves an unconfigured registry reports
// a clear sentinel rather than an empty success.
func TestServiceListClustersWithoutClusters(t *testing.T) {
	svc := NewService(nil)
	_, err := svc.ListClusters(context.Background(), Principal{Source: SourceAPI, Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}})
	if !errors.Is(err, ErrRegistryNotConfigured) {
		t.Fatalf("list: %v, want ErrRegistryNotConfigured", err)
	}
	if svc.Configured() {
		t.Error("a nil registry must not report configured")
	}
}

// captureSink records audit entries in memory.
type captureSink struct {
	mu     sync.Mutex
	stored []store.AuditLog
}

func (c *captureSink) SaveAuditLog(_ context.Context, entry store.AuditLog) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stored = append(c.stored, entry)
	return nil
}

func (c *captureSink) entries() []store.AuditLog {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]store.AuditLog(nil), c.stored...)
}
