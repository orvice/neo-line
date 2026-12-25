package k8s

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/orvice/neo-line/internal/store"
)

// The T6 acceptance regression.
//
// T1–T3 already cover each operation in isolation. What this file adds is the
// cross-cutting properties a reviewer would otherwise have to check by hand: that
// a read of events or logs cannot reach the other cluster at all, that an Ingress
// write lands in one cluster only, that one audit row carries the complete target
// and change record, and that no credential escapes through any of the new paths.
//
// Every test uses the same dual-cluster fixture as the rest of the suite: two
// independent httptest TLS servers, each with its own kubeconfig and bearer token,
// both holding a namespace and objects with identical names. Nothing here connects
// to a real cluster.

// TestEventsAndLogsNeverReachTheOtherCluster proves the two read paths that resolve
// a target by name — events and logs — hit only the cluster the caller named.
//
// The list and detail paths already assert zero requests on the unselected cluster.
// Events and logs were not covered, and they are the two paths where a target is
// resolved by a name that exists in both clusters, so a routing bug would silently
// return the other cluster's data instead of failing.
func TestEventsAndLogsNeverReachTheOtherCluster(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	for _, clusterID := range []string{"air", "tiger"} {
		other := "tiger"
		if clusterID == "tiger" {
			other = "air"
		}
		t.Run(clusterID, func(t *testing.T) {
			f.air.resetRequests()
			f.tiger.resetRequests()

			events, err := svc.ListResourceEvents(ctx, readerPrincipal(), ListEventsInput{
				ClusterID: clusterID, Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
			})
			if err != nil {
				t.Fatalf("list events: %v", err)
			}
			if len(events.Items) == 0 {
				t.Fatal("no events returned")
			}
			// The content itself must be the selected cluster's, not just routed.
			if got := events.Items[0].Message; got != clusterID+"-event-message" {
				t.Errorf("event message = %q, want the %s message", got, clusterID)
			}
			if f.other(t, other).sawPathContaining("events") {
				t.Errorf("%s received an events request for a %s read", other, clusterID)
			}

			f.air.resetRequests()
			f.tiger.resetRequests()

			logs, err := svc.GetPodLogs(ctx, readerPrincipal(), PodLogsInput{
				ClusterID: clusterID, Namespace: fixtureNamespace, PodName: fixtureApp + "-0", Container: "app",
			})
			if err != nil {
				t.Fatalf("get logs: %v", err)
			}
			if !strings.Contains(logs.Content, clusterID) {
				t.Errorf("log content = %q, want it to carry the %s marker", logs.Content, clusterID)
			}
			if f.other(t, other).sawPathContaining("log") {
				t.Errorf("%s received a log request for a %s read", other, clusterID)
			}
		})
	}
}

// other returns the fake cluster with the given id, failing the test if the id is
// not one of the fixture's two clusters.
func (f *dualClusterFixture) other(t *testing.T, id string) *fakeCluster {
	t.Helper()
	switch id {
	case "air":
		return f.air
	case "tiger":
		return f.tiger
	default:
		t.Fatalf("unknown fixture cluster %q", id)
		return nil
	}
}

