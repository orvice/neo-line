package k8s

import (
	"fmt"
	"sort"
	"strings"
)

// Kind is one of the ten resource kinds this feature reads. It is a closed set:
// an unrecognised kind is rejected rather than being passed through to a
// dynamic client, so a caller cannot use this API to read an arbitrary resource
// the deployment never intended to expose.
type Kind string

const (
	KindNamespace   Kind = "Namespace"
	KindNode        Kind = "Node"
	KindDeployment  Kind = "Deployment"
	KindStatefulSet Kind = "StatefulSet"
	KindDaemonSet   Kind = "DaemonSet"
	KindJob         Kind = "Job"
	KindCronJob     Kind = "CronJob"
	KindPod         Kind = "Pod"
	KindService     Kind = "Service"
	KindIngress     Kind = "Ingress"
)

// supportedKinds is the closed set in display order. The order is used for error
// messages so they list the supported kinds deterministically.
var supportedKinds = []Kind{
	KindNamespace,
	KindNode,
	KindDeployment,
	KindStatefulSet,
	KindDaemonSet,
	KindJob,
	KindCronJob,
	KindPod,
	KindService,
	KindIngress,
}

// kindMeta records the two facts the shared target validation needs.
type kindMeta struct {
	// namespaced is false for the cluster-scoped kinds.
	namespaced bool
	// workload marks the kinds whose detail resolves related pods.
	workload bool
}

var kindRegistry = map[Kind]kindMeta{
	KindNamespace:   {namespaced: false},
	KindNode:        {namespaced: false},
	KindDeployment:  {namespaced: true, workload: true},
	KindStatefulSet: {namespaced: true, workload: true},
	KindDaemonSet:   {namespaced: true, workload: true},
	KindJob:         {namespaced: true, workload: true},
	KindCronJob:     {namespaced: true, workload: true},
	KindPod:         {namespaced: true},
	KindService:     {namespaced: true},
	KindIngress:     {namespaced: true},
}

// ErrKindUnsupported reports a kind outside the closed set.
var ErrKindUnsupported = fmt.Errorf("kubernetes resource kind is not supported")

// ParseKind normalises a caller-supplied kind. Matching is case-insensitive on
// the canonical name only: accepting aliases would make the closed set fuzzy,
// and a caller that guesses a plural should get a clear error listing the
// supported kinds.
func ParseKind(raw string) (Kind, error) {
	trimmed := strings.TrimSpace(raw)
	for _, kind := range supportedKinds {
		if strings.EqualFold(trimmed, string(kind)) {
			return kind, nil
		}
	}
	return "", fmt.Errorf("%w: %q is not one of %s", ErrKindUnsupported, trimmed, SupportedKindList())
}

// SupportedKindList renders the closed set for an error message.
func SupportedKindList() string {
	names := make([]string, 0, len(supportedKinds))
	for _, kind := range supportedKinds {
		names = append(names, string(kind))
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// Namespaced reports whether the kind lives in a namespace.
func (k Kind) Namespaced() bool {
	meta, ok := kindRegistry[k]
	return ok && meta.namespaced
}

// IsWorkload reports whether the kind's detail resolves related pods.
func (k Kind) IsWorkload() bool {
	meta, ok := kindRegistry[k]
	return ok && meta.workload
}

// Supported reports whether the kind is in the closed set.
func (k Kind) Supported() bool {
	_, ok := kindRegistry[k]
	return ok
}

// SupportedKinds returns the closed set in display order.
func SupportedKinds() []Kind {
	return append([]Kind(nil), supportedKinds...)
}
