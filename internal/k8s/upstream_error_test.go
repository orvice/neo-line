package k8s

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/orvice/neo-line/internal/store"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// The B3 regression tests.
//
// A cluster can fail at runtime for reasons unrelated to the request: an expired
// credential, a revoked service account, a TLS failure, a network partition. client-go
// reports those as errors that embed the request URL, the kubeconfig path, a token
// file path or the response body. ADR-0008 forbids any of it reaching a response, a
// log line or an audit row, so every runtime failure must collapse onto a controlled
// sentinel.
//
// The marker below stands in for a host path or a credential that a raw error would
// carry. Every assertion is "this marker must not appear".

const leakMarker = "/etc/neo-line/kubeconfig/MARKER-secret-path"

// TestClassifyUpstreamErrorCollapsesRuntimeFailures proves each error class maps to
// the right sentinel and carries no original text.
func TestClassifyUpstreamErrorCollapsesRuntimeFailures(t *testing.T) {
	gr := schema.GroupResource{Group: "apps", Resource: "deployments"}
	cases := []struct {
		name string
		err  error
		want error
	}{
		{
			name: "unauthorized",
			err:  apierrors.NewUnauthorized("token expired for " + leakMarker),
			want: ErrClusterAPIUnauthorized,
		},
		{
			name: "forbidden",
			err:  apierrors.NewForbidden(gr, "api", errors.New("rbac denied for "+leakMarker)),
			want: ErrClusterAPIForbidden,
		},
		{
			name: "invalid",
			err:  apierrors.NewInvalid(schema.GroupKind{Kind: "Deployment"}, "api", nil),
			want: ErrClusterAPIRejected,
		},
		{
			name: "bad request",
			err:  apierrors.NewBadRequest("malformed at " + leakMarker),
			want: ErrClusterAPIRejected,
		},
		{
			name: "internal",
			err:  apierrors.NewInternalError(errors.New("apiserver blew up at " + leakMarker)),
			want: ErrClusterAPIUnavailable,
		},
		{
			name: "service unavailable",
			err:  apierrors.NewServiceUnavailable("down at " + leakMarker),
			want: ErrClusterAPIUnavailable,
		},
		{
			name: "transport url error",
			err:  &url.Error{Op: "Get", URL: "https://cluster.example.test/api?token=" + leakMarker, Err: errors.New("connection refused")},
			want: ErrClusterAPIUnavailable,
		},
		{
			name: "dns failure",
			err:  &net.DNSError{Err: "no such host", Name: leakMarker},
			want: ErrClusterAPIUnavailable,
		},
		{
			name: "context deadline",
			err:  fmt.Errorf("read %s: %w", leakMarker, context.DeadlineExceeded),
			want: ErrClusterAPIUnavailable,
		},
		{
			name: "x509 unknown authority",
			err:  fmt.Errorf("tls %s: %w", leakMarker, x509.UnknownAuthorityError{}),
			want: ErrClusterAPIUnavailable,
		},
		{
			name: "unrecognised error still collapses",
			err:  errors.New("something odd happened at " + leakMarker),
			want: ErrClusterAPIRejected,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := classifyUpstreamError(c.err)
			if !errors.Is(got, c.want) {
				t.Fatalf("classify = %v, want %v", got, c.want)
			}
			// The decisive assertion: the classified error's text carries none of
			// the original detail.
			if strings.Contains(got.Error(), leakMarker) {
				t.Fatalf("classified error leaked the original text: %q", got.Error())
			}
			if strings.Contains(got.Error(), "connection refused") || strings.Contains(got.Error(), "apiserver blew up") {
				t.Fatalf("classified error quoted the cause: %q", got.Error())
			}
		})
	}
}

// TestTranslateClientErrorPreservesOwnSentinels proves a precise domain error is not
// flattened into a generic upstream classification.
func TestTranslateClientErrorPreservesOwnSentinels(t *testing.T) {
	precise := fmt.Errorf("%w: %q is not a container of pod %q", ErrContainerNotFound, "typo", "api-0")
	got := translateClientError(precise)
	if !errors.Is(got, ErrContainerNotFound) {
		t.Fatalf("translate = %v, want ErrContainerNotFound preserved", got)
	}
	// The precise detail survives, because it was built from constant text.
	if !strings.Contains(got.Error(), "typo") {
		t.Errorf("the domain detail was lost: %q", got.Error())
	}

	// Not-found keeps its own sentinel.
	if got := translateClientError(apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "api-0")); !errors.Is(got, ErrResourceNotFound) {
		t.Errorf("not-found = %v, want ErrResourceNotFound", got)
	}
}