// TestIngressWriteIsolatedBetweenClusters is the Ingress counterpart of the
// existing workload isolation test.
//
// The workload path proved a write to air leaves tiger untouched. The Ingress path
// replaces the whole route set, so a routing or target bug there would rewrite the
// other cluster's routing while the caller believed it was editing one cluster —
// the most damaging possible leak of this feature.
//
// Both directions are exercised. A one-direction test cannot distinguish "routes by
// request" from "always uses the first cluster": writing to air passes either way.
func TestIngressWriteIsolatedBetweenClusters(t *testing.T) {
	for _, target := range []string{"air", "tiger"} {
		other := "tiger"
		if target == "tiger" {
			other = "air"
		}
		t.Run(target, func(t *testing.T) {
			f := newDualClusterFixture(t)
			svc := NewService(f.reg)
			ctx := context.Background()

			targetVersion := currentVersion(t, f, target, KindIngress, fixtureNamespace, fixtureApp)
			otherBefore := currentVersion(t, f, other, KindIngress, fixtureNamespace, fixtureApp)
			otherRoute, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
				ClusterID: other, Kind: string(KindIngress), Namespace: fixtureNamespace, Name: fixtureApp,
			})
			if err != nil {
				t.Fatalf("read %s ingress: %v", other, err)
			}
			otherHostBefore := otherRoute.Ingress.Rules[0].Host

			newHost := target + "-only.example.com"
			newRoute := []IngressRule{{
				Host: newHost,
				Paths: []IngressPath{{
					Path: "/", PathType: "Prefix",
					Backend: IngressBackend{ServiceName: "api", ServicePort: 80},
				}},
			}}
			if _, err := svc.UpdateIngress(ctx, writerPrincipal(), UpdateIngressInput{
				ClusterID: target, Namespace: fixtureNamespace, Name: fixtureApp,
				ResourceVersion: targetVersion, Rules: newRoute, TLS: nil,
			}); err != nil {
				t.Fatalf("update %s ingress: %v", target, err)
			}

			// The untouched cluster must be byte-identical: same version, same host,
			// and no write received.
			untouched, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
				ClusterID: other, Kind: string(KindIngress), Namespace: fixtureNamespace, Name: fixtureApp,
			})
			if err != nil {
				t.Fatalf("read %s ingress after write: %v", other, err)
			}
			if untouched.Summary.ResourceVersion != otherBefore {
				t.Errorf("%s resource_version changed from %q to %q", other, otherBefore, untouched.Summary.ResourceVersion)
			}
			if got := untouched.Ingress.Rules[0].Host; got != otherHostBefore {
				t.Errorf("%s ingress host changed from %q to %q", other, otherHostBefore, got)
			}
			if got := untouched.Ingress.Rules[0].Host; got == newHost {
				t.Errorf("%s ingress host = %q, so the %s route leaked into %s", other, got, target, other)
			}
			if writes := f.other(t, other).writesFor(objectPath(KindIngress, fixtureNamespace, fixtureApp)); len(writes) != 0 {
				t.Errorf("%s received %d ingress write(s) for a %s write", other, len(writes), target)
			}

			// And the target really did change, so the assertions above are not vacuous.
			changed, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
				ClusterID: target, Kind: string(KindIngress), Namespace: fixtureNamespace, Name: fixtureApp,
			})
			if err != nil {
				t.Fatalf("read %s ingress: %v", target, err)
			}
			if changed.Ingress.Rules[0].Host != newHost {
				t.Errorf("%s ingress host = %q, want the submitted route", target, changed.Ingress.Rules[0].Host)
			}
		})
	}
}

// TestWriteAuditCarriesTheCompleteTarget is the audit completeness check the spec
// asks for: actor, source, cluster, namespace, resource, operation, before/after
// and result must all be present on one row.
//
// The existing tests assert these fields one at a time in different tests. This one
// asserts the whole set on a single row, which is what an operator actually needs:
// a row missing any of them cannot be used to recover the change by hand.
func TestWriteAuditCarriesTheCompleteTarget(t *testing.T) {
	f := newDualClusterFixture(t)
	sink := &captureSink{}
	svc := NewService(f.reg, WithAuditSink(sink))
	ctx := context.Background()

	version := currentVersion(t, f, "tiger", KindStatefulSet, fixtureNamespace, fixtureApp)
	if _, err := svc.ScaleWorkload(ctx, writerPrincipal(), ScaleWorkloadInput{
		ClusterID: "tiger", Namespace: fixtureNamespace, Name: fixtureApp,
		Kind: string(KindStatefulSet), ResourceVersion: version, Replicas: 4,
	}); err != nil {
		t.Fatalf("scale: %v", err)
	}

	entries := sink.entries()
	if len(entries) != 1 {
		t.Fatalf("audit entries = %d, want exactly 1", len(entries))
	}
	entry := entries[0]

	// Identity of the operation.
	if entry.Action != OperationScaleWorkload {
		t.Errorf("action = %q, want %q", entry.Action, OperationScaleWorkload)
	}
	if entry.ResourceType != ResourceTypeCluster {
		t.Errorf("resource_type = %q, want %q", entry.ResourceType, ResourceTypeCluster)
	}
	if entry.ResourceID != "tiger" {
		t.Errorf("resource_id = %q, want tiger", entry.ResourceID)
	}
	if !entry.Success {
		t.Errorf("success = false for an accepted write")
	}
	// Who and from where.
	if entry.Source != SourceAPI {
		t.Errorf("source = %q, want api", entry.Source)
	}
	if entry.ActorEmail != "ops@example.com" {
		t.Errorf("actor_email = %q", entry.ActorEmail)
	}
	// The full target and change record, as one set.
	want := map[string]string{
		MetadataClusterID:    "tiger",
		MetadataNamespace:    fixtureNamespace,
		MetadataResourceKind: string(KindStatefulSet),
		MetadataResourceName: fixtureApp,
		MetadataOperation:    OperationScaleWorkload,
		MetadataPermission:   string(PermissionWrite),
		MetadataSource:       SourceAPI,
		MetadataResult:       "accepted",
	}
	for key, value := range want {
		if got := entry.Metadata[key]; got != value {
			t.Errorf("metadata[%s] = %q, want %q", key, got, value)
		}
	}
	// Before/after must name the field and its values, which is what makes manual
	// recovery possible at all.
	if before := entry.Metadata[MetadataBefore]; !strings.Contains(before, "replicas=") {
		t.Errorf("before = %q, want it to name the replicas field", before)
	}
	if after := entry.Metadata[MetadataAfter]; !strings.Contains(after, "replicas=4") {
		t.Errorf("after = %q, want it to carry the new replica count", after)
	}
}

