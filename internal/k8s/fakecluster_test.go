package k8s

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"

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
	// conflictPaths makes a PUT return 409 regardless of version, so a test can
	// exercise the API-server conflict path deterministically.
	conflictPaths map[string]bool
	// status, when non-zero, is returned for every request so a test can drive an
	// upstream 401/403/500.
	status int
	// writes records every applied update.
	writes []writeRecord
}

// newFakeCluster builds a cluster server and its kubeconfig-backed registry entry.
func newFakeCluster(t *testing.T, name string) *fakeCluster {
	t.Helper()
	c := &fakeCluster{
		name:          name,
		objects:       map[string]string{},
		logBodies:     map[string]string{},
		failPaths:     map[string]bool{},
		conflictPaths: map[string]bool{},
	}
	c.Server = httptest.NewTLSServer(http.HandlerFunc(c.handle))
	t.Cleanup(c.Close)
	return c
}

// handle routes a request to the canned object set.
//
// GET serves the stored object; PUT replaces it, enforcing the
// metadata.resourceVersion precondition the way a real API server does. That
// enforcement is what makes the conflict tests meaningful: without it a stale
// write would simply succeed and the feature's own precondition check would be the
// only thing under test.
func (c *fakeCluster) handle(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.requests = append(c.requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
	c.tokens = append(c.tokens, r.Header.Get("Authorization"))
	fail := c.failPaths[r.URL.Path]
	forcedStatus := c.status
	body, hasBody := c.objects[r.URL.Path]
	logBody, hasLog := c.logBodies[logKey(r.URL.Path, r.URL.Query().Get("previous"))]
	c.mu.Unlock()

	// A forced status short-circuits everything, so a test can drive a specific
	// upstream failure class.
	if forcedStatus != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(forcedStatus)
		_, _ = w.Write([]byte(errorBodyForStatus(forcedStatus)))
		return
	}
	if fail {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(errorBodyForStatus(http.StatusInternalServerError)))
		return
	}

	// A write.
	if r.Method == http.MethodPut {
		c.handlePut(w, r)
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

// handlePut applies an update with the resourceVersion precondition.
//
// client-go negotiates protobuf for the built-in API groups, so a real PUT body is
// a protobuf-encoded object rather than JSON. The fake accepts both: it decodes
// whichever content type arrived, applies the precondition, and re-encodes in the
// same type so the client can decode the response. Decoding protobuf here (rather
// than forcing JSON) keeps the test on the real client path.
func (c *fakeCluster) handlePut(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		statusError(w, r, http.StatusBadRequest, "BadRequest", "unreadable body")
		return
	}
	contentType := r.Header.Get("Content-Type")

	c.mu.Lock()
	forceConflict := c.conflictPaths[r.URL.Path]
	storedRaw, hasStored := c.objects[r.URL.Path]
	c.mu.Unlock()

	if forceConflict {
		statusError(w, r, http.StatusConflict, "Conflict", "Operation cannot be fulfilled on the resource: the object has been modified")
		return
	}
	if !hasStored {
		statusError(w, r, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
		return
	}

	storedVersion := storedObjectVersion(storedRaw)
	incomingVersion := submittedObjectVersion(raw, contentType)
	if incomingVersion != storedVersion {
		statusError(w, r, http.StatusConflict, "Conflict",
			"Operation cannot be fulfilled on the resource: the object has been modified; please apply your changes to the latest version and try again")
		return
	}

	next := nextResourceVersion(storedVersion)
	// Re-encode the submitted object with the new version. The client decodes the
	// response with the same codec it encoded with, so the type must match.
	encoded, err := rewriteResourceVersion(raw, contentType, next)
	if err != nil {
		statusError(w, r, http.StatusInternalServerError, "InternalError", "cannot rewrite the submitted object")
		return
	}
	// The fixture stores objects as JSON so a later GET can serve them regardless of
	// which encoding the write used. Without this, a protobuf write would leave
	// protobuf bytes behind and the next read would fail to decode them.
	storedJSON, err := rewriteResourceVersion(raw, "application/json", next)
	if err != nil {
		statusError(w, r, http.StatusInternalServerError, "InternalError", "cannot store the submitted object")
		return
	}

	c.mu.Lock()
	c.objects[r.URL.Path] = string(storedJSON)
	c.writes = append(c.writes, writeRecord{path: r.URL.Path, resourceVersion: next})
	c.mu.Unlock()

	w.Header().Set("Content-Type", contentType)
	_, _ = w.Write(encoded)
}

// storedObjectVersion reads metadata.resourceVersion from a stored object, which is
// always JSON in this fixture.
func storedObjectVersion(storedRaw string) string {
	var stored map[string]any
	if err := json.Unmarshal([]byte(storedRaw), &stored); err != nil {
		return ""
	}
	return objectResourceVersion(stored)
}

// rewriteResourceVersion returns the submitted object re-encoded with a new
// resourceVersion, in the requested output type.
//
// The input is always decoded with the codec the request used, so the same call
// serves both "reply in the negotiated type" and "store as JSON".
func rewriteResourceVersion(raw []byte, outputContentType, version string) ([]byte, error) {
	obj, err := decodeAnyObject(raw)
	if err != nil {
		return nil, err
	}
	obj.SetResourceVersion(version)
	return encodeObject(obj, outputContentType)
}

// isProtobuf reports whether a content type is a protobuf variant.
func isProtobuf(contentType string) bool {
	return strings.Contains(contentType, "protobuf")
}

// objectResourceVersion reads metadata.resourceVersion from a decoded object.
func objectResourceVersion(obj map[string]any) string {
	meta, ok := obj["metadata"].(map[string]any)
	if !ok {
		return ""
	}
	version, _ := meta["resourceVersion"].(string)
	return version
}

// setObjectResourceVersion writes metadata.resourceVersion on a decoded object.
func setObjectResourceVersion(obj map[string]any, version string) {
	meta, ok := obj["metadata"].(map[string]any)
	if !ok {
		meta = map[string]any{}
		obj["metadata"] = meta
	}
	meta["resourceVersion"] = version
}

// bumpGeneration increments metadata.generation when the spec changed, mirroring
// how a real API server treats a spec update.
func bumpGeneration(incoming, stored map[string]any) {
	incomingSpec, _ := json.Marshal(incoming["spec"])
	storedSpec, _ := json.Marshal(stored["spec"])
	if string(incomingSpec) == string(storedSpec) {
		return
	}
	meta, ok := incoming["metadata"].(map[string]any)
	if !ok {
		meta = map[string]any{}
		incoming["metadata"] = meta
	}
	current, _ := meta["generation"].(float64)
	meta["generation"] = int64(current) + 1
}

// nextResourceVersion produces a version that differs from the current one.
func nextResourceVersion(current string) string {
	if current == "" {
		return "101"
	}
	var n int64
	for _, r := range current {
		if r < '0' || r > '9' {
			return current + "-next"
		}
		n = n*10 + int64(r-'0')
	}
	return strconv.FormatInt(n+1, 10)
}

// writeRecord is one applied update, so a test can prove a write reached a cluster.
type writeRecord struct {
	path            string
	resourceVersion string
}

// writesFor returns the writes this cluster applied to a path.
func (c *fakeCluster) writesFor(path string) []writeRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]writeRecord, 0, len(c.writes))
	for _, write := range c.writes {
		if write.path == path {
			out = append(out, write)
		}
	}
	return out
}

