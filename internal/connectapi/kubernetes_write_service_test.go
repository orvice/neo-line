package connectapi

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/orvice/neo-line/internal/k8s"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
)

// The console write contract tests. They run through the Connect handlers so the
// translation layer, the interceptor's write-permission gate and the shared audit
// path are all covered.

// consoleVersion reads a resource's version through the RPC.
func consoleVersion(t *testing.T, env *consoleK8sEnv, clusterID string, kind k8s.Kind, namespace, name, token string) string {
	t.Helper()
	res, err := env.clustersClient().GetResource(context.Background(), withAuth(&pb.GetResourceRequest{
		ClusterId: clusterID, Kind: string(kind), Namespace: namespace, Name: name,
	}, token))
	if err != nil {
		t.Fatalf("read %s/%s: %v", kind, name, err)
	}
	version := res.Msg.GetResource().GetSummary().GetResourceVersion()
	if version == "" {
		t.Fatalf("%s/%s has no resource_version", kind, name)
	}
	return version
}

// TestConsoleUpdateWorkloadImage proves the image update works through the RPC and
// reports the acceptance plus the read-back state.
func TestConsoleUpdateWorkloadImage(t *testing.T) {
	env := newConsoleReadEnv(t)
	ctx := context.Background()
	version := consoleVersion(t, env, "air", k8s.KindDeployment, "prod", "api", "operator")

	res, err := env.clustersClient().UpdateWorkloadImage(ctx, withAuth(&pb.UpdateWorkloadImageRequest{
		Target: &pb.KubernetesWriteRequestBase{
			ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: version,
		},
		Kind: "Deployment", ContainerName: "app", Image: "air-image:v2",
	}, "operator"))
	if err != nil {
		t.Fatalf("update image: %v", err)
	}
	outcome := res.Msg.GetOutcome()
	if !outcome.GetAccepted() {
		t.Error("the outcome must be accepted")
	}
	if outcome.GetResourceVersion() == version {
		t.Error("the resource_version must change")
	}
	// The two halves of the contract must both be present.
	if outcome.GetObject() == nil {
		t.Error("the read-back object is missing")
	}
	if outcome.GetRollout() == nil {
		t.Error("the rollout block is missing")
	}
	if outcome.GetTrafficVerified() {
		t.Error("traffic_verified must always be false")
	}
	if !strings.Contains(outcome.GetNote(), "traffic") {
		t.Errorf("the note must state the accepted-versus-observed distinction, got %q", outcome.GetNote())
	}
	// The change set must describe the image move.
	if len(res.Msg.GetChanges()) != 1 {
		t.Fatalf("changes = %+v", res.Msg.GetChanges())
	}
	change := res.Msg.GetChanges()[0]
	if change.GetBefore() != "air-image:v1" || change.GetAfter() != "air-image:v2" {
		t.Errorf("change = %+v", change)
	}
}

