package mcpserver

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/orvice/neo-line/internal/k8s"
)

// Fixtures shared by the Kubernetes MCP tests. Every cluster is a local
// httptest TLS server and every kubeconfig a temporary file with a fictional
// token, so no test reaches a real cluster or carries a real credential.

// fakeK8sServer is a minimal Kubernetes API endpoint that serves the ten kinds.
// It exists so a cluster in these tests is a genuine, loadable connection rather
// than a stub: the registry has to parse a real kubeconfig and build a real
// clientset, and a tool call has to traverse the real HTTP path.
//
// Every value a test asserts on is tagged by the cluster name, so a call that
// reached the wrong cluster returns visibly different data.
type fakeK8sServer struct {
	*httptest.Server
	name string

	mu      sync.Mutex
	objects map[string]string
	logs    map[string]string
}

func newFakeK8sServer(t *testing.T) *fakeK8sServer {
	t.Helper()
	return newFakeK8sServerNamed(t, "air")
}

func newFakeK8sServerNamed(t *testing.T, name string) *fakeK8sServer {
	t.Helper()
	s := &fakeK8sServer{name: name, objects: map[string]string{}, logs: map[string]string{}}
	populateMCPCluster(s)
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		body, hasBody := s.objects[r.URL.Path]
		logBody, hasLog := s.logs[mcpLogKey(r.URL.Path, r.URL.Query().Get("previous"))]
		s.mu.Unlock()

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

// mcpLogKey identifies one log stream.
func mcpLogKey(path, previous string) string {
	if previous == "true" {
		return path + "|previous"
	}
	return path + "|current"
}

// addObject registers a canned JSON response.
func (s *fakeK8sServer) addObject(path string, obj any) {
	raw, err := json.Marshal(obj)
	if err != nil {
		panic(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[path] = string(raw)
}

// addLog registers a canned log body.
func (s *fakeK8sServer) addLog(path, previous, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs[mcpLogKey(path, previous)] = body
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
	air := newFakeK8sServerNamed(t, "air")
	tiger := newFakeK8sServerNamed(t, "tiger")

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