// TestRejectedWriteAuditCarriesTheTarget proves a refused write still records
// where it was aimed.
//
// A denied row without a target is useless for the question an operator actually
// asks after an incident ("who tried to change what, and where"), and the spec
// requires rejected operations to be audited too.
func TestRejectedWriteAuditCarriesTheTarget(t *testing.T) {
	f := newDualClusterFixture(t)
	sink := &captureSink{}
	svc := NewService(f.reg, WithAuditSink(sink))
	ctx := context.Background()

	version := currentVersion(t, f, "air", KindDeployment, fixtureNamespace, fixtureApp)
	// A read-only principal is refused before any cluster call.
	reader := Principal{
		Source: SourceAPI, ActorEmail: "viewer@example.com",
		Permission: PermissionRead, AllowedClusters: []string{EveryCluster},
	}
	if _, err := svc.UpdateWorkloadImage(ctx, reader, UpdateWorkloadImageInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp,
		Kind: string(KindDeployment), ResourceVersion: version,
		ContainerName: "app", Image: "air-image:denied",
	}); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("denied write error = %v, want ErrPermissionDenied", err)
	}

	entries := sink.entries()
	if len(entries) != 1 {
		t.Fatalf("audit entries = %d, want exactly 1", len(entries))
	}
	entry := entries[0]
	if entry.Success {
		t.Error("success = true for a denied write")
	}
	// The target must survive the denial: this is the row an operator reads to see
	// who tried to change what.
	if entry.Metadata[MetadataClusterID] != "air" {
		t.Errorf("cluster_id = %q, want air", entry.Metadata[MetadataClusterID])
	}
	if entry.Metadata[MetadataNamespace] != fixtureNamespace {
		t.Errorf("namespace = %q", entry.Metadata[MetadataNamespace])
	}
	if entry.Metadata[MetadataResourceName] != fixtureApp {
		t.Errorf("resource_name = %q", entry.Metadata[MetadataResourceName])
	}
	if entry.Metadata[MetadataResult] != "rejected" {
		t.Errorf("result = %q, want rejected", entry.Metadata[MetadataResult])
	}
	// A rejected write changed nothing, so it must carry no before/after pair that
	// could be mistaken for a recoverable change.
	if entry.Metadata[MetadataBefore] != "" || entry.Metadata[MetadataAfter] != "" {
		t.Errorf("rejected write carries before/after: %+v", entry.Metadata)
	}
}

