package mcpserver

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/orvice/neo-line/internal/k8s"
	"github.com/orvice/neo-line/internal/store"
)

// The MCP read tool tests. They run against the same dual-cluster fixture shape as
// the console tests, but through the MCP endpoint, so the tool schema, the
// principal resolution from the stored token, and the audit path are all covered.

// readToken registers a token with read on every cluster and returns its plaintext.
func (e *k8sEnv) readToken(t *testing.T) string {
	t.Helper()
	const plaintext = "mcp_read_all"
	e.store.addToken(plaintext, store.McpToken{
		ID: "tok_read_all", Name: "reader", K8sPermission: "read", AllowedClusters: []string{k8s.EveryCluster},
	})
	return plaintext
}

// TestMCPK8sListResourcesIsolatesClusters walks all ten kinds and proves each list
// tool call reaches the selected cluster.
func TestMCPK8sListResourcesIsolatesClusters(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	session := env.client(t, env.readToken(t))

	for _, kind := range k8s.SupportedKinds() {
		for _, clusterID := range []string{"air", "tiger"} {
			namespace := "prod"
			if !kind.Namespaced() {
				namespace = ""
			}
			out, err := callTool(t, session, listResourcesToolName, map[string]any{
				"cluster_id": clusterID,
				"kind":       string(kind),
				"namespace":  namespace,
			})
			if err != nil {
				t.Fatalf("list %s in %s: %v", kind, clusterID, err)
			}
			rows, ok := out["resources"].([]any)
			if !ok || len(rows) == 0 {
				t.Fatalf("list %s in %s returned %v", kind, clusterID, out["resources"])
			}
			row, ok := rows[0].(map[string]any)
			if !ok {
				t.Fatalf("row is %T", rows[0])
			}
			if got, _ := row["kind"].(string); got != string(kind) {
				t.Errorf("row kind = %q, want %q", got, kind)
			}
			uid, _ := row["uid"].(string)
			if !strings.HasPrefix(uid, clusterID+"-") {
				t.Errorf("uid = %q, want a %s-derived uid", uid, clusterID)
			}
		}
	}
}

// TestMCPK8sGetResourceReturnsKindDetail proves each kind's detail block comes back
// through the tool.
func TestMCPK8sGetResourceReturnsKindDetail(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	session := env.client(t, env.readToken(t))

	cases := []struct {
		kind      k8s.Kind
		name      string
		namespace string
		block     string
	}{
		{k8s.KindDeployment, "api", "prod", "workload"},
		{k8s.KindStatefulSet, "api", "prod", "workload"},
		{k8s.KindDaemonSet, "api", "prod", "workload"},
		{k8s.KindJob, "api", "prod", "job"},
		{k8s.KindCronJob, "api", "prod", "cron_job"},
		{k8s.KindPod, "api-0", "prod", "pod"},
		{k8s.KindService, "api", "prod", "service"},
		{k8s.KindIngress, "api", "prod", "ingress"},
		{k8s.KindNode, "node-1", "", "node"},
		{k8s.KindNamespace, "prod", "", "namespace_info"},
	}
	for _, c := range cases {
		t.Run(string(c.kind), func(t *testing.T) {
			out, err := callTool(t, session, getResourceToolName, map[string]any{
				"cluster_id": "air",
				"kind":       string(c.kind),
				"namespace":  c.namespace,
				"name":       c.name,
			})
			if err != nil {
				t.Fatalf("get %s: %v", c.kind, err)
			}
			resource, ok := out["summary"].(map[string]any)
			if !ok {
				t.Fatalf("summary is %T", out["summary"])
			}
			if got, _ := resource["kind"].(string); got != string(c.kind) {
				t.Errorf("kind = %q, want %q", got, c.kind)
			}
			if _, ok := out[c.block]; !ok {
				t.Errorf("the %s block is missing from the response", c.block)
			}
		})
	}
}

// TestMCPK8sWorkloadDetailCarriesClusterImage proves the image names the cluster,
// so a mix-up is visible in the data.
func TestMCPK8sWorkloadDetailCarriesClusterImage(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	session := env.client(t, env.readToken(t))

	for _, clusterID := range []string{"air", "tiger"} {
		out, err := callTool(t, session, getResourceToolName, map[string]any{
			"cluster_id": clusterID, "kind": string(k8s.KindDeployment), "namespace": "prod", "name": "api",
		})
		if err != nil {
			t.Fatalf("%s: %v", clusterID, err)
		}
		workload, ok := out["workload"].(map[string]any)
		if !ok {
			t.Fatalf("%s workload block = %T", clusterID, out["workload"])
		}
		containers, ok := workload["containers"].([]any)
		if !ok || len(containers) == 0 {
			t.Fatalf("%s has no containers", clusterID)
		}
		container, _ := containers[0].(map[string]any)
		if got, _ := container["image"].(string); got != clusterID+"-image:v1" {
			t.Errorf("%s image = %q", clusterID, got)
		}
	}
}

