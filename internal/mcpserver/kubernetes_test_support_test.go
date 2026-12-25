package mcpserver

import (
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/orvice/neo-line/internal/k8s"
)

// Fixtures shared by the Kubernetes MCP tests. Every cluster is a local
// httptest TLS server and every kubeconfig a temporary file with a fictional
// token, so no test reaches a real cluster or carries a real credential.

// fakeK8sServer is a minimal Kubernetes API endpoint. It exists so a cluster in
// these tests is a genuine, loadable connection rather than a stub: the registry
// has to parse a real kubeconfig and build a real clientset.
type fakeK8sServer struct {
	*httptest.Server
}

func newFakeK8sServer(t *testing.T) *fakeK8sServer {
	t.Helper()
	s := &fakeK8sServer{Server: httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/version":
			_, _ = w.Write([]byte(`{"major":"1","minor":"31","gitVersion":"v1.31.0"}`))
		default:
			_, _ = w.Write([]byte(`{"kind":"APIVersions","versions":["v1"]}`))
		}
	}))}
	t.Cleanup(s.Close)
	return s
}

// caPEM returns the base64-encoded CA that trusts exactly this server.
func (s *fakeK8sServer) caPEM() string {
	cert := s.Certificate()
	if cert == nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
}

// newTwoClusterRegistry builds a registry with the air and tiger clusters, each
// with its own kubeconfig and its own API server, so a test that mixes them up
// would reach the wrong server with the wrong token.
func newTwoClusterRegistry(t *testing.T) *k8s.Registry {
	t.Helper()
	dir := t.TempDir()
	air := newFakeK8sServer(t)
	tiger := newFakeK8sServer(t)

	airPath := writeTestKubeconfig(t, dir, "air", air.URL, "MARKER-air-token", air.caPEM())
	tigerPath := writeTestKubeconfig(t, dir, "tiger", tiger.URL, "MARKER-tiger-token", tiger.caPEM())

	reg, err := k8s.Load(k8s.KubernetesConfig{Clusters: []k8s.ClusterConfig{
		{ID: "air", Name: "Air", KubeconfigPath: airPath},
		{ID: "tiger", Name: "Tiger", KubeconfigPath: tigerPath},
	}})
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	return reg
}

// writeTestKubeconfig writes one cluster's dedicated kubeconfig.
func writeTestKubeconfig(t *testing.T, dir, name, serverURL, token, caData string) string {
	t.Helper()
	doc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: %[1]s
  cluster:
    server: %[2]s
    certificate-authority-data: %[5]s
contexts:
- name: %[1]s
  context: {cluster: %[1]s, user: %[1]s-user}
current-context: %[1]s
users:
- name: %[1]s-user
  user: {token: %[4]s}
`, name, serverURL, name, token, caData)
	path := filepath.Join(dir, name+".kubeconfig")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	return path
}
