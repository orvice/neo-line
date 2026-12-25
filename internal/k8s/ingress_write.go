package k8s

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// The Ingress write core.
//
// An Ingress is the one object here whose spec contains fields this feature does
// not manage: ingressClassName, the default backend, and any annotations the
// controller reads. The update therefore mutates exactly two fields of the object
// that was read — spec.rules and spec.tls — and leaves everything else alone.
//
// That is why this is a read-modify-write on the stored object rather than a
// constructed replacement: a replacement built from the request would drop every
// field the request did not mention, which for an Ingress means silently losing
// the ingress class or the default backend.

// IngressWriteResult is the outcome of an Ingress update.
type IngressWriteResult struct {
	Accepted        bool
	ResourceVersion string
	Generation      int64
	// Object is the Ingress read back immediately after the write, including the
	// routing that is actually stored.
	Object  Resource
	Changes []FieldChange
}

// UpdateIngressInput is one route replacement.
type UpdateIngressInput struct {
	ClusterID       string
	Namespace       string
	Name            string
	ResourceVersion string
	// Rules and TLS replace spec.rules and spec.tls wholesale.
	Rules []IngressRule
	TLS   []IngressTLS
}

// UpdateIngress replaces an existing Ingress's routing and TLS references.
//
// It never creates or deletes an Ingress: a missing object is a not-found, not an
// implicit create. TLS entries carry a Secret name only; the Secret is never read.
func UpdateIngress(ctx context.Context, client kubernetes.Interface, in UpdateIngressInput) (IngressWriteResult, error) {
	if client == nil {
		return IngressWriteResult{}, ErrRegistryNotConfigured
	}
	if err := validateWriteTarget(in.Namespace, in.Name, in.ResourceVersion); err != nil {
		return IngressWriteResult{}, err
	}
	if err := validateIngressRoute(in.Rules, in.TLS); err != nil {
		return IngressWriteResult{}, err
	}

	current, err := client.NetworkingV1().Ingresses(in.Namespace).Get(ctx, in.Name, metav1.GetOptions{})
	if err != nil {
		return IngressWriteResult{}, translateClientError(err)
	}
	if err := checkResourceVersion(&current.ObjectMeta, in.ResourceVersion); err != nil {
		return IngressWriteResult{}, err
	}

	beforeRoute := renderIngressRoute(ingressDetailOf(current))

	// Refuse a route that would not change anything, matching the workload paths:
	// a write that changes nothing should not bump the version or claim a change in
	// the audit log. The comparison uses the same deterministic rendering the audit
	// row records.
	if beforeRoute == renderIngressRoute(&IngressDetail{Rules: in.Rules, TLS: in.TLS}) {
		return IngressWriteResult{}, fmt.Errorf("%w: the submitted route is identical to the stored one", ErrWriteFieldUnchanged)
	}

	// Only these two fields are touched. Annotations, labels, ingressClassName,
	// the default backend and the owner references all survive because they are
	// still the values read from the server.
	current.Spec.Rules = buildIngressRules(in.Rules)
	current.Spec.TLS = buildIngressTLS(in.TLS)

	updated, err := client.NetworkingV1().Ingresses(in.Namespace).Update(ctx, current, metav1.UpdateOptions{})
	if err != nil {
		if apierrors.IsConflict(err) {
			version := ""
			if latest, readErr := client.NetworkingV1().Ingresses(in.Namespace).Get(ctx, in.Name, metav1.GetOptions{}); readErr == nil {
				version = latest.ResourceVersion
			}
			return IngressWriteResult{}, &ConflictError{CurrentVersion: version, Reason: "the API server rejected the update as stale"}
		}
		if isNotFound(err) {
			return IngressWriteResult{}, fmt.Errorf("%w: Ingress %q no longer exists", ErrResourceNotFound, in.Name)
		}
		return IngressWriteResult{}, translateClientError(err)
	}

	afterRoute := renderIngressRoute(ingressDetailOf(updated))
	changes := []FieldChange{{Field: "spec.rules+spec.tls", Before: beforeRoute, After: afterRoute}}

	result := IngressWriteResult{
		Accepted:        true,
		ResourceVersion: updated.ResourceVersion,
		Generation:      updated.Generation,
		Changes:         changes,
	}

	// Read back so the caller sees the routing that is actually stored. A failure
	// here does not fail the write: the write was accepted.
	latest, err := client.NetworkingV1().Ingresses(in.Namespace).Get(ctx, in.Name, metav1.GetOptions{})
	if err != nil {
		result.Object = ingressResource(updated)
		return result, nil
	}
	result.Object = ingressResource(latest)
	result.ResourceVersion = latest.ResourceVersion
	result.Generation = latest.Generation
	return result, nil
}