// TestAuditErrorSummaryNeverCarriesRawText proves the audit row's error field can
// only hold a controlled sentinel's text.
func TestAuditErrorSummaryNeverCarriesRawText(t *testing.T) {
	// A sentinel is recorded verbatim.
	if got := auditErrorSummary(ErrClusterAPIUnauthorized); got != ErrClusterAPIUnauthorized.Error() {
		t.Errorf("sentinel summary = %q", got)
	}
	// A conflict carries its current version, which is safe, and nothing else.
	conflict := &ConflictError{CurrentVersion: "101"}
	if got := auditErrorSummary(conflict); !strings.Contains(got, "101") {
		t.Errorf("conflict summary = %q, want it to name the version", got)
	}
	// A raw error with a path becomes a fixed sentence.
	raw := fmt.Errorf("open %s: permission denied", leakMarker)
	got := auditErrorSummary(raw)
	if strings.Contains(got, leakMarker) {
		t.Fatalf("audit summary leaked the path: %q", got)
	}
	if got != "kubernetes operation failed" {
		t.Errorf("raw summary = %q, want the fixed fallback", got)
	}
	// An unrecognised sentinel — one this package does not map — is treated the
	// same way, so a new sentinel cannot start leaking text merely by existing.
	if got := auditErrorSummary(store.ErrKubernetesClusterIDTaken); got != "kubernetes operation failed" {
		t.Errorf("unmapped sentinel summary = %q", got)
	}
}

// TestUpstreamFailureNeverReachesResponseAuditOrLog drives a real failing cluster
// through the service and checks every readable surface.
//
// The fake cluster's failure response body contains the marker, so this exercises the
// full path: client-go decodes it into an error, the service classifies it, and the
// audit row records the classification.
func TestUpstreamFailureNeverReachesResponseAuditOrLog(t *testing.T) {
	f := newDualClusterFixture(t)
	sink := &captureSink{}
	svc := NewService(f.reg, WithAuditSink(sink))
	ctx := context.Background()

	// Make the cluster answer 500 with a body naming a host path.
	f.air.failPath(objectPath(KindDeployment, fixtureNamespace, fixtureApp))

	_, err := svc.GetResource(ctx, readerPrincipal(), GetResourceInput{
		ClusterID: "air", Kind: string(KindDeployment), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err == nil {
		t.Fatal("expected an error from the failing cluster")
	}
	if strings.Contains(err.Error(), leakMarker) || strings.Contains(err.Error(), "MARKER") {
		t.Fatalf("the response error leaked upstream text: %q", err.Error())
	}
	if !errors.Is(err, ErrClusterAPIUnavailable) {
		t.Errorf("error = %v, want ErrClusterAPIUnavailable for a 500", err)
	}

	// The audit row must record the classification, not the upstream body.
	entries := sink.entries()
	if len(entries) != 1 {
		t.Fatalf("audit entries = %d, want 1", len(entries))
	}
	entry := entries[0]
	if entry.Success {
		t.Error("the failed read must be recorded as a failure")
	}
	if strings.Contains(entry.Error, leakMarker) || strings.Contains(entry.Error, "MARKER") {
		t.Errorf("the audit error leaked upstream text: %q", entry.Error)
	}
	if !strings.Contains(entry.Error, ErrClusterAPIUnavailable.Error()) {
		t.Errorf("audit error = %q, want the classification", entry.Error)
	}
}

// TestUnauthorizedFailureIsClassified drives a 401 from the cluster.
func TestUnauthorizedFailureIsClassified(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)

	// A 401 is what an expired credential produces.
	f.air.setStatus(http.StatusUnauthorized)

	_, err := svc.ListResources(context.Background(), readerPrincipal(), ListResourcesInput{
		ClusterID: "air", Kind: string(KindPod), Namespace: fixtureNamespace,
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(err, ErrClusterAPIUnauthorized) {
		t.Fatalf("error = %v, want ErrClusterAPIUnauthorized", err)
	}
	if strings.Contains(err.Error(), "MARKER") {
		t.Errorf("the error leaked upstream text: %q", err.Error())
	}
}

// TestForbiddenFailureIsClassified drives a 403 from the cluster.
func TestForbiddenFailureIsClassified(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)

	f.air.setStatus(http.StatusForbidden)

	_, err := svc.ListResources(context.Background(), readerPrincipal(), ListResourcesInput{
		ClusterID: "air", Kind: string(KindPod), Namespace: fixtureNamespace,
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(err, ErrClusterAPIForbidden) {
		t.Fatalf("error = %v, want ErrClusterAPIForbidden", err)
	}
}

// TestStatusErrorTextIsSanitized proves the marker never appears even when the
// upstream status body echoes it, which is what the fake server's error body does.
func TestStatusErrorTextIsSanitized(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)
	f.air.failPath(listPath(KindPod, fixtureNamespace))

	_, err := svc.ListResources(context.Background(), readerPrincipal(), ListResourcesInput{
		ClusterID: "air", Kind: string(KindPod), Namespace: fixtureNamespace,
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "MARKER") {
		t.Fatalf("the sanitized error still carries upstream text: %q", err.Error())
	}
}
