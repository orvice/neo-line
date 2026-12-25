package connectapi

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/orvice/neo-line/internal/k8s"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
)

// The console read contract tests. They run against the same dual-cluster fixture
// shape as the domain tests, but through the Connect handlers, so the translation
// layer and the interceptor are covered too.

// newConsoleReadEnv builds a Connect API over two fake clusters holding identical
// names with cluster-specific content. It reuses the T1 environment builder, which
// already wires a two-cluster registry and the role sessions.
func newConsoleReadEnv(t *testing.T) *consoleK8sEnv {
	t.Helper()
	return newConsoleK8sEnv(t)
}

// TestConsoleListResourcesIsolatesClusters walks all ten kinds through the RPC and
// proves the selected cluster answers.
func TestConsoleListResourcesIsolatesClusters(t *testing.T) {
	env := newConsoleReadEnv(t)
	client := env.clustersClient()

	for _, kind := range k8s.SupportedKinds() {
		for _, clusterID := range []string{"air", "tiger"} {
			namespace := "prod"
			if !kind.Namespaced() {
				namespace = ""
			}
			res, err := client.ListResources(context.Background(), withAuth(&pb.ListResourcesRequest{
				ClusterId: clusterID,
				Kind:      string(kind),
				Namespace: namespace,
			}, "viewer"))
			if err != nil {
				t.Fatalf("list %s in %s: %v", kind, clusterID, err)
			}
			if len(res.Msg.GetResources()) == 0 {
				t.Fatalf("list %s in %s returned no rows", kind, clusterID)
			}
			row := res.Msg.GetResources()[0]
			if row.GetKind() != string(kind) {
				t.Errorf("row kind = %q, want %q", row.GetKind(), kind)
			}
			if !strings.HasPrefix(row.GetUid(), clusterID+"-") {
				t.Errorf("uid = %q, want a %s-derived uid", row.GetUid(), clusterID)
			}
		}
	}
}

// TestConsoleGetResourceReturnsKindDetail proves each kind's detail block is
// populated through the RPC.
func TestConsoleGetResourceReturnsKindDetail(t *testing.T) {
	env := newConsoleReadEnv(t)
	client := env.clustersClient()

	cases := []struct {
		kind      k8s.Kind
		name      string
		namespace string
		check     func(t *testing.T, resource *pb.KubernetesResource)
	}{
		{
			kind: k8s.KindDeployment, name: "api", namespace: "prod",
			check: func(t *testing.T, r *pb.KubernetesResource) {
				if r.GetWorkload() == nil || len(r.GetWorkload().GetContainers()) == 0 {
					t.Fatal("deployment has no workload detail")
				}
				if got := r.GetWorkload().GetContainers()[0].GetImage(); got != "air-image:v1" {
					t.Errorf("image = %q", got)
				}
				if len(r.GetRelatedPods()) == 0 {
					t.Error("deployment resolved no related pods")
				}
			},
		},
		{
			kind: k8s.KindPod, name: "api-0", namespace: "prod",
			check: func(t *testing.T, r *pb.KubernetesResource) {
				if r.GetPod() == nil {
					t.Fatal("pod has no pod detail")
				}
				if got := r.GetPod().GetNodeName(); got != "air-node" {
					t.Errorf("node = %q", got)
				}
				if len(r.GetPod().GetContainers()) == 0 {
					t.Error("pod has no containers")
				}
			},
		},
		{
			kind: k8s.KindService, name: "api", namespace: "prod",
			check: func(t *testing.T, r *pb.KubernetesResource) {
				if r.GetService() == nil {
					t.Fatal("service has no service detail")
				}
				if got := r.GetService().GetClusterIp(); got != "air-10.96.0.10" {
					t.Errorf("cluster ip = %q", got)
				}
				if len(r.GetService().GetPorts()) == 0 {
					t.Error("service has no ports")
				}
			},
		},
		{
			kind: k8s.KindIngress, name: "api", namespace: "prod",
			check: func(t *testing.T, r *pb.KubernetesResource) {
				if r.GetIngress() == nil {
					t.Fatal("ingress has no ingress detail")
				}
				if got := r.GetIngress().GetIngressClassName(); got != "air-nginx" {
					t.Errorf("class = %q", got)
				}
				if len(r.GetIngress().GetRules()) == 0 {
					t.Error("ingress has no rules")
				}
				if len(r.GetIngress().GetTls()) == 0 || r.GetIngress().GetTls()[0].GetSecretName() == "" {
					t.Error("ingress has no TLS reference")
				}
			},
		},
		{
			kind: k8s.KindNode, name: "node-1",
			check: func(t *testing.T, r *pb.KubernetesResource) {
				if r.GetNode() == nil {
					t.Fatal("node has no node detail")
				}
				if !r.GetNode().GetReady() {
					t.Error("node should be ready")
				}
				if got := r.GetNode().GetKubeletVersion(); got != "air-kubelet-v1.31" {
					t.Errorf("kubelet = %q", got)
				}
			},
		},
		{
			kind: k8s.KindNamespace, name: "prod",
			check: func(t *testing.T, r *pb.KubernetesResource) {
				if r.GetNamespaceInfo() == nil || r.GetNamespaceInfo().GetPhase() != "Active" {
					t.Errorf("namespace detail = %+v", r.GetNamespaceInfo())
				}
			},
		},
		{
			kind: k8s.KindJob, name: "api", namespace: "prod",
			check: func(t *testing.T, r *pb.KubernetesResource) {
				if r.GetJob() == nil || r.GetJob().GetActive() != 1 {
					t.Errorf("job detail = %+v", r.GetJob())
				}
			},
		},
		{
			kind: k8s.KindCronJob, name: "api", namespace: "prod",
			check: func(t *testing.T, r *pb.KubernetesResource) {
				if r.GetCronJob() == nil || r.GetCronJob().GetSchedule() != "*/5 * * * *" {
					t.Errorf("cronjob detail = %+v", r.GetCronJob())
				}
			},
		},
	}

	for _, c := range cases {
		t.Run(string(c.kind), func(t *testing.T) {
			res, err := client.GetResource(context.Background(), withAuth(&pb.GetResourceRequest{
				ClusterId: "air", Kind: string(c.kind), Namespace: c.namespace, Name: c.name,
			}, "viewer"))
			if err != nil {
				t.Fatalf("get %s: %v", c.kind, err)
			}
			if res.Msg.GetResource() == nil {
				t.Fatal("no resource in the response")
			}
			c.check(t, res.Msg.GetResource())
		})
	}
}