// TestConsoleScaleWorkload proves scaling works and DaemonSet is refused with the
// right code.
func TestConsoleScaleWorkload(t *testing.T) {
	env := newConsoleReadEnv(t)
	ctx := context.Background()

	version := consoleVersion(t, env, "tiger", k8s.KindDeployment, "prod", "api", "operator")
	res, err := env.clustersClient().ScaleWorkload(ctx, withAuth(&pb.ScaleWorkloadRequest{
		Target: &pb.KubernetesWriteRequestBase{
			ClusterId: "tiger", Namespace: "prod", Name: "api", ResourceVersion: version,
		},
		Kind: "Deployment", Replicas: 7,
	}, "operator"))
	if err != nil {
		t.Fatalf("scale: %v", err)
	}
	if res.Msg.GetOutcome().GetRollout().GetDesiredReplicas() != 7 {
		t.Errorf("read-back desired replicas = %d, want 7", res.Msg.GetOutcome().GetRollout().GetDesiredReplicas())
	}

	// A DaemonSet scale is a parameter error, not a server error.
	dsVersion := consoleVersion(t, env, "air", k8s.KindDaemonSet, "prod", "api", "operator")
	_, err = env.clustersClient().ScaleWorkload(ctx, withAuth(&pb.ScaleWorkloadRequest{
		Target: &pb.KubernetesWriteRequestBase{
			ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: dsVersion,
		},
		Kind: "DaemonSet", Replicas: 3,
	}, "operator"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("daemonset scale: %v, want invalid argument", err)
	}
}

// TestConsoleRestartWorkload proves the restart works through the RPC.
func TestConsoleRestartWorkload(t *testing.T) {
	env := newConsoleReadEnv(t)
	ctx := context.Background()
	version := consoleVersion(t, env, "air", k8s.KindStatefulSet, "prod", "api", "operator")

	res, err := env.clustersClient().RestartWorkload(ctx, withAuth(&pb.RestartWorkloadRequest{
		Target: &pb.KubernetesWriteRequestBase{
			ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: version,
		},
		Kind: "StatefulSet",
	}, "operator"))
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	if len(res.Msg.GetChanges()) != 1 {
		t.Fatalf("changes = %+v", res.Msg.GetChanges())
	}
	if !strings.Contains(res.Msg.GetChanges()[0].GetField(), "restartedAt") {
		t.Errorf("field = %q", res.Msg.GetChanges()[0].GetField())
	}
}

// TestConsoleUpdateIngress proves the route replacement works and reports the
// stored routing.
func TestConsoleUpdateIngress(t *testing.T) {
	env := newConsoleReadEnv(t)
	ctx := context.Background()
	version := consoleVersion(t, env, "air", k8s.KindIngress, "prod", "api", "operator")

	res, err := env.clustersClient().UpdateIngress(ctx, withAuth(&pb.UpdateIngressRequest{
		Target: &pb.KubernetesWriteRequestBase{
			ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: version,
		},
		Route: &pb.KubernetesIngressRoute{
			Rules: []*pb.KubernetesIngressRule{{
				Host: "air.example.test",
				Paths: []*pb.KubernetesIngressPath{{
					Path: "/v2", PathType: "Prefix",
					Backend: &pb.KubernetesIngressBackend{ServiceName: "api-v2", ServicePort: 8080},
				}},
			}},
			Tls: []*pb.KubernetesIngressTLS{{Hosts: []string{"air.example.test"}, SecretName: "air-tls-secret"}},
		},
	}, "operator"))
	if err != nil {
		t.Fatalf("update ingress: %v", err)
	}
	outcome := res.Msg.GetOutcome()
	if !outcome.GetAccepted() {
		t.Error("the outcome must be accepted")
	}
	// An Ingress has no rollout, and the response must not invent one.
	if outcome.GetRollout() != nil {
		t.Errorf("an ingress outcome must not carry a rollout block: %+v", outcome.GetRollout())
	}
	stored := outcome.GetObject().GetIngress()
	if stored == nil || len(stored.GetRules()) == 0 {
		t.Fatalf("the read-back has no ingress detail")
	}
	path := stored.GetRules()[0].GetPaths()[0]
	if path.GetPath() != "/v2" || path.GetBackend().GetServiceName() != "api-v2" {
		t.Errorf("stored path = %+v", path)
	}
	// The ingress class must have been preserved.
	if stored.GetIngressClassName() != "air-nginx" {
		t.Errorf("ingressClassName = %q, want it preserved", stored.GetIngressClassName())
	}
}

// TestConsoleWriteConflict proves a stale version maps to Aborted and names the
// current version.
func TestConsoleWriteConflict(t *testing.T) {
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

	_, err := env.clustersClient().UpdateWorkloadImage(ctx, withAuth(&pb.UpdateWorkloadImageRequest{
		Target: &pb.KubernetesWriteRequestBase{
			ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: stale,
		},
		Kind: "Deployment", ContainerName: "app", Image: "air-image:v3",
	}, "operator"))
	if connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("stale write: %v, want aborted", err)
	}
	if !strings.Contains(err.Error(), "resource_version") {
		t.Errorf("the conflict must mention resource_version: %v", err)
	}
}

// TestConsoleWriteRequiresResourceVersion proves an omitted version is rejected
// with a clear message.
func TestConsoleWriteRequiresResourceVersion(t *testing.T) {
	env := newConsoleReadEnv(t)
	_, err := env.clustersClient().UpdateWorkloadImage(context.Background(), withAuth(&pb.UpdateWorkloadImageRequest{
		Target: &pb.KubernetesWriteRequestBase{ClusterId: "air", Namespace: "prod", Name: "api"},
		Kind:   "Deployment", ContainerName: "app", Image: "x:v1",
	}, "operator"))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("no version: %v, want invalid argument", err)
	}
	if !strings.Contains(err.Error(), "resource_version") {
		t.Errorf("the error must name resource_version: %v", err)
	}
}
