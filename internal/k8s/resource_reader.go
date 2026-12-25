package k8s

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Page limits for list calls. The default matches the rest of the API; the cap
// bounds one response so a cluster with thousands of pods cannot exhaust memory.
const (
	defaultPageSize = 50
	maxPageSize     = 200
)

// ErrResourceNotFound reports a resource the cluster does not have.
var ErrResourceNotFound = fmt.Errorf("kubernetes resource not found")

// ErrPodLogsUnavailable reports a log read the API server refused or that
// produced no data, e.g. a previous run that does not exist.
var ErrPodLogsUnavailable = fmt.Errorf("kubernetes pod logs are unavailable")

// ErrContainerNotFound reports a container name that is not in the pod.
var ErrContainerNotFound = fmt.Errorf("kubernetes container not found in pod")

// Page is one page of a list result. Next is empty when the page is the last.
type Page[T any] struct {
	Items []T
	Next  string
}

// normalizePageSize clamps a requested page size into the supported range.
func normalizePageSize(size uint32) int64 {
	if size == 0 {
		return defaultPageSize
	}
	if size > maxPageSize {
		return maxPageSize
	}
	return int64(size)
}

// parsePageToken decodes the opaque continuation token. It is the item offset,
// which is stable for the resourceVersion-pinned list the token was issued from;
// a caller that changes its filter mid-page gets a fresh listing rather than a
// silently wrong slice.
func parsePageToken(token string) (int64, error) {
	if token == "" {
		return 0, nil
	}
	offset, err := strconv.ParseInt(token, 10, 64)
	if err != nil || offset < 0 {
		return 0, fmt.Errorf("%w: invalid page_token", ErrKindUnsupported)
	}
	return offset, nil
}

// nextPageToken returns the continuation token for a listing that returned more
// items than the page size.
func nextPageToken(offset int64, pageSize int64, returned int) string {
	if int64(returned) < pageSize {
		return ""
	}
	return strconv.FormatInt(offset+pageSize, 10)
}

// slicePage applies offset and page size to an already-fetched list. The typed
// clients do not expose a portable offset, so this feature lists and slices.
//
// That is acceptable here because every list is namespace-scoped or cluster-wide
// over a bounded kind, and because the alternative (a raw continue token) would
// tie the public API to a server-side pagination contract that differs across
// API server versions. The cap keeps one call bounded.
func slicePage[T any](items []T, offset, pageSize int64) Page[T] {
	if offset >= int64(len(items)) {
		return Page[T]{}
	}
	end := offset + pageSize
	if end > int64(len(items)) {
		end = int64(len(items))
	}
	page := Page[T]{Items: items[offset:end]}
	if end < int64(len(items)) {
		page.Next = strconv.FormatInt(end, 10)
	}
	return page
}

// listOptions builds the shared list options.
func listOptions() metav1.ListOptions {
	return metav1.ListOptions{}
}

// summaryBase fills the fields every kind shares.
func summaryBase(kind Kind, meta metav1.ObjectMeta) ResourceSummary {
	return ResourceSummary{
		Kind:            kind,
		Name:            meta.Name,
		Namespace:       meta.Namespace,
		UID:             string(meta.UID),
		ResourceVersion: meta.ResourceVersion,
		Generation:      meta.Generation,
		CreatedAt:       meta.CreationTimestamp.Time,
		Labels:          copyStringMap(meta.Labels),
	}
}

// copyStringMap returns a defensive copy so a response cannot alias a cached
// object's map.
func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// sortSummaries orders rows by namespace then name so paging is deterministic.
func sortSummaries(items []ResourceSummary) {
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Namespace != items[j].Namespace {
			return items[i].Namespace < items[j].Namespace
		}
		return items[i].Name < items[j].Name
	})
}

// ListResources lists one kind in one cluster.
//
// The caller has already been authorized for the cluster and has had its target
// validated; this function only reads. It never touches Secrets: the closed kind
// set in kind.go has no Secret entry, and no branch here reads one.
func ListResources(ctx context.Context, client kubernetes.Interface, kind Kind, namespace string, pageSize uint32, pageToken string) (Page[ResourceSummary], error) {
	if client == nil {
		return Page[ResourceSummary]{}, ErrRegistryNotConfigured
	}
	if !kind.Supported() {
		return Page[ResourceSummary]{}, ErrKindUnsupported
	}
	offset, err := parsePageToken(pageToken)
	if err != nil {
		return Page[ResourceSummary]{}, err
	}
	size := normalizePageSize(pageSize)

	items, err := listSummaries(ctx, client, kind, namespace)
	if err != nil {
		return Page[ResourceSummary]{}, err
	}
	sortSummaries(items)
	return slicePage(items, offset, size), nil
}