// validateIngressRoute rejects a route the API server would refuse, with an error
// naming the field.
//
// Catching these here rather than at the API server is what makes the failure
// useful: "rule 0 path 1 has no backend service" is actionable, while the API
// server's message about an empty field is not.
func validateIngressRoute(rules []IngressRule, tls []IngressTLS) error {
	if len(rules) == 0 {
		// An Ingress with no rules is valid only with a default backend, which this
		// API does not manage. Refusing avoids producing an Ingress that silently
		// routes nothing.
		return fmt.Errorf("%w: at least one rule is required", ErrIngressRouteInvalid)
	}
	for i, rule := range rules {
		host := strings.TrimSpace(rule.Host)
		if host != "" && !validHost(host) {
			return fmt.Errorf("%w: rule %d host %q is not a valid DNS name", ErrIngressRouteInvalid, i, host)
		}
		if len(rule.Paths) == 0 {
			return fmt.Errorf("%w: rule %d has no paths", ErrIngressRouteInvalid, i)
		}
		for j, path := range rule.Paths {
			if err := validateIngressPath(i, j, path); err != nil {
				return err
			}
		}
	}
	for i, block := range tls {
		if strings.TrimSpace(block.SecretName) == "" {
			return fmt.Errorf("%w: tls %d has no secretName", ErrIngressRouteInvalid, i)
		}
		for _, host := range block.Hosts {
			if strings.TrimSpace(host) == "" {
				return fmt.Errorf("%w: tls %d has an empty host", ErrIngressRouteInvalid, i)
			}
		}
	}
	return nil
}

// validateIngressPath checks one path rule.
func validateIngressPath(ruleIndex, pathIndex int, path IngressPath) error {
	if !strings.HasPrefix(path.Path, "/") {
		return fmt.Errorf("%w: rule %d path %d must start with %q, got %q",
			ErrIngressRouteInvalid, ruleIndex, pathIndex, "/", path.Path)
	}
	switch strings.TrimSpace(path.PathType) {
	case "Prefix", "Exact", "ImplementationSpecific":
	default:
		return fmt.Errorf("%w: rule %d path %d pathType must be Prefix, Exact or ImplementationSpecific, got %q",
			ErrIngressRouteInvalid, ruleIndex, pathIndex, path.PathType)
	}
	if strings.TrimSpace(path.Backend.ServiceName) == "" {
		return fmt.Errorf("%w: rule %d path %d has no backend service name", ErrIngressRouteInvalid, ruleIndex, pathIndex)
	}
	if path.Backend.ServicePort <= 0 && strings.TrimSpace(path.Backend.ServicePortName) == "" {
		return fmt.Errorf("%w: rule %d path %d needs a backend service port number or name", ErrIngressRouteInvalid, ruleIndex, pathIndex)
	}
	if path.Backend.ServicePort < 0 || path.Backend.ServicePort > 65535 {
		return fmt.Errorf("%w: rule %d path %d backend port %d is out of range",
			ErrIngressRouteInvalid, ruleIndex, pathIndex, path.Backend.ServicePort)
	}
	if path.Backend.ServicePort > 0 && strings.TrimSpace(path.Backend.ServicePortName) != "" {
		return fmt.Errorf("%w: rule %d path %d sets both a backend port number and name; use one",
			ErrIngressRouteInvalid, ruleIndex, pathIndex)
	}
	return nil
}

