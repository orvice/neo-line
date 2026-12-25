package k8s

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/orvice/neo-line/internal/store"
)

// Test doubles and helpers for the multi-cluster isolation tests.
//
// Everything here is a local httptest.Server standing in for a Kubernetes API
// server, and every credential is a fictional marker string carried inline in a
// stored record. No test reads ~/.kube/config, touches a real cluster, or
// contains a real credential.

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
	return base64OfPEM(cert.Raw)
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

// versionOf performs one live call against the cluster's clientset so a test can
// prove which API server and credential the cluster actually uses.
func versionOf(t *testing.T, c *Cluster) error {
	t.Helper()
	_, err := c.Clientset().Discovery().ServerVersion()
	return err
}

// TestClustersUseIndependentKubeconfigs is the core isolation test: two clusters
// stored with their own inline kubeconfig documents reach their own API servers
// with their own credentials, and neither ever presents the other's token.
func TestClustersUseIndependentKubeconfigs(t *testing.T) {
	airServer := newFakeAPIServer(t, "air")
	tigerServer := newFakeAPIServer(t, "tiger")

	reg := loadTestRegistry(t,
		kubeconfigRecord("air", "Air", kubeconfigDocFor("air", airServer.URL, "air-token-AAA", "air-ctx", airServer.caPEM()), ""),
		kubeconfigRecord("tiger", "Tiger", kubeconfigDocFor("tiger", tigerServer.URL, "tiger-token-BBB", "tiger-ctx", tigerServer.caPEM()), ""),
	)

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
	airServer := newFakeAPIServer(t, "air")
	tigerServer := newFakeAPIServer(t, "tiger")

	// One kubeconfig document declaring both clusters, with air as the current
	// context. Selecting tiger by name must reach tiger's server with tiger's
	// token, not the document's default.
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

	reg := loadTestRegistry(t,
		kubeconfigRecord("air", "Air", doc, "air"),
		kubeconfigRecord("tiger", "Tiger", doc, "tiger"),
	)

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

// TestMissingContextFailsClosed covers a kubeconfig that exists but does not
// declare the requested context.
func TestMissingContextFailsClosed(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	doc := kubeconfigDocFor("air", server.URL, "air-token", "air-ctx", server.caPEM())

	reg := loadTestRegistry(t, kubeconfigRecord("air", "Air", doc, "absent"))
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

	reg := loadTestRegistry(t, kubeconfigRecord("air", "Air", doc, ""))
	if _, err := reg.Get("air"); !errors.Is(err, ErrContextNotFound) {
		t.Fatalf("get: %v, want ErrContextNotFound", err)
	}
}

// TestKubeconfigWithoutCredentialFailsClosed covers a context that names no user
// credential. An anonymous client must be refused rather than allowed to try.
func TestKubeconfigWithoutCredentialFailsClosed(t *testing.T) {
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

	reg := loadTestRegistry(t, kubeconfigRecord("air", "Air", doc, ""))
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
	reg := loadTestRegistry(t, store.KubernetesCluster{
		ID:         "air",
		Name:       "Air",
		AuthType:   store.KubernetesAuthKubeconfig,
		Enabled:    true,
		Kubeconfig: "this is not: [valid kubeconfig",
	})
	_, err := reg.Get("air")
	if !errors.Is(err, ErrKubeconfigInvalid) {
		t.Fatalf("get: %v, want ErrKubeconfigInvalid", err)
	}
	if strings.Contains(err.Error(), "this is not") {
		t.Errorf("error must not echo the submitted document: %v", err)
	}
}

// TestDisabledClusterFailsClosed covers an explicitly disabled cluster: its
// credentials are never built, so no request can reach its server.
func TestDisabledClusterFailsClosed(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	record := kubeconfigRecord("air", "Air", kubeconfigDocFor("air", server.URL, "air-token", "air-ctx", server.caPEM()), "")
	record.Enabled = false

	reg := loadTestRegistry(t, record)
	if _, err := reg.Get("air"); !errors.Is(err, ErrClusterDisabled) {
		t.Fatalf("get: %v, want ErrClusterDisabled", err)
	}
	if got := server.seenTokens(); len(got) != 0 {
		t.Errorf("a disabled cluster must never be contacted, saw %v", got)
	}
}

// TestAPIServerTokenIsIsolated covers the api_server_token type: two clusters
// assemble their credentials from separate inline values and reach separate
// servers.
func TestAPIServerTokenIsIsolated(t *testing.T) {
	airServer := newFakeAPIServer(t, "air")
	tigerServer := newFakeAPIServer(t, "tiger")

	reg := loadTestRegistry(t,
		store.KubernetesCluster{
			ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
			ServerHost: airServer.URL, CACert: airServer.caPEM(), BearerToken: "air-token",
		},
		store.KubernetesCluster{
			ID: "tiger", Name: "Tiger", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
			ServerHost: tigerServer.URL, CACert: tigerServer.caPEM(), BearerToken: "tiger-token",
		},
	)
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

// TestAPIServerTokenWithoutTokenFailsClosed covers the missing bearer token.
func TestAPIServerTokenWithoutTokenFailsClosed(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	reg := loadTestRegistry(t, store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: server.URL,
	})
	if _, err := reg.Get("air"); !errors.Is(err, ErrCredentialUnavailable) {
		t.Fatalf("get: %v, want ErrCredentialUnavailable", err)
	}
	if got := server.seenTokens(); len(got) != 0 {
		t.Errorf("no request may be attempted without a token, saw %v", got)
	}
}

// TestAPIServerRejectsURLUserinfo covers a server URL carrying credentials.
func TestAPIServerRejectsURLUserinfo(t *testing.T) {
	reg := loadTestRegistry(t, store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: "https://user:pass@air.example.test", BearerToken: "token",
	})
	if _, err := reg.Get("air"); !errors.Is(err, ErrAPIServerInvalid) {
		t.Fatalf("get: %v, want ErrAPIServerInvalid", err)
	}
}

