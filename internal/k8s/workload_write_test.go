package k8s

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// The write tests. They run against the dual-cluster fixture, whose fake API
// servers enforce the resourceVersion precondition exactly as a real one does, so
// the conflict tests exercise the real path rather than only this feature's own
// version check.

// writerPrincipal has write on every cluster.
func writerPrincipal() Principal {
	return Principal{Source: SourceAPI, ActorEmail: "ops@example.com", Permission: PermissionWrite, AllowedClusters: []string{EveryCluster}}
}

// currentVersion reads a resource's resource_version directly from the cluster,
// bypassing the service so the helper does not itself write an audit row and
// confuse an assertion about how many rows a write produced.
func currentVersion(t *testing.T, f *dualClusterFixture, clusterID string, kind Kind, namespace, name string) string {
	t.Helper()
	cluster, err := f.reg.Get(clusterID)
	if err != nil {
		t.Fatalf("get cluster %s: %v", clusterID, err)
	}
	resource, err := GetResource(context.Background(), cluster.Clientset(), kind, namespace, name)
	if err != nil {
		t.Fatalf("read %s/%s in %s: %v", kind, name, clusterID, err)
	}
	if resource.Summary.ResourceVersion == "" {
		t.Fatalf("%s/%s has no resource_version", kind, name)
	}
	return resource.Summary.ResourceVersion
}

// TestUpdateWorkloadImageAcrossKinds proves the image update works for all three
// workload kinds and reports the change.
func TestUpdateWorkloadImageAcrossKinds(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	for _, kind := range []Kind{KindDeployment, KindStatefulSet, KindDaemonSet} {
		t.Run(string(kind), func(t *testing.T) {
			version := currentVersion(t, f, "air", kind, fixtureNamespace, fixtureApp)
			outcome, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
				ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(kind),
				ResourceVersion: version, ContainerName: "app", Image: "air-image:v2",
			})
			if err != nil {
				t.Fatalf("update image: %v", err)
			}
			if !outcome.Accepted {
				t.Error("the write must be reported as accepted")
			}
			if len(outcome.Changes) != 1 {
				t.Fatalf("changes = %+v, want one", outcome.Changes)
			}
			change := outcome.Changes[0]
			if change.Field != "containers[app].image" {
				t.Errorf("field = %q", change.Field)
			}
			if change.Before != "air-image:v1" || change.After != "air-image:v2" {
				t.Errorf("change = %+v, want air-image:v1 -> air-image:v2", change)
			}
			// The read-back must show the new image.
			if outcome.Object.Workload == nil || len(outcome.Object.Workload.Containers) == 0 {
				t.Fatal("the read-back has no containers")
			}
			if got := outcome.Object.Workload.Containers[0].Image; got != "air-image:v2" {
				t.Errorf("read-back image = %q, want air-image:v2", got)
			}
			// The version must have moved.
			if outcome.ResourceVersion == version {
				t.Error("the resource_version must change after a write")
			}
		})
	}
}

// TestScaleWorkload proves scaling works for Deployment and StatefulSet, reports
// the replica change, and is refused for DaemonSet.
func TestScaleWorkload(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	for _, kind := range []Kind{KindDeployment, KindStatefulSet} {
		t.Run(string(kind), func(t *testing.T) {
			version := currentVersion(t, f, "tiger", kind, fixtureNamespace, fixtureApp)
			outcome, err := svc.ScaleWorkload(ctx, writerPrincipal(), ScaleWorkloadInput{
				ClusterID: "tiger", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(kind),
				ResourceVersion: version, Replicas: 5,
			})
			if err != nil {
				t.Fatalf("scale: %v", err)
			}
			if len(outcome.Changes) != 1 || outcome.Changes[0].Field != "replicas" {
				t.Fatalf("changes = %+v", outcome.Changes)
			}
			if outcome.Changes[0].After != "5" {
				t.Errorf("after = %q, want 5", outcome.Changes[0].After)
			}
			if outcome.Rollout.DesiredReplicas != 5 {
				t.Errorf("read-back desired replicas = %d, want 5", outcome.Rollout.DesiredReplicas)
			}
		})
	}

	t.Run("DaemonSet is refused", func(t *testing.T) {
		version := currentVersion(t, f, "air", KindDaemonSet, fixtureNamespace, fixtureApp)
		_, err := svc.ScaleWorkload(ctx, writerPrincipal(), ScaleWorkloadInput{
			ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(KindDaemonSet),
			ResourceVersion: version, Replicas: 3,
		})
		if !errors.Is(err, ErrScaleDaemonSet) {
			t.Fatalf("scale daemonset: %v, want ErrScaleDaemonSet", err)
		}
	})
}

