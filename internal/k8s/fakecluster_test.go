package k8s

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// The fake Kubernetes API used by the dual-cluster isolation tests.
//
// It is a real HTTP server speaking the subset of the Kubernetes API this feature
// reads, so the tests exercise the actual client-go path — request construction,
// URL routing, JSON decoding — rather than a mock clientset. That is what makes
// "did this request go to the right cluster with the right credential" a
// meaningful question: with a fake clientset there is no request to observe.
//
// It deliberately does NOT implement Secret reads. A test that tried to read one
// would get 404, which is the honest answer for a server that has no Secret
// support, and the feature never asks.

// fakeCluster is one simulated Kubernetes API server holding a fixed object set.
type fakeCluster struct {
	*httptest.Server

	name string

	mu sync.Mutex
	// requests records every path the server received, so a test can prove which
	// cluster a call reached.
	requests []string
	tokens   []string
	// objects holds the list and detail responses keyed by request path.
	objects map[string]string
	// logBodies holds the log text keyed by "namespace/pod/container/previous".
	logBodies map[string]string
	// failPaths makes a path return 500, for error-path coverage.
	failPaths map[string]bool
}

// newFakeCluster builds a cluster server and its kubeconfig-backed registry entry.
func newFakeCluster(t *testing.T, name string) *fakeCluster {
	t.Helper()
	c := &fakeCluster{
		name:      name,
		objects:   map[string]string{},
		logBodies: map[string]string{},
		failPaths: map[string]bool{},
	}
	c.Server = httptest.NewTLSServer(http.HandlerFunc(c.handle))
	t.Cleanup(c.Close)
	return c
}

// handle routes a request to the canned object set.
func (c *fakeCluster) handle(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.requests = append(c.requests, r.URL.Path+"?"+r.URL.RawQuery)
	c.tokens = append(c.tokens, r.Header.Get("Authorization"))
	fail := c.failPaths[r.URL.Path]
	body, hasBody := c.objects[r.URL.Path]
	logBody, hasLog := c.logBodies[logKey(r.URL.Path, r.URL.Query().Get("previous"))]
	c.mu.Unlock()

	if fail {
		writeStatusError(w, http.StatusInternalServerError, "InternalError", "simulated upstream failure")
		return
	}
	// Pod logs are served as plain text, not JSON.
	if hasLog && strings.HasSuffix(r.URL.Path, "/log") {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(logBody))
		return
	}
	if hasBody {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
		return
	}
	// A path with no canned object is a not-found, which is what a real API server
	// answers for an object that does not exist.
	writeStatusError(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
}

// logKey identifies one log stream.
func logKey(path, previous string) string {
	if previous == "true" {
		return path + "|previous"
	}
	return path + "|current"
}

// writeStatusError writes a Kubernetes Status object.
func writeStatusError(w http.ResponseWriter, code int, reason, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	status := metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
		Status:   metav1.StatusFailure,
		Message:  message,
		Reason:   metav1.StatusReason(reason),
		Code:     int32(code),
	}
	_ = json.NewEncoder(w).Encode(status)
}

// addObject registers a canned JSON response for a path.
func (c *fakeCluster) addObject(path string, obj any) {
	raw, err := json.Marshal(obj)
	if err != nil {
		panic(fmt.Sprintf("marshal canned object for %s: %v", path, err))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.objects[path] = string(raw)
}

// addLog registers a canned log body for one container stream.
func (c *fakeCluster) addLog(path, previous, body string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logBodies[logKey(path, previous)] = body
}

// failPath makes one path return 500.
func (c *fakeCluster) failPath(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failPaths[path] = true
}

// seenPaths returns every request path this cluster received.
func (c *fakeCluster) seenPaths() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.requests...)
}

// sawPathContaining reports whether any request path contains the fragment.
func (c *fakeCluster) sawPathContaining(fragment string) bool {
	for _, path := range c.seenPaths() {
		if strings.Contains(path, fragment) {
			return true
		}
	}
	return false
}

// seenTokens returns the bearer tokens this cluster received.
func (c *fakeCluster) seenTokens() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.tokens...)
}

// resetRequests clears the request log, so a test can assert on one call only.
func (c *fakeCluster) resetRequests() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = nil
	c.tokens = nil
}

// ---- object builders ----
//
// These build the canned responses. Every cluster gets the same names and the
// same kinds but different content, so a request that reached the wrong cluster
// produces visibly different data rather than passing unnoticed.

// listPath builds the collection path for a kind.
func listPath(kind Kind, namespace string) string {
	switch kind {
	case KindNamespace:
		return "/api/v1/namespaces"
	case KindNode:
		return "/api/v1/nodes"
	case KindPod:
		return "/api/v1/namespaces/" + namespace + "/pods"
	case KindService:
		return "/api/v1/namespaces/" + namespace + "/services"
	case KindDeployment:
		return "/apis/apps/v1/namespaces/" + namespace + "/deployments"
	case KindStatefulSet:
		return "/apis/apps/v1/namespaces/" + namespace + "/statefulsets"
	case KindDaemonSet:
		return "/apis/apps/v1/namespaces/" + namespace + "/daemonsets"
	case KindJob:
		return "/apis/batch/v1/namespaces/" + namespace + "/jobs"
	case KindCronJob:
		return "/apis/batch/v1/namespaces/" + namespace + "/cronjobs"
	case KindIngress:
		return "/apis/networking.k8s.io/v1/namespaces/" + namespace + "/ingresses"
	default:
		return ""
	}
}

// objectPath builds the single-object path for a kind.
func objectPath(kind Kind, namespace, name string) string {
	if kind == KindNamespace {
		return "/api/v1/namespaces/" + name
	}
	if kind == KindNode {
		return "/api/v1/nodes/" + name
	}
	return listPath(kind, namespace) + "/" + name
}

// podLogPath builds the log path for a container.
func podLogPath(namespace, pod, container string) string {
	return "/api/v1/namespaces/" + namespace + "/pods/" + pod + "/log"
}

// listEnvelope wraps items in a Kubernetes List response.
func listEnvelope(kind, apiVersion string, items []any) map[string]any {
	return map[string]any{
		"kind":       kind + "List",
		"apiVersion": apiVersion,
		"metadata":   map[string]any{"resourceVersion": "1"},
		"items":      items,
	}
}

// testMeta builds object metadata with a uid derived from the cluster, namespace
// and name, so a cross-cluster mix-up also shows up in the uid.
func testMeta(cluster, namespace, name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:              name,
		Namespace:         namespace,
		UID:               types.UID(cluster + "-" + namespace + "-" + name),
		ResourceVersion:   "100",
		Generation:        1,
		CreationTimestamp: metav1.Now(),
		Labels:            map[string]string{"app": name},
	}
}
