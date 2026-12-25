package connectapi

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/orvice/neo-line/internal/k8s"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
)

// The B5 regression tests.
//
// Before this change every console Kubernetes call wrote two audit rows: one from
// k8s.Service with full target metadata and one from the generic auditInterceptor
// with none. The generic row also mislabelled ScaleWorkload/RestartWorkload as
// "read" and recorded a CodeAborted conflict as status 500.
//
// These tests pin the contract: exactly one row per call, with the target metadata,
// the correct action and the correct status.

// kubernetesAuditActions returns the action of every Kubernetes audit row.
func kubernetesAuditActions(env *consoleK8sEnv) []string {
	var actions []string
	for _, entry := range env.store.auditEntries() {
		if entry.ResourceType == k8s.ResourceTypeCluster {
			actions = append(actions, entry.Action)
		}
	}
	return actions
}

// TestConsoleReadWritesExactlyOneAuditRow proves a successful read produces one row.
func TestConsoleReadWritesExactlyOneAuditRow(t *testing.T) {
	env := newConsoleReadEnv(t)
	if _, err := env.clustersClient().ListResources(context.Background(), withAuth(&pb.ListResourcesRequest{
		ClusterId: "air", Kind: "Pod", Namespace: "prod",
	}, "viewer")); err != nil {
		t.Fatalf("list: %v", err)
	}

	rows := kubernetesAuditActions(env)
	if len(rows) != 1 {
		t.Fatalf("audit rows = %d (%v), want exactly 1", len(rows), rows)
	}
	if rows[0] != k8s.OperationListResources {
		t.Errorf("action = %q, want %q", rows[0], k8s.OperationListResources)
	}
	// The row must carry the target metadata the domain service recorded.
	for _, entry := range env.store.auditEntries() {
		if entry.Action != k8s.OperationListResources {
			continue
		}
		if entry.Metadata[k8s.MetadataClusterID] != "air" || entry.Metadata[k8s.MetadataResourceKind] != "Pod" {
			t.Errorf("metadata = %+v, want the cluster and kind", entry.Metadata)
		}
		if entry.Metadata[k8s.MetadataSource] != k8s.SourceAPI {
			t.Errorf("source = %q", entry.Metadata[k8s.MetadataSource])
		}
		if entry.Metadata[k8s.MetadataResult] == "" {
			t.Errorf("result is missing: %+v", entry.Metadata)
		}
	}
}

// TestConsoleWriteWritesExactlyOneAuditRow proves a successful write produces one
// row, with the write action — not "read".
func TestConsoleWriteWritesExactlyOneAuditRow(t *testing.T) {
	env := newConsoleReadEnv(t)
	ctx := context.Background()
	version := consoleVersion(t, env, "air", k8s.KindDeployment, "prod", "api", "operator")
	env.store.clearAudits()

	if _, err := env.clustersClient().ScaleWorkload(ctx, withAuth(&pb.ScaleWorkloadRequest{
		Target: &pb.KubernetesWriteRequestBase{
			ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: version,
		},
		Kind: "Deployment", Replicas: 4,
	}, "operator")); err != nil {
		t.Fatalf("scale: %v", err)
	}

	rows := kubernetesAuditActions(env)
	if len(rows) != 1 {
		t.Fatalf("audit rows = %d (%v), want exactly 1", len(rows), rows)
	}
	if rows[0] != k8s.OperationScaleWorkload {
		t.Errorf("action = %q, want %q; a scale must not be recorded as a read", rows[0], k8s.OperationScaleWorkload)
	}
}

// TestConsoleRestartAuditActionIsNotRead proves the restart action is mapped. This
// is the specific case that was mislabelled before.
func TestConsoleRestartAuditActionIsNotRead(t *testing.T) {
	// The action mapping is also asserted directly, so a future rename of the RPC
	// cannot silently fall back to "read".
	if got := auditAction("/neoline.v1.KubernetesService/RestartWorkload"); got == "read" {
		t.Error("RestartWorkload must not map to read")
	}
	if got := auditAction("/neoline.v1.KubernetesService/ScaleWorkload"); got == "read" {
		t.Error("ScaleWorkload must not map to read")
	}
	if got := auditAction("/neoline.v1.KubernetesService/UpdateWorkloadImage"); got == "read" {
		t.Error("UpdateWorkloadImage must not map to read")
	}
	if got := auditAction("/neoline.v1.KubernetesService/UpdateIngress"); got == "read" {
		t.Error("UpdateIngress must not map to read")
	}
	// Reads must still be reads.
	if got := auditAction("/neoline.v1.KubernetesService/ListResources"); got != "read" {
		t.Errorf("ListResources action = %q, want read", got)
	}
}