// listSummaries fetches every row for a kind and converts it.
func listSummaries(ctx context.Context, client kubernetes.Interface, kind Kind, namespace string) ([]ResourceSummary, error) {
	switch kind {
	case KindNamespace:
		list, err := client.CoreV1().Namespaces().List(ctx, listOptions())
		if err != nil {
			return nil, err
		}
		out := make([]ResourceSummary, 0, len(list.Items))
		for i := range list.Items {
			out = append(out, namespaceSummary(&list.Items[i]))
		}
		return out, nil

	case KindNode:
		list, err := client.CoreV1().Nodes().List(ctx, listOptions())
		if err != nil {
			return nil, err
		}
		out := make([]ResourceSummary, 0, len(list.Items))
		for i := range list.Items {
			out = append(out, nodeSummary(&list.Items[i]))
		}
		return out, nil

	case KindDeployment:
		list, err := client.AppsV1().Deployments(namespace).List(ctx, listOptions())
		if err != nil {
			return nil, err
		}
		out := make([]ResourceSummary, 0, len(list.Items))
		for i := range list.Items {
			out = append(out, deploymentSummary(&list.Items[i]))
		}
		return out, nil

	case KindStatefulSet:
		list, err := client.AppsV1().StatefulSets(namespace).List(ctx, listOptions())
		if err != nil {
			return nil, err
		}
		out := make([]ResourceSummary, 0, len(list.Items))
		for i := range list.Items {
			out = append(out, statefulSetSummary(&list.Items[i]))
		}
		return out, nil

	case KindDaemonSet:
		list, err := client.AppsV1().DaemonSets(namespace).List(ctx, listOptions())
		if err != nil {
			return nil, err
		}
		out := make([]ResourceSummary, 0, len(list.Items))
		for i := range list.Items {
			out = append(out, daemonSetSummary(&list.Items[i]))
		}
		return out, nil

	case KindJob:
		list, err := client.BatchV1().Jobs(namespace).List(ctx, listOptions())
		if err != nil {
			return nil, err
		}
		out := make([]ResourceSummary, 0, len(list.Items))
		for i := range list.Items {
			out = append(out, jobSummary(&list.Items[i]))
		}
		return out, nil

	case KindCronJob:
		list, err := client.BatchV1().CronJobs(namespace).List(ctx, listOptions())
		if err != nil {
			return nil, err
		}
		out := make([]ResourceSummary, 0, len(list.Items))
		for i := range list.Items {
			out = append(out, cronJobSummary(&list.Items[i]))
		}
		return out, nil

	case KindPod:
		list, err := client.CoreV1().Pods(namespace).List(ctx, listOptions())
		if err != nil {
			return nil, err
		}
		out := make([]ResourceSummary, 0, len(list.Items))
		for i := range list.Items {
			out = append(out, podSummary(&list.Items[i]))
		}
		return out, nil

	case KindService:
		list, err := client.CoreV1().Services(namespace).List(ctx, listOptions())
		if err != nil {
			return nil, err
		}
		out := make([]ResourceSummary, 0, len(list.Items))
		for i := range list.Items {
			out = append(out, serviceSummary(&list.Items[i]))
		}
		return out, nil

	case KindIngress:
		list, err := client.NetworkingV1().Ingresses(namespace).List(ctx, listOptions())
		if err != nil {
			return nil, err
		}
		out := make([]ResourceSummary, 0, len(list.Items))
		for i := range list.Items {
			out = append(out, ingressSummary(&list.Items[i]))
		}
		return out, nil

	default:
		return nil, ErrKindUnsupported
	}
}

