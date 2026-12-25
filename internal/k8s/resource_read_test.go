package k8s

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// The cross-cluster isolation tests. Both fake clusters hold the same namespace
// and the same ten resource names with different content, so every assertion here
// is also a cluster-identity check: if a request reached the wrong cluster the
// value would differ.

// readerPrincipal has read on every cluster.
func readerPrincipal() Principal {
	return Principal{Source: SourceAPI, ActorEmail: "ops@example.com", Permission: PermissionRead, AllowedClusters: []string{EveryCluster}}
}

// TestListResourcesRoutesToSelectedCluster walks all ten kinds and proves each
// list call reaches only the selected cluster.
func TestListResourcesRoutesToSelectedCluster(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)

	for _, kind := range SupportedKinds() {
		for _, clusterID := range []string{"air", "tiger"} {
			t.Run(string(kind)+"/"+clusterID, func(t *testing.T) {
				f.air.resetRequests()
				f.tiger.resetRequests()

				namespace := fixtureNamespace
				if !kind.Namespaced() {
					namespace = ""
				}
				page, err := svc.ListResources(context.Background(), readerPrincipal(), ListResourcesInput{
					ClusterID: clusterID,
					Kind:      string(kind),
					Namespace: namespace,
				})
				if err != nil {
					t.Fatalf("list %s in %s: %v", kind, clusterID, err)
				}
				if len(page.Items) == 0 {
					t.Fatalf("list %s in %s returned no rows", kind, clusterID)
				}

				selected, other := f.air, f.tiger
				if clusterID == "tiger" {
					selected, other = f.tiger, f.air
				}
				if !selected.sawPathContaining(listPath(kind, namespace)) {
					t.Errorf("%s did not receive the %s list request", clusterID, kind)
				}
				if paths := other.seenPaths(); len(paths) != 0 {
					t.Errorf("the unselected cluster received %d request(s): %v", len(paths), paths)
				}

				// The row's uid is derived from the cluster, so it proves which
				// cluster answered.
				if !strings.HasPrefix(page.Items[0].UID, clusterID+"-") {
					t.Errorf("uid = %q, want a %s-derived uid", page.Items[0].UID, clusterID)
				}
				if page.Items[0].Kind != kind {
					t.Errorf("row kind = %q, want %q", page.Items[0].Kind, kind)
				}
			})
		}
	}
}

// TestGetResourceRoutesToSelectedCluster walks all ten kinds and proves each
// detail read reaches only the selected cluster.
func TestGetResourceRoutesToSelectedCluster(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)

	for _, kind := range SupportedKinds() {
		for _, clusterID := range []string{"air", "tiger"} {
			t.Run(string(kind)+"/"+clusterID, func(t *testing.T) {
				f.air.resetRequests()
				f.tiger.resetRequests()

				name := fixtureApp
				namespace := fixtureNamespace
				if kind == KindNamespace {
					name, namespace = fixtureNamespace, ""
				}
				if kind == KindNode {
					name, namespace = "node-1", ""
				}
				if kind == KindPod {
					name = "api-0"
				}

				resource, err := svc.GetResource(context.Background(), readerPrincipal(), GetResourceInput{
					ClusterID: clusterID,
					Kind:      string(kind),
					Namespace: namespace,
					Name:      name,
				})
				if err != nil {
					t.Fatalf("get %s/%s in %s: %v", kind, name, clusterID, err)
				}
				if resource.Summary.Kind != kind {
					t.Errorf("kind = %q, want %q", resource.Summary.Kind, kind)
				}
				if !strings.HasPrefix(resource.Summary.UID, clusterID+"-") {
					t.Errorf("uid = %q, want a %s-derived uid", resource.Summary.UID, clusterID)
				}

				selected, other := f.air, f.tiger
				if clusterID == "tiger" {
					selected, other = f.tiger, f.air
				}
				if !selected.sawPathContaining(objectPath(kind, namespace, name)) {
					t.Errorf("%s did not receive the %s detail request", clusterID, kind)
				}
				if paths := other.seenPaths(); len(paths) != 0 {
					t.Errorf("the unselected cluster received %d request(s): %v", len(paths), paths)
				}
			})
		}
	}
}