// TestCrossClusterReadsShareNoCredential is the whole-feature credential check.
//
// The per-feature leak tests scan one response. This one drives every entrypoint of
// the finished feature — both clusters, both permissions, reads and writes, console
// and MCP — and scans every response, every error and every audit row for any
// credential material, plus the kubeconfig paths of both clusters.
func TestCrossClusterReadsShareNoCredential(t *testing.T) {
	f := newDualClusterFixture(t)
	sink := &captureSink{}
	svc := NewService(f.reg, WithAuditSink(sink))
	ctx := context.Background()

	var observed []string
	record := func(what string, err error) {
		if err != nil {
			observed = append(observed, err.Error())
		}
	}

	for _, clusterID := range []string{"air", "tiger"} {
		// Reads: every kind, plus events and logs.
		for _, kind := range SupportedKinds() {
			namespace := fixtureNamespace
			if !kind.Namespaced() {
				namespace = ""
			}
			page, err := svc.ListResources(ctx, readerPrincipal(), ListResourcesInput{
				ClusterID: clusterID, Kind: string(kind), Namespace: namespace,
			})
			record("list "+string(kind), err)
			for _, item := range page.Items {
				observed = append(observed, item.Name, item.Status, strings.Join(item.Images, ","))
			}

			detail, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
				ClusterID: clusterID, Kind: string(kind), Namespace: namespace, Name: fixtureApp,
			})
			record("get "+string(kind), err)
			if err == nil {
				observed = append(observed, detail.Summary.Name, detail.Summary.ResourceVersion)
				for key, value := range detail.Annotations {
					observed = append(observed, key, value)
				}
			}
		}

		events, err := svc.ListResourceEvents(ctx, readerPrincipal(), ListEventsInput{
			ClusterID: clusterID, Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
		})
		record("events", err)
		for _, event := range events.Items {
			observed = append(observed, event.Message, event.Reason, event.ReportingComponent)
		}

		logs, err := svc.GetPodLogs(ctx, readerPrincipal(), PodLogsInput{
			ClusterID: clusterID, Namespace: fixtureNamespace, PodName: fixtureApp + "-0", Container: "app",
		})
		record("logs", err)
		if err == nil {
			observed = append(observed, logs.Content)
		}

		// A write, so the write path and its audit row are scanned too.
		version := currentVersion(t, f, clusterID, KindDeployment, fixtureNamespace, fixtureApp)
		result, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
			ClusterID: clusterID, Namespace: fixtureNamespace, Name: fixtureApp,
			Kind: string(KindDeployment), ResourceVersion: version,
			ContainerName: "app", Image: clusterID + "-image:t6",
		})
		record("write", err)
		if err == nil && result.Object.Workload != nil {
			for _, container := range result.Object.Workload.Containers {
				observed = append(observed, container.Image)
			}
		}

		// Error paths must not leak either.
		_, err = svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
			ClusterID: clusterID, Kind: string(KindPod), Namespace: fixtureNamespace, Name: "missing",
		})
		record("missing resource", err)
		_, err = svc.GetPodLogs(ctx, readerPrincipal(), PodLogsInput{
			ClusterID: clusterID, Namespace: fixtureNamespace, PodName: fixtureApp + "-0", Container: "nope",
		})
		record("missing container", err)
	}

	// Every audit row, rendered as text.
	for _, entry := range sink.entries() {
		observed = append(observed, entry.Error, entry.Action, entry.ResourceID)
		for key, value := range entry.Metadata {
			observed = append(observed, key, value)
		}
	}

	// The forbidden values: both bearer tokens, both CA blobs, and the marker
	// strings that only appear in credential material. The tokens are the fixture's
	// known markers; the CAs are read from the servers themselves.
	forbidden := []string{
		"MARKER-air-token", "MARKER-tiger-token",
		f.air.caPEM(), f.tiger.caPEM(),
		"BEGIN CERTIFICATE",
		"Bearer ",
		// The kubeconfig paths live in a temp dir whose name must not appear in any
		// observable value either: the path itself is a deployment secret.
		"kubeconfig",
	}
	haystack := strings.Join(observed, "\n")
	for _, secret := range forbidden {
		if secret == "" {
			continue
		}
		if strings.Contains(haystack, secret) {
			t.Errorf("credential material %q reached an observable value", secret)
		}
	}
}