// TestMCPK8sTroubleshootingChain proves the drill-down works through the tools:
// deployment -> related pods -> events -> current log -> previous log.
func TestMCPK8sTroubleshootingChain(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	session := env.client(t, env.readToken(t))

	deployment, err := callTool(t, session, getResourceToolName, map[string]any{
		"cluster_id": "tiger", "kind": string(k8s.KindDeployment), "namespace": "prod", "name": "api",
	})
	if err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	pods, ok := deployment["related_pods"].([]any)
	if !ok || len(pods) == 0 {
		t.Fatalf("related_pods = %v", deployment["related_pods"])
	}
	pod, _ := pods[0].(map[string]any)
	podName, _ := pod["name"].(string)
	if podName == "" {
		t.Fatal("the related pod has no name")
	}

	events, err := callTool(t, session, listEventsToolName, map[string]any{
		"cluster_id": "tiger", "kind": string(k8s.KindDeployment), "namespace": "prod", "name": "api",
	})
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	eventList, ok := events["events"].([]any)
	if !ok || len(eventList) == 0 {
		t.Fatalf("events = %v", events["events"])
	}
	firstEvent, _ := eventList[0].(map[string]any)
	if got, _ := firstEvent["message"].(string); got != "tiger-event-message" {
		t.Errorf("event message = %q", got)
	}

	current, err := callTool(t, session, getPodLogsToolName, map[string]any{
		"cluster_id": "tiger", "namespace": "prod", "pod_name": podName, "container": "app",
	})
	if err != nil {
		t.Fatalf("current logs: %v", err)
	}
	if content, _ := current["content"].(string); !strings.Contains(content, "tiger-current-log-line-1") {
		t.Errorf("current log = %q", current["content"])
	}

	previous, err := callTool(t, session, getPodLogsToolName, map[string]any{
		"cluster_id": "tiger", "namespace": "prod", "pod_name": podName, "container": "app", "previous": true,
	})
	if err != nil {
		t.Fatalf("previous logs: %v", err)
	}
	if content, _ := previous["content"].(string); !strings.Contains(content, "tiger-previous-log-line-1") {
		t.Errorf("previous log = %q", previous["content"])
	}
	if flag, _ := previous["previous"].(bool); !flag {
		t.Error("the response must echo previous=true")
	}
}

// TestMCPK8sReadErrorsAreClear proves each boundary produces a clear tool error.
func TestMCPK8sReadErrorsAreClear(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	session := env.client(t, env.readToken(t))

	cases := []struct {
		name string
		tool string
		args map[string]any
		want string
	}{
		{
			// cluster_id is a required property in the tool schema, so a missing
			// value is rejected before the handler runs. That is stricter than a
			// handler-side check and is what the assertion pins.
			name: "missing cluster",
			tool: listResourcesToolName,
			args: map[string]any{"kind": "Pod", "namespace": "prod"},
			want: "cluster_id",
		},
		{
			name: "missing namespace",
			tool: listResourcesToolName,
			args: map[string]any{"cluster_id": "air", "kind": "Pod"},
			want: "namespace is required",
		},
		{
			name: "namespace on cluster-scoped kind",
			tool: listResourcesToolName,
			args: map[string]any{"cluster_id": "air", "kind": "Node", "namespace": "prod"},
			want: "namespace does not apply",
		},
		{
			name: "unknown kind",
			tool: listResourcesToolName,
			args: map[string]any{"cluster_id": "air", "kind": "Secret", "namespace": "prod"},
			want: "not supported",
		},
		{
			name: "unknown container",
			tool: getPodLogsToolName,
			args: map[string]any{"cluster_id": "air", "namespace": "prod", "pod_name": "api-0", "container": "typo"},
			want: "container not found",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := callTool(t, session, c.tool, c.args)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(c.want)) {
				t.Fatalf("error = %q, want it to mention %q", err, c.want)
			}
		})
	}
}

// TestMCPK8sReadDeniedWithoutClusterGrant proves a token scoped to one cluster
// cannot read another, on every read tool.
func TestMCPK8sReadDeniedWithoutClusterGrant(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	env.store.addToken("mcp_only_air", store.McpToken{
		ID: "tok_only_air", Name: "air only", K8sPermission: "read", AllowedClusters: []string{"air"},
	})
	session := env.client(t, "mcp_only_air")

	calls := []struct {
		tool string
		args map[string]any
	}{
		{listResourcesToolName, map[string]any{"cluster_id": "tiger", "kind": "Pod", "namespace": "prod"}},
		{getResourceToolName, map[string]any{"cluster_id": "tiger", "kind": "Pod", "namespace": "prod", "name": "api-0"}},
		{listEventsToolName, map[string]any{"cluster_id": "tiger", "kind": "Deployment", "namespace": "prod", "name": "api"}},
		{getPodLogsToolName, map[string]any{"cluster_id": "tiger", "namespace": "prod", "pod_name": "api-0", "container": "app"}},
	}
	for _, c := range calls {
		if _, err := callTool(t, session, c.tool, c.args); err == nil {
			t.Errorf("%s must be denied for a cluster outside the token's allowlist", c.tool)
		}
	}
}