// TestWorkloadDetailCarriesClusterSpecificImage proves a workload detail's image
// names the cluster that answered, so a mix-up is visible in the data itself and
// not only in the request log.
func TestWorkloadDetailCarriesClusterSpecificImage(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)

	for _, kind := range []Kind{KindDeployment, KindStatefulSet, KindDaemonSet, KindJob, KindCronJob} {
		for _, clusterID := range []string{"air", "tiger"} {
			resource, err := svc.GetResource(context.Background(), readerPrincipal(), GetResourceInput{
				ClusterID: clusterID,
				Kind:      string(kind),
				Namespace: fixtureNamespace,
				Name:      fixtureApp,
			})
			if err != nil {
				t.Fatalf("%s in %s: %v", kind, clusterID, err)
			}
			if resource.Workload == nil {
				t.Fatalf("%s in %s has no workload detail", kind, clusterID)
			}
			if len(resource.Workload.Containers) == 0 {
				t.Fatalf("%s in %s has no containers", kind, clusterID)
			}
			wantImage := clusterID + "-image:v1"
			if got := resource.Workload.Containers[0].Image; got != wantImage {
				t.Errorf("%s in %s image = %q, want %q", kind, clusterID, got, wantImage)
			}
		}
	}
}

// TestWorkloadToPodToEventsToLogsChain is the troubleshooting chain test: from a
// Deployment, find its pods, read an event for it, and read both the current and
// the previous log of a container in that pod — all within one cluster.
func TestWorkloadToPodToEventsToLogsChain(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	for _, clusterID := range []string{"air", "tiger"} {
		t.Run(clusterID, func(t *testing.T) {
			// 1. Workload detail resolves related pods.
			deployment, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
				ClusterID: clusterID, Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
			})
			if err != nil {
				t.Fatalf("get deployment: %v", err)
			}
			if len(deployment.RelatedPods) == 0 {
				t.Fatal("the deployment resolved no related pods")
			}
			podName := deployment.RelatedPods[0].Name
			if !strings.HasPrefix(deployment.RelatedPods[0].UID, clusterID+"-") {
				t.Errorf("related pod uid = %q, want a %s-derived uid", deployment.RelatedPods[0].UID, clusterID)
			}

			// 2. The pod's own detail resolves too, and names its owner.
			pod, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
				ClusterID: clusterID, Kind: string(KindPod), Namespace: fixtureNamespace, Name: podName,
			})
			if err != nil {
				t.Fatalf("get pod: %v", err)
			}
			if pod.Pod == nil || len(pod.Pod.Containers) == 0 {
				t.Fatal("the pod detail has no containers")
			}
			if pod.Pod.OwnerKind != "ReplicaSet" {
				t.Errorf("pod owner kind = %q, want ReplicaSet", pod.Pod.OwnerKind)
			}

			// 3. Events for the deployment, matched by involved object.
			events, err := svc.ListResourceEvents(ctx, readerPrincipal(), ListEventsInput{
				ClusterID: clusterID, Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
			})
			if err != nil {
				t.Fatalf("list events: %v", err)
			}
			if len(events.Items) == 0 {
				t.Fatal("no events were associated with the deployment")
			}
			if got := events.Items[0].Message; got != clusterID+"-event-message" {
				t.Errorf("event message = %q, want the %s message", got, clusterID)
			}
			if events.Items[0].InvolvedKind != "Deployment" || events.Items[0].InvolvedName != fixtureApp {
				t.Errorf("event involved object = %+v", events.Items[0])
			}

			// 4. Current log of the pod's container.
			containerName := pod.Pod.Containers[0].Name
			current, err := svc.GetPodLogs(ctx, readerPrincipal(), PodLogsInput{
				ClusterID: clusterID, Namespace: fixtureNamespace, PodName: podName, Container: containerName,
			})
			if err != nil {
				t.Fatalf("current logs: %v", err)
			}
			if !strings.Contains(current.Content, clusterID+"-current-log-line-1") {
				t.Errorf("current log = %q, want the %s current log", current.Content, clusterID)
			}
			if current.Previous {
				t.Error("current log must not be marked previous")
			}

			// 5. Previous run of the same container.
			previous, err := svc.GetPodLogs(ctx, readerPrincipal(), PodLogsInput{
				ClusterID: clusterID, Namespace: fixtureNamespace, PodName: podName, Container: containerName, Previous: true,
			})
			if err != nil {
				t.Fatalf("previous logs: %v", err)
			}
			if !strings.Contains(previous.Content, clusterID+"-previous-log-line-1") {
				t.Errorf("previous log = %q, want the %s previous log", previous.Content, clusterID)
			}
			if !previous.Previous {
				t.Error("previous log must be marked previous")
			}
			if strings.Contains(previous.Content, "current-log") {
				t.Error("the previous log must not contain current-run lines")
			}
		})
	}
}

