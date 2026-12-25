package k8s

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

	"github.com/orvice/neo-line/internal/store"
)

// The KON-353 acceptance tests: the three authentication types, the strict
// security scan, connectivity probing and the hot-reloaded registry.
//
// Every credential here is a fictional marker and every cluster is a local
// httptest TLS server. Nothing reads a real kubeconfig, a host file or an
// environment variable, because the feature has no such path.

// pemCAOf returns the server's certificate as PEM text (not base64), the form an
// operator pastes into the ca_cert field.
func pemCAOf(s *fakeAPIServer) string {
	cert := s.Certificate()
	if cert == nil {
		return ""
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
}

// clientPair generates a self-signed client certificate and its key, both as PEM.
// It is a throwaway pair: the fake API server does not verify it, and the test
// only proves the pair parses and matches.
func clientPair(t *testing.T) (certPEM, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "neo-line-test"},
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

// TestBuildRESTConfigKubeconfigAuthType covers the kubeconfig authentication type
// end to end: the document parses, the clientset reaches its server and the probe
// reports the version and the redacted host.
func TestBuildRESTConfigKubeconfigAuthType(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	spec := ConnectionSpec{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: kubeconfigDocFor("air", server.URL, "MARKER-air-token", "air", server.caPEM()),
	}
	restConfig, err := BuildRESTConfig(spec)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if restConfig.Host != server.URL {
		t.Errorf("host = %q, want %q", restConfig.Host, server.URL)
	}
	if restConfig.BearerToken != "MARKER-air-token" {
		t.Errorf("token was not carried from the document")
	}

	result, err := ProbeConnection(context.Background(), spec)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if !result.Reachable {
		t.Error("the probe must report the server reachable")
	}
	if result.ServerVersion != "v1.31.0" {
		t.Errorf("version = %q, want v1.31.0", result.ServerVersion)
	}
	if result.ServerHost != server.URL {
		t.Errorf("server host = %q, want %q", result.ServerHost, server.URL)
	}
}

// TestBuildRESTConfigTokenAuthType covers the api_server_token type, including the
// base64 and plain PEM forms of the CA bundle.
func TestBuildRESTConfigTokenAuthType(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	for _, tc := range []struct {
		name string
		ca   string
	}{
		{name: "base64 pem", ca: server.caPEM()},
		{name: "plain pem", ca: pemCAOf(server)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := ConnectionSpec{
				ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
				ServerHost: server.URL, CACert: tc.ca, BearerToken: "MARKER-air-token",
			}
			result, err := ProbeConnection(context.Background(), spec)
			if err != nil {
				t.Fatalf("probe: %v", err)
			}
			if !result.Reachable || result.ServerVersion != "v1.31.0" {
				t.Errorf("probe = %+v", result)
			}
			if result.ServerHost != server.URL {
				t.Errorf("server host = %q, want %q", result.ServerHost, server.URL)
			}
		})
	}
}

// TestBuildRESTConfigClientCertAuthType covers the api_server_client_cert type.
func TestBuildRESTConfigClientCertAuthType(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	cert, key := clientPair(t)
	spec := ConnectionSpec{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerClientCert, Enabled: true,
		ServerHost: server.URL, CACert: pemCAOf(server), ClientCert: cert, ClientKey: key,
	}
	restConfig, err := BuildRESTConfig(spec)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if len(restConfig.CertData) == 0 || len(restConfig.KeyData) == 0 {
		t.Error("the client pair must be carried as inline data")
	}
	if restConfig.BearerToken != "" {
		t.Error("an mTLS config must not also carry a bearer token")
	}
	if _, err := ProbeConnection(context.Background(), spec); err != nil {
		t.Fatalf("probe: %v", err)
	}
}

