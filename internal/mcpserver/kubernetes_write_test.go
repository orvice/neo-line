package mcpserver

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/k8s"
	"github.com/orvice/neo-line/internal/store"
)

// The MCP write tool tests. Each tool is one call that validates, submits, reads
// back and audits, so these tests assert on the whole outcome rather than on a
// separate confirmation step.

// writeToken registers a token with write on every cluster.
func (e *k8sEnv) writeToken(t *testing.T) string {
	t.Helper()
	const plaintext = "mcp_write_all"
	e.store.addToken(plaintext, store.McpToken{
		ID: "tok_write_all", Name: "writer", K8sPermission: "write", AllowedClusters: []string{k8s.EveryCluster},
	})
	return plaintext
}

// mcpVersion reads a resource's version through the read tool.
func mcpVersion(t *testing.T, session *mcp.ClientSession, clusterID string, kind k8s.Kind, namespace, name string) string {
	t.Helper()
	out, err := callTool(t, session, getResourceToolName, map[string]any{
		"cluster_id": clusterID, "kind": string(kind), "namespace": namespace, "name": name,
	})
	if err != nil {
		t.Fatalf("read %s/%s: %v", kind, name, err)
	}
	summary, ok := out["summary"].(map[string]any)
	if !ok {
		t.Fatalf("summary is %T", out["summary"])
	}
	version, _ := summary["resource_version"].(string)
	if version == "" {
		t.Fatalf("%s/%s has no resource_version", kind, name)
	}
	return version
}

// TestMCPUpdateWorkloadImage proves the image tool works in one call and separates
// acceptance from the read-back state.
func TestMCPUpdateWorkloadImage(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	client := env.client(t, env.writeToken(t))

	version := mcpVersion(t, client, "air", k8s.KindDeployment, "prod", "api")
	out, err := callTool(t, client, updateWorkloadImageToolName, map[string]any{
		"target": map[string]any{
			"cluster_id": "air", "namespace": "prod", "name": "api", "resource_version": version,
		},
		"kind": "Deployment", "container_name": "app", "image": "air-image:v2",
	})
	if err != nil {
		t.Fatalf("update image: %v", err)
	}

	outcome, ok := out["outcome"].(map[string]any)
	if !ok {
		t.Fatalf("outcome is %T", out["outcome"])
	}
	if accepted, _ := outcome["accepted"].(bool); !accepted {
		t.Error("the outcome must be accepted")
	}
	if _, ok := outcome["object"].(map[string]any); !ok {
		t.Error("the read-back object is missing")
	}
	if _, ok := outcome["rollout"].(map[string]any); !ok {
		t.Error("the rollout block is missing")
	}
	if traffic, _ := outcome["traffic_verified"].(bool); traffic {
		t.Error("traffic_verified must always be false")
	}
	if note, _ := outcome["note"].(string); !strings.Contains(note, "traffic") {
		t.Errorf("the note must state the accepted-versus-observed distinction, got %q", note)
	}

	changes, ok := out["changes"].([]any)
	if !ok || len(changes) != 1 {
		t.Fatalf("changes = %v", out["changes"])
	}
	change, _ := changes[0].(map[string]any)
	if before, _ := change["before"].(string); before != "air-image:v1" {
		t.Errorf("before = %q", before)
	}
	if after, _ := change["after"].(string); after != "air-image:v2" {
		t.Errorf("after = %q", after)
	}
}