// TestRestartWorkloadWritesTheAnnotation proves the restart writes the standard
// annotation and reports it.
func TestRestartWorkloadWritesTheAnnotation(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	for _, kind := range []Kind{KindDeployment, KindStatefulSet, KindDaemonSet} {
		t.Run(string(kind), func(t *testing.T) {
			version := currentVersion(t, f, "air", kind, fixtureNamespace, fixtureApp)
			outcome, err := svc.RestartWorkload(ctx, writerPrincipal(), RestartWorkloadInput{
				ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(kind),
				ResourceVersion: version,
			})
			if err != nil {
				t.Fatalf("restart: %v", err)
			}
			if len(outcome.Changes) != 1 {
				t.Fatalf("changes = %+v", outcome.Changes)
			}
			if !strings.Contains(outcome.Changes[0].Field, restartedAtAnnotation) {
				t.Errorf("field = %q, want it to name the restartedAt annotation", outcome.Changes[0].Field)
			}
			if outcome.Changes[0].After == "" {
				t.Error("the restart must record the timestamp it wrote")
			}
		})
	}
}

// TestWriteIsolatedBetweenClusters proves a write to air does not touch tiger's
// same-named resource.
func TestWriteIsolatedBetweenClusters(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	airVersion := currentVersion(t, f, "air", KindDeployment, fixtureNamespace, fixtureApp)
	tigerVersionBefore := currentVersion(t, f, "tiger", KindDeployment, fixtureNamespace, fixtureApp)

	if _, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(KindDeployment),
		ResourceVersion: airVersion, ContainerName: "app", Image: "air-image:v9",
	}); err != nil {
		t.Fatalf("update air: %v", err)
	}

	// tiger must be untouched: same version, same image.
	tiger, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "tiger", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("read tiger: %v", err)
	}
	if tiger.Summary.ResourceVersion != tigerVersionBefore {
		t.Errorf("tiger resource_version changed from %q to %q", tigerVersionBefore, tiger.Summary.ResourceVersion)
	}
	if got := tiger.Workload.Containers[0].Image; got != "tiger-image:v1" {
		t.Errorf("tiger image = %q, want it unchanged", got)
	}
	// And tiger must have received no write.
	if writes := f.tiger.writesFor(objectPath(KindDeployment, fixtureNamespace, fixtureApp)); len(writes) != 0 {
		t.Errorf("tiger received %d write(s)", len(writes))
	}
}

// TestStaleResourceVersionIsRefused proves a write based on an old version is
// refused and does not change the object.
func TestStaleResourceVersionIsRefused(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	stale := currentVersion(t, f, "air", KindDeployment, fixtureNamespace, fixtureApp)
	// Make a first write so the version moves on.
	if _, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(KindDeployment),
		ResourceVersion: stale, ContainerName: "app", Image: "air-image:v2",
	}); err != nil {
		t.Fatalf("first write: %v", err)
	}

	// A second write still using the original version must be refused.
	_, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(KindDeployment),
		ResourceVersion: stale, ContainerName: "app", Image: "air-image:v3",
	})
	if !errors.Is(err, ErrResourceVersionConflict) {
		t.Fatalf("stale write: %v, want ErrResourceVersionConflict", err)
	}
	// The conflict must name the current version so a caller can retry.
	var conflict *ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("error is %T, want *ConflictError", err)
	}
	if conflict.CurrentVersion == "" {
		t.Error("the conflict must report the current resource_version")
	}
	if !strings.Contains(err.Error(), conflict.CurrentVersion) {
		t.Errorf("message %q does not name the current version %q", err.Error(), conflict.CurrentVersion)
	}

	// The object must still hold the first write's value, not the refused one.
	current, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "air", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got := current.Workload.Containers[0].Image; got != "air-image:v2" {
		t.Errorf("image = %q, want the first write's value; the stale write must not have applied", got)
	}
}

