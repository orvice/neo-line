package k8s

import (
	"strings"
	"testing"
)

// The annotation filter is the boundary that stops "read a Deployment" from
// becoming "read a secret". These tests pin both directions: operational
// annotations survive, and anything that could carry configuration material does
// not.

// TestAnnotationFilterKeepsOperationalMetadata proves the allowlist admits the
// annotations an operator actually needs.
func TestAnnotationFilterKeepsOperationalMetadata(t *testing.T) {
	allowed := []string{
		"deployment.kubernetes.io/revision",
		"kubernetes.io/change-cause",
		"kubectl.kubernetes.io/restartedAt",
		"app.kubernetes.io/name",
		"app.kubernetes.io/version",
		"meta.helm.sh/release-name",
		"meta.helm.sh/release-namespace",
	}
	in := make(map[string]string, len(allowed))
	for _, key := range allowed {
		in[key] = "value-" + key
	}

	out := filterAnnotations(in)
	for _, key := range allowed {
		if _, ok := out[key]; !ok {
			t.Errorf("%q must be kept", key)
		}
	}
}

// TestAnnotationFilterDropsConfigurationMaterial proves the deny path. Each key
// here is a real naming convention for configuration material; none may be
// returned.
func TestAnnotationFilterDropsConfigurationMaterial(t *testing.T) {
	dropped := []string{
		// Not on the allowlist at all.
		"nginx.ingress.kubernetes.io/auth-secret",
		"nginx.ingress.kubernetes.io/auth-url",
		"custom.example.com/anything",
		"vault.hashicorp.com/agent-inject-secret-db",
		// On an allowlisted prefix but carrying configuration material. These are
		// the cases the marker guard exists for.
		"kubernetes.io/service-account-token",
		"kubectl.kubernetes.io/last-applied-configuration",
		"kubectl.kubernetes.io/password",
		"meta.helm.sh/secret-name",
		"app.kubernetes.io/token",
		"kubernetes.io/credential",
		"kubernetes.io/tls-certificate",
		"app.kubernetes.io/private-key",
		"kubernetes.io/api-key",
		"kubernetes.io/access-key",
	}
	in := make(map[string]string, len(dropped))
	for _, key := range dropped {
		in[key] = "SECRET-VALUE-" + key
	}

	out := filterAnnotations(in)
	if len(out) != 0 {
		t.Fatalf("filtered annotations = %+v, want none", out)
	}
	for _, key := range dropped {
		if _, ok := out[key]; ok {
			t.Errorf("%q must be dropped", key)
		}
	}
}

// TestAnnotationFilterCaseInsensitiveMarkers proves a marker is matched regardless
// of case, so "Password" is not a loophole.
func TestAnnotationFilterCaseInsensitiveMarkers(t *testing.T) {
	in := map[string]string{
		"app.kubernetes.io/Password": "x",
		"app.kubernetes.io/API-KEY":  "x",
		"app.kubernetes.io/Secret":   "x",
	}
	if out := filterAnnotations(in); len(out) != 0 {
		t.Fatalf("filtered = %+v, want none", out)
	}
}

// TestAnnotationFilterHandlesEmptyInput proves the filter is safe on a nil map and
// returns nil rather than an empty map, so a response omits the field entirely.
func TestAnnotationFilterHandlesEmptyInput(t *testing.T) {
	if out := filterAnnotations(nil); out != nil {
		t.Errorf("nil input = %+v, want nil", out)
	}
	if out := filterAnnotations(map[string]string{}); out != nil {
		t.Errorf("empty input = %+v, want nil", out)
	}
	if out := filterAnnotations(map[string]string{"custom/only": "x"}); out != nil {
		t.Errorf("all-dropped input = %+v, want nil", out)
	}
}

// TestAnnotationFilterRejectsBlankKeys proves an empty key cannot slip through.
func TestAnnotationFilterRejectsBlankKeys(t *testing.T) {
	in := map[string]string{"": "x", "   ": "x"}
	if out := filterAnnotations(in); len(out) != 0 {
		t.Fatalf("filtered = %+v, want none", out)
	}
}

// TestAnnotationFilterValueIsNotInspected documents the deliberate choice: the
// decision is made on the key, because a value cannot be classified reliably and
// an allowlisted key is trusted by construction.
func TestAnnotationFilterValueIsNotInspected(t *testing.T) {
	in := map[string]string{"deployment.kubernetes.io/revision": "3"}
	out := filterAnnotations(in)
	if out["deployment.kubernetes.io/revision"] != "3" {
		t.Fatalf("filtered = %+v, want the revision kept", out)
	}
}

// TestIngressTLSSecretNameIsAReferenceOnly proves the ingress view exposes the
// Secret name but never its contents, and that no Secret read is attempted.
func TestIngressTLSSecretNameIsAReferenceOnly(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)

	resource, err := svc.GetResource(t.Context(), readerPrincipal(), GetResourceInput{
		ClusterID: "air", Kind: string(KindIngress), Namespace: fixtureNamespace, Name: fixtureApp,
	})
	if err != nil {
		t.Fatalf("get ingress: %v", err)
	}
	if resource.Ingress == nil || len(resource.Ingress.TLS) == 0 {
		t.Fatal("the ingress has no TLS block")
	}
	if got := resource.Ingress.TLS[0].SecretName; got != "air-tls-secret" {
		t.Errorf("secret name = %q, want the reference air-tls-secret", got)
	}
	// The Secret itself must never have been requested. The fixture has no Secret
	// route at all, so any attempt would have produced a 404 and failed the read.
	for _, path := range f.air.seenPaths() {
		if strings.Contains(path, "/secrets") {
			t.Errorf("the ingress read requested a Secret: %s", path)
		}
	}
}

// TestSecretKindIsNeverReachable proves the closed kind set has no Secret entry,
// so the API has no path to Secret contents even by name.
func TestSecretKindIsNeverReachable(t *testing.T) {
	for _, kind := range SupportedKinds() {
		if strings.Contains(strings.ToLower(string(kind)), "secret") {
			t.Fatalf("%q must not be a supported kind", kind)
		}
	}
	if _, err := ParseKind("Secret"); err == nil {
		t.Fatal("Secret must not parse as a supported kind")
	}
	if _, err := ParseKind("secrets"); err == nil {
		t.Fatal("the plural form must not parse either")
	}
	if _, err := ParseKind("ConfigMap"); err == nil {
		t.Fatal("ConfigMap must not parse: it can carry configuration material")
	}
}