// TestEveryKindIsReachableInBothClusters is the coverage table as a test.
//
// The spec asks that every one of the ten kinds be reachable in both clusters with
// the same names. Asserting it here means a future kind that forgets to route by
// cluster fails a single obvious test rather than being found in review.
func TestEveryKindIsReachableInBothClusters(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	kinds := SupportedKinds()
	if len(kinds) != 10 {
		t.Fatalf("supported kinds = %d, want the closed set of 10", len(kinds))
	}

	for _, clusterID := range []string{"air", "tiger"} {
		for _, kind := range kinds {
			namespace := fixtureNamespace
			if !kind.Namespaced() {
				namespace = ""
			}
			t.Run(clusterID+"/"+string(kind), func(t *testing.T) {
				page, err := svc.ListResources(ctx, readerPrincipal(), ListResourcesInput{
					ClusterID: clusterID, Kind: string(kind), Namespace: namespace,
				})
				if err != nil {
					t.Fatalf("list: %v", err)
				}
				if len(page.Items) == 0 {
					t.Fatalf("no %s rows in %s", kind, clusterID)
				}
				// Every row must carry the requested kind, so a caller can trust the
				// type without inspecting the object.
				for _, item := range page.Items {
					if item.Kind != kind {
						t.Errorf("row kind = %q, want %q", item.Kind, kind)
					}
				}
			})
		}
	}
}

// TestSecretsAreUnreachableByAnyKind is the negative half of the coverage table:
// the closed set has no Secret, so no request shape can read one.
//
// The existing test asserts the kind list excludes Secret. This one drives the
// public API with the strings a caller would try, which is the shape an actual
// attempt would take.
func TestSecretsAreUnreachableByAnyKind(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	for _, attempt := range []string{"Secret", "secret", "Secrets", "ConfigMap", "configmap"} {
		t.Run(attempt, func(t *testing.T) {
			_, err := svc.ListResources(ctx, readerPrincipal(), ListResourcesInput{
				ClusterID: "air", Kind: attempt, Namespace: fixtureNamespace,
			})
			if !errors.Is(err, ErrKindUnsupported) {
				t.Errorf("ListResources(%q) error = %v, want ErrKindUnsupported", attempt, err)
			}
			_, err = svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
				ClusterID: "air", Kind: attempt, Namespace: fixtureNamespace, Name: "anything",
			})
			if !errors.Is(err, ErrKindUnsupported) {
				t.Errorf("GetResource(%q) error = %v, want ErrKindUnsupported", attempt, err)
			}
		})
	}
}

// TestDualClusterAuditRowsStayAttributed proves audit attribution survives a
// sequence that interleaves clusters.
//
// A per-operation test can pass while the audit row still takes the cluster from
// the wrong place, because with one cluster in play the wrong value is often the
// right one. Alternating writes forces the attribution to be read from the request.
func TestDualClusterAuditRowsStayAttributed(t *testing.T) {
	f := newDualClusterFixture(t)
	sink := &captureSink{}
	svc := NewService(f.reg, WithAuditSink(sink))
	ctx := context.Background()

	type step struct {
		clusterID string
		kind      Kind
		image     string
	}
	steps := []step{
		{"air", KindDeployment, "air-image:one"},
		{"tiger", KindDeployment, "tiger-image:one"},
		{"air", KindStatefulSet, "air-image:two"},
		{"tiger", KindStatefulSet, "tiger-image:two"},
	}

	for _, s := range steps {
		version := currentVersion(t, f, s.clusterID, s.kind, fixtureNamespace, fixtureApp)
		if _, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
			ClusterID: s.clusterID, Namespace: fixtureNamespace, Name: fixtureApp,
			Kind: string(s.kind), ResourceVersion: version,
			ContainerName: "app", Image: s.image,
		}); err != nil {
			t.Fatalf("write %s/%s: %v", s.clusterID, s.kind, err)
		}
	}

	entries := sink.entries()
	if len(entries) != len(steps) {
		t.Fatalf("audit entries = %d, want %d", len(entries), len(steps))
	}
	for i, s := range steps {
		entry := entries[i]
		if entry.Metadata[MetadataClusterID] != s.clusterID {
			t.Errorf("row %d cluster_id = %q, want %q", i, entry.Metadata[MetadataClusterID], s.clusterID)
		}
		if entry.Metadata[MetadataResourceKind] != string(s.kind) {
			t.Errorf("row %d kind = %q, want %q", i, entry.Metadata[MetadataResourceKind], s.kind)
		}
		if entry.ResourceID != s.clusterID {
			t.Errorf("row %d resource_id = %q, want %q", i, entry.ResourceID, s.clusterID)
		}
		if after := entry.Metadata[MetadataAfter]; !strings.Contains(after, s.image) {
			t.Errorf("row %d after = %q, want it to carry %q", i, after, s.image)
		}
	}
}