// TestAPIServerConflictIsReported proves a 409 from the API server becomes the same
// conflict error, so a race between the version check and the update is caught.
func TestAPIServerConflictIsReported(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	version := currentVersion(t, f, "air", KindDeployment, fixtureNamespace, fixtureApp)
	// Force the API server to answer 409 even though the version matches, which is
	// exactly what a racing writer would cause.
	f.air.conflictPath(objectPath(KindDeployment, fixtureNamespace, fixtureApp))

	_, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(KindDeployment),
		ResourceVersion: version, ContainerName: "app", Image: "air-image:v2",
	})
	if !errors.Is(err, ErrResourceVersionConflict) {
		t.Fatalf("api conflict: %v, want ErrResourceVersionConflict", err)
	}
	var conflict *ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("error is %T, want *ConflictError", err)
	}
	// The re-read after the 409 must surface the current version.
	if conflict.CurrentVersion == "" {
		t.Error("the conflict must report the current resource_version")
	}

	// The object must be unchanged.
	current, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "air", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got := current.Workload.Containers[0].Image; got != "air-image:v1" {
		t.Errorf("image = %q, want the original value", got)
	}
}

// TestWriteRequiresResourceVersion proves the write cannot be sent without a
// version, so a blind overwrite is impossible.
func TestWriteRequiresResourceVersion(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	_, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(KindDeployment),
		ContainerName: "app", Image: "air-image:v2",
	})
	if !errors.Is(err, ErrResourceVersionRequired) {
		t.Fatalf("no version: %v, want ErrResourceVersionRequired", err)
	}
	if writes := f.air.writesFor(objectPath(KindDeployment, fixtureNamespace, fixtureApp)); len(writes) != 0 {
		t.Errorf("a write without a version must not reach the cluster, saw %d", len(writes))
	}
}

// TestWriteParameterBoundaries proves each invalid parameter is refused before any
// request.
func TestWriteParameterBoundaries(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()
	version := currentVersion(t, f, "air", KindDeployment, fixtureNamespace, fixtureApp)

	cases := []struct {
		name    string
		run     func() error
		wantErr error
	}{
		{
			name: "unknown container",
			run: func() error {
				_, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
					ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: "Deployment",
					ResourceVersion: version, ContainerName: "typo", Image: "x:v1",
				})
				return err
			},
			wantErr: ErrContainerNotInWorkload,
		},
		{
			name: "empty image",
			run: func() error {
				_, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
					ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: "Deployment",
					ResourceVersion: version, ContainerName: "app", Image: "  ",
				})
				return err
			},
			wantErr: ErrWriteFieldUnchanged,
		},
		{
			name: "negative replicas",
			run: func() error {
				_, err := svc.ScaleWorkload(ctx, writerPrincipal(), ScaleWorkloadInput{
					ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: "Deployment",
					ResourceVersion: version, Replicas: -1,
				})
				return err
			},
			wantErr: ErrReplicasInvalid,
		},
		{
			name: "replicas over the cap",
			run: func() error {
				_, err := svc.ScaleWorkload(ctx, writerPrincipal(), ScaleWorkloadInput{
					ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: "Deployment",
					ResourceVersion: version, Replicas: MaxReplicas + 1,
				})
				return err
			},
			wantErr: ErrReplicasInvalid,
		},
		{
			name: "unsupported kind for image update",
			run: func() error {
				_, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
					ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: "Service",
					ResourceVersion: version, ContainerName: "app", Image: "x:v1",
				})
				return err
			},
			wantErr: ErrWriteKindUnsupported,
		},
		{
			name: "missing namespace",
			run: func() error {
				_, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
					ClusterID: "air", Name: fixtureApp, Kind: "Deployment",
					ResourceVersion: version, ContainerName: "app", Image: "x:v1",
				})
				return err
			},
			wantErr: ErrNamespaceRequired,
		},
		{
			name: "unchanged image is refused",
			run: func() error {
				_, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
					ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: "Deployment",
					ResourceVersion: version, ContainerName: "app", Image: "air-image:v1",
				})
				return err
			},
			wantErr: ErrWriteFieldUnchanged,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.run()
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("err = %v, want %v", err, c.wantErr)
			}
		})
	}
}