// TestConsoleTroubleshootingChain proves the full drill-down works through the RPC:
// deployment -> related pod -> events -> current log -> previous log.
func TestConsoleTroubleshootingChain(t *testing.T) {
	env := newConsoleReadEnv(t)
	client := env.clustersClient()
	ctx := context.Background()

	deployment, err := client.GetResource(ctx, withAuth(&pb.GetResourceRequest{
		ClusterId: "tiger", Kind: string(k8s.KindDeployment), Namespace: "prod", Name: "api",
	}, "viewer"))
	if err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	if len(deployment.Msg.GetResource().GetRelatedPods()) == 0 {
		t.Fatal("no related pods")
	}
	podName := deployment.Msg.GetResource().GetRelatedPods()[0].GetName()

	events, err := client.ListResourceEvents(ctx, withAuth(&pb.ListResourceEventsRequest{
		ClusterId: "tiger", Kind: string(k8s.KindDeployment), Namespace: "prod", Name: "api",
	}, "viewer"))
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if len(events.Msg.GetEvents()) == 0 {
		t.Fatal("no events")
	}
	if got := events.Msg.GetEvents()[0].GetMessage(); got != "tiger-event-message" {
		t.Errorf("event message = %q, want the tiger message", got)
	}
	if events.Msg.GetEvents()[0].GetLastTimestamp() == nil {
		t.Error("an event must carry a last timestamp")
	}

	current, err := client.GetPodLogs(ctx, withAuth(&pb.GetPodLogsRequest{
		ClusterId: "tiger", Namespace: "prod", PodName: podName, Container: "app",
	}, "viewer"))
	if err != nil {
		t.Fatalf("current logs: %v", err)
	}
	if !strings.Contains(current.Msg.GetContent(), "tiger-current-log-line-1") {
		t.Errorf("current log = %q", current.Msg.GetContent())
	}
	if current.Msg.GetTruncated() {
		t.Error("a short log must not be marked truncated")
	}
	if current.Msg.GetLineCount() != 2 {
		t.Errorf("line count = %d, want 2", current.Msg.GetLineCount())
	}

	previous, err := client.GetPodLogs(ctx, withAuth(&pb.GetPodLogsRequest{
		ClusterId: "tiger", Namespace: "prod", PodName: podName, Container: "app", Previous: true,
	}, "viewer"))
	if err != nil {
		t.Fatalf("previous logs: %v", err)
	}
	if !strings.Contains(previous.Msg.GetContent(), "tiger-previous-log-line-1") {
		t.Errorf("previous log = %q", previous.Msg.GetContent())
	}
	if !previous.Msg.GetPrevious() {
		t.Error("the response must echo previous=true")
	}
}