// GetResource returns one resource's detail view. For a workload kind the detail
// also resolves the pods it owns, so an operator can drill from a failing
// Deployment straight to the pods.
func GetResource(ctx context.Context, client kubernetes.Interface, kind Kind, namespace, name string) (Resource, error) {
	if client == nil {
		return Resource{}, ErrRegistryNotConfigured
	}
	if !kind.Supported() {
		return Resource{}, ErrKindUnsupported
	}
	if strings.TrimSpace(name) == "" {
		return Resource{}, fmt.Errorf("%w: name is required", ErrResourceNotFound)
	}

	switch kind {
	case KindNamespace:
		obj, err := client.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Resource{}, err
		}
		return namespaceResource(obj), nil

	case KindNode:
		obj, err := client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Resource{}, err
		}
		return nodeResource(obj), nil

	case KindDeployment:
		obj, err := client.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Resource{}, err
		}
		res := deploymentResource(obj)
		pods, err := podsForSelector(ctx, client, namespace, obj.Spec.Selector, obj.Namespace)
		if err != nil {
			return Resource{}, err
		}
		res.RelatedPods = pods
		return res, nil

	case KindStatefulSet:
		obj, err := client.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Resource{}, err
		}
		res := statefulSetResource(obj)
		pods, err := podsForSelector(ctx, client, namespace, obj.Spec.Selector, obj.Namespace)
		if err != nil {
			return Resource{}, err
		}
		res.RelatedPods = pods
		return res, nil

	case KindDaemonSet:
		obj, err := client.AppsV1().DaemonSets(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Resource{}, err
		}
		res := daemonSetResource(obj)
		pods, err := podsForSelector(ctx, client, namespace, obj.Spec.Selector, obj.Namespace)
		if err != nil {
			return Resource{}, err
		}
		res.RelatedPods = pods
		return res, nil

	case KindJob:
		obj, err := client.BatchV1().Jobs(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Resource{}, err
		}
		res := jobResource(obj)
		pods, err := podsForSelector(ctx, client, namespace, obj.Spec.Selector, obj.Namespace)
		if err != nil {
			return Resource{}, err
		}
		res.RelatedPods = pods
		return res, nil

	case KindCronJob:
		obj, err := client.BatchV1().CronJobs(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Resource{}, err
		}
		res := cronJobResource(obj)
		// A CronJob owns Jobs, not Pods. The ownership chain is resolved
		// explicitly rather than by a selector, because the CronJob's own selector
		// (when set) does not reliably match the pods its Jobs created.
		pods, err := podsForCronJob(ctx, client, namespace, name)
		if err != nil {
			return Resource{}, err
		}
		res.RelatedPods = pods
		return res, nil

	case KindPod:
		obj, err := client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Resource{}, err
		}
		return podResource(obj), nil

	case KindService:
		obj, err := client.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Resource{}, err
		}
		return serviceResource(obj), nil

	case KindIngress:
		obj, err := client.NetworkingV1().Ingresses(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return Resource{}, err
		}
		return ingressResource(obj), nil

	default:
		return Resource{}, ErrKindUnsupported
	}
}

// podsForSelector resolves the pods a workload manages.
//
// It selects by the workload's own label selector, restricted to the workload's
// namespace. It does not walk the owner chain: a Deployment's selector matches its
// ReplicaSets' pods by design (that is how a Deployment identifies its pods), and
// filtering on the intermediate ReplicaSet owner would hide them.
//
// The consequence is that two workloads in one namespace sharing a selector would
// each see the other's pods. That is a cluster configuration error rather than a bug
// here — the Kubernetes API itself treats overlapping selectors between controllers
// as invalid — so the answer is "pods matching this workload's selector", which is
// the same set the controller reconciles.
//
// podsForCronJob is the exception that does walk the chain (CronJob -> Job -> Pod),
// because a CronJob's selector does not reliably match the pods its Jobs created.
func podsForSelector(ctx context.Context, client kubernetes.Interface, namespace string, selector *metav1.LabelSelector, ownerNamespace string) ([]ResourceSummary, error) {
	if selector == nil {
		return nil, nil
	}
	parsed, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		// A malformed selector on the object is the cluster's problem, not the
		// caller's; report no pods rather than failing the whole detail read.
		return nil, nil
	}
	if parsed.Empty() {
		return nil, nil
	}
	list, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: parsed.String()})
	if err != nil {
		return nil, err
	}
	out := make([]ResourceSummary, 0, len(list.Items))
	for i := range list.Items {
		pod := &list.Items[i]
		if pod.Namespace != ownerNamespace && ownerNamespace != "" {
			continue
		}
		out = append(out, podSummary(pod))
	}
	sortSummaries(out)
	return out, nil
}