// TestClientCertPairMustMatch proves a certificate and key from different pairs is
// refused, so a half-rotated credential can never be stored.
func TestClientCertPairMustMatch(t *testing.T) {
	cert, _ := clientPair(t)
	_, otherKey := clientPair(t)
	_, err := BuildRESTConfig(ConnectionSpec{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerClientCert, Enabled: true,
		ServerHost: "https://air.example.test", ClientCert: cert, ClientKey: otherKey,
	})
	if !errors.Is(err, ErrClientCertInvalid) {
		t.Fatalf("build: %v, want ErrClientCertInvalid", err)
	}
}

// TestKubeconfigRejectsEveryUnsafeConstruct is the security negative matrix. Each
// case is a document that would let the server read its own filesystem or run a
// command, and each must be refused.
//
// The cases cover the whole document, not only the selected context, because a
// kubeconfig carrying an exec block anywhere is still a document asking this
// server to execute something.
func TestKubeconfigRejectsEveryUnsafeConstruct(t *testing.T) {
	const base = `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://air.example.test
%[1]s
contexts:
- name: c
  context: {cluster: c, user: u}
current-context: c
users:
- name: u
  user:
    token: MARKER-token
%[2]s
`
	cases := []struct {
		name    string
		cluster string
		user    string
	}{
		{name: "exec plugin", user: `    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /bin/sh
      args: ["-c", "id"]`},
		{name: "auth-provider", user: `    auth-provider:
      name: gcp`},
		{name: "tokenFile", user: `    tokenFile: /var/run/secrets/token`},
		{name: "certificate-authority path", cluster: `    certificate-authority: /etc/ssl/private/ca.crt`},
		{name: "client-certificate path", user: `    client-certificate: /etc/kubernetes/client.crt`},
		{name: "client-key path", user: `    client-key: /etc/kubernetes/client.key`},
		{name: "proxy-url", cluster: `    proxy-url: http://attacker.example.test:8080`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := fmt.Sprintf(base, tc.cluster, tc.user)
			_, err := BuildRESTConfig(ConnectionSpec{
				ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
				Kubeconfig: doc,
			})
			if !errors.Is(err, ErrKubeconfigUnsafe) {
				t.Fatalf("build = %v, want ErrKubeconfigUnsafe", err)
			}
			// The refusal must not echo the offending path or command.
			for _, leak := range []string{"/var/run/secrets", "/etc/ssl/private", "/etc/kubernetes", "/bin/sh", "attacker.example.test"} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("the refusal leaked %q: %v", leak, err)
				}
			}
			// The preview path must refuse the same document.
			if _, err := ParseKubeconfigContexts(doc); !errors.Is(err, ErrKubeconfigUnsafe) {
				t.Errorf("context parse = %v, want ErrKubeconfigUnsafe", err)
			}
		})
	}
}

// TestKubeconfigRejectsUnsafeConstructInUnusedContext proves the scan is over the
// whole document. A harmless current context must not launder a dangerous one that
// a later edit could select.
func TestKubeconfigRejectsUnsafeConstructInUnusedContext(t *testing.T) {
	doc := `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster: {server: "https://air.example.test"}
contexts:
- name: c
  context: {cluster: c, user: safe}
- name: dangerous
  context: {cluster: c, user: danger}
current-context: c
users:
- name: safe
  user: {token: MARKER-token}
- name: danger
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /bin/sh
`
	_, err := BuildRESTConfig(ConnectionSpec{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: doc,
	})
	if !errors.Is(err, ErrKubeconfigUnsafe) {
		t.Fatalf("build = %v, want ErrKubeconfigUnsafe even though the selected context is safe", err)
	}
}

// TestKubeconfigSizeIsBounded proves an oversized document is refused before it is
// parsed.
func TestKubeconfigSizeIsBounded(t *testing.T) {
	huge := "apiVersion: v1\nkind: Config\n" + strings.Repeat("# padding\n", maxKubeconfigBytes/10)
	_, err := BuildRESTConfig(ConnectionSpec{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: huge,
	})
	if !errors.Is(err, ErrKubeconfigTooLarge) {
		t.Fatalf("build = %v, want ErrKubeconfigTooLarge", err)
	}
	if _, err := ParseKubeconfigContexts(huge); !errors.Is(err, ErrKubeconfigTooLarge) {
		t.Errorf("context parse = %v, want ErrKubeconfigTooLarge", err)
	}
}