// TestPodLogsPreviousRunRequiresATermination proves a container that never
// restarted produces a precise error instead of an empty log that looks quiet.
func TestPodLogsPreviousRunRequiresATermination(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)

	// Replace the pod's status so the container has never restarted.
	freshPod := podWithoutPreviousRun("air")
	f.air.addObject(objectPath(KindPod, fixtureNamespace, "api-0"), freshPod)
	f.air.addObject(listPath(KindPod, fixtureNamespace), listEnvelope("Pod", "v1", []any{freshPod}))

	_, err := svc.GetPodLogs(context.Background(), readerPrincipal(), PodLogsInput{
		ClusterID: "air", Namespace: fixtureNamespace, PodName: "api-0", Container: "app", Previous: true,
	})
	if !errors.Is(err, ErrPodLogsUnavailable) {
		t.Fatalf("previous logs: %v, want ErrPodLogsUnavailable", err)
	}
	if !strings.Contains(err.Error(), "has not restarted") {
		t.Errorf("error = %q, want it to explain the missing previous run", err)
	}
}

// TestPodLogsUnknownContainerNamesTheContainer proves a typo is reported precisely.
func TestPodLogsUnknownContainerNamesTheContainer(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)

	_, err := svc.GetPodLogs(context.Background(), readerPrincipal(), PodLogsInput{
		ClusterID: "air", Namespace: fixtureNamespace, PodName: "api-0", Container: "typo",
	})
	if !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("unknown container: %v, want ErrContainerNotFound", err)
	}
	if !strings.Contains(err.Error(), "typo") || !strings.Contains(err.Error(), "app") {
		t.Errorf("error = %q, want it to name the requested container and list the available ones", err)
	}
}

// TestEventsMatchOnlyTheRequestedObject proves the event filter does not return
// events for a different resource that happens to share a namespace.
func TestEventsMatchOnlyTheRequestedObject(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)

	// Ask for events of a resource the fixture has no events for.
	page, err := svc.ListResourceEvents(context.Background(), readerPrincipal(), ListEventsInput{
		ClusterID: "air", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: "some-other-deployment",
	})
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("events for an unrelated object = %+v, want none", page.Items)
	}

	// A UID that does not match the involved object excludes the event too.
	page, err = svc.ListResourceEvents(context.Background(), readerPrincipal(), ListEventsInput{
		ClusterID: "air", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp, UID: "some-other-uid",
	})
	if err != nil {
		t.Fatalf("list events with uid: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("events with a non-matching uid = %+v, want none", page.Items)
	}
}

