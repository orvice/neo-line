package mcpserver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/k8s"
	"github.com/orvice/neo-line/internal/store"
)

// TestE2EZeroClustersThenThreeAuthTypesGoLive is the core acceptance scenario: the
// process starts with no cluster, an administrator creates one cluster of each
// authentication type while it runs, and an MCP session opened before the first
// create sees all three — and can read through each — without reconnecting.
func TestE2EZeroClustersThenThreeAuthTypesGoLive(t *testing.T) {
	env := newE2EEnv(t)
	env.addToken("mcp_wild", "read", k8s.EveryCluster)

	// A session opened before any cluster exists must survive the whole scenario:
	// the tools are already registered, so nothing about the surface changes when a
	// cluster appears.
	session := env.client(t, "mcp_wild")

	// 1. Zero clusters: an authorized token gets an empty list, not an error.
	out, err := callTool(t, session, listClustersToolName, map[string]any{})
	if err != nil {
		t.Fatalf("list clusters with none configured: %v", err)
	}
	if ids := clusterIDs(t, out); len(ids) != 0 {
		t.Fatalf("clusters = %v, want an empty list", ids)
	}

	// 2. Create one cluster per authentication type, exactly as the console does.
	tokenServer := newFakeK8sServerNamed(t, "token-cluster")
	kubeconfigServer := newFakeK8sServerNamed(t, "kubeconfig-cluster")
	mtlsServer := newFakeK8sServerNamed(t, "mtls-cluster")
	env.createTokenCluster(t, "token-cluster", "Token", tokenServer, "MARKER-e2e-token")
	env.createKubeconfigCluster(t, "kubeconfig-cluster", "Kubeconfig", kubeconfigServer, "MARKER-e2e-kubeconfig")
	env.createClientCertCluster(t, "mtls-cluster", "MTLS", mtlsServer)

	// 3. The same session sees all three immediately: no restart, no reconnect.
	out, err = callTool(t, session, listClustersToolName, map[string]any{})
	if err != nil {
		t.Fatalf("list clusters after creating three: %v", err)
	}
	ids := clusterIDs(t, out)
	if len(ids) != 3 {
		t.Fatalf("clusters = %v, want all three", ids)
	}
	for _, want := range []string{"token-cluster", "kubeconfig-cluster", "mtls-cluster"} {
		if !containsString(ids, want) {
			t.Errorf("cluster %q is missing from the list: %v", want, ids)
		}
	}

	// 4. Each cluster is readable through its own connection, which proves all
	// three credential paths produced a working client.
	for _, clusterID := range []string{"token-cluster", "kubeconfig-cluster", "mtls-cluster"} {
		rows, err := listPodRows(t, session, clusterID)
		if err != nil {
			t.Fatalf("list pods in %s: %v", clusterID, err)
		}
		if len(rows) == 0 {
			t.Fatalf("listing pods in %s returned nothing", clusterID)
		}
		// The content must be the selected cluster's, not just routed: every fake
		// server tags its values with its own name.
		uid, _ := rows[0]["uid"].(string)
		if !strings.HasPrefix(uid, clusterID) {
			t.Errorf("%s returned uid %q, which belongs to another cluster", clusterID, uid)
		}
	}
}