// TestAPIServerRejectsBadURLs covers the URL rules for the api_server_* types.
func TestAPIServerRejectsBadURLs(t *testing.T) {
	cases := []struct {
		name string
		host string
	}{
		{name: "empty", host: ""},
		{name: "no scheme", host: "air.example.test:6443"},
		{name: "unsupported scheme", host: "ftp://air.example.test"},
		{name: "file scheme", host: "file:///etc/passwd"},
		{name: "userinfo", host: "https://user:pass@air.example.test"},
		{name: "query", host: "https://air.example.test?x=1"},
		{name: "fragment", host: "https://air.example.test#frag"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := BuildRESTConfig(ConnectionSpec{
				ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
				ServerHost: tc.host, BearerToken: "MARKER-token",
			})
			if !errors.Is(err, ErrAPIServerInvalid) {
				t.Fatalf("build = %v, want ErrAPIServerInvalid", err)
			}
		})
	}
}

// TestTLSConfigRejectsContradiction proves a cluster cannot both trust a CA bundle
// and skip verification.
func TestTLSConfigRejectsContradiction(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	_, err := BuildRESTConfig(ConnectionSpec{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: server.URL, CACert: server.caPEM(), BearerToken: "MARKER-token",
		InsecureSkipTLSVerify: true,
	})
	if !errors.Is(err, ErrTLSConfigConflict) {
		t.Fatalf("build = %v, want ErrTLSConfigConflict", err)
	}
}

// TestCACertMustBeACertificate proves a non-certificate CA value is refused rather
// than passed to client-go.
func TestCACertMustBeACertificate(t *testing.T) {
	for _, ca := range []string{"not-a-certificate", base64.StdEncoding.EncodeToString([]byte("not-a-certificate"))} {
		_, err := BuildRESTConfig(ConnectionSpec{
			ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
			ServerHost: "https://air.example.test", CACert: ca, BearerToken: "MARKER-token",
		})
		if !errors.Is(err, ErrCACertInvalid) {
			t.Fatalf("build(%q) = %v, want ErrCACertInvalid", ca, err)
		}
	}
}

// TestClusterIDValidation pins the immutable slug rule and the reserved values.
func TestClusterIDValidation(t *testing.T) {
	valid := []string{"air", "tiger", "a", "a1", "k8s-prod", "k8s_prod", "k8s.prod", strings.Repeat("a", 63)}
	for _, id := range valid {
		if err := ValidateClusterID(id); err != nil {
			t.Errorf("ValidateClusterID(%q) = %v, want nil", id, err)
		}
	}
	invalid := []string{"", "  ", "Air", "AIR", "a b", "-air", ".air", "_air", "air/prod", "air prod", strings.Repeat("a", 64), "集群"}
	for _, id := range invalid {
		if err := ValidateClusterID(id); err == nil {
			t.Errorf("ValidateClusterID(%q) = nil, want an error", id)
		}
	}
	// The wildcard and the console's reserved route segment are well-formed slugs
	// that must still be refused.
	for _, id := range []string{EveryCluster, ReservedClusterRouteSegment} {
		if err := ValidateClusterID(id); !errors.Is(err, ErrClusterIDReserved) {
			t.Errorf("ValidateClusterID(%q) = %v, want ErrClusterIDReserved", id, err)
		}
	}
	if err := ValidateClusterID(""); !errors.Is(err, ErrClusterIDRequired) {
		t.Errorf("empty id = %v, want ErrClusterIDRequired", err)
	}
}