// TestMCPK8sReadDeniedWithoutPermission proves a token with no Kubernetes
// permission is refused on every read tool.
func TestMCPK8sReadDeniedWithoutPermission(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	env.store.addToken("mcp_none", store.McpToken{ID: "tok_none", Name: "none"})
	session := env.client(t, "mcp_none")

	for _, tool := range []string{listResourcesToolName, getResourceToolName, listEventsToolName, getPodLogsToolName} {
		args := map[string]any{"cluster_id": "air", "kind": "Pod", "namespace": "prod", "name": "api-0", "pod_name": "api-0", "container": "app"}
		if _, err := callTool(t, session, tool, args); err == nil {
			t.Errorf("%s must be denied for a token with no Kubernetes permission", tool)
		}
	}
}

// TestMCPK8sReadResponsesCarryNoCredential proves no read tool response carries a
// credential or a kubeconfig path.
func TestMCPK8sReadResponsesCarryNoCredential(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	session := env.client(t, env.readToken(t))

	var rendered strings.Builder
	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{listResourcesToolName, map[string]any{"cluster_id": "air", "kind": "Pod", "namespace": "prod"}},
		{getResourceToolName, map[string]any{"cluster_id": "air", "kind": "Ingress", "namespace": "prod", "name": "api"}},
		{listEventsToolName, map[string]any{"cluster_id": "air", "kind": "Deployment", "namespace": "prod", "name": "api"}},
		{getPodLogsToolName, map[string]any{"cluster_id": "air", "namespace": "prod", "pod_name": "api-0", "container": "app"}},
	} {
		out, err := callTool(t, session, call.tool, call.args)
		if err != nil {
			t.Fatalf("%s: %v", call.tool, err)
		}
		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatalf("marshal %s: %v", call.tool, err)
		}
		rendered.Write(raw)
	}

	text := rendered.String()
	for _, secret := range []string{"MARKER-air-token", "MARKER-tiger-token", "kubeconfig", "BEGIN CERTIFICATE", ".kubeconfig"} {
		if strings.Contains(text, secret) {
			t.Errorf("a read tool response leaked %q", secret)
		}
	}
}

// TestMCPK8sReadToolsAreAudited proves each read tool writes one audit row with the
// MCP source and the cluster.
func TestMCPK8sReadToolsAreAudited(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	session := env.client(t, env.readToken(t))

	if _, err := callTool(t, session, listResourcesToolName, map[string]any{
		"cluster_id": "air", "kind": "Pod", "namespace": "prod",
	}); err != nil {
		t.Fatalf("list: %v", err)
	}

	var found bool
	for _, entry := range env.store.auditEntries() {
		if entry.Action != k8s.OperationListResources || !entry.Success {
			continue
		}
		found = true
		if entry.Source != k8s.SourceMCP {
			t.Errorf("source = %q", entry.Source)
		}
		if entry.Metadata[k8s.MetadataClusterID] != "air" {
			t.Errorf("cluster = %q", entry.Metadata[k8s.MetadataClusterID])
		}
		if entry.Metadata[k8s.MetadataResourceKind] != "Pod" {
			t.Errorf("kind = %q", entry.Metadata[k8s.MetadataResourceKind])
		}
	}
	if !found {
		t.Fatal("no list_resources audit row from the MCP tool")
	}
}

// TestMCPK8sReadToolsMountWithoutClusters proves the read tools are registered on
// a wired service with no cluster yet, and each one fails closed with a
// permission sentence rather than a missing-tool error: the capability exists and
// the answer is "not authorized", which is a different fact from "not offered".
func TestMCPK8sReadToolsMountWithoutClusters(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	st := newK8sTestStore()
	st.addToken("mcp_any", store.McpToken{ID: "tok", Name: "any", K8sPermission: "write", AllowedClusters: []string{k8s.EveryCluster}})

	env := newK8sEnvWithService(t, st, k8s.NewService(k8s.NewRegistry()))
	session := env.client(t, "mcp_any")
	// Each call is schema-valid so it reaches the domain service: the point is
	// that a registered tool answers a controlled denial, not a schema error.
	calls := map[string]map[string]any{
		listResourcesToolName: {"cluster_id": "air", "kind": "Pod", "namespace": "prod"},
		getResourceToolName:   {"cluster_id": "air", "kind": "Pod", "namespace": "prod", "name": "api-0"},
		listEventsToolName:    {"cluster_id": "air", "kind": "Pod", "namespace": "prod", "name": "api-0"},
		getPodLogsToolName:    {"cluster_id": "air", "namespace": "prod", "pod_name": "api-0"},
	}
	for tool, args := range calls {
		_, err := callTool(t, session, tool, args)
		if err == nil {
			t.Errorf("%s must fail closed for a cluster that does not exist", tool)
			continue
		}
		// The tool ran: it is the domain service that denied, not a missing tool.
		if !strings.Contains(strings.ToLower(err.Error()), "permission denied") {
			t.Errorf("%s error = %q, want the controlled permission sentence", tool, err)
		}
	}
}
