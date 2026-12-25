package k8s

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/orvice/neo-line/internal/store"
)

// The manual recovery test.
//
// This is the acceptance criterion that ties the whole feature together: an
// operator changes something, then decides to undo it using only what the audit log
// recorded. The test therefore drives the real recovery path — read the audit row,
// extract the original value from its before field, and submit it through the same
// public write API — rather than asserting on a helper.

// TestManualRecoveryOfWorkloadImage proves a workload image change can be reverted
// from the audit record alone.
func TestManualRecoveryOfWorkloadImage(t *testing.T) {
	f := newDualClusterFixture(t)
	sink := &captureSink{}
	svc := NewService(f.reg, WithAuditSink(sink))
	ctx := context.Background()

	// 1. Read the original state, then change it.
	originalVersion := currentVersion(t, f, "air", KindDeployment, fixtureNamespace, fixtureApp)
	if _, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(KindDeployment),
		ResourceVersion: originalVersion, ContainerName: "app", Image: "air-image:broken",
	}); err != nil {
		t.Fatalf("change: %v", err)
	}

	// 2. Recover the original image from the audit row, exactly as an operator
	// reading the audit page would.
	entry := lastWriteEntry(t, sink, OperationUpdateWorkloadImage)
	originalImage := auditBeforeValue(t, entry, "containers[app].image")

	// 3. Re-read the object to get the current version, then submit the original
	// value back through the public write API.
	currentRead, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "air", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if _, err := svc.UpdateWorkloadImage(ctx, writerPrincipal(), UpdateWorkloadImageInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(KindDeployment),
		ResourceVersion: currentRead.Summary.ResourceVersion, ContainerName: "app", Image: originalImage,
	}); err != nil {
		t.Fatalf("recover: %v", err)
	}

	// 4. Read back and confirm the object matches the original.
	recovered, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "air", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if got := recovered.Workload.Containers[0].Image; got != "air-image:v1" {
		t.Errorf("recovered image = %q, want the original air-image:v1", got)
	}

	// The recovery itself must have been audited, so the full history is
	// reconstructable.
	recoveryEntry := lastWriteEntry(t, sink, OperationUpdateWorkloadImage)
	if recoveryEntry.entry.Metadata[MetadataAfter] != "containers[app].image=air-image:v1" {
		t.Errorf("recovery audit after = %q", recoveryEntry.entry.Metadata[MetadataAfter])
	}
}

// TestManualRecoveryOfWorkloadReplicas proves a scale change can be reverted from
// the audit record.
func TestManualRecoveryOfWorkloadReplicas(t *testing.T) {
	f := newDualClusterFixture(t)
	sink := &captureSink{}
	svc := NewService(f.reg, WithAuditSink(sink))
	ctx := context.Background()

	originalVersion := currentVersion(t, f, "tiger", KindDeployment, fixtureNamespace, fixtureApp)
	if _, err := svc.ScaleWorkload(ctx, writerPrincipal(), ScaleWorkloadInput{
		ClusterID: "tiger", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(KindDeployment),
		ResourceVersion: originalVersion, Replicas: 11,
	}); err != nil {
		t.Fatalf("scale: %v", err)
	}

	entry := lastWriteEntry(t, sink, OperationScaleWorkload)
	originalReplicas := auditBeforeValue(t, entry, "replicas")
	count, err := strconv.ParseInt(originalReplicas, 10, 32)
	if err != nil {
		t.Fatalf("audit before value %q is not a replica count: %v", originalReplicas, err)
	}

	currentRead, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "tiger", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if _, err := svc.ScaleWorkload(ctx, writerPrincipal(), ScaleWorkloadInput{
		ClusterID: "tiger", Namespace: fixtureNamespace, Name: fixtureApp, Kind: string(KindDeployment),
		ResourceVersion: currentRead.Summary.ResourceVersion, Replicas: int32(count),
	}); err != nil {
		t.Fatalf("recover: %v", err)
	}

	recovered, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "tiger", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if got := recovered.Workload.DesiredReplicas; got != 3 {
		t.Errorf("recovered replicas = %d, want the original 3", got)
	}
}