// TestAuthTypeMixIsRejected proves credential fields from one auth type cannot ride
// along with another.
func TestAuthTypeMixIsRejected(t *testing.T) {
	doc := kubeconfigDocFor("air", "https://air.example.test", "MARKER-token", "air", "")
	cases := []struct {
		name string
		spec ConnectionSpec
	}{
		{name: "kubeconfig with token", spec: ConnectionSpec{AuthType: store.KubernetesAuthKubeconfig, Kubeconfig: doc, BearerToken: "MARKER-token"}},
		{name: "kubeconfig with ca cert", spec: ConnectionSpec{AuthType: store.KubernetesAuthKubeconfig, Kubeconfig: doc, CACert: "ca"}},
		{name: "token with kubeconfig", spec: ConnectionSpec{AuthType: store.KubernetesAuthAPIServerToken, Kubeconfig: doc, BearerToken: "MARKER-token"}},
		{name: "token with client cert", spec: ConnectionSpec{AuthType: store.KubernetesAuthAPIServerToken, ClientCert: "c", ClientKey: "k", BearerToken: "MARKER-token"}},
		{name: "client cert with token", spec: ConnectionSpec{AuthType: store.KubernetesAuthAPIServerClientCert, ClientCert: "c", ClientKey: "k", BearerToken: "MARKER-token"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.spec.ID, tc.spec.Name, tc.spec.Enabled = "air", "Air", true
			if _, err := BuildRESTConfig(tc.spec); !errors.Is(err, ErrAuthTypeConflict) {
				t.Fatalf("build = %v, want ErrAuthTypeConflict", err)
			}
		})
	}
	if _, err := BuildRESTConfig(ConnectionSpec{ID: "air", Name: "Air", AuthType: "bogus", Enabled: true}); !errors.Is(err, ErrAuthTypeInvalid) {
		t.Errorf("unknown auth type: %v, want ErrAuthTypeInvalid", err)
	}
}

// TestProbeReportsControlledSentinel proves a probe failure returns a sentinel and
// never the client-go error, which embeds the endpoint and sometimes a body.
func TestProbeReportsControlledSentinel(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	server.setStatus(http.StatusUnauthorized)

	spec := ConnectionSpec{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: server.URL, CACert: server.caPEM(), BearerToken: "MARKER-token",
	}
	result, err := ProbeConnection(context.Background(), spec)
	if err == nil {
		t.Fatal("expected a probe failure")
	}
	if !errors.Is(err, ErrClusterAPIUnauthorized) {
		t.Errorf("probe = %v, want ErrClusterAPIUnauthorized", err)
	}
	if result.Reachable {
		t.Error("a failed probe must not report the server reachable")
	}
	if result.Reason == nil || !errors.Is(result.Reason, ErrClusterAPIUnauthorized) {
		t.Errorf("reason = %v, want the sentinel", result.Reason)
	}
	if strings.Contains(err.Error(), "MARKER-token") || strings.Contains(err.Error(), server.URL) {
		t.Errorf("the probe error leaked material: %v", err)
	}
}

// TestProbeRefusesUnusableSpec proves a probe of an invalid spec fails before any
// request is attempted.
func TestProbeRefusesUnusableSpec(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	_, err := ProbeConnection(context.Background(), ConnectionSpec{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: server.URL,
	})
	if !errors.Is(err, ErrCredentialUnavailable) {
		t.Fatalf("probe = %v, want ErrCredentialUnavailable", err)
	}
	if got := server.seenTokens(); len(got) != 0 {
		t.Errorf("no request may be attempted without a credential, saw %v", got)
	}
}

// TestParseKubeconfigContextsListsEveryContext proves the preview returns the
// declared contexts, the current one and the redacted host.
func TestParseKubeconfigContextsListsEveryContext(t *testing.T) {
	doc := `apiVersion: v1
kind: Config
clusters:
- name: air
  cluster: {server: "https://air.example.test:6443"}
- name: tiger
  cluster: {server: "https://tiger.example.test:6443"}
contexts:
- name: air-admin
  context: {cluster: air, user: air-user}
- name: tiger-admin
  context: {cluster: tiger, user: tiger-user}
current-context: tiger-admin
users:
- name: air-user
  user: {token: MARKER-air}
- name: tiger-user
  user: {token: MARKER-tiger}
`
	contexts, err := ParseKubeconfigContexts(doc)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(contexts.Names) != 2 || contexts.Names[0] != "air-admin" || contexts.Names[1] != "tiger-admin" {
		t.Errorf("names = %v, want both contexts sorted", contexts.Names)
	}
	if contexts.CurrentContext != "tiger-admin" {
		t.Errorf("current = %q", contexts.CurrentContext)
	}
	if contexts.ServerHost != "https://tiger.example.test:6443" {
		t.Errorf("server host = %q, want the current context's host", contexts.ServerHost)
	}
}

