package connectapi

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/orvice/neo-line/internal/k8s"
	"github.com/orvice/neo-line/internal/store"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
)

// The R1 regression tests.
//
// Three residual defects in the B5 fix, all about who and what a denial row names:
//
//  1. The auth interceptor only recorded the session on the allowed path, so a
//     refused call produced an audit row with an empty ActorID and ActorEmail —
//     exactly the "who tried this" question the row exists to answer.
//  2. interceptedBeforeHandler treated every PermissionDenied as its own, so an
//     authorised caller naming an unknown cluster got two rows: one from the domain
//     service and one from the interceptor.
//  3. UpdateIngress and GetPodLogs do not carry a kind (and the log call names its
//     target pod_name), so their denial rows had an empty resource_kind or
//     resource_name.

// onlyKubernetesAuditRow returns the single Kubernetes audit row, failing when there
// is not exactly one.
func onlyKubernetesAuditRow(t *testing.T, env *consoleK8sEnv) k8sRow {
	t.Helper()
	var rows []k8sRow
	for _, entry := range env.store.auditEntries() {
		if entry.ResourceType == k8s.ResourceTypeCluster {
			rows = append(rows, k8sRow{entry: entry})
		}
	}
	if len(rows) != 1 {
		t.Fatalf("kubernetes audit rows = %d, want exactly 1", len(rows))
	}
	return rows[0]
}

// k8sRow wraps a stored audit row for readable assertions.
type k8sRow struct {
	entry store.AuditLog
}

// TestViewerDenialRecordsTheRealActor is the first R1 defect.
//
// A k8s_viewer attempting a write is refused before the handler runs. The row must
// name the person, not an anonymous denial: without ActorID/ActorEmail an operator
// cannot tell who tried to mutate the cluster.
func TestViewerDenialRecordsTheRealActor(t *testing.T) {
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

	row := onlyKubernetesAuditRow(t, env)
	// The actor is the viewer session, not empty.
	if row.entry.ActorID == "" {
		t.Error("ActorID is empty; a denial must name who attempted it")
	}
	if row.entry.ActorID != "u-viewer" {
		t.Errorf("ActorID = %q, want the viewer session id u-viewer", row.entry.ActorID)
	}
	if row.entry.ActorEmail != "viewer@example.com" {
		t.Errorf("ActorEmail = %q, want viewer@example.com", row.entry.ActorEmail)
	}
	// The permission the caller actually held is recorded, which is what explains
	// why the write was refused.
	if got := row.entry.Metadata[k8s.MetadataPermission]; got != string(k8s.PermissionRead) {
		t.Errorf("permission = %q, want read (the viewer's level)", got)
	}
	if row.entry.Source != k8s.SourceAPI {
		t.Errorf("source = %q, want api", row.entry.Source)
	}
	if row.entry.Success {
		t.Error("a denial must be recorded as a failure")
	}
	if row.entry.Metadata[k8s.MetadataResult] != "rejected" {
		t.Errorf("result = %q, want rejected", row.entry.Metadata[k8s.MetadataResult])
	}
	if got := row.entry.Metadata[k8s.MetadataResourceKind]; got != "Deployment" {
		t.Errorf("resource_kind = %q, want Deployment", got)
	}
	if got := row.entry.Metadata[k8s.MetadataResourceName]; got != "api" {
		t.Errorf("resource_name = %q, want api", got)
	}
	if got := row.entry.Metadata[k8s.MetadataClusterID]; got != "air" {
		t.Errorf("cluster_id = %q, want air", got)
	}
}

// TestViewerDeniedUpdateIngressRecordsKind is the third R1 defect for UpdateIngress.
//
// UpdateIngressRequest has no kind field, so without a procedure default the denial
// row would carry an empty resource_kind.
func TestViewerDeniedUpdateIngressRecordsKind(t *testing.T) {
	env := newConsoleReadEnv(t)
	ctx := context.Background()
	version := consoleVersion(t, env, "air", k8s.KindIngress, "prod", "api", "viewer")
	env.store.clearAudits()

	_, err := env.clustersClient().UpdateIngress(ctx, withAuth(&pb.UpdateIngressRequest{
		Target: &pb.KubernetesWriteRequestBase{
			ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: version,
		},
		Route: &pb.KubernetesIngressRoute{Rules: []*pb.KubernetesIngressRule{{
			Host: "air.example.test",
			Paths: []*pb.KubernetesIngressPath{{
				Path: "/x", PathType: "Prefix",
				Backend: &pb.KubernetesIngressBackend{ServiceName: "api", ServicePort: 80},
			}},
		}}},
	}, "viewer"))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer ingress write: %v, want permission denied", err)
	}

	row := onlyKubernetesAuditRow(t, env)
	if got := row.entry.Metadata[k8s.MetadataResourceKind]; got != "Ingress" {
		t.Errorf("resource_kind = %q, want Ingress; UpdateIngressRequest carries no kind", got)
	}
	if got := row.entry.Metadata[k8s.MetadataResourceName]; got != "api" {
		t.Errorf("resource_name = %q, want api", got)
	}
	if row.entry.ActorEmail != "viewer@example.com" {
		t.Errorf("ActorEmail = %q, want the viewer session", row.entry.ActorEmail)
	}
	if row.entry.Action != k8s.OperationUpdateIngress {
		t.Errorf("action = %q", row.entry.Action)
	}
}