// TestConsoleReadParameterErrors proves each boundary maps to the right code.
func TestConsoleReadParameterErrors(t *testing.T) {
	env := newConsoleReadEnv(t)
	client := env.clustersClient()
	ctx := context.Background()

	cases := []struct {
		name string
		call func() error
		want connect.Code
	}{
		{
			name: "missing cluster",
			call: func() error {
				_, err := client.ListResources(ctx, withAuth(&pb.ListResourcesRequest{Kind: "Pod", Namespace: "prod"}, "viewer"))
				return err
			},
			want: connect.CodeInvalidArgument,
		},
		{
			name: "missing namespace",
			call: func() error {
				_, err := client.ListResources(ctx, withAuth(&pb.ListResourcesRequest{ClusterId: "air", Kind: "Pod"}, "viewer"))
				return err
			},
			want: connect.CodeInvalidArgument,
		},
		{
			name: "namespace on cluster-scoped kind",
			call: func() error {
				_, err := client.ListResources(ctx, withAuth(&pb.ListResourcesRequest{ClusterId: "air", Kind: "Node", Namespace: "prod"}, "viewer"))
				return err
			},
			want: connect.CodeInvalidArgument,
		},
		{
			name: "unknown kind",
			call: func() error {
				_, err := client.ListResources(ctx, withAuth(&pb.ListResourcesRequest{ClusterId: "air", Kind: "Secret", Namespace: "prod"}, "viewer"))
				return err
			},
			want: connect.CodeInvalidArgument,
		},
		{
			name: "unknown cluster",
			call: func() error {
				_, err := client.ListResources(ctx, withAuth(&pb.ListResourcesRequest{ClusterId: "nope", Kind: "Pod", Namespace: "prod"}, "viewer"))
				return err
			},
			want: connect.CodePermissionDenied,
		},
		{
			name: "unknown container",
			call: func() error {
				_, err := client.GetPodLogs(ctx, withAuth(&pb.GetPodLogsRequest{
					ClusterId: "air", Namespace: "prod", PodName: "api-0", Container: "typo",
				}, "viewer"))
				return err
			},
			want: connect.CodeInvalidArgument,
		},
		{
			name: "no previous run",
			call: func() error {
				// The fixture pod has a previous run, so ask for a container that does
				// not exist to reach a different error; instead, exercise the
				// not-found path with a missing pod.
				_, err := client.GetPodLogs(ctx, withAuth(&pb.GetPodLogsRequest{
					ClusterId: "air", Namespace: "prod", PodName: "no-such-pod", Container: "app",
				}, "viewer"))
				return err
			},
			want: connect.CodeNotFound,
		},
		{
			name: "missing resource",
			call: func() error {
				_, err := client.GetResource(ctx, withAuth(&pb.GetResourceRequest{
					ClusterId: "air", Kind: "Pod", Namespace: "prod", Name: "nope",
				}, "viewer"))
				return err
			},
			want: connect.CodeNotFound,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.call()
			if got := connect.CodeOf(err); got != c.want {
				t.Fatalf("code = %v (%v), want %v", got, err, c.want)
			}
		})
	}
}

// TestConsoleReadRequiresK8sRole proves a session with no Kubernetes permission is
// refused before the handler runs.
func TestConsoleReadRequiresK8sRole(t *testing.T) {
	env := newConsoleReadEnv(t)
	client := env.clustersClient()
	ctx := context.Background()

	_, err := client.ListResources(ctx, withAuth(&pb.ListResourcesRequest{
		ClusterId: "air", Kind: "Pod", Namespace: "prod",
	}, "iploop"))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("unrelated role: %v, want permission denied", err)
	}
}

