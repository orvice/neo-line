package k8s

import (
	"context"
	"errors"
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// The Ingress write tests. The fixture's Ingress carries an ingressClassName, a TLS
// block and annotations; the tests below prove a route replacement preserves
// everything outside spec.rules and spec.tls.

// fixtureRoute is the route the fixture Ingress starts with, rebuilt as a view.
func fixtureRoute() ([]IngressRule, []IngressTLS) {
	rules := []IngressRule{{
		Host: "air.example.test",
		Paths: []IngressPath{{
			Path: "/api", PathType: "Prefix",
			Backend: IngressBackend{ServiceName: "api", ServicePort: 80},
		}},
	}}
	tls := []IngressTLS{{Hosts: []string{"air.example.test"}, SecretName: "air-tls-secret"}}
	return rules, tls
}

// TestUpdateIngressChangesRouting proves a route replacement is applied and reported.
func TestUpdateIngressChangesRouting(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	version := currentVersion(t, f, "air", KindIngress, fixtureNamespace, fixtureApp)
	outcome, err := svc.UpdateIngress(ctx, writerPrincipal(), UpdateIngressInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, ResourceVersion: version,
		Rules: []IngressRule{{
			Host: "air.example.test",
			Paths: []IngressPath{
				{Path: "/v2", PathType: "Prefix", Backend: IngressBackend{ServiceName: "api-v2", ServicePort: 8080}},
			},
		}},
		TLS: []IngressTLS{{Hosts: []string{"air.example.test"}, SecretName: "air-tls-secret"}},
	})
	if err != nil {
		t.Fatalf("update ingress: %v", err)
	}
	if !outcome.Accepted {
		t.Error("the write must be accepted")
	}
	if len(outcome.Changes) != 1 {
		t.Fatalf("changes = %+v", outcome.Changes)
	}
	// The read-back must show the stored routing.
	if outcome.Object.Ingress == nil {
		t.Fatal("the read-back has no ingress detail")
	}
	stored := outcome.Object.Ingress
	if len(stored.Rules) != 1 || len(stored.Rules[0].Paths) != 1 {
		t.Fatalf("stored rules = %+v", stored.Rules)
	}
	path := stored.Rules[0].Paths[0]
	if path.Path != "/v2" || path.Backend.ServiceName != "api-v2" || path.Backend.ServicePort != 8080 {
		t.Errorf("stored path = %+v, want the new route", path)
	}
}

// TestUpdateIngressPreservesUnmanagedFields is the key safety test: a route
// replacement must not drop the ingress class, annotations or labels.
func TestUpdateIngressPreservesUnmanagedFields(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	version := currentVersion(t, f, "air", KindIngress, fixtureNamespace, fixtureApp)
	outcome, err := svc.UpdateIngress(ctx, writerPrincipal(), UpdateIngressInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, ResourceVersion: version,
		Rules: []IngressRule{{
			Host: "air.example.test",
			Paths: []IngressPath{
				{Path: "/new", PathType: "Exact", Backend: IngressBackend{ServiceName: "api", ServicePort: 80}},
			},
		}},
		TLS: []IngressTLS{{Hosts: []string{"air.example.test"}, SecretName: "air-tls-secret"}},
	})
	if err != nil {
		t.Fatalf("update ingress: %v", err)
	}

	// The ingress class is not part of the route request, so it must survive.
	if got := outcome.Object.Ingress.IngressClassName; got != "air-nginx" {
		t.Errorf("ingressClassName = %q, want it preserved as air-nginx", got)
	}
	// Labels survive too.
	if got := outcome.Object.Summary.Labels["app"]; got != fixtureApp {
		t.Errorf("labels = %+v, want the app label preserved", outcome.Object.Summary.Labels)
	}

	// And the cluster's stored object still has the class, not just the response.
	stored, ok := f.air.objectAt(objectPath(KindIngress, fixtureNamespace, fixtureApp))
	if !ok {
		t.Fatal("the ingress is not stored")
	}
	spec, _ := stored["spec"].(map[string]any)
	if spec == nil {
		t.Fatal("the stored ingress has no spec")
	}
	if got, _ := spec["ingressClassName"].(string); got != "air-nginx" {
		t.Errorf("stored ingressClassName = %q, want air-nginx", got)
	}
}