// TestAuditStatusCodeMapsAborted proves a concurrency conflict is recorded as 409,
// not 500.
func TestAuditStatusCodeMapsAborted(t *testing.T) {
	err := connect.NewError(connect.CodeAborted, nil)
	if got := auditStatusCode(err); got != 409 {
		t.Fatalf("auditStatusCode(Aborted) = %d, want 409", got)
	}
	// The pre-existing mappings must be unchanged.
	cases := map[connect.Code]int{
		connect.CodeInvalidArgument:    400,
		connect.CodeUnauthenticated:    401,
		connect.CodePermissionDenied:   403,
		connect.CodeNotFound:           404,
		connect.CodeAlreadyExists:      409,
		connect.CodeFailedPrecondition: 412,
		connect.CodeResourceExhausted:  429,
		connect.CodeUnavailable:        503,
		connect.CodeDeadlineExceeded:   504,
	}
	for code, want := range cases {
		if got := auditStatusCode(connect.NewError(code, nil)); got != want {
			t.Errorf("auditStatusCode(%v) = %d, want %d", code, got, want)
		}
	}
}

// TestConsoleConflictWritesExactlyOneAuditRow proves a conflict produces one row
// with a rejected result.
func TestConsoleConflictWritesExactlyOneAuditRow(t *testing.T) {
	env := newConsoleReadEnv(t)
	ctx := context.Background()

	stale := consoleVersion(t, env, "air", k8s.KindDeployment, "prod", "api", "operator")
	// Move the version on.
	if _, err := env.clustersClient().UpdateWorkloadImage(ctx, withAuth(&pb.UpdateWorkloadImageRequest{
		Target: &pb.KubernetesWriteRequestBase{
			ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: stale,
		},
		Kind: "Deployment", ContainerName: "app", Image: "air-image:v2",
	}, "operator")); err != nil {
		t.Fatalf("first write: %v", err)
	}
	// Reset the captured rows so only the conflict is counted.
	env.store.clearAudits()

	_, err := env.clustersClient().UpdateWorkloadImage(ctx, withAuth(&pb.UpdateWorkloadImageRequest{
		Target: &pb.KubernetesWriteRequestBase{
			ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: stale,
		},
		Kind: "Deployment", ContainerName: "app", Image: "air-image:v3",
	}, "operator"))
	if connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("stale write: %v, want aborted", err)
	}

	rows := kubernetesAuditActions(env)
	if len(rows) != 1 {
		t.Fatalf("audit rows = %d (%v), want exactly 1", len(rows), rows)
	}
	for _, entry := range env.store.auditEntries() {
		if entry.ResourceType != k8s.ResourceTypeCluster {
			continue
		}
		if entry.Success {
			t.Error("a conflict must be recorded as a failure")
		}
		if entry.Metadata[k8s.MetadataResult] != "rejected" {
			t.Errorf("result = %q, want rejected", entry.Metadata[k8s.MetadataResult])
		}
	}
}

// TestConsoleViewerDenialWritesExactlyOneAuditRow is the case the domain service
// cannot cover: the auth interceptor rejects the call before the handler runs, so
// the interceptor must write the row — with the target metadata recovered from the
// request.
func TestConsoleViewerDenialWritesExactlyOneAuditRow(t *testing.T) {
	env := newConsoleReadEnv(t)
	ctx := context.Background()
	version := consoleVersion(t, env, "air", k8s.KindDeployment, "prod", "api", "viewer")
	env.store.clearAudits()

	_, err := env.clustersClient().ScaleWorkload(ctx, withAuth(&pb.ScaleWorkloadRequest{
		Target: &pb.KubernetesWriteRequestBase{
			ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: version,
		},
		Kind: "Deployment", Replicas: 9,
	}, "viewer"))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer scale: %v, want permission denied", err)
	}

	rows := kubernetesAuditActions(env)
	if len(rows) != 1 {
		t.Fatalf("audit rows = %d (%v), want exactly 1", len(rows), rows)
	}
	if rows[0] != k8s.OperationScaleWorkload {
		t.Errorf("action = %q, want %q; a denied scale must not be recorded as a read", rows[0], k8s.OperationScaleWorkload)
	}
	for _, entry := range env.store.auditEntries() {
		if entry.ResourceType != k8s.ResourceTypeCluster {
			continue
		}
		if entry.Success {
			t.Error("a denial must be recorded as a failure")
		}
		// The row must name the target even though the handler never ran.
		if entry.Metadata[k8s.MetadataClusterID] != "air" {
			t.Errorf("cluster_id = %q, want air", entry.Metadata[k8s.MetadataClusterID])
		}
		if entry.Metadata[k8s.MetadataNamespace] != "prod" {
			t.Errorf("namespace = %q, want prod", entry.Metadata[k8s.MetadataNamespace])
		}
		if entry.Metadata[k8s.MetadataResourceName] != "api" {
			t.Errorf("resource_name = %q, want api", entry.Metadata[k8s.MetadataResourceName])
		}
		if entry.Metadata[k8s.MetadataResult] != "rejected" {
			t.Errorf("result = %q, want rejected", entry.Metadata[k8s.MetadataResult])
		}
		if entry.Metadata[k8s.MetadataSource] != k8s.SourceAPI {
			t.Errorf("source = %q, want api", entry.Metadata[k8s.MetadataSource])
		}
	}
}