// TestDuplicateClusterIDIsRejected covers two stored records claiming one id. The
// store's unique index makes this unreachable through the console, but the
// registry still refuses to let the second silently replace the first.
func TestDuplicateClusterIDIsRejected(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	doc := kubeconfigDocFor("air", server.URL, "air-token", "air-ctx", server.caPEM())
	reg := LoadRecords([]store.KubernetesCluster{
		kubeconfigRecord("air", "Air", doc, ""),
		kubeconfigRecord("air", "Air again", doc, ""),
	})
	if _, err := reg.Get("air"); !errors.Is(err, ErrClusterDuplicate) {
		t.Fatalf("get: %v, want ErrClusterDuplicate", err)
	}
	if got := reg.Len(); got != 1 {
		t.Errorf("len = %d, want 1 (one id)", got)
	}
}

// TestClusterWithoutCredentialSourceIsRejected covers a record that names no
// credential at all. It must be unusable rather than quietly anonymous.
func TestClusterWithoutCredentialSourceIsRejected(t *testing.T) {
	reg := loadTestRegistry(t, store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
	})
	if _, err := reg.Get("air"); !errors.Is(err, ErrCredentialUnavailable) {
		t.Fatalf("get: %v, want ErrCredentialUnavailable", err)
	}
}

// TestClusterWithMixedCredentialFieldsIsRejected covers a record whose fields
// belong to a different auth type than the one it declares. Mixing them would
// leave the server guessing which identity to present.
func TestClusterWithMixedCredentialFieldsIsRejected(t *testing.T) {
	reg := loadTestRegistry(t, store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: "https://air.example.test", BearerToken: "token", ClientCert: "cert", ClientKey: "key",
	})
	if _, err := reg.Get("air"); !errors.Is(err, ErrAuthTypeConflict) {
		t.Fatalf("get: %v, want ErrAuthTypeConflict", err)
	}
}

// TestUnknownClusterIsReported covers a request naming a cluster that is not
// stored.
func TestUnknownClusterIsReported(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	reg := loadTestRegistry(t, kubeconfigRecord("air", "Air", kubeconfigDocFor("air", server.URL, "air-token", "air-ctx", server.caPEM()), ""))
	if _, err := reg.Get("nope"); !errors.Is(err, ErrClusterUnknown) {
		t.Fatalf("get: %v, want ErrClusterUnknown", err)
	}
	if _, err := reg.Get(""); !errors.Is(err, ErrClusterIDRequired) {
		t.Fatalf("get empty: %v, want ErrClusterIDRequired", err)
	}
}