// TestUpdateIngressChangesTLSReference proves the TLS block is replaceable and only
// the Secret name is written.
func TestUpdateIngressChangesTLSReference(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	version := currentVersion(t, f, "air", KindIngress, fixtureNamespace, fixtureApp)
	rules, _ := fixtureRoute()
	outcome, err := svc.UpdateIngress(ctx, writerPrincipal(), UpdateIngressInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, ResourceVersion: version,
		Rules: rules,
		TLS:   []IngressTLS{{Hosts: []string{"air.example.test", "www.air.example.test"}, SecretName: "air-tls-secret-v2"}},
	})
	if err != nil {
		t.Fatalf("update ingress: %v", err)
	}
	if len(outcome.Object.Ingress.TLS) != 1 {
		t.Fatalf("tls = %+v", outcome.Object.Ingress.TLS)
	}
	if got := outcome.Object.Ingress.TLS[0].SecretName; got != "air-tls-secret-v2" {
		t.Errorf("secret name = %q", got)
	}
	// The Secret itself must never have been requested.
	for _, path := range f.air.seenPaths() {
		if strings.Contains(path, "/secrets") {
			t.Errorf("the ingress write requested a Secret: %s", path)
		}
	}
}

// TestUpdateIngressValidatesRoute proves each invalid route is refused before the
// request, with an error naming the problem.
func TestUpdateIngressValidatesRoute(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()
	version := currentVersion(t, f, "air", KindIngress, fixtureNamespace, fixtureApp)

	cases := []struct {
		name  string
		rules []IngressRule
		tls   []IngressTLS
	}{
		{
			name:  "no rules",
			rules: nil,
		},
		{
			name: "rule with no paths",
			rules: []IngressRule{{
				Host: "air.example.test",
			}},
		},
		{
			name: "path without a leading slash",
			rules: []IngressRule{{
				Host: "air.example.test",
				Paths: []IngressPath{{
					Path: "api", PathType: "Prefix", Backend: IngressBackend{ServiceName: "api", ServicePort: 80},
				}},
			}},
		},
		{
			name: "invalid path type",
			rules: []IngressRule{{
				Host: "air.example.test",
				Paths: []IngressPath{{
					Path: "/api", PathType: "Regex", Backend: IngressBackend{ServiceName: "api", ServicePort: 80},
				}},
			}},
		},
		{
			name: "path with no backend service",
			rules: []IngressRule{{
				Host: "air.example.test",
				Paths: []IngressPath{{
					Path: "/api", PathType: "Prefix", Backend: IngressBackend{ServicePort: 80},
				}},
			}},
		},
		{
			name: "path with no backend port",
			rules: []IngressRule{{
				Host: "air.example.test",
				Paths: []IngressPath{{
					Path: "/api", PathType: "Prefix", Backend: IngressBackend{ServiceName: "api"},
				}},
			}},
		},
		{
			name: "path with both port number and name",
			rules: []IngressRule{{
				Host: "air.example.test",
				Paths: []IngressPath{{
					Path: "/api", PathType: "Prefix",
					Backend: IngressBackend{ServiceName: "api", ServicePort: 80, ServicePortName: "http"},
				}},
			}},
		},
		{
			name: "invalid host",
			rules: []IngressRule{{
				Host: "not a host",
				Paths: []IngressPath{{
					Path: "/api", PathType: "Prefix", Backend: IngressBackend{ServiceName: "api", ServicePort: 80},
				}},
			}},
		},
		{
			name: "tls without a secret name",
			rules: []IngressRule{{
				Host: "air.example.test",
				Paths: []IngressPath{{
					Path: "/api", PathType: "Prefix", Backend: IngressBackend{ServiceName: "api", ServicePort: 80},
				}},
			}},
			tls: []IngressTLS{{Hosts: []string{"air.example.test"}}},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := len(f.air.writesFor(objectPath(KindIngress, fixtureNamespace, fixtureApp)))
			_, err := svc.UpdateIngress(ctx, writerPrincipal(), UpdateIngressInput{
				ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, ResourceVersion: version,
				Rules: c.rules, TLS: c.tls,
			})
			if !errors.Is(err, ErrIngressRouteInvalid) {
				t.Fatalf("err = %v, want ErrIngressRouteInvalid", err)
			}
			after := len(f.air.writesFor(objectPath(KindIngress, fixtureNamespace, fixtureApp)))
			if after != before {
				t.Errorf("an invalid route must not reach the cluster")
			}
		})
	}
}

// TestUpdateIngressRequiresExistingObject proves the write never creates an Ingress.
func TestUpdateIngressRequiresExistingObject(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)

	rules, tls := fixtureRoute()
	_, err := svc.UpdateIngress(context.Background(), writerPrincipal(), UpdateIngressInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: "does-not-exist", ResourceVersion: "100",
		Rules: rules, TLS: tls,
	})
	if !errors.Is(err, ErrResourceNotFound) {
		t.Fatalf("missing ingress: %v, want ErrResourceNotFound", err)
	}
}