// TestManualRecoveryOfIngressRoute proves an Ingress route change can be reverted
// from the audit record.
func TestManualRecoveryOfIngressRoute(t *testing.T) {
	f := newDualClusterFixture(t)
	sink := &captureSink{}
	svc := NewService(f.reg, WithAuditSink(sink))
	ctx := context.Background()

	originalVersion := currentVersion(t, f, "air", KindIngress, fixtureNamespace, fixtureApp)
	if _, err := svc.UpdateIngress(ctx, writerPrincipal(), UpdateIngressInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, ResourceVersion: originalVersion,
		Rules: []IngressRule{{
			Host: "air.example.test",
			Paths: []IngressPath{{
				Path: "/broken", PathType: "Prefix", Backend: IngressBackend{ServiceName: "wrong", ServicePort: 9999},
			}},
		}},
		TLS: []IngressTLS{{Hosts: []string{"air.example.test"}, SecretName: "air-tls-secret"}},
	}); err != nil {
		t.Fatalf("change: %v", err)
	}

	// The audit row records the original route. An operator reconstructs it from
	// that string; the test parses it the same way. The before field is
	// "field=value", so the route is the value part.
	entry := lastWriteEntry(t, sink, OperationUpdateIngress)
	originalRoute := auditBeforeValue(t, entry, "spec.rules+spec.tls")
	if !strings.Contains(originalRoute, "/api") || !strings.Contains(originalRoute, "api:80") {
		t.Fatalf("audit before = %q, want it to describe the original route", originalRoute)
	}

	// Rebuild the original route and submit it.
	currentRead, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "air", Kind: string(KindIngress), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if _, err := svc.UpdateIngress(ctx, writerPrincipal(), UpdateIngressInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp,
		ResourceVersion: currentRead.Summary.ResourceVersion,
		Rules: []IngressRule{{
			Host: "air.example.test",
			Paths: []IngressPath{{
				Path: "/api", PathType: "Prefix", Backend: IngressBackend{ServiceName: "api", ServicePort: 80},
			}},
		}},
		TLS: []IngressTLS{{Hosts: []string{"air.example.test"}, SecretName: "air-tls-secret"}},
	}); err != nil {
		t.Fatalf("recover: %v", err)
	}

	// Confirm the stored routing matches the original.
	recovered, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "air", Kind: string(KindIngress), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	path := recovered.Ingress.Rules[0].Paths[0]
	if path.Path != "/api" || path.Backend.ServiceName != "api" || path.Backend.ServicePort != 80 {
		t.Errorf("recovered route = %+v, want the original /api -> api:80", path)
	}
	if got := recovered.Ingress.TLS[0].SecretName; got != "air-tls-secret" {
		t.Errorf("recovered tls = %q", got)
	}

	// The rendered route must be identical to what the audit recorded as before,
	// which is what makes the audit value sufficient for recovery.
	if got := renderIngressRoute(recovered.Ingress); got != originalRoute {
		t.Errorf("recovered route rendering = %q, want it to match the audit before value %q", got, originalRoute)
	}
}

// lastWriteEntry returns the most recent audit row for an operation.
func lastWriteEntry(t *testing.T, sink *captureSink, operation string) auditEntryForTest {
	t.Helper()
	entries := sink.entries()
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Action == operation {
			return auditEntryForTest{entry: entries[i]}
		}
	}
	t.Fatalf("no audit entry for %q", operation)
	return auditEntryForTest{}
}

// auditEntryForTest wraps a stored audit row so the helpers below read clearly.
type auditEntryForTest struct {
	entry store.AuditLog
}

// auditBeforeValue extracts one field's original value from the row's before field.
//
// The before field is a "field=value; field=value" string. Parsing it here mirrors
// what an operator does when reading the audit page, and it is why the format is
// deliberately simple and ordered.
func auditBeforeValue(t *testing.T, entry auditEntryForTest, field string) string {
	t.Helper()
	before := entry.entry.Metadata[MetadataBefore]
	if before == "" {
		t.Fatalf("the audit row has no before value: %+v", entry.entry.Metadata)
	}
	for _, part := range strings.Split(before, "; ") {
		key, value, found := strings.Cut(part, "=")
		if !found {
			continue
		}
		if strings.TrimSpace(key) == field {
			return value
		}
	}
	t.Fatalf("the audit before value %q has no field %q", before, field)
	return ""
}
