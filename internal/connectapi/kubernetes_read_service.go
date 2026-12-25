package connectapi

import (
	"context"
	"time"

	"connectrpc.com/connect"
	"github.com/orvice/neo-line/internal/k8s"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The Kubernetes read RPCs. Each handler only translates: authorization, target
// validation, the credential boundary and the audit row all live in the shared
// k8s.Service, so these handlers cannot drift from the MCP tools.

func (s *Service) ListResources(ctx context.Context, req *connect.Request[pb.ListResourcesRequest]) (*connect.Response[pb.ListResourcesResponse], error) {
	principal, err := consoleK8sPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.k8sService().ListResources(ctx, principal, k8s.ListResourcesInput{
		ClusterID: req.Msg.GetClusterId(),
		Kind:      req.Msg.GetKind(),
		Namespace: req.Msg.GetNamespace(),
		PageSize:  req.Msg.GetPageSize(),
		PageToken: req.Msg.GetPageToken(),
	})
	if err != nil {
		return nil, toK8sConnectError(err)
	}
	out := &pb.ListResourcesResponse{
		Resources:     make([]*pb.KubernetesResourceSummary, 0, len(page.Items)),
		NextPageToken: page.Next,
	}
	for _, item := range page.Items {
		out.Resources = append(out.Resources, summaryToProto(item))
	}
	return connect.NewResponse(out), nil
}

func (s *Service) GetResource(ctx context.Context, req *connect.Request[pb.GetResourceRequest]) (*connect.Response[pb.GetResourceResponse], error) {
	principal, err := consoleK8sPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	resource, err := s.k8sService().GetResource(ctx, principal, k8s.GetResourceInput{
		ClusterID: req.Msg.GetClusterId(),
		Kind:      req.Msg.GetKind(),
		Namespace: req.Msg.GetNamespace(),
		Name:      req.Msg.GetName(),
	})
	if err != nil {
		return nil, toK8sConnectError(err)
	}
	return connect.NewResponse(&pb.GetResourceResponse{Resource: resourceToProto(resource)}), nil
}

func (s *Service) ListResourceEvents(ctx context.Context, req *connect.Request[pb.ListResourceEventsRequest]) (*connect.Response[pb.ListResourceEventsResponse], error) {
	principal, err := consoleK8sPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.k8sService().ListResourceEvents(ctx, principal, k8s.ListEventsInput{
		ClusterID: req.Msg.GetClusterId(),
		Kind:      req.Msg.GetKind(),
		Namespace: req.Msg.GetNamespace(),
		Name:      req.Msg.GetName(),
		UID:       req.Msg.GetUid(),
		PageSize:  req.Msg.GetPageSize(),
		PageToken: req.Msg.GetPageToken(),
	})
	if err != nil {
		return nil, toK8sConnectError(err)
	}
	out := &pb.ListResourceEventsResponse{
		Events:        make([]*pb.KubernetesEvent, 0, len(page.Items)),
		NextPageToken: page.Next,
	}
	for _, event := range page.Items {
		out.Events = append(out.Events, eventToProto(event))
	}
	return connect.NewResponse(out), nil
}

func (s *Service) GetPodLogs(ctx context.Context, req *connect.Request[pb.GetPodLogsRequest]) (*connect.Response[pb.GetPodLogsResponse], error) {
	principal, err := consoleK8sPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	logs, err := s.k8sService().GetPodLogs(ctx, principal, k8s.PodLogsInput{
		ClusterID:    req.Msg.GetClusterId(),
		Namespace:    req.Msg.GetNamespace(),
		PodName:      req.Msg.GetPodName(),
		Container:    req.Msg.GetContainer(),
		Previous:     req.Msg.GetPrevious(),
		TailLines:    req.Msg.GetTailLines(),
		SinceSeconds: req.Msg.GetSinceSeconds(),
	})
	if err != nil {
		return nil, toK8sConnectError(err)
	}
	return connect.NewResponse(&pb.GetPodLogsResponse{
		PodName:   logs.PodName,
		Container: logs.Container,
		Previous:  logs.Previous,
		Content:   logs.Content,
		Truncated: logs.Truncated,
		ByteSize:  logs.ByteSize,
		LineCount: logs.LineCount,
	}), nil
}

// summaryToProto converts one list row.
func summaryToProto(summary k8s.ResourceSummary) *pb.KubernetesResourceSummary {
	return &pb.KubernetesResourceSummary{
		Kind:            string(summary.Kind),
		Name:            summary.Name,
		Namespace:       summary.Namespace,
		Uid:             summary.UID,
		ResourceVersion: summary.ResourceVersion,
		Generation:      summary.Generation,
		CreatedAt:       timeToTimestamp(summary.CreatedAt),
		Labels:          summary.Labels,
		Status:          summary.Status,
		Images:          summary.Images,
		NodeName:        summary.NodeName,
	}
}

// resourceToProto converts one detail view, populating exactly one kind block.
func resourceToProto(resource k8s.Resource) *pb.KubernetesResource {
	out := &pb.KubernetesResource{
		Summary:     summaryToProto(resource.Summary),
		Annotations: resource.Annotations,
	}
	for _, pod := range resource.RelatedPods {
		out.RelatedPods = append(out.RelatedPods, summaryToProto(pod))
	}
	if resource.Workload != nil {
		out.Workload = workloadToProto(resource.Workload)
	}
	if resource.Pod != nil {
		out.Pod = podToProto(resource.Pod)
	}
	if resource.Service != nil {
		out.Service = serviceToProto(resource.Service)
	}
	if resource.Ingress != nil {
		out.Ingress = ingressToProto(resource.Ingress)
	}
	if resource.Node != nil {
		out.Node = nodeToProto(resource.Node)
	}
	if resource.Namespace != nil {
		out.NamespaceInfo = &pb.KubernetesNamespaceDetail{Phase: resource.Namespace.Phase}
	}
	if resource.Job != nil {
		out.Job = jobToProto(resource.Job)
	}
	if resource.CronJob != nil {
		out.CronJob = cronJobToProto(resource.CronJob)
	}
	return out
}

func workloadToProto(detail *k8s.WorkloadDetail) *pb.KubernetesWorkloadDetail {
	return &pb.KubernetesWorkloadDetail{
		Containers:        containersToProto(detail.Containers),
		DesiredReplicas:   detail.DesiredReplicas,
		ReadyReplicas:     detail.ReadyReplicas,
		AvailableReplicas: detail.AvailableReplicas,
		UpdatedReplicas:   detail.UpdatedReplicas,
		Strategy:          detail.Strategy,
		Selector:          detail.Selector,
		RolloutStatus:     detail.RolloutStatus,
		RestartedAt:       detail.RestartedAt,
	}
}

func containersToProto(containers []k8s.Container) []*pb.KubernetesContainer {
	if len(containers) == 0 {
		return nil
	}
	out := make([]*pb.KubernetesContainer, 0, len(containers))
	for _, container := range containers {
		out = append(out, &pb.KubernetesContainer{
			Name:         container.Name,
			Image:        container.Image,
			Ready:        container.Ready,
			RestartCount: container.RestartCount,
			State:        container.State,
			Reason:       container.Reason,
		})
	}
	return out
}

func podToProto(detail *k8s.PodDetail) *pb.KubernetesPodDetail {
	out := &pb.KubernetesPodDetail{
		Phase:          detail.Phase,
		NodeName:       detail.NodeName,
		PodIp:          detail.PodIP,
		HostIp:         detail.HostIP,
		Containers:     containersToProto(detail.Containers),
		InitContainers: containersToProto(detail.InitContainers),
		QosClass:       detail.QOSClass,
		RestartCount:   detail.RestartCount,
		OwnerKind:      detail.OwnerKind,
		OwnerName:      detail.OwnerName,
	}
	for _, condition := range detail.Conditions {
		out.Conditions = append(out.Conditions, &pb.KubernetesPodCondition{
			Type:    condition.Type,
			Status:  condition.Status,
			Reason:  condition.Reason,
			Message: condition.Message,
		})
	}
	return out
}

func serviceToProto(detail *k8s.ServiceDetail) *pb.KubernetesServiceDetail {
	out := &pb.KubernetesServiceDetail{
		Type:                detail.Type,
		ClusterIp:           detail.ClusterIP,
		ExternalIps:         detail.ExternalIPs,
		Selector:            detail.Selector,
		LoadBalancerIngress: detail.LoadBalancerIngress,
	}
	for _, port := range detail.Ports {
		out.Ports = append(out.Ports, &pb.KubernetesServicePort{
			Name:       port.Name,
			Protocol:   port.Protocol,
			Port:       port.Port,
			TargetPort: port.TargetPort,
			NodePort:   port.NodePort,
		})
	}
	return out
}

func ingressToProto(detail *k8s.IngressDetail) *pb.KubernetesIngressDetail {
	out := &pb.KubernetesIngressDetail{
		IngressClassName:    detail.IngressClassName,
		LoadBalancerIngress: detail.LoadBalancerIngress,
	}
	for _, rule := range detail.Rules {
		ruleOut := &pb.KubernetesIngressRule{Host: rule.Host}
		for _, path := range rule.Paths {
			ruleOut.Paths = append(ruleOut.Paths, &pb.KubernetesIngressPath{
				Path:     path.Path,
				PathType: path.PathType,
				Backend: &pb.KubernetesIngressBackend{
					ServiceName:     path.Backend.ServiceName,
					ServicePort:     path.Backend.ServicePort,
					ServicePortName: path.Backend.ServicePortName,
				},
			})
		}
		out.Rules = append(out.Rules, ruleOut)
	}
	for _, tls := range detail.TLS {
		// SecretName is a reference; the Secret's contents are never read.
		out.Tls = append(out.Tls, &pb.KubernetesIngressTLS{Hosts: tls.Hosts, SecretName: tls.SecretName})
	}
	return out
}

func nodeToProto(detail *k8s.NodeDetail) *pb.KubernetesNodeDetail {
	out := &pb.KubernetesNodeDetail{
		Ready:            detail.Ready,
		KubeletVersion:   detail.KubeletVersion,
		OsImage:          detail.OSImage,
		ContainerRuntime: detail.ContainerRuntime,
		CapacityCpu:      detail.CapacityCPU,
		CapacityMemory:   detail.CapacityMemory,
		CapacityPods:     detail.CapacityPods,
		Unschedulable:    detail.Unschedulable,
	}
	for _, condition := range detail.Conditions {
		out.Conditions = append(out.Conditions, &pb.KubernetesNodeCondition{
			Type:    condition.Type,
			Status:  condition.Status,
			Reason:  condition.Reason,
			Message: condition.Message,
		})
	}
	for _, address := range detail.Addresses {
		out.Addresses = append(out.Addresses, &pb.KubernetesNodeAddress{Type: address.Type, Address: address.Address})
	}
	return out
}

func jobToProto(detail *k8s.JobDetail) *pb.KubernetesJobDetail {
	return &pb.KubernetesJobDetail{
		Active:         detail.Active,
		Succeeded:      detail.Succeeded,
		Failed:         detail.Failed,
		Completions:    detail.Completions,
		Parallelism:    detail.Parallelism,
		StartTime:      timeToTimestampPtr(detail.StartTime),
		CompletionTime: timeToTimestampPtr(detail.CompletionTime),
	}
}

func cronJobToProto(detail *k8s.CronJobDetail) *pb.KubernetesCronJobDetail {
	return &pb.KubernetesCronJobDetail{
		Schedule:          detail.Schedule,
		TimeZone:          detail.TimeZone,
		Suspend:           detail.Suspend,
		ConcurrencyPolicy: detail.ConcurrencyPolicy,
		LastScheduleTime:  timeToTimestampPtr(detail.LastScheduleTime),
		Active:            detail.Active,
	}
}

func eventToProto(event k8s.Event) *pb.KubernetesEvent {
	return &pb.KubernetesEvent{
		Namespace:          event.Namespace,
		Type:               event.Type,
		Reason:             event.Reason,
		Message:            event.Message,
		Count:              event.Count,
		FirstTimestamp:     timeToTimestampPtr(event.FirstTimestamp),
		LastTimestamp:      timeToTimestampPtr(event.LastTimestamp),
		InvolvedKind:       event.InvolvedKind,
		InvolvedNamespace:  event.InvolvedNamespace,
		InvolvedName:       event.InvolvedName,
		InvolvedUid:        event.InvolvedUID,
		ReportingComponent: event.ReportingComponent,
	}
}

// timeToTimestamp converts a time, treating the zero value as absent so a
// response does not claim an object was created at the Unix epoch.
func timeToTimestamp(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t.UTC())
}

// timeToTimestampPtr converts an optional time.
func timeToTimestampPtr(t *time.Time) *timestamppb.Timestamp {
	if t == nil || t.IsZero() {
		return nil
	}
	return timestamppb.New(t.UTC())
}
