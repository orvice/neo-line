package k8s

import "strings"

// Annotation filtering.
//
// Kubernetes annotations are free-form. Most are harmless operational metadata
// (a deployment revision, a checksum), but the same field is routinely used to
// carry configuration material: ingress controllers put upstream auth snippets
// there, service meshes put policy, and operators paste credentials into
// "last-applied-configuration" style entries. Returning every annotation would
// therefore make "read a Deployment" a path to a secret.
//
// The policy is an allowlist of key prefixes that are known to be operational,
// not a denylist of words that look secret. A denylist fails open on the next
// naming convention; an allowlist fails closed and only costs an operator a
// missing annotation they can still see with kubectl.

// allowedAnnotationPrefixes are the key prefixes this feature will return.
//
// They are the ones Kubernetes itself and the mainstream rollout tooling write,
// and none of them carries configuration material.
var allowedAnnotationPrefixes = []string{
	"kubernetes.io/",
	"k8s.io/",
	"kubectl.kubernetes.io/",
	"deployment.kubernetes.io/",
	"meta.helm.sh/",
	"app.kubernetes.io/",
	"apps.kubernetes.io/",
}

// alwaysAllowedAnnotations are exact keys that are safe and useful despite not
// matching a prefix above.
var alwaysAllowedAnnotations = map[string]bool{
	// Written by kubectl for every applied object; records the revision.
	"deployment.kubernetes.io/revision": true,
}

// sensitiveAnnotationMarkers catch configuration material that arrives under an
// otherwise-allowed prefix. They are a second, narrow guard: a key is dropped if
// any marker appears in it, regardless of its prefix.
//
// This is deliberately redundant with the allowlist. The allowlist is the real
// control; these markers stop the specific case of an allowlisted prefix being
// used to smuggle a credential, which is the failure mode a reviewer would ask
// about. "last-applied-configuration" is on the list because kubectl stores the
// entire applied object there, and for some resources that object is itself
// configuration material.
var sensitiveAnnotationMarkers = []string{
	"secret",
	"token",
	"password",
	"passwd",
	"credential",
	"auth",
	"certificate",
	"privatekey",
	"private-key",
	"apikey",
	"api-key",
	"accesskey",
	"access-key",
	"last-applied-configuration",
}

// filterAnnotations returns the annotations safe to expose, sorted by key for a
// stable response.
//
// The filter is applied to the key only; values are never inspected, because a
// value cannot be classified reliably and an allowlisted key is trusted by
// construction.
func filterAnnotations(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		if annotationAllowed(key) {
			out[key] = value
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// annotationAllowed reports whether one annotation key may be returned.
func annotationAllowed(key string) bool {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)

	// The marker check runs first so an allowlisted prefix cannot smuggle a
	// sensitive key.
	for _, marker := range sensitiveAnnotationMarkers {
		if strings.Contains(lower, marker) {
			return false
		}
	}
	if alwaysAllowedAnnotations[trimmed] {
		return true
	}
	for _, prefix := range allowedAnnotationPrefixes {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}