// TestRoleWithoutK8sPermissionDeniedGetPodLogsRecordsPod is the third R1 defect for
// GetPodLogs, which names its target pod_name rather than name.
func TestRoleWithoutK8sPermissionDeniedGetPodLogsRecordsPod(t *testing.T) {
	env := newConsoleReadEnv(t)
	env.store.clearAudits()

	// An IP rotation role has no Kubernetes permission at all.
	_, err := env.clustersClient().GetPodLogs(context.Background(), withAuth(&pb.GetPodLogsRequest{
		ClusterId: "air", Namespace: "prod", PodName: "api-0", Container: "app",
	}, "iploop"))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("unprivileged log read: %v, want permission denied", err)
	}

	row := onlyKubernetesAuditRow(t, env)
	if got := row.entry.Metadata[k8s.MetadataResourceKind]; got != "Pod" {
		t.Errorf("resource_kind = %q, want Pod; GetPodLogsRequest carries no kind", got)
	}
	if got := row.entry.Metadata[k8s.MetadataResourceName]; got != "api-0" {
		t.Errorf("resource_name = %q, want api-0; the pod is named pod_name, not name", got)
	}
	if row.entry.ActorEmail != "ip@example.com" {
		t.Errorf("ActorEmail = %q, want the iploop session", row.entry.ActorEmail)
	}
	if got := row.entry.Metadata[k8s.MetadataPermission]; got != string(k8s.PermissionNone) {
		t.Errorf("permission = %q, want none", got)
	}
}

// TestDomainDenialWritesExactlyOneRow is the second R1 defect.
//
// An authorised caller naming an unknown cluster is refused by the domain service,
// which writes its own row. The interceptor must not add a second: that was the
// double-row regression, caused by treating every PermissionDenied as its own
// interception.
func TestDomainDenialWritesExactlyOneRow(t *testing.T) {
	env := newConsoleReadEnv(t)
	env.store.clearAudits()

	_, err := env.clustersClient().ListResources(context.Background(), withAuth(&pb.ListResourcesRequest{
		ClusterId: "unknown", Kind: "Pod", Namespace: "prod",
	}, "admin"))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("unknown cluster: %v, want permission denied", err)
	}

	// Exactly one row, written by the domain service.
	row := onlyKubernetesAuditRow(t, env)
	if row.entry.Action != k8s.OperationListResources {
		t.Errorf("action = %q, want the domain operation", row.entry.Action)
	}
	if row.entry.Success {
		t.Error("the domain denial must be recorded as a failure")
	}
	if got := row.entry.Metadata[k8s.MetadataClusterID]; got != "unknown" {
		t.Errorf("cluster_id = %q, want unknown", got)
	}
	if row.entry.ActorEmail != "admin@example.com" {
		t.Errorf("ActorEmail = %q, want the admin session", row.entry.ActorEmail)
	}
}

// TestDomainDenialForDisabledClusterWritesOneRow proves the same for a disabled
// cluster, which reaches the same domain path.
func TestDomainDenialForDisabledClusterWritesOneRow(t *testing.T) {
	env := newConsoleReadEnv(t)
	env.store.clearAudits()

	_, err := env.clustersClient().GetResource(context.Background(), withAuth(&pb.GetResourceRequest{
		ClusterId: "disabled-cluster", Kind: "Pod", Namespace: "prod", Name: "api-0",
	}, "admin"))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("disabled cluster: %v, want permission denied", err)
	}

	row := onlyKubernetesAuditRow(t, env)
	if row.entry.Success {
		t.Error("the domain denial must be recorded as a failure")
	}
	if row.entry.ActorEmail != "admin@example.com" {
		t.Errorf("ActorEmail = %q, want the admin session", row.entry.ActorEmail)
	}
}

// TestSuccessfulCallWritesOneRow proves the handler path still writes exactly one
// row after the holder changes, so the fix did not regress the success case.
func TestSuccessfulCallWritesOneRow(t *testing.T) {
	env := newConsoleReadEnv(t)
	env.store.clearAudits()

	if _, err := env.clustersClient().ListResources(context.Background(), withAuth(&pb.ListResourcesRequest{
		ClusterId: "air", Kind: "Pod", Namespace: "prod",
	}, "operator")); err != nil {
		t.Fatalf("list: %v", err)
	}

	row := onlyKubernetesAuditRow(t, env)
	if !row.entry.Success {
		t.Error("a successful call must be recorded as a success")
	}
	if row.entry.ActorEmail != "op@example.com" {
		t.Errorf("ActorEmail = %q, want the operator session", row.entry.ActorEmail)
	}
}

// TestInterceptedBeforeHandlerUsesTheHandlerFlag pins the mechanism directly, so a
// future change cannot silently go back to guessing from the error code.
func TestInterceptedBeforeHandlerUsesTheHandlerFlag(t *testing.T) {
	denied := connect.NewError(connect.CodePermissionDenied, nil)

	// The handler did not run: the interceptor owns the row.
	if !interceptedBeforeHandler(denied, &sessionHolder{}) {
		t.Error("a denial with the handler unreached must be attributed to the interceptor")
	}
	// The handler ran: the domain service wrote its own row.
	if interceptedBeforeHandler(denied, &sessionHolder{handlerReached: true}) {
		t.Error("a denial after the handler ran must not be double-recorded")
	}
	// A success never needs a denial row.
	if interceptedBeforeHandler(nil, &sessionHolder{}) {
		t.Error("a nil error is not an interception")
	}
	// A 401 keeps the generic outer row, regardless of the flag.
	unauthenticated := connect.NewError(connect.CodeUnauthenticated, nil)
	if interceptedBeforeHandler(unauthenticated, &sessionHolder{}) {
		t.Error("a 401 must fall through to the generic row")
	}
}