// conflictPath makes one path answer 409 regardless of the version.
func (c *fakeCluster) conflictPath(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.conflictPaths[path] = true
}

// objectAt returns the stored object at a path, decoded, so a test can assert on
// what the cluster actually holds.
func (c *fakeCluster) objectAt(path string) (map[string]any, bool) {
	c.mu.Lock()
	raw, ok := c.objects[path]
	c.mu.Unlock()
	if !ok {
		return nil, false
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return nil, false
	}
	return obj, true
}

// logKey identifies one log stream.
func logKey(path, previous string) string {
	if previous == "true" {
		return path + "|previous"
	}
	return path + "|current"
}

// writeStatusError writes a Kubernetes Status object.
//
// The body is JSON, which client-go accepts for a Status response even when the
// request was protobuf: a Status carries no typed object, so the client falls back
// to decoding it as JSON. That fallback is what makes a 409 readable rather than a
// decode error.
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

// writeProtobufStatusError writes a Status in the protobuf encoding the client
// negotiated.
//
// A protobuf client decodes the error body with the protobuf codec, so a JSON
// Status becomes "couldn't get version/kind" instead of the real conflict. When the
// request was protobuf the response must be too, or the caller loses the reason it
// was refused.
func writeProtobufStatusError(w http.ResponseWriter, code int, reason, message string) {
	status := &metav1.Status{
		TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
		Status:   metav1.StatusFailure,
		Message:  message,
		Reason:   metav1.StatusReason(reason),
		Code:     int32(code),
	}
	info, ok := runtime.SerializerInfoForMediaType(fakeCodecs.SupportedMediaTypes(), "application/vnd.kubernetes.protobuf")
	if !ok {
		writeStatusError(w, code, reason, message)
		return
	}
	var buf bytes.Buffer
	if err := info.Serializer.Encode(status, &buf); err != nil {
		writeStatusError(w, code, reason, message)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.kubernetes.protobuf")
	w.WriteHeader(code)
	_, _ = w.Write(buf.Bytes())
}

// statusError writes a Status in the encoding that matches the request.
func statusError(w http.ResponseWriter, r *http.Request, code int, reason, message string) {
	if isProtobuf(r.Header.Get("Content-Type")) {
		writeProtobufStatusError(w, code, reason, message)
		return
	}
	writeStatusError(w, code, reason, message)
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

// setStatus makes every request return a specific HTTP status, so a test can drive
// an upstream 401 or 403 without a real cluster. The body names a marker path, which
// is what makes the sanitization assertions meaningful: a leak would be visible.
func (c *fakeCluster) setStatus(status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status = status
}

// errorBodyForStatus builds the Status body for a forced failure.
//
// The body's `code` and `reason` must agree with the HTTP status: client-go decodes
// the body and trusts its code, so a mismatched body would make a 401 look like a
// 500 and the classification test would pass for the wrong reason.
//
// The message deliberately contains a host-path marker, so a test can prove the value
// never reaches a response, a log or an audit row.
func errorBodyForStatus(status int) string {
	reason := "InternalError"
	switch status {
	case http.StatusUnauthorized:
		reason = "Unauthorized"
	case http.StatusForbidden:
		reason = "Forbidden"
	case http.StatusNotFound:
		reason = "NotFound"
	case http.StatusConflict:
		reason = "Conflict"
	}
	return fmt.Sprintf(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":%q,`+
		`"message":"operation failed for /etc/neo-line/kubeconfig/MARKER-secret-path","code":%d}`, reason, status)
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