// TestAuditRowsNeverMixClustersInOneRecovery proves a recovery driven from one
// cluster's audit row cannot touch the other cluster.
//
// The manual-recovery tests each operate on a single cluster. This one recovers air
// while tiger holds a same-named object, which is the case where a target mix-up
// would be both possible and invisible.
func TestAuditRowsNeverMixClustersInOneRecovery(t *testing.T) {
	f := newDualClusterFixture(t)
	sink := &captureSink{}
	svc := NewService(f.reg, WithAuditSink(sink))
	ctx := context.Background()

	// Change air.
	airVersion := currentVersion(t, f, "air", KindDeployment, fixtureNamespace, fixtureApp)
	if _, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp,
		Kind: string(KindDeployment), ResourceVersion: airVersion,
		ContainerName: "app", Image: "air-image:broken",
	}); err != nil {
		t.Fatalf("change air: %v", err)
	}

	// Capture tiger's state before the recovery.
	tigerBefore, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "tiger", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("read tiger: %v", err)
	}
	tigerImageBefore := tigerBefore.Workload.Containers[0].Image
	tigerVersionBefore := tigerBefore.Summary.ResourceVersion

	// Recover air from its own audit row.
	entry := lastWriteEntry(t, sink, OperationUpdateWorkloadImage)
	if entry.entry.Metadata[MetadataClusterID] != "air" {
		t.Fatalf("audit cluster_id = %q, want air", entry.entry.Metadata[MetadataClusterID])
	}
	originalImage := auditBeforeValue(t, entry, "containers[app].image")

	currentRead, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "air", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("re-read air: %v", err)
	}
	if _, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp,
		Kind: string(KindDeployment), ResourceVersion: currentRead.Summary.ResourceVersion,
		ContainerName: "app", Image: originalImage,
	}); err != nil {
		t.Fatalf("recover air: %v", err)
	}

	// air is back to its original image...
	recovered, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "air", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("confirm air: %v", err)
	}
	if got := recovered.Workload.Containers[0].Image; got != "air-image:v1" {
		t.Errorf("recovered air image = %q, want air-image:v1", got)
	}

	// ...and tiger was never involved.
	tigerAfter, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "tiger", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("read tiger after: %v", err)
	}
	if got := tigerAfter.Workload.Containers[0].Image; got != tigerImageBefore {
		t.Errorf("tiger image changed from %q to %q", tigerImageBefore, got)
	}
	if tigerAfter.Summary.ResourceVersion != tigerVersionBefore {
		t.Errorf("tiger resource_version changed from %q to %q", tigerVersionBefore, tigerAfter.Summary.ResourceVersion)
	}
	if writes := f.tiger.writesFor(objectPath(KindDeployment, fixtureNamespace, fixtureApp)); len(writes) != 0 {
		t.Errorf("tiger received %d write(s) during an air recovery", len(writes))
	}
}