// TestWriteRequiresWritePermission proves a read-only principal is refused and
// never reaches the cluster.
func TestWriteRequiresWritePermission(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()
	version := currentVersion(t, f, "air", KindDeployment, fixtureNamespace, fixtureApp)

	readOnly := Principal{Source: SourceMCP, Permission: PermissionRead, AllowedClusters: []string{EveryCluster}, TokenPrefix: "mcp_ro"}
	_, err := svc.UpdateWorkloadImage(ctx, readOnly, UpdateWorkloadImageInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(KindDeployment),
		ResourceVersion: version, ContainerName: "app", Image: "air-image:v2",
	})
	if !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("read-only write: %v, want ErrPermissionDenied", err)
	}
	if writes := f.air.writesFor(objectPath(KindDeployment, fixtureNamespace, fixtureApp)); len(writes) != 0 {
		t.Errorf("a denied write must not reach the cluster, saw %d", len(writes))
	}
}

// TestWriteDeniedForClusterOutsideAllowlist proves a token scoped to one cluster
// cannot write another.
func TestWriteDeniedForClusterOutsideAllowlist(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	version := currentVersion(t, f, "tiger", KindDeployment, fixtureNamespace, fixtureApp)
	onlyAir := Principal{Source: SourceMCP, Permission: PermissionWrite, AllowedClusters: []string{"air"}, TokenPrefix: "mcp_air"}
	_, err := svc.ScaleWorkload(ctx, onlyAir, ScaleWorkloadInput{
		ClusterID: "tiger", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(KindDeployment),
		ResourceVersion: version, Replicas: 9,
	})
	if !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("cross-cluster write: %v, want ErrPermissionDenied", err)
	}
	if writes := f.tiger.writesFor(objectPath(KindDeployment, fixtureNamespace, fixtureApp)); len(writes) != 0 {
		t.Errorf("a denied write must not reach tiger, saw %d", len(writes))
	}
}

// TestWriteAuditCarriesBeforeAndAfter proves every write records one audit row with
// the actor, source, target, operation and the before/after values.
func TestWriteAuditCarriesBeforeAndAfter(t *testing.T) {
	f := newDualClusterFixture(t)
	sink := &captureSink{}
	svc := NewService(f.reg, WithAuditSink(sink))
	ctx := context.Background()
	version := currentVersion(t, f, "air", KindDeployment, fixtureNamespace, fixtureApp)

	if _, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(KindDeployment),
		ResourceVersion: version, ContainerName: "app", Image: "air-image:v2",
	}); err != nil {
		t.Fatalf("update: %v", err)
	}

	entries := sink.entries()
	if len(entries) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(entries))
	}
	entry := entries[0]
	if entry.Action != OperationUpdateWorkloadImage {
		t.Errorf("action = %q", entry.Action)
	}
	if entry.Source != SourceAPI || entry.ActorEmail != "ops@example.com" {
		t.Errorf("identity = %+v", entry)
	}
	if entry.Metadata[MetadataClusterID] != "air" || entry.Metadata[MetadataNamespace] != fixtureNamespace {
		t.Errorf("target = %+v", entry.Metadata)
	}
	if entry.Metadata[MetadataResourceKind] != "Deployment" || entry.Metadata[MetadataResourceName] != fixtureApp {
		t.Errorf("resource = %+v", entry.Metadata)
	}
	if !entry.Success {
		t.Errorf("entry recorded a failure: %s", entry.Error)
	}
	if entry.Metadata[MetadataResult] != "accepted" {
		t.Errorf("result = %q", entry.Metadata[MetadataResult])
	}
	before := entry.Metadata[MetadataBefore]
	after := entry.Metadata[MetadataAfter]
	if !strings.Contains(before, "air-image:v1") || !strings.Contains(after, "air-image:v2") {
		t.Errorf("before/after = %q / %q, want the image change", before, after)
	}
}