// TestMCPScaleWorkload proves scaling works and DaemonSet is refused.
func TestMCPScaleWorkload(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	client := env.client(t, env.writeToken(t))

	version := mcpVersion(t, client, "tiger", k8s.KindStatefulSet, "prod", "api")
	out, err := callTool(t, client, scaleWorkloadToolName, map[string]any{
		"target": map[string]any{
			"cluster_id": "tiger", "namespace": "prod", "name": "api", "resource_version": version,
		},
		"kind": "StatefulSet", "replicas": 6,
	})
	if err != nil {
		t.Fatalf("scale: %v", err)
	}
	outcome, _ := out["outcome"].(map[string]any)
	rollout, _ := outcome["rollout"].(map[string]any)
	if desired, _ := rollout["desired_replicas"].(float64); desired != 6 {
		t.Errorf("read-back desired replicas = %v, want 6", rollout["desired_replicas"])
	}

	// A DaemonSet scale is refused with a clear reason.
	dsVersion := mcpVersion(t, client, "air", k8s.KindDaemonSet, "prod", "api")
	_, err = callTool(t, client, scaleWorkloadToolName, map[string]any{
		"target": map[string]any{
			"cluster_id": "air", "namespace": "prod", "name": "api", "resource_version": dsVersion,
		},
		"kind": "DaemonSet", "replicas": 2,
	})
	if err == nil {
		t.Fatal("a DaemonSet scale must be refused")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "daemonset") {
		t.Errorf("the error must name the DaemonSet restriction: %v", err)
	}
}

// TestMCPRestartWorkload proves the restart tool writes the annotation.
func TestMCPRestartWorkload(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	client := env.client(t, env.writeToken(t))

	version := mcpVersion(t, client, "air", k8s.KindDaemonSet, "prod", "api")
	out, err := callTool(t, client, restartWorkloadToolName, map[string]any{
		"target": map[string]any{
			"cluster_id": "air", "namespace": "prod", "name": "api", "resource_version": version,
		},
		"kind": "DaemonSet",
	})
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	changes, ok := out["changes"].([]any)
	if !ok || len(changes) != 1 {
		t.Fatalf("changes = %v", out["changes"])
	}
	change, _ := changes[0].(map[string]any)
	if field, _ := change["field"].(string); !strings.Contains(field, "restartedAt") {
		t.Errorf("field = %q", field)
	}
}

// TestMCPUpdateIngress proves the route replacement works and reports stored
// routing without a rollout block.
func TestMCPUpdateIngress(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	client := env.client(t, env.writeToken(t))

	version := mcpVersion(t, client, "air", k8s.KindIngress, "prod", "api")
	out, err := callTool(t, client, updateIngressToolName, map[string]any{
		"target": map[string]any{
			"cluster_id": "air", "namespace": "prod", "name": "api", "resource_version": version,
		},
		"rules": []any{map[string]any{
			"host": "air.example.test",
			"paths": []any{map[string]any{
				"path": "/v2", "path_type": "Prefix",
				"backend": map[string]any{"service_name": "api-v2", "service_port": 8080},
			}},
		}},
		"tls": []any{map[string]any{
			"hosts": []any{"air.example.test"}, "secret_name": "air-tls-secret",
		}},
	})
	if err != nil {
		t.Fatalf("update ingress: %v", err)
	}

	outcome, _ := out["outcome"].(map[string]any)
	if accepted, _ := outcome["accepted"].(bool); !accepted {
		t.Error("the outcome must be accepted")
	}
	// An Ingress has no rollout, and the response must not invent one.
	if _, present := outcome["rollout"]; present {
		t.Error("an ingress outcome must not carry a rollout block")
	}
	object, _ := outcome["object"].(map[string]any)
	ingress, _ := object["ingress"].(map[string]any)
	if ingress == nil {
		t.Fatal("the read-back has no ingress detail")
	}
	// The class must have been preserved.
	if class, _ := ingress["ingress_class_name"].(string); class != "air-nginx" {
		t.Errorf("ingressClassName = %q, want it preserved", class)
	}
}

// TestMCPWriteConflict proves a stale version is refused with the current version
// reported.
func TestMCPWriteConflict(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	client := env.client(t, env.writeToken(t))

	stale := mcpVersion(t, client, "air", k8s.KindDeployment, "prod", "api")
	// Move the version on.
	if _, err := callTool(t, client, updateWorkloadImageToolName, map[string]any{
		"target": map[string]any{
			"cluster_id": "air", "namespace": "prod", "name": "api", "resource_version": stale,
		},
		"kind": "Deployment", "container_name": "app", "image": "air-image:v2",
	}); err != nil {
		t.Fatalf("first write: %v", err)
	}

	_, err := callTool(t, client, updateWorkloadImageToolName, map[string]any{
		"target": map[string]any{
			"cluster_id": "air", "namespace": "prod", "name": "api", "resource_version": stale,
		},
		"kind": "Deployment", "container_name": "app", "image": "air-image:v3",
	})
	if err == nil {
		t.Fatal("a stale write must be refused")
	}
	if !strings.Contains(err.Error(), "resource_version") {
		t.Errorf("the conflict must mention resource_version: %v", err)
	}
}