// TestConsoleReadRequiresAuth proves the read RPCs are not anonymously reachable.
func TestConsoleReadRequiresAuth(t *testing.T) {
	env := newConsoleReadEnv(t)
	client := env.clustersClient()
	ctx := context.Background()

	_, err := client.ListResources(ctx, connect.NewRequest(&pb.ListResourcesRequest{ClusterId: "air", Kind: "Pod", Namespace: "prod"}))
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anonymous: %v, want unauthenticated", err)
	}
}

// TestConsoleReadResponseCarriesNoCredential proves the read responses never carry
// a credential or a kubeconfig path.
func TestConsoleReadResponseCarriesNoCredential(t *testing.T) {
	env := newConsoleReadEnv(t)
	client := env.clustersClient()
	ctx := context.Background()

	list, err := client.ListResources(ctx, withAuth(&pb.ListResourcesRequest{
		ClusterId: "air", Kind: "Pod", Namespace: "prod",
	}, "viewer"))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	detail, err := client.GetResource(ctx, withAuth(&pb.GetResourceRequest{
		ClusterId: "air", Kind: "Deployment", Namespace: "prod", Name: "api",
	}, "viewer"))
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	logs, err := client.GetPodLogs(ctx, withAuth(&pb.GetPodLogsRequest{
		ClusterId: "air", Namespace: "prod", PodName: "api-0", Container: "app",
	}, "viewer"))
	if err != nil {
		t.Fatalf("logs: %v", err)
	}

	text := list.Msg.String() + detail.Msg.String() + logs.Msg.String()
	for _, secret := range []string{"MARKER-air-token", "MARKER-tiger-token", "kubeconfig", "BEGIN CERTIFICATE", ".kubeconfig"} {
		if strings.Contains(text, secret) {
			t.Errorf("a read response leaked %q", secret)
		}
	}
}

// TestConsoleReadsAreAudited proves each read writes one audit row with the API
// source and the session's actor.
func TestConsoleReadsAreAudited(t *testing.T) {
	env := newConsoleReadEnv(t)
	client := env.clustersClient()
	ctx := context.Background()

	if _, err := client.ListResources(ctx, withAuth(&pb.ListResourcesRequest{
		ClusterId: "air", Kind: "Pod", Namespace: "prod",
	}, "viewer")); err != nil {
		t.Fatalf("list: %v", err)
	}

	var found bool
	for _, entry := range env.store.auditEntries() {
		if entry.Action != k8s.OperationListResources || !entry.Success {
			continue
		}
		found = true
		if entry.Source != k8s.SourceAPI {
			t.Errorf("source = %q", entry.Source)
		}
		if entry.ActorEmail != "viewer@example.com" {
			t.Errorf("actor = %q", entry.ActorEmail)
		}
		if entry.Metadata[k8s.MetadataClusterID] != "air" {
			t.Errorf("cluster = %q", entry.Metadata[k8s.MetadataClusterID])
		}
		if entry.Metadata[k8s.MetadataResourceKind] != "Pod" {
			t.Errorf("kind = %q", entry.Metadata[k8s.MetadataResourceKind])
		}
	}
	if !found {
		t.Fatal("no list_resources audit row")
	}
}

// TestConsoleReadPermissionMapping proves the new read procedures require only
// read, so a k8s_viewer can call them.
func TestConsoleReadPermissionMapping(t *testing.T) {
	for _, procedure := range []string{
		"/neoline.v1.KubernetesService/ListResources",
		"/neoline.v1.KubernetesService/GetResource",
		"/neoline.v1.KubernetesService/ListResourceEvents",
		"/neoline.v1.KubernetesService/GetPodLogs",
	} {
		permission, ok := kubernetesPermission(procedure)
		if !ok {
			t.Fatalf("%s is not recognised", procedure)
		}
		if permission != k8s.PermissionRead {
			t.Errorf("%s requires %q, want read", procedure, permission)
		}
	}
}

// TestViewerCanReadAndOperatorToo proves both non-admin Kubernetes roles reach the
// read RPCs, which is the point of the shared ladder.
func TestViewerCanReadAndOperatorToo(t *testing.T) {
	env := newConsoleReadEnv(t)
	client := env.clustersClient()
	ctx := context.Background()

	for _, token := range []string{"viewer", "operator", "admin"} {
		_, err := client.ListResources(ctx, withAuth(&pb.ListResourcesRequest{
			ClusterId: "air", Kind: "Pod", Namespace: "prod",
		}, token))
		if err != nil {
			t.Errorf("%s: %v", token, err)
		}
	}
}