// validHost reports whether a host is a usable DNS name or a wildcard DNS name.
// It deliberately accepts an empty host elsewhere; here it is only called when a
// host was supplied.
func validHost(host string) bool {
	trimmed := strings.TrimPrefix(host, "*.")
	if trimmed == "" {
		return false
	}
	// A host must be a DNS name, not an IP or a URL.
	if ip := net.ParseIP(trimmed); ip != nil {
		return false
	}
	if strings.ContainsAny(trimmed, "/ :") {
		return false
	}
	labels := strings.Split(trimmed, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 {
			return false
		}
		if strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, r := range label {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
				continue
			}
			return false
		}
	}
	return true
}

// buildIngressRules converts the view rules to the API type.
func buildIngressRules(rules []IngressRule) []networkingv1.IngressRule {
	if len(rules) == 0 {
		return nil
	}
	out := make([]networkingv1.IngressRule, 0, len(rules))
	for _, rule := range rules {
		paths := make([]networkingv1.HTTPIngressPath, 0, len(rule.Paths))
		for _, path := range rule.Paths {
			pathType := networkingv1.PathType(path.PathType)
			backend := networkingv1.IngressBackend{
				Service: &networkingv1.IngressServiceBackend{
					Name: path.Backend.ServiceName,
				},
			}
			if path.Backend.ServicePort > 0 {
				backend.Service.Port.Number = path.Backend.ServicePort
			} else {
				backend.Service.Port.Name = path.Backend.ServicePortName
			}
			paths = append(paths, networkingv1.HTTPIngressPath{
				Path:     path.Path,
				PathType: &pathType,
				Backend:  backend,
			})
		}
		out = append(out, networkingv1.IngressRule{
			Host: rule.Host,
			IngressRuleValue: networkingv1.IngressRuleValue{
				HTTP: &networkingv1.HTTPIngressRuleValue{Paths: paths},
			},
		})
	}
	return out
}

// buildIngressTLS converts the view TLS blocks to the API type. Only the Secret
// reference is written; the Secret itself is never touched.
func buildIngressTLS(blocks []IngressTLS) []networkingv1.IngressTLS {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]networkingv1.IngressTLS, 0, len(blocks))
	for _, block := range blocks {
		out = append(out, networkingv1.IngressTLS{
			Hosts:      append([]string(nil), block.Hosts...),
			SecretName: block.SecretName,
		})
	}
	return out
}

// ingressDetailOf converts an Ingress to the read view's detail block.
func ingressDetailOf(obj *networkingv1.Ingress) *IngressDetail {
	resource := ingressResource(obj)
	return resource.Ingress
}

// renderIngressRoute renders a route as a stable, comparable string.
//
// It is used both for the before/after audit values and to decide whether a write
// changed anything. The rendering is deterministic (rules and paths in the order
// stored, no map iteration) so two identical routes always render identically.
func renderIngressRoute(detail *IngressDetail) string {
	if detail == nil {
		return ""
	}
	var b strings.Builder
	for _, rule := range detail.Rules {
		b.WriteString("host=")
		b.WriteString(rule.Host)
		for _, path := range rule.Paths {
			b.WriteString(";path=")
			b.WriteString(path.Path)
			b.WriteString("(")
			b.WriteString(path.PathType)
			b.WriteString(")->")
			b.WriteString(path.Backend.ServiceName)
			b.WriteString(":")
			if path.Backend.ServicePort > 0 {
				b.WriteString(strconv.Itoa(int(path.Backend.ServicePort)))
			} else {
				b.WriteString(path.Backend.ServicePortName)
			}
		}
		b.WriteString(" | ")
	}
	for _, block := range detail.TLS {
		b.WriteString("tls=")
		b.WriteString(strings.Join(block.Hosts, ","))
		b.WriteString("->")
		b.WriteString(block.SecretName)
		b.WriteString(" | ")
	}
	return strings.TrimSuffix(b.String(), " | ")
}