// TestNoCredentialsLeakFromRegistry proves the loaded cluster's public surface
// carries no token and no kubeconfig document.
func TestNoCredentialsLeakFromRegistry(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	const token = "super-secret-air-token"
	doc := kubeconfigDocFor("air", server.URL, token, "air-ctx", server.caPEM())

	reg := loadTestRegistry(t, kubeconfigRecord("air", "Air", doc, ""))
	cluster, err := reg.Get("air")
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	// The redacted summary is what every response is built from.
	info := cluster.info()
	rendered := fmt.Sprintf("%+v %v %s", info, info, info.ServerHost)
	for _, secret := range []string{token, doc, "BEGIN CERTIFICATE"} {
		if strings.Contains(rendered, secret) {
			t.Errorf("cluster summary leaked %q: %s", secret, rendered)
		}
	}

	// The registry listing is the same data, so it must be clean too.
	for _, listed := range reg.ListVisible(Principal{Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}}) {
		text := fmt.Sprintf("%+v %v", listed, listed)
		for _, secret := range []string{token, doc, "BEGIN CERTIFICATE"} {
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
	if _, err := reg.Status("air"); !errors.Is(err, ErrRegistryNotConfigured) {
		t.Errorf("nil registry status: %v", err)
	}
	if reg.Remove("air") {
		t.Error("a nil registry cannot remove anything")
	}
	if err := reg.Upsert(store.KubernetesCluster{ID: "air"}); !errors.Is(err, ErrRegistryNotConfigured) {
		t.Errorf("nil registry upsert: %v", err)
	}
}

// TestLoadRecordsSentinelOnly proves a client-go failure is translated, not
// wrapped: the stored reason is the sentinel and carries no submitted content.
func TestLoadRecordsSentinelOnly(t *testing.T) {
	const marker = "MARKER-broken-kubeconfig-body"
	reg := loadTestRegistry(t, store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: "apiVersion: v1\nkind: Config\ncurrent-context: " + marker + "\n",
	})
	_, getErr := reg.Get("air")
	if getErr == nil {
		t.Fatal("expected a failure")
	}
	if strings.Contains(getErr.Error(), marker) {
		t.Errorf("recorded failure leaked the document: %v", getErr)
	}
}

// TestListVisibleFiltersByAllowlist proves the response is filtered by the
// caller's cluster allowlist and by usability.
func TestListVisibleFiltersByAllowlist(t *testing.T) {
	airServer := newFakeAPIServer(t, "air")
	tigerServer := newFakeAPIServer(t, "tiger")

	reg := loadTestRegistry(t,
		kubeconfigRecord("air", "Air", kubeconfigDocFor("air", airServer.URL, "air-token", "air-ctx", airServer.caPEM()), ""),
		kubeconfigRecord("tiger", "Tiger", kubeconfigDocFor("tiger", tigerServer.URL, "tiger-token", "tiger-ctx", tigerServer.caPEM()), ""),
	)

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
	server := newFakeAPIServer(t, "air")
	reg := loadTestRegistry(t, kubeconfigRecord("air", "Air", kubeconfigDocFor("air", server.URL, "air-token", "air-ctx", server.caPEM()), ""))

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
	airServer := newFakeAPIServer(t, "air")
	tigerServer := newFakeAPIServer(t, "tiger")
	reg := loadTestRegistry(t,
		kubeconfigRecord("air", "Air", kubeconfigDocFor("air", airServer.URL, "air-token", "air-ctx", airServer.caPEM()), ""),
		kubeconfigRecord("tiger", "Tiger", kubeconfigDocFor("tiger", tigerServer.URL, "tiger-token", "tiger-ctx", tigerServer.caPEM()), ""),
	)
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

// TestServiceListClustersWithoutClusters proves an empty registry answers with an
// empty list for an authorized caller, while a missing registry still fails
// closed.
func TestServiceListClustersWithoutClusters(t *testing.T) {
	// An installed-but-empty registry is the normal fresh-deployment state.
	empty := NewService(NewRegistry())
	infos, err := empty.ListClusters(context.Background(), Principal{Source: SourceAPI, Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}})
	if err != nil {
		t.Fatalf("empty registry list: %v, want an empty success", err)
	}
	if len(infos) != 0 {
		t.Fatalf("infos = %+v, want none", infos)
	}
	if infos == nil {
		t.Error("an empty registry must return an empty slice, not nil, so the response encodes as []")
	}
	if empty.Configured() {
		t.Error("an empty registry must not report configured")
	}

	// A registry that was never installed is a wiring failure and still fails
	// closed, so a half-built deployment cannot look like an empty one.
	missing := NewService(nil)
	if _, err := missing.ListClusters(context.Background(), Principal{Source: SourceAPI, Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}}); !errors.Is(err, ErrRegistryNotConfigured) {
		t.Fatalf("missing registry list: %v, want ErrRegistryNotConfigured", err)
	}
}

// TestServiceListClustersEmptyStillDeniesNone proves an empty registry does not
// turn a permission denial into an empty list: the two must stay distinguishable.
func TestServiceListClustersEmptyStillDeniesNone(t *testing.T) {
	svc := NewService(NewRegistry())
	if _, err := svc.ListClusters(context.Background(), Principal{Source: SourceAPI, Permission: PermissionNone}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("list: %v, want ErrPermissionDenied", err)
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
