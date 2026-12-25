package mcpserver

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/orvice/neo-line/internal/k8s"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	clientscheme "k8s.io/client-go/kubernetes/scheme"
)

// mcpCodecs decodes and encodes the objects the MCP fixture serves.
var mcpCodecs = serializer.NewCodecFactory(clientscheme.Scheme)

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

		// Writes apply the resourceVersion precondition, so the write tools are
		// tested against the same semantics a real API server enforces.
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

// handlePut applies an update with the resourceVersion precondition.
func (s *fakeK8sServer) handlePut(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		mcpWriteStatus(w, r, http.StatusBadRequest, "BadRequest", "unreadable body")
		return
	}
	contentType := r.Header.Get("Content-Type")

	s.mu.Lock()
	storedRaw, hasStored := s.objects[r.URL.Path]
	s.mu.Unlock()

	if !hasStored {
		mcpWriteStatus(w, r, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
		return
	}

	storedVersion := mcpStoredVersion(storedRaw)
	if mcpSubmittedVersion(raw) != storedVersion {
		mcpWriteStatus(w, r, http.StatusConflict, "Conflict",
			"Operation cannot be fulfilled on the resource: the object has been modified; please apply your changes to the latest version and try again")
		return
	}

	next := mcpNextVersion(storedVersion)
	encoded, err := mcpRewriteVersion(raw, contentType, next)
	if err != nil {
		mcpWriteStatus(w, r, http.StatusInternalServerError, "InternalError", "cannot rewrite the submitted object")
		return
	}
	storedJSON, err := mcpRewriteVersion(raw, "application/json", next)
	if err != nil {
		mcpWriteStatus(w, r, http.StatusInternalServerError, "InternalError", "cannot store the submitted object")
		return
	}

	s.mu.Lock()
	s.objects[r.URL.Path] = string(storedJSON)
	s.mu.Unlock()

	w.Header().Set("Content-Type", contentType)
	_, _ = w.Write(encoded)
}

// mcpStoredVersion reads the version from a stored JSON object.
func mcpStoredVersion(storedRaw string) string {
	var stored map[string]any
	if err := json.Unmarshal([]byte(storedRaw), &stored); err != nil {
		return ""
	}
	meta, _ := stored["metadata"].(map[string]any)
	version, _ := meta["resourceVersion"].(string)
	return version
}

// mcpSubmittedVersion reads the version from a submitted body.
func mcpSubmittedVersion(raw []byte) string {
	obj, _, err := mcpCodecs.UniversalDeserializer().Decode(raw, nil, nil)
	if err != nil {
		return ""
	}
	meta, ok := obj.(metav1.Object)
	if !ok {
		return ""
	}
	return meta.GetResourceVersion()
}

// mcpRewriteVersion re-encodes the submitted object with a new version.
func mcpRewriteVersion(raw []byte, outputContentType, version string) ([]byte, error) {
	obj, _, err := mcpCodecs.UniversalDeserializer().Decode(raw, nil, nil)
	if err != nil {
		return nil, err
	}
	meta, ok := obj.(metav1.Object)
	if !ok {
		return nil, err
	}
	meta.SetResourceVersion(version)
	runtimeObj, ok := obj.(runtime.Object)
	if !ok {
		return nil, err
	}
	info, ok := runtime.SerializerInfoForMediaType(mcpCodecs.SupportedMediaTypes(), outputContentType)
	if !ok {
		return nil, err
	}
	var buf bytes.Buffer
	if err := info.Serializer.Encode(runtimeObj, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// mcpNextVersion produces a version that differs from the current one.
func mcpNextVersion(current string) string {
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

// mcpWriteStatus writes a Status in the encoding that matches the request.
func mcpWriteStatus(w http.ResponseWriter, r *http.Request, code int, reason, message string) {
	status := &metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
		Status:   metav1.StatusFailure,
		Message:  message,
		Reason:   metav1.StatusReason(reason),
		Code:     int32(code),
	}
	if strings.Contains(r.Header.Get("Content-Type"), "protobuf") {
		info, ok := runtime.SerializerInfoForMediaType(mcpCodecs.SupportedMediaTypes(), "application/vnd.kubernetes.protobuf")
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