// TestClusterScopedEventsSearchAllNamespaces proves a Node's events are found
// even though the object itself has no namespace.
func TestClusterScopedEventsSearchAllNamespaces(t *testing.T) {
	f := newDualClusterFixture(t)

	// A node event lives in a namespace, but the Node object is cluster-scoped.
	nodeEvent := eventFor("air", "", "Node", "node-1", "NodeReady", "air-node-event")
	f.air.addObject("/api/v1/events", listEnvelope("Event", "v1", []any{nodeEvent}))

	svc := NewService(f.reg)
	page, err := svc.ListResourceEvents(context.Background(), readerPrincipal(), ListEventsInput{
		ClusterID: "air", Kind: string(KindNode), Name: "node-1",
	})
	if err != nil {
		t.Fatalf("list node events: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Reason != "NodeReady" {
		t.Fatalf("node events = %+v, want the single NodeReady event", page.Items)
	}
	// The cluster-wide events path must have been used, not a namespaced one.
	if !f.air.sawPathContaining("/api/v1/events") {
		t.Error("a cluster-scoped events lookup must use the cluster-wide path")
	}
}

// TestReadsRecordAuditWithClusterAndSource proves each read writes one audit row
// naming the cluster, kind and source.
func TestReadsRecordAuditWithClusterAndSource(t *testing.T) {
	f := newDualClusterFixture(t)
	sink := &captureSink{}
	svc := NewService(f.reg, WithAuditSink(sink))
	ctx := context.Background()

	if _, err := svc.ListResources(ctx, readerPrincipal(), ListResourcesInput{
		ClusterID: "air", Kind: string(KindPod), Namespace: fixtureNamespace,
	}); err != nil {
		t.Fatalf("list: %v", err)
	}
	if _, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "tiger", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	}); err != nil {
		t.Fatalf("get: %v", err)
	}
	if _, err := svc.ListResourceEvents(ctx, readerPrincipal(), ListEventsInput{
		ClusterID: "air", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	}); err != nil {
		t.Fatalf("events: %v", err)
	}
	if _, err := svc.GetPodLogs(ctx, readerPrincipal(), PodLogsInput{
		ClusterID: "tiger", Namespace: fixtureNamespace, PodName: "api-0", Container: "app", Previous: true,
	}); err != nil {
		t.Fatalf("logs: %v", err)
	}

	entries := sink.entries()
	if len(entries) != 4 {
		t.Fatalf("audit entries = %d, want 4", len(entries))
	}
	wantActions := []string{OperationListResources, OperationGetResource, OperationListEvents, OperationGetPodLogs}
	wantClusters := []string{"air", "tiger", "air", "tiger"}
	for i, entry := range entries {
		if entry.Action != wantActions[i] {
			t.Errorf("entry %d action = %q, want %q", i, entry.Action, wantActions[i])
		}
		if entry.Metadata[MetadataClusterID] != wantClusters[i] {
			t.Errorf("entry %d cluster = %q, want %q", i, entry.Metadata[MetadataClusterID], wantClusters[i])
		}
		if entry.Source != SourceAPI {
			t.Errorf("entry %d source = %q", i, entry.Source)
		}
		if !entry.Success {
			t.Errorf("entry %d recorded a failure: %s", i, entry.Error)
		}
		if entry.Metadata[MetadataPermission] != string(PermissionRead) {
			t.Errorf("entry %d permission = %q", i, entry.Metadata[MetadataPermission])
		}
	}
	// The log row must record which container and which run, which is the
	// security-relevant part of a log read.
	logEntry := entries[3]
	if logEntry.Metadata["container"] != "app" || logEntry.Metadata["previous"] != "true" {
		t.Errorf("log audit metadata = %+v", logEntry.Metadata)
	}
}