// TestConsoleUnauthenticatedStillAuditedOnce proves the 401 path keeps its single
// outer row, which is the pre-existing behaviour for every service.
func TestConsoleUnauthenticatedStillAuditedOnce(t *testing.T) {
	env := newConsoleReadEnv(t)
	env.store.clearAudits()

	_, err := env.clustersClient().ListResources(context.Background(), connect.NewRequest(&pb.ListResourcesRequest{
		ClusterId: "air", Kind: "Pod", Namespace: "prod",
	}))
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anonymous: %v, want unauthenticated", err)
	}
	// Exactly one row, and it is the generic outer one.
	entries := env.store.auditEntries()
	if len(entries) != 1 {
		t.Fatalf("audit rows = %d, want exactly 1", len(entries))
	}
	if entries[0].Success {
		t.Error("a 401 must be recorded as a failure")
	}
}

// TestKubernetesAuditSubjectRecoversTargetFromRequest proves the denial row's
// metadata really is extracted from the message, not guessed.
func TestKubernetesAuditSubjectRecoversTargetFromRequest(t *testing.T) {
	// A write request nests its target.
	writeMsg := &pb.ScaleWorkloadRequest{
		Target: &pb.KubernetesWriteRequestBase{
			ClusterId: "tiger", Namespace: "staging", Name: "worker", ResourceVersion: "9",
		},
		Kind: "StatefulSet", Replicas: 3,
	}
	subject := kubernetesAuditSubject("/neoline.v1.KubernetesService/ScaleWorkload", writeMsg)
	if subject.ClusterID != "tiger" || subject.Namespace != "staging" || subject.ResourceName != "worker" {
		t.Errorf("write subject = %+v", subject)
	}
	if subject.ResourceKind != "StatefulSet" {
		t.Errorf("kind = %q, want StatefulSet", subject.ResourceKind)
	}

	// A read request carries the fields directly.
	readMsg := &pb.GetResourceRequest{ClusterId: "air", Namespace: "prod", Kind: "Pod", Name: "api-0"}
	subject = kubernetesAuditSubject("/neoline.v1.KubernetesService/GetResource", readMsg)
	if subject.ClusterID != "air" || subject.Namespace != "prod" || subject.ResourceName != "api-0" || subject.ResourceKind != "Pod" {
		t.Errorf("read subject = %+v", subject)
	}
}

// TestKubernetesOperationMatchesDomainNames proves a denial and a success of the
// same call share one audit vocabulary.
func TestKubernetesOperationMatchesDomainNames(t *testing.T) {
	cases := map[string]string{
		"/neoline.v1.KubernetesService/ListClusters":        k8s.OperationListClusters,
		"/neoline.v1.KubernetesService/ListResources":       k8s.OperationListResources,
		"/neoline.v1.KubernetesService/GetResource":         k8s.OperationGetResource,
		"/neoline.v1.KubernetesService/ListResourceEvents":  k8s.OperationListEvents,
		"/neoline.v1.KubernetesService/GetPodLogs":          k8s.OperationGetPodLogs,
		"/neoline.v1.KubernetesService/UpdateWorkloadImage": k8s.OperationUpdateWorkloadImage,
		"/neoline.v1.KubernetesService/ScaleWorkload":       k8s.OperationScaleWorkload,
		"/neoline.v1.KubernetesService/RestartWorkload":     k8s.OperationRestartWorkload,
		"/neoline.v1.KubernetesService/UpdateIngress":       k8s.OperationUpdateIngress,
	}
	for procedure, want := range cases {
		if got := kubernetesOperation(procedure); got != want {
			t.Errorf("%s -> %q, want %q", procedure, got, want)
		}
	}
}

// TestKubernetesDenialAuditCarriesNoCredential proves a denial row holds no
// credential, matching the success path.
func TestKubernetesDenialAuditCarriesNoCredential(t *testing.T) {
	env := newConsoleReadEnv(t)
	ctx := context.Background()
	version := consoleVersion(t, env, "air", k8s.KindDeployment, "prod", "api", "viewer")
	env.store.clearAudits()

	if _, err := env.clustersClient().RestartWorkload(ctx, withAuth(&pb.RestartWorkloadRequest{
		Target: &pb.KubernetesWriteRequestBase{
			ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: version,
		},
		Kind: "Deployment",
	}, "viewer")); err == nil {
		t.Fatal("expected a denial")
	}

	for _, entry := range env.store.auditEntries() {
		text := entry.Error
		for _, value := range entry.Metadata {
			text += " " + value
		}
		for _, secret := range []string{"MARKER-air-token", "MARKER-tiger-token", "kubeconfig", "BEGIN CERTIFICATE", ".kubeconfig"} {
			if strings.Contains(text, secret) {
				t.Errorf("denial audit leaked %q: %s", secret, text)
			}
		}
	}
}