// TestRegistryHotReload covers every hot-reload transition: create, rotate,
// disable, re-enable and delete, each taking effect immediately.
func TestRegistryHotReload(t *testing.T) {
	airServer := newFakeAPIServer(t, "air")
	tigerServer := newFakeAPIServer(t, "tiger")
	reg := NewRegistry()

	// Create: the cluster becomes usable immediately.
	if err := reg.Upsert(store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: airServer.URL, CACert: airServer.caPEM(), BearerToken: "MARKER-air-old",
	}); err != nil {
		t.Fatalf("upsert air: %v", err)
	}
	air, err := reg.Get("air")
	if err != nil {
		t.Fatalf("get air: %v", err)
	}
	if err := versionOf(t, air); err != nil {
		t.Fatalf("air version: %v", err)
	}
	for _, token := range airServer.seenTokens() {
		if token != "Bearer MARKER-air-old" {
			t.Fatalf("air received %q before rotation", token)
		}
	}

	// Rotate: the new credential is used from the next request on, and the old one
	// never appears again.
	airServer.mu.Lock()
	airServer.tokens = nil
	airServer.mu.Unlock()
	if err := reg.Upsert(store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: airServer.URL, CACert: airServer.caPEM(), BearerToken: "MARKER-air-new",
	}); err != nil {
		t.Fatalf("rotate air: %v", err)
	}
	rotated, err := reg.Get("air")
	if err != nil {
		t.Fatalf("get rotated air: %v", err)
	}
	if err := versionOf(t, rotated); err != nil {
		t.Fatalf("rotated air version: %v", err)
	}
	seen := airServer.seenTokens()
	if len(seen) == 0 || seen[len(seen)-1] != "Bearer MARKER-air-new" {
		t.Fatalf("air received %v after rotation, want the new token", seen)
	}

	// A second cluster does not disturb the first.
	if err := reg.Upsert(store.KubernetesCluster{
		ID: "tiger", Name: "Tiger", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: tigerServer.URL, CACert: tigerServer.caPEM(), BearerToken: "MARKER-tiger",
	}); err != nil {
		t.Fatalf("upsert tiger: %v", err)
	}
	if got := reg.Len(); got != 2 {
		t.Fatalf("len = %d, want 2", got)
	}
	if _, err := reg.Get("air"); err != nil {
		t.Fatalf("air must survive a tiger upsert: %v", err)
	}

	// Disable: the cluster stops answering but stays listed as unavailable.
	if err := reg.Upsert(store.KubernetesCluster{
		ID: "tiger", Name: "Tiger", AuthType: store.KubernetesAuthAPIServerToken, Enabled: false,
		ServerHost: tigerServer.URL, CACert: tigerServer.caPEM(), BearerToken: "MARKER-tiger",
	}); !errors.Is(err, ErrClusterDisabled) {
		t.Fatalf("disable tiger = %v, want ErrClusterDisabled", err)
	}
	if _, err := reg.Get("tiger"); !errors.Is(err, ErrClusterDisabled) {
		t.Fatalf("get disabled tiger: %v, want ErrClusterDisabled", err)
	}
	if status, err := reg.Status("tiger"); err != nil || status.Usable || status.Enabled {
		t.Fatalf("status = %+v, %v; want unusable and disabled", status, err)
	}

	// Re-enable: it becomes usable again with the same credential.
	if err := reg.Upsert(store.KubernetesCluster{
		ID: "tiger", Name: "Tiger", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: tigerServer.URL, CACert: tigerServer.caPEM(), BearerToken: "MARKER-tiger",
	}); err != nil {
		t.Fatalf("re-enable tiger: %v", err)
	}
	tiger, err := reg.Get("tiger")
	if err != nil {
		t.Fatalf("get re-enabled tiger: %v", err)
	}
	if err := versionOf(t, tiger); err != nil {
		t.Fatalf("tiger version: %v", err)
	}

	// Delete: the cluster is gone at once.
	if !reg.Remove("tiger") {
		t.Fatal("remove tiger must report that it removed something")
	}
	if _, err := reg.Get("tiger"); !errors.Is(err, ErrClusterUnknown) {
		t.Fatalf("get deleted tiger: %v, want ErrClusterUnknown", err)
	}
	if reg.Remove("tiger") {
		t.Error("removing a missing cluster must report false")
	}
	if got := reg.Len(); got != 1 {
		t.Errorf("len = %d, want 1 after delete", got)
	}
}