// TestDeniedReadsAreAudited proves a refusal leaves a row too.
func TestDeniedReadsAreAudited(t *testing.T) {
	f := newDualClusterFixture(t)
	sink := &captureSink{}
	svc := NewService(f.reg, WithAuditSink(sink))

	// A token allowed only on air tries to read tiger.
	onlyAir := Principal{Source: SourceMCP, Permission: PermissionRead, AllowedClusters: []string{"air"}, TokenPrefix: "mcp_abcd"}
	_, err := svc.ListResources(context.Background(), onlyAir, ListResourcesInput{
		ClusterID: "tiger", Kind: string(KindPod), Namespace: fixtureNamespace,
	})
	if !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("cross-cluster read: %v, want ErrPermissionDenied", err)
	}
	if f.tiger.sawPathContaining("/pods") {
		t.Error("a denied read must not reach the cluster")
	}

	entries := sink.entries()
	if len(entries) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(entries))
	}
	if entries[0].Success {
		t.Error("a denied read must be recorded as a failure")
	}
	if entries[0].Source != SourceMCP || entries[0].TokenPrefix != "mcp_abcd" {
		t.Errorf("denied entry identity = %+v", entries[0])
	}
}

// TestParameterBoundaries proves every missing or inapplicable target parameter is
// rejected before any cluster is contacted.
func TestParameterBoundaries(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	cases := []struct {
		name    string
		run     func() error
		wantErr error
	}{
		{
			name: "list without cluster",
			run: func() error {
				_, err := svc.ListResources(ctx, readerPrincipal(), ListResourcesInput{Kind: string(KindPod), Namespace: fixtureNamespace})
				return err
			},
			wantErr: ErrClusterIDRequired,
		},
		{
			name: "list namespaced kind without namespace",
			run: func() error {
				_, err := svc.ListResources(ctx, readerPrincipal(), ListResourcesInput{ClusterID: "air", Kind: string(KindPod)})
				return err
			},
			wantErr: ErrNamespaceRequired,
		},
		{
			name: "list cluster-scoped kind with a namespace",
			run: func() error {
				_, err := svc.ListResources(ctx, readerPrincipal(), ListResourcesInput{ClusterID: "air", Kind: string(KindNode), Namespace: "prod"})
				return err
			},
			wantErr: ErrNamespaceNotApplicable,
		},
		{
			name: "unknown kind",
			run: func() error {
				_, err := svc.ListResources(ctx, readerPrincipal(), ListResourcesInput{ClusterID: "air", Kind: "Secret", Namespace: "prod"})
				return err
			},
			wantErr: ErrKindUnsupported,
		},
		{
			name: "secret kind is refused",
			run: func() error {
				_, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{ClusterID: "air", Kind: "Secret", Namespace: "prod", Name: "x"})
				return err
			},
			wantErr: ErrKindUnsupported,
		},
		{
			name: "get without name",
			run: func() error {
				_, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{ClusterID: "air", Kind: string(KindPod), Namespace: fixtureNamespace})
				return err
			},
			wantErr: ErrResourceNotFound,
		},
		{
			name: "unknown cluster",
			run: func() error {
				_, err := svc.ListResources(ctx, readerPrincipal(), ListResourcesInput{ClusterID: "nope", Kind: string(KindPod), Namespace: fixtureNamespace})
				return err
			},
			wantErr: ErrClusterUnknown,
		},
		{
			name: "logs without namespace",
			run: func() error {
				_, err := svc.GetPodLogs(ctx, readerPrincipal(), PodLogsInput{ClusterID: "air", PodName: "api-0", Container: "app"})
				return err
			},
			wantErr: ErrNamespaceRequired,
		},
		{
			name: "events without name",
			run: func() error {
				_, err := svc.ListResourceEvents(ctx, readerPrincipal(), ListEventsInput{ClusterID: "air", Kind: string(KindPod), Namespace: fixtureNamespace})
				return err
			},
			wantErr: ErrResourceNotFound,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f.air.resetRequests()
			f.tiger.resetRequests()
			err := c.run()
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("err = %v, want %v", err, c.wantErr)
			}
			if paths := f.air.seenPaths(); len(paths) != 0 {
				t.Errorf("a rejected request must not reach the cluster, saw %v", paths)
			}
			if paths := f.tiger.seenPaths(); len(paths) != 0 {
				t.Errorf("a rejected request must not reach the cluster, saw %v", paths)
			}
		})
	}
}