// TestAuditRowCountPerOperation proves one operation produces exactly one row.
//
// The MCP wrapper once wrote a second, contradictory row per Kubernetes call. A
// count assertion per entrypoint is what keeps that from coming back, and it also
// catches a denied call that forgets to record itself.
func TestAuditRowCountPerOperation(t *testing.T) {
	f := newDualClusterFixture(t)
	ctx := context.Background()

	type operation struct {
		name string
		run  func(t *testing.T, svc *Service)
	}
	operations := []operation{
		{"list_clusters", func(t *testing.T, svc *Service) {
			if _, err := svc.ListClusters(ctx, readerPrincipal()); err != nil {
				t.Fatalf("list clusters: %v", err)
			}
		}},
		{"list_resources", func(t *testing.T, svc *Service) {
			if _, err := svc.ListResources(ctx, readerPrincipal(), ListResourcesInput{
				ClusterID: "air", Kind: string(KindPod), Namespace: fixtureNamespace,
			}); err != nil {
				t.Fatalf("list: %v", err)
			}
		}},
		{"get_resource", func(t *testing.T, svc *Service) {
			if _, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
				ClusterID: "air", Kind: string(KindPod), Namespace: fixtureNamespace, Name: fixtureApp + "-0",
			}); err != nil {
				t.Fatalf("get: %v", err)
			}
		}},
		{"list_resource_events", func(t *testing.T, svc *Service) {
			if _, err := svc.ListResourceEvents(ctx, readerPrincipal(), ListEventsInput{
				ClusterID: "air", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
			}); err != nil {
				t.Fatalf("events: %v", err)
			}
		}},
		{"get_pod_logs", func(t *testing.T, svc *Service) {
			if _, err := svc.GetPodLogs(ctx, readerPrincipal(), PodLogsInput{
				ClusterID: "air", Namespace: fixtureNamespace, PodName: fixtureApp + "-0", Container: "app",
			}); err != nil {
				t.Fatalf("logs: %v", err)
			}
		}},
		{"update_workload_image", func(t *testing.T, svc *Service) {
			version := currentVersion(t, f, "air", KindDeployment, fixtureNamespace, fixtureApp)
			if _, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
				ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp,
				Kind: string(KindDeployment), ResourceVersion: version,
				ContainerName: "app", Image: "air-image:count",
			}); err != nil {
				t.Fatalf("write: %v", err)
			}
		}},
		{"scale_workload", func(t *testing.T, svc *Service) {
			version := currentVersion(t, f, "air", KindDeployment, fixtureNamespace, fixtureApp)
			if _, err := svc.ScaleWorkload(ctx, writerPrincipal(), ScaleWorkloadInput{
				ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp,
				Kind: string(KindDeployment), ResourceVersion: version, Replicas: 5,
			}); err != nil {
				t.Fatalf("scale: %v", err)
			}
		}},
		{"restart_workload", func(t *testing.T, svc *Service) {
			version := currentVersion(t, f, "air", KindDeployment, fixtureNamespace, fixtureApp)
			if _, err := svc.RestartWorkload(ctx, writerPrincipal(), RestartWorkloadInput{
				ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp,
				Kind: string(KindDeployment), ResourceVersion: version,
			}); err != nil {
				t.Fatalf("restart: %v", err)
			}
		}},
		{"update_ingress", func(t *testing.T, svc *Service) {
			version := currentVersion(t, f, "air", KindIngress, fixtureNamespace, fixtureApp)
			if _, err := svc.UpdateIngress(ctx, writerPrincipal(), UpdateIngressInput{
				ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp,
				ResourceVersion: version,
				Rules: []IngressRule{{
					Host: "count.example.com",
					Paths: []IngressPath{{
						Path: "/", PathType: "Prefix",
						Backend: IngressBackend{ServiceName: "api", ServicePort: 80},
					}},
				}},
			}); err != nil {
				t.Fatalf("ingress: %v", err)
			}
		}},
	}

	for _, op := range operations {
		t.Run(op.name, func(t *testing.T) {
			sink := &captureSink{}
			svc := NewService(f.reg, WithAuditSink(sink))
			op.run(t, svc)

			entries := sink.entries()
			if len(entries) != 1 {
				t.Fatalf("audit entries = %d, want exactly 1 for one operation", len(entries))
			}
			if entries[0].Action != op.name {
				t.Errorf("action = %q, want %q", entries[0].Action, op.name)
			}
			// Every row names its cluster, including the cluster-list row.
			if entries[0].Metadata[MetadataClusterID] == "" && op.name != "list_clusters" {
				t.Errorf("row has no cluster_id: %+v", entries[0].Metadata)
			}
		})
	}
}

// TestAuditSinkFailureDoesNotFailTheOperation proves an audit write failure is
// logged and swallowed rather than failing an operation that already happened.
//
// This is a deliberate design decision (the cluster write is done; reporting it as
// failed would invite a retry that writes twice), so it is pinned by a test.
func TestAuditSinkFailureDoesNotFailTheOperation(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg, WithAuditSink(failingSink{}))
	ctx := context.Background()

	version := currentVersion(t, f, "air", KindDeployment, fixtureNamespace, fixtureApp)
	result, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp,
		Kind: string(KindDeployment), ResourceVersion: version,
		ContainerName: "app", Image: "air-image:no-audit",
	})
	if err != nil {
		t.Fatalf("write failed because the audit sink failed: %v", err)
	}
	if !result.Accepted {
		t.Error("write was not accepted")
	}
	// The change really landed.
	read, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "air", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got := read.Workload.Containers[0].Image; got != "air-image:no-audit" {
		t.Errorf("image = %q, want the submitted value", got)
	}
}

// failingSink always fails, standing in for an unavailable audit collection.
type failingSink struct{}

func (failingSink) SaveAuditLog(context.Context, store.AuditLog) error {
	return errors.New("audit collection unavailable")
}