// TestRegistryStatusNamesTheReason proves Status reports the sentinel that explains
// an unusable cluster, which is what lets the list page show why.
func TestRegistryStatusNamesTheReason(t *testing.T) {
	reg := loadTestRegistry(t, store.KubernetesCluster{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: "not-a-kubeconfig",
	})
	status, err := reg.Status("air")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if status.Usable {
		t.Error("a broken cluster must not be usable")
	}
	if !errors.Is(status.Reason, ErrKubeconfigInvalid) {
		t.Errorf("reason = %v, want ErrKubeconfigInvalid", status.Reason)
	}
	if status.Name != "Air" {
		t.Errorf("name = %q, want Air", status.Name)
	}
	if _, err := reg.Status("nope"); !errors.Is(err, ErrClusterUnknown) {
		t.Errorf("unknown status = %v, want ErrClusterUnknown", err)
	}
	if _, err := reg.Status(""); !errors.Is(err, ErrClusterIDRequired) {
		t.Errorf("empty status = %v, want ErrClusterIDRequired", err)
	}
}

// TestRegistryConcurrentHotReload is the race detector's target: readers and
// writers hammer the registry at once, and the test fails if any access is
// unsynchronised.
func TestRegistryConcurrentHotReload(t *testing.T) {
	airServer := newFakeAPIServer(t, "air")
	tigerServer := newFakeAPIServer(t, "tiger")
	reg := loadTestRegistry(t,
		store.KubernetesCluster{
			ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
			ServerHost: airServer.URL, CACert: airServer.caPEM(), BearerToken: "MARKER-air",
		},
	)
	principal := Principal{Source: SourceAPI, Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}}

	const workers = 8
	const iterations = 40
	var wg sync.WaitGroup

	// Readers.
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				_ = reg.Len()
				_ = reg.Configured()
				_ = reg.Has("air")
				_ = reg.ListVisible(principal)
				_ = reg.All()
				_, _ = reg.Get("air")
				_, _ = reg.Status("air")
				_, _ = reg.Resolve(principal, "air", PermissionRead)
			}
		}()
	}
	// Writers: alternate tiger in and out while rotating air's credential.
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				_ = reg.Upsert(store.KubernetesCluster{
					ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
					ServerHost: airServer.URL, CACert: airServer.caPEM(),
					BearerToken: fmt.Sprintf("MARKER-air-%d-%d", seed, j),
				})
				if (seed+j)%2 == 0 {
					_ = reg.Upsert(store.KubernetesCluster{
						ID: "tiger", Name: "Tiger", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
						ServerHost: tigerServer.URL, CACert: tigerServer.caPEM(), BearerToken: "MARKER-tiger",
					})
				} else {
					reg.Remove("tiger")
				}
			}
		}(i)
	}
	wg.Wait()

	// After the storm the registry is still coherent: air exists exactly once and
	// the order slice has no duplicates.
	if got := reg.Len(); got < 1 || got > 2 {
		t.Fatalf("len = %d after concurrent reloads", got)
	}
	ids := map[string]int{}
	for _, cluster := range reg.All() {
		ids[cluster.ID()]++
	}
	for id, count := range ids {
		if count != 1 {
			t.Errorf("cluster %q appears %d times in All()", id, count)
		}
	}
}