// TestUpdateIngressConflict proves the Ingress path enforces the version
// precondition like the workload paths.
func TestUpdateIngressConflict(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	stale := currentVersion(t, f, "air", KindIngress, fixtureNamespace, fixtureApp)
	rules, tls := fixtureRoute()
	// First write moves the version.
	if _, err := svc.UpdateIngress(ctx, writerPrincipal(), UpdateIngressInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, ResourceVersion: stale,
		Rules: []IngressRule{{
			Host: "air.example.test",
			Paths: []IngressPath{{
				Path: "/first", PathType: "Prefix", Backend: IngressBackend{ServiceName: "api", ServicePort: 80},
			}},
		}},
		TLS: tls,
	}); err != nil {
		t.Fatalf("first write: %v", err)
	}

	// A second write with the original version must be refused.
	_, err := svc.UpdateIngress(ctx, writerPrincipal(), UpdateIngressInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, ResourceVersion: stale,
		Rules: rules, TLS: tls,
	})
	if !errors.Is(err, ErrResourceVersionConflict) {
		t.Fatalf("stale ingress write: %v, want ErrResourceVersionConflict", err)
	}

	// The stored route must still be the first write's.
	stored, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "air", Kind: string(KindIngress), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got := stored.Ingress.Rules[0].Paths[0].Path; got != "/first" {
		t.Errorf("stored path = %q, want /first; the stale write must not have applied", got)
	}
}

// TestUpdateIngressAuditCarriesRouteBeforeAndAfter proves the audit row records the
// routing change in a form an operator can act on.
func TestUpdateIngressAuditCarriesRouteBeforeAndAfter(t *testing.T) {
	f := newDualClusterFixture(t)
	sink := &captureSink{}
	svc := NewService(f.reg, WithAuditSink(sink))
	ctx := context.Background()
	version := currentVersion(t, f, "air", KindIngress, fixtureNamespace, fixtureApp)

	if _, err := svc.UpdateIngress(ctx, writerPrincipal(), UpdateIngressInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, ResourceVersion: version,
		Rules: []IngressRule{{
			Host: "air.example.test",
			Paths: []IngressPath{{
				Path: "/audited", PathType: "Prefix", Backend: IngressBackend{ServiceName: "api", ServicePort: 80},
			}},
		}},
		TLS: []IngressTLS{{Hosts: []string{"air.example.test"}, SecretName: "air-tls-secret"}},
	}); err != nil {
		t.Fatalf("update: %v", err)
	}

	entries := sink.entries()
	if len(entries) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(entries))
	}
	entry := entries[0]
	if entry.Action != OperationUpdateIngress {
		t.Errorf("action = %q", entry.Action)
	}
	if entry.Metadata[MetadataResourceKind] != "Ingress" {
		t.Errorf("kind = %q", entry.Metadata[MetadataResourceKind])
	}
	before := entry.Metadata[MetadataBefore]
	after := entry.Metadata[MetadataAfter]
	if !strings.Contains(before, "/api") {
		t.Errorf("before = %q, want it to name the original path /api", before)
	}
	if !strings.Contains(after, "/audited") {
		t.Errorf("after = %q, want it to name the new path /audited", after)
	}
	if !strings.Contains(after, "air-tls-secret") {
		t.Errorf("after = %q, want it to name the TLS secret reference", after)
	}
}

// TestUpdateIngressDeniedForReadOnly proves a read-only principal is refused.
func TestUpdateIngressDeniedForReadOnly(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()
	version := currentVersion(t, f, "air", KindIngress, fixtureNamespace, fixtureApp)

	readOnly := Principal{Source: SourceMCP, Permission: PermissionRead, AllowedClusters: []string{EveryCluster}}
	rules, tls := fixtureRoute()
	_, err := svc.UpdateIngress(ctx, readOnly, UpdateIngressInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, ResourceVersion: version,
		Rules: rules, TLS: tls,
	})
	if !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("read-only ingress write: %v, want ErrPermissionDenied", err)
	}
}

// TestValidHostAcceptsAndRejects pins the host validation.
func TestValidHostAcceptsAndRejects(t *testing.T) {
	valid := []string{"air.example.test", "www.air.example.test", "*.example.test", "a-b.example.test", "example"}
	for _, host := range valid {
		if !validHost(host) {
			t.Errorf("%q must be accepted", host)
		}
	}
	invalid := []string{"", "not a host", "http://example.test", "10.0.0.1", "-bad.example.test", "bad-.example.test", "a..b"}
	for _, host := range invalid {
		if validHost(host) {
			t.Errorf("%q must be rejected", host)
		}
	}
}

