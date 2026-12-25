package connectapi

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/orvice/neo-line/internal/k8s"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
)

// The remaining console write tests: authorization, audit and the response
// contract.

// TestConsoleWriteRequiresWriteRole proves a k8s_viewer cannot write, on every write
// RPC.
func TestConsoleWriteRequiresWriteRole(t *testing.T) {
	env := newConsoleReadEnv(t)
	ctx := context.Background()
	version := consoleVersion(t, env, "air", k8s.KindDeployment, "prod", "api", "viewer")

	calls := []struct {
		name string
		run  func() error
	}{
		{
			name: "update image",
			run: func() error {
				_, err := env.clustersClient().UpdateWorkloadImage(ctx, withAuth(&pb.UpdateWorkloadImageRequest{
					Target: &pb.KubernetesWriteRequestBase{ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: version},
					Kind:   "Deployment", ContainerName: "app", Image: "x:v1",
				}, "viewer"))
				return err
			},
		},
		{
			name: "scale",
			run: func() error {
				_, err := env.clustersClient().ScaleWorkload(ctx, withAuth(&pb.ScaleWorkloadRequest{
					Target: &pb.KubernetesWriteRequestBase{ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: version},
					Kind:   "Deployment", Replicas: 2,
				}, "viewer"))
				return err
			},
		},
		{
			name: "restart",
			run: func() error {
				_, err := env.clustersClient().RestartWorkload(ctx, withAuth(&pb.RestartWorkloadRequest{
					Target: &pb.KubernetesWriteRequestBase{ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: version},
					Kind:   "Deployment",
				}, "viewer"))
				return err
			},
		},
		{
			name: "update ingress",
			run: func() error {
				_, err := env.clustersClient().UpdateIngress(ctx, withAuth(&pb.UpdateIngressRequest{
					Target: &pb.KubernetesWriteRequestBase{ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: version},
					Route: &pb.KubernetesIngressRoute{Rules: []*pb.KubernetesIngressRule{{
						Host: "air.example.test",
						Paths: []*pb.KubernetesIngressPath{{
							Path: "/x", PathType: "Prefix",
							Backend: &pb.KubernetesIngressBackend{ServiceName: "api", ServicePort: 80},
						}},
					}}},
				}, "viewer"))
				return err
			},
		},
	}
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			if err := c.run(); connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatalf("%s as viewer: %v, want permission denied", c.name, err)
			}
		})
	}
}

// TestConsoleWritesAreAudited proves each write records one audit row with the API
// source and before/after values.
func TestConsoleWritesAreAudited(t *testing.T) {
	env := newConsoleReadEnv(t)
	ctx := context.Background()
	version := consoleVersion(t, env, "air", k8s.KindDeployment, "prod", "api", "operator")

	if _, err := env.clustersClient().UpdateWorkloadImage(ctx, withAuth(&pb.UpdateWorkloadImageRequest{
		Target: &pb.KubernetesWriteRequestBase{ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: version},
		Kind:   "Deployment", ContainerName: "app", Image: "air-image:v2",
	}, "operator")); err != nil {
		t.Fatalf("update: %v", err)
	}

	var found bool
	for _, entry := range env.store.auditEntries() {
		if entry.Action != k8s.OperationUpdateWorkloadImage || !entry.Success {
			continue
		}
		found = true
		if entry.Source != k8s.SourceAPI {
			t.Errorf("source = %q", entry.Source)
		}
		if entry.ActorEmail != "op@example.com" {
			t.Errorf("actor = %q, want the operator session email", entry.ActorEmail)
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
		t.Fatal("no update_workload_image audit row")
	}
}

// TestConsoleWritePermissionMapping proves the write procedures require write, so a
// viewer is gated at the interceptor.
func TestConsoleWritePermissionMapping(t *testing.T) {
	for _, procedure := range []string{
		"/neoline.v1.KubernetesService/UpdateWorkloadImage",
		"/neoline.v1.KubernetesService/ScaleWorkload",
		"/neoline.v1.KubernetesService/RestartWorkload",
		"/neoline.v1.KubernetesService/UpdateIngress",
	} {
		permission, ok := kubernetesPermission(procedure)
		if !ok {
			t.Fatalf("%s is not recognised", procedure)
		}
		if permission != k8s.PermissionWrite {
			t.Errorf("%s requires %q, want write", procedure, permission)
		}
	}
}

// TestConsoleWriteResponseCarriesNoCredential proves a write response never carries
// a credential or kubeconfig path.
func TestConsoleWriteResponseCarriesNoCredential(t *testing.T) {
	env := newConsoleReadEnv(t)
	ctx := context.Background()
	version := consoleVersion(t, env, "air", k8s.KindDeployment, "prod", "api", "operator")

	res, err := env.clustersClient().UpdateWorkloadImage(ctx, withAuth(&pb.UpdateWorkloadImageRequest{
		Target: &pb.KubernetesWriteRequestBase{ClusterId: "air", Namespace: "prod", Name: "api", ResourceVersion: version},
		Kind:   "Deployment", ContainerName: "app", Image: "air-image:v2",
	}, "operator"))
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	text := res.Msg.String()
	for _, secret := range []string{"MARKER-air-token", "MARKER-tiger-token", "kubeconfig", "BEGIN CERTIFICATE", ".kubeconfig"} {
		if strings.Contains(text, secret) {
			t.Errorf("the write response leaked %q", secret)
		}
	}
}