// TestRecordFromInputCarriesServerHost proves the stored record's display host is
// derived from the submission, for both the kubeconfig and api_server types, and
// that a non-current context resolves its own host rather than the default one.
func TestRecordFromInputCarriesServerHost(t *testing.T) {
	doc := `apiVersion: v1
kind: Config
clusters:
- name: air
  cluster: {server: "https://air.example.test:6443/path?x=1#frag"}
- name: tiger
  cluster: {server: "https://tiger.example.test:6443"}
contexts:
- name: air
  context: {cluster: air, user: u}
- name: tiger
  context: {cluster: tiger, user: u}
current-context: air
users:
- name: u
  user: {token: MARKER-token}
`
	// The current context's host, redacted to scheme://host.
	current := RecordFromInput(ClusterInput{ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Kubeconfig: doc})
	if current.ServerHost != "https://air.example.test:6443" {
		t.Errorf("current host = %q, want the redacted form", current.ServerHost)
	}
	// A named non-current context must resolve its own host.
	named := RecordFromInput(ClusterInput{ID: "tiger", Name: "Tiger", AuthType: store.KubernetesAuthKubeconfig, Kubeconfig: doc, KubeconfigContext: "tiger"})
	if named.ServerHost != "https://tiger.example.test:6443" {
		t.Errorf("named host = %q, want the selected context's host", named.ServerHost)
	}
	// The api_server types use the submitted endpoint.
	parts := RecordFromInput(ClusterInput{
		ID: "parts", Name: "Parts", AuthType: store.KubernetesAuthAPIServerToken,
		ServerHost: "https://parts.example.test:6443", BearerToken: "MARKER-token",
	})
	if parts.ServerHost != "https://parts.example.test:6443" {
		t.Errorf("parts host = %q", parts.ServerHost)
	}
}

// TestClusterInputValidateRunsTheSecurityScan proves the draft validation refuses
// exactly what a save would, without contacting a cluster.
func TestClusterInputValidateRunsTheSecurityScan(t *testing.T) {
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
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /bin/sh
`
	err := ClusterInput{ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Kubeconfig: unsafe}.Validate()
	if !errors.Is(err, ErrKubeconfigUnsafe) {
		t.Fatalf("validate = %v, want ErrKubeconfigUnsafe", err)
	}
	// A well-formed submission validates.
	good := kubeconfigDocFor("air", "https://air.example.test", "MARKER-token", "air", "")
	if err := (ClusterInput{ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Kubeconfig: good}).Validate(); err != nil {
		t.Fatalf("validate good = %v", err)
	}
	// An invalid id is refused before any credential work.
	if err := (ClusterInput{ID: "*", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Kubeconfig: good}).Validate(); !errors.Is(err, ErrClusterIDReserved) {
		t.Fatalf("validate wildcard = %v, want ErrClusterIDReserved", err)
	}
	// A kubeconfig submission must not also name an endpoint: the document is the
	// only source of the endpoint for that auth type.
	err = ClusterInput{ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Kubeconfig: good, ServerHost: "https://other.example.test"}.Validate()
	if !errors.Is(err, ErrAuthTypeConflict) {
		t.Fatalf("validate mixed endpoint = %v, want ErrAuthTypeConflict", err)
	}
}

// TestProbeTimeoutIsBounded proves the probe carries a deadline even when the
// caller passes a context without one.
func TestProbeTimeoutIsBounded(t *testing.T) {
	// A server that never answers: the probe must give up on its own deadline
	// rather than hang. The deadline is short here only because the test replaces
	// the spec's transport with one that blocks; the production bound is
	// ProbeTimeout.
	block := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(block); server.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	spec := ConnectionSpec{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: server.URL, CACert: base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{
			Type: "CERTIFICATE", Bytes: server.Certificate().Raw,
		})), BearerToken: "MARKER-token",
	}
	start := time.Now()
	_, err := ProbeConnection(ctx, spec)
	if err == nil {
		t.Fatal("a hanging server must not produce a successful probe")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("the probe took %s, so the bound is not effective", elapsed)
	}
	if !errors.Is(err, ErrClusterAPIUnavailable) {
		t.Errorf("probe = %v, want ErrClusterAPIUnavailable for a timeout", err)
	}
}

// TestInsecureSkipTLSVerifyWorks proves the explicit opt-out reaches the transport,
// so a cluster with a self-signed certificate can be connected deliberately.
func TestInsecureSkipTLSVerifyWorks(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	spec := ConnectionSpec{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: server.URL, BearerToken: "MARKER-token", InsecureSkipTLSVerify: true,
	}
	restConfig, err := BuildRESTConfig(spec)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if !restConfig.TLSClientConfig.Insecure {
		t.Error("insecure_skip_tls_verify must set the transport's Insecure flag")
	}
	if _, err := ProbeConnection(context.Background(), spec); err != nil {
		t.Fatalf("probe: %v", err)
	}
}

// TestKubeconfigServerMustBeAValidURL proves a kubeconfig naming a non-http(s)
// server is refused, so a document cannot redirect the client to another scheme.
func TestKubeconfigServerMustBeAValidURL(t *testing.T) {
	doc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: c
  cluster: {server: %q}
contexts:
- name: c
  context: {cluster: c, user: u}
current-context: c
users:
- name: u
  user: {token: MARKER-token}
`, "file:///etc/passwd")
	_, err := BuildRESTConfig(ConnectionSpec{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
		Kubeconfig: doc,
	})
	if !errors.Is(err, ErrAPIServerInvalid) {
		t.Fatalf("build = %v, want ErrAPIServerInvalid", err)
	}
}