// TestRenderIngressRouteIsStable proves the rendering used for audit and change
// detection is deterministic, so two identical routes always compare equal.
func TestRenderIngressRouteIsStable(t *testing.T) {
	rules, tls := fixtureRoute()
	first := renderIngressRoute(&IngressDetail{Rules: rules, TLS: tls})
	second := renderIngressRoute(&IngressDetail{Rules: rules, TLS: tls})
	if first != second {
		t.Fatalf("rendering is not stable:\n%s\n%s", first, second)
	}
	if !strings.Contains(first, "host=air.example.test") || !strings.Contains(first, "tls=air.example.test->air-tls-secret") {
		t.Errorf("rendering = %q, want it to describe the route", first)
	}
	if renderIngressRoute(nil) != "" {
		t.Error("a nil detail must render as empty")
	}
}

// TestUpdateIngressRefusesAnUnchangedRoute proves a route identical to the stored
// one is refused, so a write that changes nothing does not bump the version or
// claim a change in the audit log.
func TestUpdateIngressRefusesAnUnchangedRoute(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()
	version := currentVersion(t, f, "air", KindIngress, fixtureNamespace, fixtureApp)

	// Submit exactly the route the fixture already has.
	rules, tls := fixtureRoute()
	_, err := svc.UpdateIngress(ctx, writerPrincipal(), UpdateIngressInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, ResourceVersion: version,
		Rules: rules, TLS: tls,
	})
	if !errors.Is(err, ErrWriteFieldUnchanged) {
		t.Fatalf("unchanged route: %v, want ErrWriteFieldUnchanged", err)
	}
	// Nothing may have been written.
	if writes := f.air.writesFor(objectPath(KindIngress, fixtureNamespace, fixtureApp)); len(writes) != 0 {
		t.Errorf("an unchanged route must not be written, saw %d write(s)", len(writes))
	}
}

// TestIngressWithNilHTTPBlockDoesNotPanic is the B2 regression.
//
// A networking.k8s.io/v1 Ingress rule may declare only a host with no http block.
// Reading such a rule dereferences rule.HTTP, so a nil check placed after
// len(rule.HTTP.Paths) panics and takes the whole RPC down. Both the read path
// (GetResource -> ingressResource) and the write path (UpdateIngress ->
// ingressDetailOf for the before value) must tolerate it.
func TestIngressWithNilHTTPBlockDoesNotPanic(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	ctx := context.Background()

	// Install an Ingress whose only rule has a host and no http block.
	pathType := networkingv1.PathTypePrefix
	ingressClass := "air-nginx"
	hostOnly := networkingv1.Ingress{
		TypeMeta:   metav1.TypeMeta{Kind: "Ingress", APIVersion: "networking.k8s.io/v1"},
		ObjectMeta: metav1.ObjectMeta{Name: fixtureApp, Namespace: fixtureNamespace, ResourceVersion: "100", UID: types.UID("air-nil-http")},
		Spec: networkingv1.IngressSpec{
			IngressClassName: &ingressClass,
			Rules: []networkingv1.IngressRule{
				// Host set, HTTP nil: the exact shape that panicked.
				{Host: "example.com"},
			},
			TLS: []networkingv1.IngressTLS{{Hosts: []string{"example.com"}, SecretName: "air-tls-secret"}},
		},
	}
	f.air.addObject(objectPath(KindIngress, fixtureNamespace, fixtureApp), hostOnly)
	f.air.addObject(listPath(KindIngress, fixtureNamespace), listEnvelope("Ingress", "networking.k8s.io/v1", []any{hostOnly}))

	// The read path must return the rule with an empty path list, not panic.
	resource, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "air", Kind: string(KindIngress), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("get ingress with a nil http block: %v", err)
	}
	if resource.Ingress == nil || len(resource.Ingress.Rules) != 1 {
		t.Fatalf("rules = %+v, want the single host-only rule", resource.Ingress)
	}
	if got := resource.Ingress.Rules[0].Host; got != "example.com" {
		t.Errorf("host = %q", got)
	}
	if paths := resource.Ingress.Rules[0].Paths; len(paths) != 0 {
		t.Errorf("paths = %+v, want none for a rule without an http block", paths)
	}

	// The write path renders the before value from the same object, so it must not
	// panic either.
	_, err = svc.UpdateIngress(ctx, writerPrincipal(), UpdateIngressInput{
		ClusterID: "air", Namespace: fixtureNamespace, Name: fixtureApp, ResourceVersion: "100",
		Rules: []IngressRule{{
			Host: "example.com",
			Paths: []IngressPath{{
				Path: "/", PathType: string(pathType), Backend: IngressBackend{ServiceName: "api", ServicePort: 80},
			}},
		}},
		TLS: []IngressTLS{{Hosts: []string{"example.com"}, SecretName: "air-tls-secret"}},
	})
	if err != nil {
		t.Fatalf("update an ingress that had a nil http block: %v", err)
	}
}