// TestRejectedWriteIsAudited proves a refused write still records a row, so an
// operator can see attempts that never applied.
func TestRejectedWriteIsAudited(t *testing.T) {
	f := newDualClusterFixture(t)
	sink := &captureSink{}
	svc := NewService(f.reg, WithAuditSink(sink))
	ctx := context.Background()

	// A read-only principal's attempt.
	readOnly := Principal{Source: SourceMCP, Permission: PermissionRead, AllowedClusters: []string{EveryCluster}, TokenPrefix: "mcp_ro"}
	version := currentVersion(t, f, "air", KindDeployment, fixtureNamespace, fixtureApp)
	if _, err := svc.UpdateWorkloadImage(ctx, readOnly, UpdateWorkloadImageInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(KindDeployment),
		ResourceVersion: version, ContainerName: "app", Image: "x:v1",
	}); err == nil {
		t.Fatal("expected a denial")
	}

	entries := sink.entries()
	if len(entries) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(entries))
	}
	entry := entries[0]
	if entry.Success {
		t.Error("a denied write must be recorded as a failure")
	}
	if entry.Source != SourceMCP || entry.TokenPrefix != "mcp_ro" {
		t.Errorf("denied entry identity = %+v", entry)
	}
	if entry.Metadata[MetadataResult] != "rejected" {
		t.Errorf("result = %q, want rejected", entry.Metadata[MetadataResult])
	}
}

// TestWriteAuditNeverCarriesCredential proves the audit row for a write holds no
// credential or kubeconfig path.
func TestWriteAuditNeverCarriesCredential(t *testing.T) {
	f := newDualClusterFixture(t)
	sink := &captureSink{}
	svc := NewService(f.reg, WithAuditSink(sink))
	ctx := context.Background()
	version := currentVersion(t, f, "air", KindDeployment, fixtureNamespace, fixtureApp)

	if _, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(KindDeployment),
		ResourceVersion: version, ContainerName: "app", Image: "air-image:v2",
	}); err != nil {
		t.Fatalf("update: %v", err)
	}

	for _, entry := range sink.entries() {
		text := dumpAuditEntry(entry)
		for _, secret := range []string{"MARKER-air-token", "MARKER-tiger-token", "kubeconfig", "BEGIN CERTIFICATE", ".kubeconfig"} {
			if strings.Contains(text, secret) {
				t.Errorf("write audit leaked %q: %s", secret, text)
			}
		}
	}
}

// TestWorkloadDetailReportsRestartedAt is the N3 backend half.
//
// The restartedAt annotation lives on the pod template, not the object's own
// metadata, so it never appears in Resource.Annotations. The detail view must report
// it explicitly, otherwise a client cannot show the previous value in a restart
// confirmation and renders "—" even for a workload that was restarted.
func TestWorkloadDetailReportsRestartedAt(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	// Before any restart the value is empty.
	before, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "air", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if before.Workload.RestartedAt != "" {
		t.Errorf("restarted_at = %q, want empty before any restart", before.Workload.RestartedAt)
	}

	// Restart, then read the value back through the detail view.
	version := currentVersion(t, f, "air", KindDeployment, fixtureNamespace, fixtureApp)
	outcome, err := svc.RestartWorkload(ctx, writerPrincipal(), RestartWorkloadInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(KindDeployment),
		ResourceVersion: version,
	})
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	wrote := outcome.Changes[0].After

	after, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "air", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if after.Workload.RestartedAt != wrote {
		t.Errorf("restarted_at = %q, want the value the restart wrote %q", after.Workload.RestartedAt, wrote)
	}
	// And it must NOT be in the top-level annotations, which is what the client
	// previously (and wrongly) read.
	if _, present := after.Annotations[restartedAtAnnotation]; present {
		t.Error("the restart annotation must not appear in the object's own annotations")
	}
}