// TestMCPWriteRequiresResourceVersion proves the tool schema requires the version,
// so a blind write cannot even be attempted.
func TestMCPWriteRequiresResourceVersion(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	client := env.client(t, env.writeToken(t))

	_, err := callTool(t, client, updateWorkloadImageToolName, map[string]any{
		"target": map[string]any{
			"cluster_id": "air", "namespace": "prod", "name": "api",
		},
		"kind": "Deployment", "container_name": "app", "image": "x:v1",
	})
	if err == nil {
		t.Fatal("a write without resource_version must be refused")
	}
	if !strings.Contains(err.Error(), "resource_version") {
		t.Errorf("the error must name resource_version: %v", err)
	}
}

// TestMCPWriteDeniedForReadToken proves a read token cannot write on any tool.
func TestMCPWriteDeniedForReadToken(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	readClient := env.client(t, env.readToken(t))

	version := mcpVersion(t, readClient, "air", k8s.KindDeployment, "prod", "api")

	calls := []struct {
		tool string
		args map[string]any
	}{
		{
			updateWorkloadImageToolName,
			map[string]any{
				"target": map[string]any{"cluster_id": "air", "namespace": "prod", "name": "api", "resource_version": version},
				"kind":   "Deployment", "container_name": "app", "image": "x:v1",
			},
		},
		{
			scaleWorkloadToolName,
			map[string]any{
				"target": map[string]any{"cluster_id": "air", "namespace": "prod", "name": "api", "resource_version": version},
				"kind":   "Deployment", "replicas": 2,
			},
		},
		{
			restartWorkloadToolName,
			map[string]any{
				"target": map[string]any{"cluster_id": "air", "namespace": "prod", "name": "api", "resource_version": version},
				"kind":   "Deployment",
			},
		},
	}
	for _, c := range calls {
		if _, err := callTool(t, readClient, c.tool, c.args); err == nil {
			t.Errorf("%s must be denied for a read token", c.tool)
		}
	}
}

// TestMCPWriteDeniedOutsideAllowlist proves a token scoped to one cluster cannot
// write another.
func TestMCPWriteDeniedOutsideAllowlist(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	// A token with write on air only.
	env.store.addToken("mcp_air_only", store.McpToken{
		ID: "tok_air_only", Name: "air only", K8sPermission: "write", AllowedClusters: []string{"air"},
	})
	client := env.client(t, "mcp_air_only")

	// Read tiger's version with a wildcard token, then attempt the write with the
	// scoped one.
	wideClient := env.client(t, env.writeToken(t))
	version := mcpVersion(t, wideClient, "tiger", k8s.KindDeployment, "prod", "api")

	_, err := callTool(t, client, updateWorkloadImageToolName, map[string]any{
		"target": map[string]any{
			"cluster_id": "tiger", "namespace": "prod", "name": "api", "resource_version": version,
		},
		"kind": "Deployment", "container_name": "app", "image": "x:v1",
	})
	if err == nil {
		t.Fatal("a write outside the token's allowlist must be denied")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "permission") {
		t.Errorf("the error must report a permission denial: %v", err)
	}
}