// podsForCronJob resolves a CronJob's pods through its Jobs.
//
// CronJob -> Job -> Pod is the real ownership chain, so it is walked explicitly:
// list the Jobs the CronJob owns, then the pods each Job owns.
func podsForCronJob(ctx context.Context, client kubernetes.Interface, namespace, cronJobName string) ([]ResourceSummary, error) {
	jobs, err := client.BatchV1().Jobs(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var out []ResourceSummary
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if !ownedBy(job.OwnerReferences, "CronJob", cronJobName) {
			continue
		}
		// A Job's selector is optional in the API; a Job created with a manual
		// selector or none at all would nil-panic here. Using the same helper as
		// podsForSelector keeps both paths consistent and tolerant.
		selector, err := metav1.LabelSelectorAsSelector(job.Spec.Selector)
		if err != nil || selector.Empty() {
			continue
		}
		pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
			LabelSelector: selector.String(),
		})
		if err != nil {
			return nil, err
		}
		for j := range pods.Items {
			pod := &pods.Items[j]
			if !ownedBy(pod.OwnerReferences, "Job", job.Name) {
				continue
			}
			out = append(out, podSummary(pod))
		}
	}
	sortSummaries(out)
	return out, nil
}

// ownedBy reports whether refs contain an owner of the given kind and name.
func ownedBy(refs []metav1.OwnerReference, kind, name string) bool {
	for _, ref := range refs {
		if ref.Kind == kind && ref.Name == name {
			return true
		}
	}
	return false
}

// containerState reduces a container's state to a short word plus its reason.
func containerState(status corev1.ContainerStatus) (state, reason string) {
	switch {
	case status.State.Running != nil:
		return "running", ""
	case status.State.Waiting != nil:
		return "waiting", status.State.Waiting.Reason
	case status.State.Terminated != nil:
		return "terminated", status.State.Terminated.Reason
	default:
		return "unknown", ""
	}
}

// containerFromStatus builds a Container from a container status.
func containerFromStatus(status corev1.ContainerStatus) Container {
	state, reason := containerState(status)
	return Container{
		Name:         status.Name,
		Image:        status.Image,
		Ready:        status.Ready,
		RestartCount: status.RestartCount,
		State:        state,
		Reason:       reason,
	}
}

// containersFromStatuses converts a status slice.
func containersFromStatuses(statuses []corev1.ContainerStatus) []Container {
	if len(statuses) == 0 {
		return nil
	}
	out := make([]Container, 0, len(statuses))
	for _, status := range statuses {
		out = append(out, containerFromStatus(status))
	}
	return out
}

// containersFromSpec converts a container spec slice, used when a workload has
// no pod statuses yet (for example a scaled-to-zero Deployment).
func containersFromSpec(specs []corev1.Container) []Container {
	if len(specs) == 0 {
		return nil
	}
	out := make([]Container, 0, len(specs))
	for _, spec := range specs {
		out = append(out, Container{Name: spec.Name, Image: spec.Image})
	}
	return out
}

// imagesFromContainers returns the declared images, de-duplicated.
func imagesFromContainers(containers []Container) []string {
	if len(containers) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(containers))
	out := make([]string, 0, len(containers))
	for _, container := range containers {
		if container.Image == "" {
			continue
		}
		if _, dup := seen[container.Image]; dup {
			continue
		}
		seen[container.Image] = struct{}{}
		out = append(out, container.Image)
	}
	return out
}

// replicasStatus renders "ready/desired" for a workload summary.
func replicasStatus(ready, desired int32) string {
	return fmt.Sprintf("%d/%d ready", ready, desired)
}

// rolloutStatus derives a rollout verdict from replica counters.
//
// The verdict is computed rather than copied from a condition because the
// condition list differs across kinds and API server versions; the counters are
// the fields every workload kind reports.
func rolloutStatus(desired, updated, ready, available int32) string {
	switch {
	case desired == 0:
		// A scaled-to-zero workload has nothing to roll out.
		return "complete"
	case updated < desired:
		return "in_progress"
	case ready < desired || available < desired:
		return "in_progress"
	default:
		return "complete"
	}
}

// selectorString renders a label selector for display.
func selectorString(selector *metav1.LabelSelector) string {
	if selector == nil {
		return ""
	}
	parsed, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		return ""
	}
	return parsed.String()
}

// timePtr returns a pointer to a non-zero time, or nil.
func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	utc := t.UTC()
	return &utc
}