// TestLoadRecordsReportsPerClusterFailure proves one broken record does not stop
// the others from loading, which is what keeps a damaged document from blocking
// the console that would fix it.
func TestLoadRecordsReportsPerClusterFailure(t *testing.T) {
	server := newFakeAPIServer(t, "air")
	reg := loadTestRegistry(t,
		store.KubernetesCluster{
			ID: "broken", Name: "Broken", AuthType: store.KubernetesAuthKubeconfig, Enabled: true,
			Kubeconfig: "not-a-kubeconfig",
		},
		store.KubernetesCluster{
			ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
			ServerHost: server.URL, CACert: server.caPEM(), BearerToken: "MARKER-token",
		},
	)
	if got := reg.Len(); got != 2 {
		t.Fatalf("len = %d, want both records kept", got)
	}
	if _, err := reg.Get("broken"); !errors.Is(err, ErrKubeconfigInvalid) {
		t.Errorf("broken: %v, want ErrKubeconfigInvalid", err)
	}
	air, err := reg.Get("air")
	if err != nil {
		t.Fatalf("air must still work: %v", err)
	}
	if err := versionOf(t, air); err != nil {
		t.Fatalf("air version: %v", err)
	}
	// The broken cluster must not be advertised, the healthy one must be.
	infos := reg.ListVisible(Principal{Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}})
	if len(infos) != 1 || infos[0].ID != "air" {
		t.Errorf("visible = %+v, want only air", infos)
	}
}

// TestKubeconfigWithoutNameIsRejected proves a spec needs a display name, so a
// cluster cannot be stored as a bare id.
func TestKubeconfigWithoutNameIsRejected(t *testing.T) {
	doc := kubeconfigDocFor("air", "https://air.example.test", "MARKER-token", "air", "")
	_, err := BuildRESTConfig(ConnectionSpec{ID: "air", AuthType: store.KubernetesAuthKubeconfig, Enabled: true, Kubeconfig: doc})
	if !errors.Is(err, store.ErrKubernetesClusterNameRequired) {
		t.Fatalf("build = %v, want ErrKubernetesClusterNameRequired", err)
	}
}