// TestE2EAllowedClustersTracksConsoleChanges proves a token's cluster list is the
// live registry, not a snapshot: a cluster created after the token was issued
// becomes visible to it, and a cluster deleted after it was granted stops
// answering.
func TestE2EAllowedClustersTracksConsoleChanges(t *testing.T) {
	env := newE2EEnv(t)
	// The token names a cluster that does not exist yet: this is exactly the state
	// an operator creates by preparing the token before the cluster.
	env.addToken("mcp_air", "read", "air")

	session := env.client(t, "mcp_air")

	out, err := callTool(t, session, listClustersToolName, map[string]any{})
	if err != nil {
		t.Fatalf("list with a not-yet-created grant: %v", err)
	}
	if ids := clusterIDs(t, out); len(ids) != 0 {
		t.Fatalf("clusters = %v, want an empty list before the cluster exists", ids)
	}

	air := newFakeK8sServerNamed(t, "air")
	env.createTokenCluster(t, "air", "Air", air, "MARKER-e2e-air")

	// The grant now resolves to a real cluster.
	out, err = callTool(t, session, listClustersToolName, map[string]any{})
	if err != nil {
		t.Fatalf("list after creating the granted cluster: %v", err)
	}
	if ids := clusterIDs(t, out); len(ids) != 1 || ids[0] != "air" {
		t.Fatalf("clusters = %v, want [air]", ids)
	}
	if _, err := listPodRows(t, session, "air"); err != nil {
		t.Fatalf("read the granted cluster: %v", err)
	}

	// Deleting the cluster removes it from the registry immediately, and the token
	// is not rewritten: its stale grant simply stops resolving.
	if err := env.manager.DeleteCluster(context.Background(), e2eAdminPrincipal(), "air"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	out, err = callTool(t, session, listClustersToolName, map[string]any{})
	if err != nil {
		t.Fatalf("list after delete: %v", err)
	}
	if ids := clusterIDs(t, out); len(ids) != 0 {
		t.Fatalf("clusters = %v, want none after the delete", ids)
	}
	if _, err := listPodRows(t, session, "air"); err == nil {
		t.Fatal("a deleted cluster must be denied, not served from a stale connection")
	}
}

// TestE2ERotationSwitchesTheCredentialImmediately proves a successful rotation is
// visible to the next request, and a failed one leaves the working credential in
// place.
func TestE2ERotationSwitchesTheCredentialImmediately(t *testing.T) {
	env := newE2EEnv(t)
	env.addToken("mcp_wild", "read", k8s.EveryCluster)
	session := env.client(t, "mcp_wild")

	air := newFakeK8sServerNamed(t, "air")
	env.createTokenCluster(t, "air", "Air", air, "MARKER-old-token")

	if _, err := listPodRows(t, session, "air"); err != nil {
		t.Fatalf("read before rotation: %v", err)
	}
	if got := air.lastToken(); got != "Bearer MARKER-old-token" {
		t.Fatalf("the first read presented %q, want the original credential", got)
	}

	// A rotation that fails must not replace the working credential: the cluster
	// rejects the probe, so nothing is persisted and the live client is untouched.
	air.setStatus(401)
	_, err := env.manager.UpdateCluster(context.Background(), e2eAdminPrincipal(), "air", k8s.ClusterInput{
		Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: air.URL, CACert: air.caPEM(), BearerToken: "MARKER-rejected-token",
	})
	if err == nil {
		t.Fatal("a rotation whose probe fails must be refused")
	}
	air.setStatus(0)
	air.resetTokens()
	if _, err := listPodRows(t, session, "air"); err != nil {
		t.Fatalf("read after a failed rotation: %v", err)
	}
	if got := air.lastToken(); got != "Bearer MARKER-old-token" {
		t.Fatalf("after a failed rotation the cluster saw %q, want the original credential", got)
	}

	// A successful rotation is used by the very next request.
	if _, err := env.manager.UpdateCluster(context.Background(), e2eAdminPrincipal(), "air", k8s.ClusterInput{
		Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: air.URL, CACert: air.caPEM(), BearerToken: "MARKER-new-token",
	}); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	air.resetTokens()
	if _, err := listPodRows(t, session, "air"); err != nil {
		t.Fatalf("read after rotation: %v", err)
	}
	if got := air.lastToken(); got != "Bearer MARKER-new-token" {
		t.Fatalf("after rotation the cluster saw %q, want the new credential", got)
	}
}

// TestE2EDisableAndDeleteFailClosedImmediately proves both the enable flag and a
// delete take effect on the next request, through the MCP surface, with no
// fallback to another cluster.
func TestE2EDisableAndDeleteFailClosedImmediately(t *testing.T) {
	env := newE2EEnv(t)
	env.addToken("mcp_wild", "read", k8s.EveryCluster)
	session := env.client(t, "mcp_wild")

	air := newFakeK8sServerNamed(t, "air")
	tiger := newFakeK8sServerNamed(t, "tiger")
	env.createTokenCluster(t, "air", "Air", air, "MARKER-air")
	env.createTokenCluster(t, "tiger", "Tiger", tiger, "MARKER-tiger")

	// 1. Disabling one cluster removes it from the list and denies its resources,
	// while the other stays usable.
	if _, err := env.manager.UpdateCluster(context.Background(), e2eAdminPrincipal(), "air", k8s.ClusterInput{
		Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: false,
	}); err != nil {
		t.Fatalf("disable: %v", err)
	}
	out, err := callTool(t, session, listClustersToolName, map[string]any{})
	if err != nil {
		t.Fatalf("list after disable: %v", err)
	}
	if ids := clusterIDs(t, out); len(ids) != 1 || ids[0] != "tiger" {
		t.Fatalf("clusters = %v, want only [tiger]", ids)
	}
	if _, err := listPodRows(t, session, "air"); err == nil {
		t.Fatal("a disabled cluster must be denied")
	}
	if _, err := listPodRows(t, session, "tiger"); err != nil {
		t.Fatalf("the remaining cluster must stay usable: %v", err)
	}

	// 2. Re-enabling it makes it usable again without a restart.
	if _, err := env.manager.UpdateCluster(context.Background(), e2eAdminPrincipal(), "air", k8s.ClusterInput{
		Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
	}); err != nil {
		t.Fatalf("re-enable: %v", err)
	}
	if _, err := listPodRows(t, session, "air"); err != nil {
		t.Fatalf("a re-enabled cluster must be usable: %v", err)
	}

	// 3. Deleting the other cluster removes it, and the first is unaffected.
	if err := env.manager.DeleteCluster(context.Background(), e2eAdminPrincipal(), "tiger"); err != nil {
		t.Fatalf("delete tiger: %v", err)
	}
	if _, err := listPodRows(t, session, "tiger"); err == nil {
		t.Fatal("a deleted cluster must be denied")
	}
	if _, err := listPodRows(t, session, "air"); err != nil {
		t.Fatalf("deleting one cluster must not disturb another: %v", err)
	}
}

// TestE2EDynamicClustersStayIsolated proves the dual-cluster isolation guarantee
// still holds when both clusters were created at runtime rather than loaded from
// configuration: identical names in each cluster must never cross over, and each
// request must carry its own cluster's credential.
func TestE2EDynamicClustersStayIsolated(t *testing.T) {
	env := newE2EEnv(t)
	env.addToken("mcp_rw", "write", k8s.EveryCluster)
	session := env.client(t, "mcp_rw")

	air := newFakeK8sServerNamed(t, "air")
	tiger := newFakeK8sServerNamed(t, "tiger")
	env.createTokenCluster(t, "air", "Air", air, "MARKER-air")
	env.createTokenCluster(t, "tiger", "Tiger", tiger, "MARKER-tiger")

	// Both clusters hold the same namespace and the same object names, so a
	// routing bug returns the other cluster's data instead of failing.
	for _, clusterID := range []string{"air", "tiger"} {
		server := air
		if clusterID == "tiger" {
			server = tiger
		}
		other := tiger
		if clusterID == "tiger" {
			other = air
		}
		// Both are cleared: creating a cluster probes it, so the request log holds
		// that probe and it belongs to neither read below.
		server.resetTokens()
		other.resetTokens()

		rows, err := listPodRows(t, session, clusterID)
		if err != nil {
			t.Fatalf("list in %s: %v", clusterID, err)
		}
		if len(rows) == 0 {
			t.Fatalf("no pods in %s", clusterID)
		}
		if uid, _ := rows[0]["uid"].(string); !strings.HasPrefix(uid, clusterID) {
			t.Errorf("%s returned uid %q, which belongs to another cluster", clusterID, uid)
		}

		// The detail view must come from the same cluster.
		detail, err := callTool(t, session, getResourceToolName, map[string]any{
			"cluster_id": clusterID, "kind": "Pod", "namespace": "prod", "name": "api-0",
		})
		if err != nil {
			t.Fatalf("get pod in %s: %v", clusterID, err)
		}
		summary, _ := detail["summary"].(map[string]any)
		if name, _ := summary["name"].(string); name != "api-0" {
			t.Errorf("%s detail = %v", clusterID, summary)
		}

		// The log stream must come from the same cluster: the fixture tags each
		// line with the cluster name.
		logs, err := callTool(t, session, getPodLogsToolName, map[string]any{
			"cluster_id": clusterID, "namespace": "prod", "pod_name": "api-0",
		})
		if err != nil {
			t.Fatalf("logs in %s: %v", clusterID, err)
		}
		if content, _ := logs["content"].(string); !strings.Contains(content, clusterID) {
			t.Errorf("%s log content = %q, want it tagged with the cluster name", clusterID, content)
		}

		// Exactly one cluster received traffic, and only with its own credential.
		for _, token := range server.seenTokens() {
			if token != "Bearer MARKER-"+clusterID {
				t.Errorf("%s received a request with %q", clusterID, token)
			}
		}
		if tokens := other.seenTokens(); len(tokens) != 0 {
			t.Errorf("a %s read sent %d request(s) to the other cluster", clusterID, len(tokens))
		}
	}

	// A write to one cluster must not touch the other.
	version := mcpVersion(t, session, "air", k8s.KindDeployment, "prod", "api")
	tiger.resetTokens()
	if _, err := callTool(t, session, updateWorkloadImageToolName, map[string]any{
		"target": map[string]any{
			"cluster_id": "air", "namespace": "prod", "name": "api", "resource_version": version,
		},
		"kind": "Deployment", "container_name": "app", "image": "air-image:v9",
	}); err != nil {
		t.Fatalf("write to air: %v", err)
	}
	if tokens := tiger.seenTokens(); len(tokens) != 0 {
		t.Errorf("a write to air sent %d request(s) to tiger", len(tokens))
	}

	// After rotating both, each cluster must present its own new credential and
	// still only its own.
	for _, clusterID := range []string{"air", "tiger"} {
		server := air
		if clusterID == "tiger" {
			server = tiger
		}
		if _, err := env.manager.UpdateCluster(context.Background(), e2eAdminPrincipal(), clusterID, k8s.ClusterInput{
			Name:     strings.ToUpper(clusterID[:1]) + clusterID[1:],
			AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
			ServerHost: server.URL, CACert: server.caPEM(), BearerToken: "MARKER-" + clusterID + "-v2",
		}); err != nil {
			t.Fatalf("rotate %s: %v", clusterID, err)
		}
	}
	for _, clusterID := range []string{"air", "tiger"} {
		server := air
		if clusterID == "tiger" {
			server = tiger
		}
		server.resetTokens()
		if _, err := listPodRows(t, session, clusterID); err != nil {
			t.Fatalf("read %s after rotation: %v", clusterID, err)
		}
		if got := server.lastToken(); got != "Bearer MARKER-"+clusterID+"-v2" {
			t.Errorf("%s presented %q after rotation, want its own new credential", clusterID, got)
		}
	}
}

// TestE2EMCPTokenCannotManageClusters proves the MCP surface exposes no cluster
// management capability at all: no tool name is cluster-administrative, and the
// domain manager refuses an MCP-sourced principal even when it holds write.
func TestE2EMCPTokenCannotManageClusters(t *testing.T) {
	env := newE2EEnv(t)
	env.addToken("mcp_write", "write", k8s.EveryCluster)
	session := env.client(t, "mcp_write")

	// 1. The tool list contains only resource tools. A management tool would have
	// to be named here, and this assertion is what keeps one from being added
	// quietly later.
	listed, err := session.ListTools(t.Context(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	allowed := map[string]bool{
		listClustersToolName:        true,
		listResourcesToolName:       true,
		getResourceToolName:         true,
		listEventsToolName:          true,
		getPodLogsToolName:          true,
		updateWorkloadImageToolName: true,
		scaleWorkloadToolName:       true,
		restartWorkloadToolName:     true,
		updateIngressToolName:       true,
	}
	for _, tool := range listed.Tools {
		if !strings.HasPrefix(tool.Name, "k8s_") {
			continue
		}
		if !allowed[tool.Name] {
			t.Errorf("unexpected Kubernetes tool %q: cluster connection management must never be exposed over MCP", tool.Name)
		}
	}

	// 2. The domain manager refuses an MCP principal, which is the structural
	// guarantee behind (1): even a code path that reached it cannot succeed.
	mcpPrincipal := k8s.McpPrincipal(
		k8s.McpTokenIdentity{Name: "mcp_write", Prefix: "mcp_wr"},
		k8s.PermissionWrite, []string{k8s.EveryCluster},
	)
	if _, err := env.manager.ListClusters(context.Background(), mcpPrincipal); err == nil {
		t.Error("an MCP principal must not be able to list cluster connections")
	}
	air := newFakeK8sServerNamed(t, "air")
	if _, err := env.manager.CreateCluster(context.Background(), mcpPrincipal, k8s.ClusterInput{
		ID: "air", Name: "Air", AuthType: store.KubernetesAuthAPIServerToken, Enabled: true,
		ServerHost: air.URL, CACert: air.caPEM(), BearerToken: "MARKER-token",
	}); err == nil {
		t.Error("an MCP principal must not be able to create a cluster connection")
	}
	// Nothing was created, so the denial is a refusal rather than a half-applied
	// write.
	if env.registry.Len() != 0 {
		t.Errorf("a denied create left %d cluster(s) in the registry", env.registry.Len())
	}
}

// TestE2ECredentialsNeverReachMCPResponsesOrAudit scans everything an MCP caller
// can observe across the whole lifecycle — tool responses, tool errors, and the
// audit rows the calls produced — for the credentials the fixture planted.
func TestE2ECredentialsNeverReachMCPResponsesOrAudit(t *testing.T) {
	env := newE2EEnv(t)
	env.addToken("mcp_wild", "write", k8s.EveryCluster)
	session := env.client(t, "mcp_wild")

	const tokenMarker = "MARKER-e2e-DO-NOT-LEAK"
	air := newFakeK8sServerNamed(t, "air")
	env.createKubeconfigCluster(t, "air", "Air", air, tokenMarker)

	var haystack strings.Builder
	collect := func(label string, out map[string]any, err error) {
		if out != nil {
			fmt.Fprintf(&haystack, "%s out=%v\n", label, out)
		}
		if err != nil {
			fmt.Fprintf(&haystack, "%s err=%v\n", label, err)
		}
	}

	out, err := callTool(t, session, listClustersToolName, map[string]any{})
	collect("list_clusters", out, err)

	rows, err := listPodRows(t, session, "air")
	if err != nil {
		t.Fatalf("list pods: %v", err)
	}
	fmt.Fprintf(&haystack, "resources=%v\n", rows)

	detail, err := callTool(t, session, getResourceToolName, map[string]any{
		"cluster_id": "air", "kind": "Pod", "namespace": "prod", "name": "api-0",
	})
	collect("get_resource", detail, err)

	logs, err := callTool(t, session, getPodLogsToolName, map[string]any{
		"cluster_id": "air", "namespace": "prod", "pod_name": "api-0",
	})
	collect("pod_logs", logs, err)

	// A denial path too: an unknown cluster must not echo a credential either.
	denied, deniedErr := callTool(t, session, listResourcesToolName, map[string]any{
		"cluster_id": "ghost", "kind": "Pod", "namespace": "prod",
	})
	collect("denied", denied, deniedErr)

	for _, entry := range env.store.auditEntries() {
		fmt.Fprintf(&haystack, "audit=%+v\n", entry)
	}
	// The structured log is the third surface a credential could reach. It is
	// scanned too, so "no credential in any log line" is asserted at the
	// entrypoint rather than only in the domain tests.
	fmt.Fprintf(&haystack, "logs=%s\n", env.logText())

	text := haystack.String()
	// "kubeconfig" is deliberately NOT scanned: it is the legitimate value of
	// auth_type and appears in the audit metadata by design. What must never appear
	// is credential material or the document body.
	for _, secret := range []string{
		tokenMarker, "Bearer " + tokenMarker,
		"BEGIN CERTIFICATE", "certificate-authority-data", "current-context:",
		"apiVersion: v1", air.caPEM(),
	} {
		if strings.Contains(text, secret) {
			t.Errorf("an MCP-observable surface leaked %q", secret)
		}
	}
}

// TestE2EMCPFailsClosedWithoutPermission covers every MCP identity that must not
// reach Kubernetes even though the tools are mounted: no permission, and a grant
// that names a different cluster.
func TestE2EMCPFailsClosedWithoutPermission(t *testing.T) {
	env := newE2EEnv(t)
	air := newFakeK8sServerNamed(t, "air")
	env.createTokenCluster(t, "air", "Air", air, "MARKER-token")

	env.addToken("mcp_none", "")
	env.addToken("mcp_narrow", "read", "tiger")

	for _, tc := range []struct {
		name  string
		token string
	}{
		{name: "no permission", token: "mcp_none"},
		{name: "outside the allowlist", token: "mcp_narrow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			air.resetTokens()
			session := env.client(t, tc.token)
			if _, err := callTool(t, session, listResourcesToolName, map[string]any{
				"cluster_id": "air", "kind": "Pod", "namespace": "prod",
			}); err == nil {
				t.Fatal("the call must be denied")
			}
			// The cluster must not have been contacted at all: a denial that still
			// made a request would leak the existence of the cluster upstream.
			if tokens := air.seenTokens(); len(tokens) != 0 {
				t.Errorf("a denied call sent %d request(s) to the cluster", len(tokens))
			}
		})
	}
}

// TestE2EMCPToolAuditCarriesSourceAndCluster proves the end-to-end audit row for a
// resource read names the MCP source and the target cluster, so an operator can
// attribute every dynamic-cluster access.
func TestE2EMCPToolAuditCarriesSourceAndCluster(t *testing.T) {
	env := newE2EEnv(t)
	env.addToken("mcp_wild", "read", k8s.EveryCluster)
	session := env.client(t, "mcp_wild")

	air := newFakeK8sServerNamed(t, "air")
	env.createTokenCluster(t, "air", "Air", air, "MARKER-token")

	if _, err := listPodRows(t, session, "air"); err != nil {
		t.Fatalf("list pods: %v", err)
	}

	var found bool
	for _, entry := range env.store.auditEntries() {
		if entry.Action != k8s.OperationListResources {
			continue
		}
		found = true
		if entry.Source != k8s.SourceMCP {
			t.Errorf("source = %q, want mcp", entry.Source)
		}
		if entry.Metadata[k8s.MetadataClusterID] != "air" {
			t.Errorf("cluster = %q, want air", entry.Metadata[k8s.MetadataClusterID])
		}
		if entry.Metadata[k8s.MetadataPermission] != string(k8s.PermissionRead) {
			t.Errorf("permission = %q", entry.Metadata[k8s.MetadataPermission])
		}
	}
	if !found {
		t.Fatal("no list_resources audit row was written for the MCP call")
	}
}

// --- helpers ---

// listPodRows reads the fixture namespace's pods through the MCP tool.
func listPodRows(t *testing.T, session *mcp.ClientSession, clusterID string) ([]map[string]any, error) {
	t.Helper()
	out, err := callTool(t, session, listResourcesToolName, map[string]any{
		"cluster_id": clusterID, "kind": "Pod", "namespace": "prod",
	})
	if err != nil {
		return nil, err
	}
	raw, ok := out["resources"].([]any)
	if !ok {
		return nil, fmt.Errorf("resources is %T", out["resources"])
	}
	rows := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		row, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("row is %T", item)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// containsString reports whether values holds want.
func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// mcpClusterKubeconfig builds a single-context kubeconfig document for one server,
// with the credential inline as the feature requires.
func mcpClusterKubeconfig(name, serverURL, token, caData string) string {
	return fmt.Sprintf(`apiVersion: v1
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
}

// e2eClientPair generates a throwaway self-signed client certificate and key as
// PEM. The fake API server does not verify them; the create path only proves the
// pair parses and matches.
func e2eClientPair(t *testing.T) (certPEM, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "neo-line-e2e-client"},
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