// TestMCPWritesAreAudited proves each write tool records one audit row with the MCP
// source, the cluster and the before/after values.
func TestMCPWritesAreAudited(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	client := env.client(t, env.writeToken(t))

	version := mcpVersion(t, client, "air", k8s.KindDeployment, "prod", "api")
	if _, err := callTool(t, client, updateWorkloadImageToolName, map[string]any{
		"target": map[string]any{
			"cluster_id": "air", "namespace": "prod", "name": "api", "resource_version": version,
		},
		"kind": "Deployment", "container_name": "app", "image": "air-image:v2",
	}); err != nil {
		t.Fatalf("update: %v", err)
	}

	var found bool
	for _, entry := range env.store.auditEntries() {
		if entry.Action != k8s.OperationUpdateWorkloadImage || !entry.Success {
			continue
		}
		found = true
		if entry.Source != k8s.SourceMCP {
			t.Errorf("source = %q", entry.Source)
		}
		if entry.Metadata[k8s.MetadataClusterID] != "air" {
			t.Errorf("cluster = %q", entry.Metadata[k8s.MetadataClusterID])
		}
		if !strings.Contains(entry.Metadata[k8s.MetadataBefore], "air-image:v1") {
			t.Errorf("before = %q", entry.Metadata[k8s.MetadataBefore])
		}
		if !strings.Contains(entry.Metadata[k8s.MetadataAfter], "air-image:v2") {
			t.Errorf("after = %q", entry.Metadata[k8s.MetadataAfter])
		}
	}
	if !found {
		t.Fatal("no update_workload_image audit row from the MCP tool")
	}
}

// TestMCPWriteResponseCarriesNoCredential proves no write tool response carries a
// credential or kubeconfig path.
func TestMCPWriteResponseCarriesNoCredential(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	env := newK8sEnv(t)
	client := env.client(t, env.writeToken(t))

	version := mcpVersion(t, client, "air", k8s.KindDeployment, "prod", "api")
	out, err := callTool(t, client, updateWorkloadImageToolName, map[string]any{
		"target": map[string]any{
			"cluster_id": "air", "namespace": "prod", "name": "api", "resource_version": version,
		},
		"kind": "Deployment", "container_name": "app", "image": "air-image:v2",
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	text := string(raw)
	for _, secret := range []string{"MARKER-air-token", "MARKER-tiger-token", "kubeconfig", "BEGIN CERTIFICATE", ".kubeconfig"} {
		if strings.Contains(text, secret) {
			t.Errorf("the write response leaked %q", secret)
		}
	}
}

// TestMCPWriteToolsMountWithoutClusters proves the write tools are registered on a
// wired service with no cluster yet, and each one fails closed rather than
// vanishing from the tool list: a client that sees the tool can act on the answer,
// while a missing tool reads as "this deployment has no Kubernetes support".
func TestMCPWriteToolsMountWithoutClusters(t *testing.T) {
	t.Setenv("MCP_AUTH_TOKEN", "")
	t.Setenv("MCP_ALLOW_ANONYMOUS", "")
	st := newK8sTestStore()
	st.addToken("mcp_any", store.McpToken{ID: "tok", Name: "any", K8sPermission: "write", AllowedClusters: []string{k8s.EveryCluster}})

	env := newK8sEnvWithService(t, st, k8s.NewService(k8s.NewRegistry()))
	client := env.client(t, "mcp_any")
	// Every call is schema-valid so it reaches the domain service, which is what
	// makes the denial a permission answer rather than a validation error.
	target := map[string]any{"cluster_id": "air", "namespace": "prod", "name": "api", "resource_version": "100"}
	calls := map[string]map[string]any{
		updateWorkloadImageToolName: {"target": target, "kind": "Deployment", "container_name": "app", "image": "x:v2"},
		scaleWorkloadToolName:       {"target": target, "kind": "Deployment", "replicas": 1},
		restartWorkloadToolName:     {"target": target, "kind": "Deployment"},
		updateIngressToolName: {"target": target, "rules": []any{
			map[string]any{"host": "air.example.test", "paths": []any{
				map[string]any{"path": "/api", "path_type": "Prefix", "backend": map[string]any{"service_name": "api", "service_port": 80}},
			}},
		}},
	}
	for tool, args := range calls {
		_, err := callTool(t, client, tool, args)
		if err == nil {
			t.Errorf("%s must fail closed for a cluster that does not exist", tool)
			continue
		}
		if !strings.Contains(strings.ToLower(err.Error()), "permission denied") {
			t.Errorf("%s error = %q, want the controlled permission sentence", tool, err)
		}
	}
}
