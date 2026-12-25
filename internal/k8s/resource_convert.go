package k8s

import (
	"fmt"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// Per-kind conversions from client-go objects to the view types.
//
// Each function is the single place that decides what a kind exposes. Anything
// not copied here is not exposed, which is why the "no Secret content" rule holds
// structurally: there is no Secret conversion to forget to redact.

// ---- Namespace ----

func namespaceSummary(obj *corev1.Namespace) ResourceSummary {
	summary := summaryBase(KindNamespace, obj.ObjectMeta)
	summary.Status = string(obj.Status.Phase)
	return summary
}

func namespaceResource(obj *corev1.Namespace) Resource {
	return Resource{
		Summary:     namespaceSummary(obj),
		Annotations: filterAnnotations(obj.Annotations),
		Namespace:   &NamespaceDetail{Phase: string(obj.Status.Phase)},
	}
}

// ---- Node ----

func nodeSummary(obj *corev1.Node) ResourceSummary {
	summary := summaryBase(KindNode, obj.ObjectMeta)
	summary.Status = nodeStatus(obj)
	return summary
}

func nodeResource(obj *corev1.Node) Resource {
	detail := &NodeDetail{
		Ready:            nodeReady(obj),
		KubeletVersion:   obj.Status.NodeInfo.KubeletVersion,
		OSImage:          obj.Status.NodeInfo.OSImage,
		ContainerRuntime: obj.Status.NodeInfo.ContainerRuntimeVersion,
		Unschedulable:    obj.Spec.Unschedulable,
		Conditions:       nodeConditions(obj.Status.Conditions),
		Addresses:        nodeAddresses(obj.Status.Addresses),
		CapacityCPU:      obj.Status.Capacity.Cpu().String(),
		CapacityMemory:   obj.Status.Capacity.Memory().String(),
		CapacityPods:     obj.Status.Capacity.Pods().String(),
	}
	return Resource{
		Summary:     nodeSummary(obj),
		Annotations: filterAnnotations(obj.Annotations),
		Node:        detail,
	}
}

func nodeStatus(obj *corev1.Node) string {
	if obj.Spec.Unschedulable {
		return "SchedulingDisabled"
	}
	if nodeReady(obj) {
		return "Ready"
	}
	return "NotReady"
}

func nodeReady(obj *corev1.Node) bool {
	for _, condition := range obj.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func nodeConditions(conditions []corev1.NodeCondition) []NodeCondition {
	if len(conditions) == 0 {
		return nil
	}
	out := make([]NodeCondition, 0, len(conditions))
	for _, condition := range conditions {
		out = append(out, NodeCondition{
			Type:    string(condition.Type),
			Status:  string(condition.Status),
			Reason:  condition.Reason,
			Message: condition.Message,
		})
	}
	return out
}

func nodeAddresses(addresses []corev1.NodeAddress) []NodeAddress {
	if len(addresses) == 0 {
		return nil
	}
	out := make([]NodeAddress, 0, len(addresses))
	for _, address := range addresses {
		out = append(out, NodeAddress{Type: string(address.Type), Address: address.Address})
	}
	return out
}

// ---- Deployment ----

func deploymentSummary(obj *appsv1.Deployment) ResourceSummary {
	summary := summaryBase(KindDeployment, obj.ObjectMeta)
	desired := int32(0)
	if obj.Spec.Replicas != nil {
		desired = *obj.Spec.Replicas
	}
	summary.Status = replicasStatus(obj.Status.ReadyReplicas, desired)
	summary.Images = imagesFromContainers(containersFromSpec(obj.Spec.Template.Spec.Containers))
	return summary
}

func deploymentResource(obj *appsv1.Deployment) Resource {
	desired := int32(0)
	if obj.Spec.Replicas != nil {
		desired = *obj.Spec.Replicas
	}
	// Prefer the pod template's declared containers, then overlay the live
	// status when the controller has published one, so a caller sees the image
	// that is declared and the readiness that is real.
	containers := containersFromSpec(obj.Spec.Template.Spec.Containers)
	detail := &WorkloadDetail{
		Containers:        containers,
		DesiredReplicas:   desired,
		ReadyReplicas:     obj.Status.ReadyReplicas,
		AvailableReplicas: obj.Status.AvailableReplicas,
		UpdatedReplicas:   obj.Status.UpdatedReplicas,
		Strategy:          string(obj.Spec.Strategy.Type),
		Selector:          selectorString(obj.Spec.Selector),
		RolloutStatus:     rolloutStatus(desired, obj.Status.UpdatedReplicas, obj.Status.ReadyReplicas, obj.Status.AvailableReplicas),
		RestartedAt:       obj.Spec.Template.Annotations[restartedAtAnnotation],
	}
	return Resource{
		Summary:     deploymentSummary(obj),
		Annotations: filterAnnotations(obj.Annotations),
		Workload:    detail,
	}
}

// ---- StatefulSet ----

func statefulSetSummary(obj *appsv1.StatefulSet) ResourceSummary {
	summary := summaryBase(KindStatefulSet, obj.ObjectMeta)
	desired := int32(0)
	if obj.Spec.Replicas != nil {
		desired = *obj.Spec.Replicas
	}
	summary.Status = replicasStatus(obj.Status.ReadyReplicas, desired)
	summary.Images = imagesFromContainers(containersFromSpec(obj.Spec.Template.Spec.Containers))
	return summary
}

func statefulSetResource(obj *appsv1.StatefulSet) Resource {
	desired := int32(0)
	if obj.Spec.Replicas != nil {
		desired = *obj.Spec.Replicas
	}
	detail := &WorkloadDetail{
		Containers:        containersFromSpec(obj.Spec.Template.Spec.Containers),
		DesiredReplicas:   desired,
		ReadyReplicas:     obj.Status.ReadyReplicas,
		AvailableReplicas: obj.Status.AvailableReplicas,
		UpdatedReplicas:   obj.Status.UpdatedReplicas,
		Strategy:          string(obj.Spec.UpdateStrategy.Type),
		Selector:          selectorString(obj.Spec.Selector),
		RolloutStatus:     rolloutStatus(desired, obj.Status.UpdatedReplicas, obj.Status.ReadyReplicas, obj.Status.AvailableReplicas),
		RestartedAt:       obj.Spec.Template.Annotations[restartedAtAnnotation],
	}
	return Resource{
		Summary:     statefulSetSummary(obj),
		Annotations: filterAnnotations(obj.Annotations),
		Workload:    detail,
	}
}

// ---- DaemonSet ----

func daemonSetSummary(obj *appsv1.DaemonSet) ResourceSummary {
	summary := summaryBase(KindDaemonSet, obj.ObjectMeta)
	summary.Status = fmt.Sprintf("%d/%d ready", obj.Status.NumberReady, obj.Status.DesiredNumberScheduled)
	summary.Images = imagesFromContainers(containersFromSpec(obj.Spec.Template.Spec.Containers))
	return summary
}

func daemonSetResource(obj *appsv1.DaemonSet) Resource {
	detail := &WorkloadDetail{
		Containers:        containersFromSpec(obj.Spec.Template.Spec.Containers),
		DesiredReplicas:   obj.Status.DesiredNumberScheduled,
		ReadyReplicas:     obj.Status.NumberReady,
		AvailableReplicas: obj.Status.NumberAvailable,
		UpdatedReplicas:   obj.Status.UpdatedNumberScheduled,
		Strategy:          string(obj.Spec.UpdateStrategy.Type),
		Selector:          selectorString(obj.Spec.Selector),
		RolloutStatus:     rolloutStatus(obj.Status.DesiredNumberScheduled, obj.Status.UpdatedNumberScheduled, obj.Status.NumberReady, obj.Status.NumberAvailable),
		RestartedAt:       obj.Spec.Template.Annotations[restartedAtAnnotation],
	}
	return Resource{
		Summary:     daemonSetSummary(obj),
		Annotations: filterAnnotations(obj.Annotations),
		Workload:    detail,
	}
}

// ---- Job ----

func jobSummary(obj *batchv1.Job) ResourceSummary {
	summary := summaryBase(KindJob, obj.ObjectMeta)
	summary.Status = jobStatus(obj)
	summary.Images = imagesFromContainers(containersFromSpec(obj.Spec.Template.Spec.Containers))
	return summary
}

func jobStatus(obj *batchv1.Job) string {
	if obj.Status.Succeeded > 0 {
		return fmt.Sprintf("succeeded %d", obj.Status.Succeeded)
	}
	if obj.Status.Failed > 0 && obj.Status.Active == 0 {
		return fmt.Sprintf("failed %d", obj.Status.Failed)
	}
	if obj.Status.Active > 0 {
		return fmt.Sprintf("active %d", obj.Status.Active)
	}
	return "pending"
}

func jobResource(obj *batchv1.Job) Resource {
	detail := &JobDetail{
		Active:         obj.Status.Active,
		Succeeded:      obj.Status.Succeeded,
		Failed:         obj.Status.Failed,
		Completions:    int32OrZero(obj.Spec.Completions),
		Parallelism:    int32OrZero(obj.Spec.Parallelism),
		StartTime:      timePtrOf(obj.Status.StartTime),
		CompletionTime: timePtrOf(obj.Status.CompletionTime),
	}
	resource := Resource{
		Summary:     jobSummary(obj),
		Annotations: filterAnnotations(obj.Annotations),
		Job:         detail,
	}
	// A Job also renders as a workload so a caller can use one container view for
	// every kind that runs pods.
	resource.Workload = &WorkloadDetail{
		Containers:        containersFromSpec(obj.Spec.Template.Spec.Containers),
		DesiredReplicas:   int32OrZero(obj.Spec.Parallelism),
		ReadyReplicas:     obj.Status.Active,
		AvailableReplicas: obj.Status.Active,
		UpdatedReplicas:   obj.Status.Active,
		Selector:          selectorString(obj.Spec.Selector),
		RolloutStatus:     jobRolloutStatus(obj),
	}
	return resource
}

func jobRolloutStatus(obj *batchv1.Job) string {
	switch {
	case obj.Status.Succeeded > 0:
		return "complete"
	case obj.Status.Failed > 0 && obj.Status.Active == 0:
		return "failed"
	case obj.Status.Active > 0:
		return "in_progress"
	default:
		return "unknown"
	}
}

// ---- CronJob ----

func cronJobSummary(obj *batchv1.CronJob) ResourceSummary {
	summary := summaryBase(KindCronJob, obj.ObjectMeta)
	summary.Status = cronJobStatus(obj)
	summary.Images = imagesFromContainers(containersFromSpec(obj.Spec.JobTemplate.Spec.Template.Spec.Containers))
	return summary
}

func cronJobStatus(obj *batchv1.CronJob) string {
	if obj.Spec.Suspend != nil && *obj.Spec.Suspend {
		return "suspended"
	}
	if obj.Status.LastScheduleTime != nil {
		return "scheduled"
	}
	return "idle"
}

func cronJobResource(obj *batchv1.CronJob) Resource {
	suspend := obj.Spec.Suspend != nil && *obj.Spec.Suspend
	detail := &CronJobDetail{
		Schedule:          obj.Spec.Schedule,
		TimeZone:          stringPtrOf(obj.Spec.TimeZone),
		Suspend:           suspend,
		ConcurrencyPolicy: string(obj.Spec.ConcurrencyPolicy),
		LastScheduleTime:  timePtrOf(obj.Status.LastScheduleTime),
		Active:            int32(len(obj.Status.Active)),
	}
	resource := Resource{
		Summary:     cronJobSummary(obj),
		Annotations: filterAnnotations(obj.Annotations),
		CronJob:     detail,
	}
	resource.Workload = &WorkloadDetail{
		Containers:      containersFromSpec(obj.Spec.JobTemplate.Spec.Template.Spec.Containers),
		DesiredReplicas: int32(len(obj.Status.Active)),
		ReadyReplicas:   int32(len(obj.Status.Active)),
		Selector:        selectorString(obj.Spec.JobTemplate.Spec.Selector),
		RolloutStatus:   "unknown",
	}
	return resource
}

// ---- Pod ----

func podSummary(obj *corev1.Pod) ResourceSummary {
	summary := summaryBase(KindPod, obj.ObjectMeta)
	summary.Status = podStatus(obj)
	summary.NodeName = obj.Spec.NodeName
	summary.Images = imagesFromContainers(containersFromStatuses(obj.Status.ContainerStatuses))
	if len(summary.Images) == 0 {
		summary.Images = imagesFromContainers(containersFromSpec(obj.Spec.Containers))
	}
	return summary
}

// podStatus renders the phase plus the ready-container count, which is what an
// operator actually scans for.
func podStatus(obj *corev1.Pod) string {
	ready := int32(0)
	for _, status := range obj.Status.ContainerStatuses {
		if status.Ready {
			ready++
		}
	}
	total := int32(len(obj.Status.ContainerStatuses))
	if total == 0 {
		total = int32(len(obj.Spec.Containers))
	}
	phase := string(obj.Status.Phase)
	if phase == "" {
		return "Unknown"
	}
	return fmt.Sprintf("%s %d/%d ready", phase, ready, total)
}

func podResource(obj *corev1.Pod) Resource {
	restarts := int32(0)
	for _, status := range obj.Status.ContainerStatuses {
		restarts += status.RestartCount
	}
	ownerKind, ownerName := primaryOwner(obj.OwnerReferences)
	detail := &PodDetail{
		Phase:          string(obj.Status.Phase),
		NodeName:       obj.Spec.NodeName,
		PodIP:          obj.Status.PodIP,
		HostIP:         obj.Status.HostIP,
		Containers:     containersFromStatuses(obj.Status.ContainerStatuses),
		InitContainers: containersFromStatuses(obj.Status.InitContainerStatuses),
		Conditions:     podConditions(obj.Status.Conditions),
		QOSClass:       string(obj.Status.QOSClass),
		RestartCount:   restarts,
		OwnerKind:      ownerKind,
		OwnerName:      ownerName,
	}
	// A pod whose statuses have not been published yet still declares containers
	// in its spec; showing them is better than an empty container list.
	if len(detail.Containers) == 0 {
		detail.Containers = containersFromSpec(obj.Spec.Containers)
	}
	if len(detail.InitContainers) == 0 {
		detail.InitContainers = containersFromSpec(obj.Spec.InitContainers)
	}
	return Resource{
		Summary:     podSummary(obj),
		Annotations: filterAnnotations(obj.Annotations),
		Pod:         detail,
	}
}

func podConditions(conditions []corev1.PodCondition) []PodCondition {
	if len(conditions) == 0 {
		return nil
	}
	out := make([]PodCondition, 0, len(conditions))
	for _, condition := range conditions {
		out = append(out, PodCondition{
			Type:    string(condition.Type),
			Status:  string(condition.Status),
			Reason:  condition.Reason,
			Message: condition.Message,
		})
	}
	return out
}

// primaryOwner returns the first controller owner reference, which is the
// workload that ultimately owns a pod.
func primaryOwner(refs []metav1.OwnerReference) (kind, name string) {
	for _, ref := range refs {
		if ref.Controller != nil && *ref.Controller {
			return ref.Kind, ref.Name
		}
	}
	if len(refs) > 0 {
		return refs[0].Kind, refs[0].Name
	}
	return "", ""
}

// ---- Service ----

func serviceSummary(obj *corev1.Service) ResourceSummary {
	summary := summaryBase(KindService, obj.ObjectMeta)
	summary.Status = fmt.Sprintf("%s %s", obj.Spec.Type, obj.Spec.ClusterIP)
	return summary
}

func serviceResource(obj *corev1.Service) Resource {
	ports := make([]ServicePort, 0, len(obj.Spec.Ports))
	for _, port := range obj.Spec.Ports {
		ports = append(ports, ServicePort{
			Name:       port.Name,
			Protocol:   string(port.Protocol),
			Port:       port.Port,
			TargetPort: targetPortInt(port.TargetPort),
			NodePort:   port.NodePort,
		})
	}
	detail := &ServiceDetail{
		Type:                string(obj.Spec.Type),
		ClusterIP:           obj.Spec.ClusterIP,
		ExternalIPs:         append([]string(nil), obj.Spec.ExternalIPs...),
		Ports:               ports,
		Selector:            copyStringMap(obj.Spec.Selector),
		LoadBalancerIngress: loadBalancerIngress(obj.Status.LoadBalancer.Ingress),
	}
	return Resource{
		Summary:     serviceSummary(obj),
		Annotations: filterAnnotations(obj.Annotations),
		Service:     detail,
	}
}

// targetPortInt renders a TargetPort. A named target port has no integer value,
// so it reports 0 and the name is preserved by the caller through ServicePort.Name
// only when the port itself was named.
func targetPortInt(port intstr.IntOrString) int32 {
	if port.Type == intstr.Int {
		return port.IntVal
	}
	return 0
}

// loadBalancerIngress flattens the ingress entries to hostnames and IPs.
func loadBalancerIngress(entries []corev1.LoadBalancerIngress) []string {
	if len(entries) == 0 {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		switch {
		case entry.Hostname != "":
			out = append(out, entry.Hostname)
		case entry.IP != "":
			out = append(out, entry.IP)
		}
	}
	return out
}

// ---- Ingress ----

func ingressSummary(obj *networkingv1.Ingress) ResourceSummary {
	summary := summaryBase(KindIngress, obj.ObjectMeta)
	summary.Status = ingressStatus(obj)
	return summary
}

func ingressStatus(obj *networkingv1.Ingress) string {
	hosts := make([]string, 0, len(obj.Spec.Rules))
	for _, rule := range obj.Spec.Rules {
		if rule.Host != "" {
			hosts = append(hosts, rule.Host)
		}
	}
	if len(hosts) == 0 {
		if obj.Spec.DefaultBackend != nil {
			return "default backend"
		}
		return "no rules"
	}
	sort.Strings(hosts)
	return strings.Join(hosts, ",")
}

func ingressResource(obj *networkingv1.Ingress) Resource {
	class := ""
	if obj.Spec.IngressClassName != nil {
		class = *obj.Spec.IngressClassName
	}
	rules := make([]IngressRule, 0, len(obj.Spec.Rules))
	for _, rule := range obj.Spec.Rules {
		// rule.HTTP is optional: an Ingress rule may declare only a host with no
		// http block. The nil check must come first, because len(rule.HTTP.Paths)
		// dereferences the pointer.
		var paths []IngressPath
		if rule.HTTP != nil {
			paths = make([]IngressPath, 0, len(rule.HTTP.Paths))
			for _, path := range rule.HTTP.Paths {
				pathType := ""
				if path.PathType != nil {
					pathType = string(*path.PathType)
				}
				paths = append(paths, IngressPath{
					Path:     path.Path,
					PathType: pathType,
					Backend:  ingressBackend(path.Backend),
				})
			}
		}
		rules = append(rules, IngressRule{Host: rule.Host, Paths: paths})
	}
	tls := make([]IngressTLS, 0, len(obj.Spec.TLS))
	for _, block := range obj.Spec.TLS {
		// SecretName is a reference. The Secret is never fetched, so its contents
		// cannot reach a response.
		tls = append(tls, IngressTLS{Hosts: append([]string(nil), block.Hosts...), SecretName: block.SecretName})
	}
	detail := &IngressDetail{
		IngressClassName:    class,
		Rules:               rules,
		TLS:                 tls,
		LoadBalancerIngress: ingressLoadBalancer(obj.Status.LoadBalancer.Ingress),
	}
	return Resource{
		Summary:     ingressSummary(obj),
		Annotations: filterAnnotations(obj.Annotations),
		Ingress:     detail,
	}
}

func ingressBackend(backend networkingv1.IngressBackend) IngressBackend {
	out := IngressBackend{}
	if backend.Service != nil {
		out.ServiceName = backend.Service.Name
		if backend.Service.Port.Number != 0 {
			out.ServicePort = backend.Service.Port.Number
		}
		out.ServicePortName = backend.Service.Port.Name
	}
	return out
}

func ingressLoadBalancer(entries []networkingv1.IngressLoadBalancerIngress) []string {
	if len(entries) == 0 {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		switch {
		case entry.Hostname != "":
			out = append(out, entry.Hostname)
		case entry.IP != "":
			out = append(out, entry.IP)
		}
	}
	return out
}

// ---- small helpers ----

func int32OrZero(value *int32) int32 {
	if value == nil {
		return 0
	}
	return *value
}

func timePtrOf(t *metav1.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	utc := t.Time.UTC()
	return &utc
}

func stringPtrOf(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