// TestMissingResourceIsNotFound proves an absent object is reported as not found
// rather than as an internal error.
func TestMissingResourceIsNotFound(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)

	_, err := svc.GetResource(context.Background(), readerPrincipal(), GetResourceInput{
		ClusterID: "air", Kind: string(KindPod), Namespace: fixtureNamespace, Name: "does-not-exist",
	})
	if !errors.Is(err, ErrResourceNotFound) {
		t.Fatalf("missing pod: %v, want ErrResourceNotFound", err)
	}
}

// TestReadsRequireReadPermission proves a principal with no Kubernetes permission
// is refused on every read path.
func TestReadsRequireReadPermission(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()
	none := Principal{Source: SourceMCP, Permission: PermissionNone, AllowedClusters: []string{EveryCluster}}

	if _, err := svc.ListResources(ctx, none, ListResourcesInput{ClusterID: "air", Kind: string(KindPod), Namespace: fixtureNamespace}); !errors.Is(err, ErrPermissionDenied) {
		t.Errorf("list: %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.GetResource(ctx, none, GetResourceInput{ClusterID: "air", Kind: string(KindPod), Namespace: fixtureNamespace, Name: "api-0"}); !errors.Is(err, ErrPermissionDenied) {
		t.Errorf("get: %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.ListResourceEvents(ctx, none, ListEventsInput{ClusterID: "air", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp}); !errors.Is(err, ErrPermissionDenied) {
		t.Errorf("events: %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.GetPodLogs(ctx, none, PodLogsInput{ClusterID: "air", Namespace: fixtureNamespace, PodName: "api-0", Container: "app"}); !errors.Is(err, ErrPermissionDenied) {
		t.Errorf("logs: %v, want ErrPermissionDenied", err)
	}
}

// TestNoCredentialsReachReadResponses proves a read response and its audit row
// carry no credential and no kubeconfig path, even for a cluster whose credential
// is a distinctive marker.
func TestNoCredentialsReachReadResponses(t *testing.T) {
	f := newDualClusterFixture(t)
	sink := &captureSink{}
	svc := NewService(f.reg, WithAuditSink(sink))
	ctx := context.Background()

	page, err := svc.ListResources(ctx, readerPrincipal(), ListResourcesInput{ClusterID: "air", Kind: string(KindPod), Namespace: fixtureNamespace})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	resource, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{ClusterID: "air", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	logs, err := svc.GetPodLogs(ctx, readerPrincipal(), PodLogsInput{ClusterID: "air", Namespace: fixtureNamespace, PodName: "api-0", Container: "app"})
	if err != nil {
		t.Fatalf("logs: %v", err)
	}

	var rendered strings.Builder
	rendered.WriteString(dumpReadPage(page))
	rendered.WriteString(dumpReadResource(resource))
	rendered.WriteString(logs.Content)
	for _, entry := range sink.entries() {
		rendered.WriteString(dumpAuditEntry(entry))
	}

	text := rendered.String()
	for _, secret := range []string{"MARKER-air-token", "MARKER-tiger-token", "kubeconfig", "BEGIN CERTIFICATE", ".kubeconfig"} {
		if strings.Contains(text, secret) {
			t.Errorf("read output leaked %q", secret)
		}
	}
	// The tokens must also never have appeared in the cluster's own logs.
	for _, token := range f.air.seenTokens() {
		if !strings.HasPrefix(token, "Bearer MARKER-air-token") {
			t.Errorf("air received an unexpected credential %q", token)
		}
	}
}
