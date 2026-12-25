package mcpserver

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/k8s"
)

// The Kubernetes read tools. Each one calls the same k8s.Service the console RPCs
// use, so authorization, target validation and audit are literally the same code
// rather than two parallel implementations that must be kept in agreement.
//
// Tool names are prefixed "k8s_" so the audit resource-type mapping can classify
// them without guessing, and so they cannot collide with the monitoring tools.

const (
	listResourcesToolName = "k8s_list_resources"
	getResourceToolName   = "k8s_get_resource"
	listEventsToolName    = "k8s_list_events"
	getPodLogsToolName    = "k8s_get_pod_logs"
)

// registerKubernetesReadTools adds the read tools. A deployment without a
// configured cluster registers none of them: an absent capability is honest,
// whereas an always-denying tool looks like a permission problem.
func (t *tools) registerKubernetesReadTools(srv *mcp.Server) {
	if t.kubernetes == nil || !t.kubernetes.Configured() {
		return
	}

	addServiceAuditedTool(srv, &mcp.Tool{
		Name: listResourcesToolName,
		Description: "List Kubernetes resources of one kind in one cluster. kind must be one of: Namespace, Node, Deployment, " +
			"StatefulSet, DaemonSet, Job, CronJob, Pod, Service, Ingress. namespace is required for namespaced kinds and must be " +
			"omitted for Namespace and Node. Returns identifying metadata plus a short status summary; use " + getResourceToolName + " for detail.",
	}, t.listK8sResources)

	addServiceAuditedTool(srv, &mcp.Tool{
		Name: getResourceToolName,
		Description: "Get one Kubernetes resource's detail: containers and images, replica and rollout progress for workloads, " +
			"pod phase and conditions, service ports, ingress rules and TLS references, or node capacity and conditions. " +
			"For a workload the response also includes its related pods, so a failing Deployment can be traced to its pods directly. " +
			"Secret contents are never returned.",
	}, t.getK8sResource)

	addServiceAuditedTool(srv, &mcp.Tool{
		Name: listEventsToolName,
		Description: "List the Kubernetes Events associated with one resource, most recent first, with type, reason, message, count " +
			"and first/last timestamps. For a namespaced kind namespace is required; for Namespace and Node the search spans all " +
			"namespaces because a cluster-scoped object's events are not confined to one. Pass uid to exclude events from a deleted " +
			"and recreated object with the same name.",
	}, t.listK8sEvents)

	addServiceAuditedTool(srv, &mcp.Tool{
		Name: getPodLogsToolName,
		Description: "Read one container's log from a pod. Set previous=true for the container's previous terminated run, which is " +
			"what a crash loop needs; it fails clearly when no previous run exists. tail_lines defaults to 200 and is capped at 2000; " +
			"content is capped at 1 MiB and the response reports whether it was truncated.",
	}, t.getK8sPodLogs)
}

// ---- k8s_list_resources ----

type listK8sResourcesInput struct {
	ClusterID string `json:"cluster_id" jsonschema:"the kubernetes cluster id; required"`
	Kind      string `json:"kind" jsonschema:"resource kind: Namespace, Node, Deployment, StatefulSet, DaemonSet, Job, CronJob, Pod, Service or Ingress"`
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace for namespaced kinds; must be empty for Namespace and Node"`
	PageSize  uint32 `json:"page_size,omitempty" jsonschema:"max results to return, 1-200, defaults to 50"`
	PageToken string `json:"page_token,omitempty" jsonschema:"opaque token from a previous response to fetch the next page"`
}

type k8sSummaryOutput struct {
	Kind            string            `json:"kind"`
	Name            string            `json:"name"`
	Namespace       string            `json:"namespace,omitempty"`
	UID             string            `json:"uid,omitempty"`
	ResourceVersion string            `json:"resource_version,omitempty"`
	Generation      int64             `json:"generation,omitempty"`
	CreatedAt       string            `json:"created_at,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
	Status          string            `json:"status,omitempty"`
	Images          []string          `json:"images,omitempty"`
	NodeName        string            `json:"node_name,omitempty"`
}

type listK8sResourcesOutput struct {
	Resources     []k8sSummaryOutput `json:"resources"`
	NextPageToken string             `json:"next_page_token,omitempty"`
}

func (t *tools) listK8sResources(ctx context.Context, _ *mcp.CallToolRequest, in listK8sResourcesInput) (*mcp.CallToolResult, listK8sResourcesOutput, error) {
	page, err := t.kubernetes.ListResources(ctx, mcpK8sPrincipal(ctx), k8s.ListResourcesInput{
		ClusterID: in.ClusterID,
		Kind:      in.Kind,
		Namespace: in.Namespace,
		PageSize:  in.PageSize,
		PageToken: in.PageToken,
	})
	if err != nil {
		return nil, listK8sResourcesOutput{}, mapK8sError(err)
	}
	out := listK8sResourcesOutput{
		Resources:     make([]k8sSummaryOutput, 0, len(page.Items)),
		NextPageToken: page.Next,
	}
	for _, item := range page.Items {
		out.Resources = append(out.Resources, summaryToOutput(item))
	}
	return nil, out, nil
}

// ---- k8s_get_resource ----

type getK8sResourceInput struct {
	ClusterID string `json:"cluster_id" jsonschema:"the kubernetes cluster id; required"`
	Kind      string `json:"kind" jsonschema:"resource kind: Namespace, Node, Deployment, StatefulSet, DaemonSet, Job, CronJob, Pod, Service or Ingress"`
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace for namespaced kinds; must be empty for Namespace and Node"`
	Name      string `json:"name" jsonschema:"the resource name"`
}

// k8sResourceOutput is the detail view. Only the blocks that apply to the kind
// are populated, and each block mirrors the console response.
type k8sResourceOutput struct {
	Summary     k8sSummaryOutput    `json:"summary"`
	Annotations map[string]string   `json:"annotations,omitempty"`
	Workload    *k8sWorkloadOutput  `json:"workload,omitempty"`
	Pod         *k8sPodOutput       `json:"pod,omitempty"`
	Service     *k8sServiceOutput   `json:"service,omitempty"`
	Ingress     *k8sIngressOutput   `json:"ingress,omitempty"`
	Node        *k8sNodeOutput      `json:"node,omitempty"`
	Namespace   *k8sNamespaceOutput `json:"namespace_info,omitempty"`
	Job         *k8sJobOutput       `json:"job,omitempty"`
	CronJob     *k8sCronJobOutput   `json:"cron_job,omitempty"`
	RelatedPods []k8sSummaryOutput  `json:"related_pods,omitempty"`
}

type k8sContainerOutput struct {
	Name         string `json:"name"`
	Image        string `json:"image,omitempty"`
	Ready        bool   `json:"ready"`
	RestartCount int32  `json:"restart_count"`
	State        string `json:"state,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

type k8sWorkloadOutput struct {
	Containers        []k8sContainerOutput `json:"containers,omitempty"`
	DesiredReplicas   int32                `json:"desired_replicas"`
	ReadyReplicas     int32                `json:"ready_replicas"`
	AvailableReplicas int32                `json:"available_replicas"`
	UpdatedReplicas   int32                `json:"updated_replicas"`
	Strategy          string               `json:"strategy,omitempty"`
	Selector          string               `json:"selector,omitempty"`
	RolloutStatus     string               `json:"rollout_status,omitempty"`
	RestartedAt       string               `json:"restarted_at,omitempty"`
}

type k8sPodConditionOutput struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

type k8sPodOutput struct {
	Phase          string                  `json:"phase,omitempty"`
	NodeName       string                  `json:"node_name,omitempty"`
	PodIP          string                  `json:"pod_ip,omitempty"`
	HostIP         string                  `json:"host_ip,omitempty"`
	Containers     []k8sContainerOutput    `json:"containers,omitempty"`
	InitContainers []k8sContainerOutput    `json:"init_containers,omitempty"`
	Conditions     []k8sPodConditionOutput `json:"conditions,omitempty"`
	QOSClass       string                  `json:"qos_class,omitempty"`
	RestartCount   int32                   `json:"restart_count"`
	OwnerKind      string                  `json:"owner_kind,omitempty"`
	OwnerName      string                  `json:"owner_name,omitempty"`
}

type k8sServicePortOutput struct {
	Name       string `json:"name,omitempty"`
	Protocol   string `json:"protocol,omitempty"`
	Port       int32  `json:"port"`
	TargetPort int32  `json:"target_port,omitempty"`
	NodePort   int32  `json:"node_port,omitempty"`
}

type k8sServiceOutput struct {
	Type                string                 `json:"type,omitempty"`
	ClusterIP           string                 `json:"cluster_ip,omitempty"`
	ExternalIPs         []string               `json:"external_ips,omitempty"`
	Ports               []k8sServicePortOutput `json:"ports,omitempty"`
	Selector            map[string]string      `json:"selector,omitempty"`
	LoadBalancerIngress []string               `json:"load_balancer_ingress,omitempty"`
}

type k8sIngressBackendOutput struct {
	ServiceName     string `json:"service_name,omitempty"`
	ServicePort     int32  `json:"service_port,omitempty"`
	ServicePortName string `json:"service_port_name,omitempty"`
}

type k8sIngressPathOutput struct {
	Path     string                   `json:"path,omitempty"`
	PathType string                   `json:"path_type,omitempty"`
	Backend  *k8sIngressBackendOutput `json:"backend,omitempty"`
}

type k8sIngressRuleOutput struct {
	Host  string                 `json:"host,omitempty"`
	Paths []k8sIngressPathOutput `json:"paths,omitempty"`
}

type k8sIngressTLSOutput struct {
	Hosts      []string `json:"hosts,omitempty"`
	SecretName string   `json:"secret_name,omitempty"`
}

type k8sIngressOutput struct {
	IngressClassName    string                 `json:"ingress_class_name,omitempty"`
	Rules               []k8sIngressRuleOutput `json:"rules,omitempty"`
	TLS                 []k8sIngressTLSOutput  `json:"tls,omitempty"`
	LoadBalancerIngress []string               `json:"load_balancer_ingress,omitempty"`
}

type k8sNodeConditionOutput struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

type k8sNodeAddressOutput struct {
	Type    string `json:"type"`
	Address string `json:"address"`
}

type k8sNodeOutput struct {
	Ready            bool                     `json:"ready"`
	KubeletVersion   string                   `json:"kubelet_version,omitempty"`
	OSImage          string                   `json:"os_image,omitempty"`
	ContainerRuntime string                   `json:"container_runtime,omitempty"`
	Conditions       []k8sNodeConditionOutput `json:"conditions,omitempty"`
	Addresses        []k8sNodeAddressOutput   `json:"addresses,omitempty"`
	CapacityCPU      string                   `json:"capacity_cpu,omitempty"`
	CapacityMemory   string                   `json:"capacity_memory,omitempty"`
	CapacityPods     string                   `json:"capacity_pods,omitempty"`
	Unschedulable    bool                     `json:"unschedulable"`
}

type k8sNamespaceOutput struct {
	Phase string `json:"phase,omitempty"`
}

type k8sJobOutput struct {
	Active         int32  `json:"active"`
	Succeeded      int32  `json:"succeeded"`
	Failed         int32  `json:"failed"`
	Completions    int32  `json:"completions"`
	Parallelism    int32  `json:"parallelism"`
	StartTime      string `json:"start_time,omitempty"`
	CompletionTime string `json:"completion_time,omitempty"`
}

type k8sCronJobOutput struct {
	Schedule          string `json:"schedule,omitempty"`
	TimeZone          string `json:"time_zone,omitempty"`
	Suspend           bool   `json:"suspend"`
	ConcurrencyPolicy string `json:"concurrency_policy,omitempty"`
	LastScheduleTime  string `json:"last_schedule_time,omitempty"`
	Active            int32  `json:"active"`
}

func (t *tools) getK8sResource(ctx context.Context, _ *mcp.CallToolRequest, in getK8sResourceInput) (*mcp.CallToolResult, k8sResourceOutput, error) {
	resource, err := t.kubernetes.GetResource(ctx, mcpK8sPrincipal(ctx), k8s.GetResourceInput{
		ClusterID: in.ClusterID,
		Kind:      in.Kind,
		Namespace: in.Namespace,
		Name:      in.Name,
	})
	if err != nil {
		return nil, k8sResourceOutput{}, mapK8sError(err)
	}
	return nil, resourceToOutput(resource), nil
}

// ---- k8s_list_events ----

type listK8sEventsInput struct {
	ClusterID string `json:"cluster_id" jsonschema:"the kubernetes cluster id; required"`
	Kind      string `json:"kind" jsonschema:"the resource kind whose events are wanted"`
	Namespace string `json:"namespace,omitempty" jsonschema:"namespace for namespaced kinds; may be empty for Namespace and Node"`
	Name      string `json:"name" jsonschema:"the resource name"`
	UID       string `json:"uid,omitempty" jsonschema:"narrow to this exact object instance so events from a recreated object are excluded"`
	PageSize  uint32 `json:"page_size,omitempty" jsonschema:"max results to return, 1-200, defaults to 50"`
	PageToken string `json:"page_token,omitempty" jsonschema:"opaque token from a previous response to fetch the next page"`
}

type k8sEventOutput struct {
	Namespace          string `json:"namespace,omitempty"`
	Type               string `json:"type,omitempty"`
	Reason             string `json:"reason,omitempty"`
	Message            string `json:"message,omitempty"`
	Count              int32  `json:"count"`
	FirstTimestamp     string `json:"first_timestamp,omitempty"`
	LastTimestamp      string `json:"last_timestamp,omitempty"`
	InvolvedKind       string `json:"involved_kind,omitempty"`
	InvolvedNamespace  string `json:"involved_namespace,omitempty"`
	InvolvedName       string `json:"involved_name,omitempty"`
	InvolvedUID        string `json:"involved_uid,omitempty"`
	ReportingComponent string `json:"reporting_component,omitempty"`
}

type listK8sEventsOutput struct {
	Events        []k8sEventOutput `json:"events"`
	NextPageToken string           `json:"next_page_token,omitempty"`
}

func (t *tools) listK8sEvents(ctx context.Context, _ *mcp.CallToolRequest, in listK8sEventsInput) (*mcp.CallToolResult, listK8sEventsOutput, error) {
	page, err := t.kubernetes.ListResourceEvents(ctx, mcpK8sPrincipal(ctx), k8s.ListEventsInput{
		ClusterID: in.ClusterID,
		Kind:      in.Kind,
		Namespace: in.Namespace,
		Name:      in.Name,
		UID:       in.UID,
		PageSize:  in.PageSize,
		PageToken: in.PageToken,
	})
	if err != nil {
		return nil, listK8sEventsOutput{}, mapK8sError(err)
	}
	out := listK8sEventsOutput{
		Events:        make([]k8sEventOutput, 0, len(page.Items)),
		NextPageToken: page.Next,
	}
	for _, event := range page.Items {
		out.Events = append(out.Events, eventToOutput(event))
	}
	return nil, out, nil
}

// ---- k8s_get_pod_logs ----

type getK8sPodLogsInput struct {
	ClusterID    string `json:"cluster_id" jsonschema:"the kubernetes cluster id; required"`
	Namespace    string `json:"namespace" jsonschema:"the pod's namespace; required"`
	PodName      string `json:"pod_name" jsonschema:"the pod name"`
	Container    string `json:"container,omitempty" jsonschema:"the container name; may be omitted when the pod has exactly one container"`
	Previous     bool   `json:"previous,omitempty" jsonschema:"read the previous terminated run instead of the current one"`
	TailLines    uint32 `json:"tail_lines,omitempty" jsonschema:"max log lines, 1-2000, defaults to 200"`
	SinceSeconds int64  `json:"since_seconds,omitempty" jsonschema:"read at most this many seconds back"`
}

type k8sPodLogsOutput struct {
	PodName   string `json:"pod_name"`
	Container string `json:"container"`
	Previous  bool   `json:"previous"`
	Content   string `json:"content"`
	Truncated bool   `json:"truncated"`
	ByteSize  int64  `json:"byte_size"`
	LineCount int32  `json:"line_count"`
}

func (t *tools) getK8sPodLogs(ctx context.Context, _ *mcp.CallToolRequest, in getK8sPodLogsInput) (*mcp.CallToolResult, k8sPodLogsOutput, error) {
	logs, err := t.kubernetes.GetPodLogs(ctx, mcpK8sPrincipal(ctx), k8s.PodLogsInput{
		ClusterID:    in.ClusterID,
		Namespace:    in.Namespace,
		PodName:      in.PodName,
		Container:    in.Container,
		Previous:     in.Previous,
		TailLines:    in.TailLines,
		SinceSeconds: in.SinceSeconds,
	})
	if err != nil {
		return nil, k8sPodLogsOutput{}, mapK8sError(err)
	}
	return nil, k8sPodLogsOutput{
		PodName:   logs.PodName,
		Container: logs.Container,
		Previous:  logs.Previous,
		Content:   logs.Content,
		Truncated: logs.Truncated,
		ByteSize:  logs.ByteSize,
		LineCount: logs.LineCount,
	}, nil
}

// ---- conversions ----

func summaryToOutput(summary k8s.ResourceSummary) k8sSummaryOutput {
	return k8sSummaryOutput{
		Kind:            string(summary.Kind),
		Name:            summary.Name,
		Namespace:       summary.Namespace,
		UID:             summary.UID,
		ResourceVersion: summary.ResourceVersion,
		Generation:      summary.Generation,
		CreatedAt:       formatTime(summary.CreatedAt),
		Labels:          summary.Labels,
		Status:          summary.Status,
		Images:          summary.Images,
		NodeName:        summary.NodeName,
	}
}

func resourceToOutput(resource k8s.Resource) k8sResourceOutput {
	out := k8sResourceOutput{
		Summary:     summaryToOutput(resource.Summary),
		Annotations: resource.Annotations,
	}
	for _, pod := range resource.RelatedPods {
		out.RelatedPods = append(out.RelatedPods, summaryToOutput(pod))
	}
	if resource.Workload != nil {
		out.Workload = &k8sWorkloadOutput{
			Containers:        containersToOutput(resource.Workload.Containers),
			DesiredReplicas:   resource.Workload.DesiredReplicas,
			ReadyReplicas:     resource.Workload.ReadyReplicas,
			AvailableReplicas: resource.Workload.AvailableReplicas,
			UpdatedReplicas:   resource.Workload.UpdatedReplicas,
			Strategy:          resource.Workload.Strategy,
			Selector:          resource.Workload.Selector,
			RolloutStatus:     resource.Workload.RolloutStatus,
			RestartedAt:       resource.Workload.RestartedAt,
		}
	}
	if resource.Pod != nil {
		out.Pod = &k8sPodOutput{
			Phase:          resource.Pod.Phase,
			NodeName:       resource.Pod.NodeName,
			PodIP:          resource.Pod.PodIP,
			HostIP:         resource.Pod.HostIP,
			Containers:     containersToOutput(resource.Pod.Containers),
			InitContainers: containersToOutput(resource.Pod.InitContainers),
			Conditions:     conditionsToOutput(resource.Pod.Conditions),
			QOSClass:       resource.Pod.QOSClass,
			RestartCount:   resource.Pod.RestartCount,
			OwnerKind:      resource.Pod.OwnerKind,
			OwnerName:      resource.Pod.OwnerName,
		}
	}
	if resource.Service != nil {
		out.Service = &k8sServiceOutput{
			Type:                resource.Service.Type,
			ClusterIP:           resource.Service.ClusterIP,
			ExternalIPs:         resource.Service.ExternalIPs,
			Selector:            resource.Service.Selector,
			LoadBalancerIngress: resource.Service.LoadBalancerIngress,
		}
		for _, port := range resource.Service.Ports {
			out.Service.Ports = append(out.Service.Ports, k8sServicePortOutput{
				Name: port.Name, Protocol: port.Protocol, Port: port.Port,
				TargetPort: port.TargetPort, NodePort: port.NodePort,
			})
		}
	}
	if resource.Ingress != nil {
		out.Ingress = &k8sIngressOutput{
			IngressClassName:    resource.Ingress.IngressClassName,
			LoadBalancerIngress: resource.Ingress.LoadBalancerIngress,
		}
		for _, rule := range resource.Ingress.Rules {
			ruleOut := k8sIngressRuleOutput{Host: rule.Host}
			for _, path := range rule.Paths {
				ruleOut.Paths = append(ruleOut.Paths, k8sIngressPathOutput{
					Path:     path.Path,
					PathType: path.PathType,
					Backend: &k8sIngressBackendOutput{
						ServiceName:     path.Backend.ServiceName,
						ServicePort:     path.Backend.ServicePort,
						ServicePortName: path.Backend.ServicePortName,
					},
				})
			}
			out.Ingress.Rules = append(out.Ingress.Rules, ruleOut)
		}
		for _, tls := range resource.Ingress.TLS {
			// SecretName is a reference; the Secret's contents are never read.
			out.Ingress.TLS = append(out.Ingress.TLS, k8sIngressTLSOutput{Hosts: tls.Hosts, SecretName: tls.SecretName})
		}
	}
	if resource.Node != nil {
		out.Node = &k8sNodeOutput{
			Ready:            resource.Node.Ready,
			KubeletVersion:   resource.Node.KubeletVersion,
			OSImage:          resource.Node.OSImage,
			ContainerRuntime: resource.Node.ContainerRuntime,
			CapacityCPU:      resource.Node.CapacityCPU,
			CapacityMemory:   resource.Node.CapacityMemory,
			CapacityPods:     resource.Node.CapacityPods,
			Unschedulable:    resource.Node.Unschedulable,
		}
		for _, condition := range resource.Node.Conditions {
			out.Node.Conditions = append(out.Node.Conditions, k8sNodeConditionOutput{
				Type: condition.Type, Status: condition.Status, Reason: condition.Reason, Message: condition.Message,
			})
		}
		for _, address := range resource.Node.Addresses {
			out.Node.Addresses = append(out.Node.Addresses, k8sNodeAddressOutput{Type: address.Type, Address: address.Address})
		}
	}
	if resource.Namespace != nil {
		out.Namespace = &k8sNamespaceOutput{Phase: resource.Namespace.Phase}
	}
	if resource.Job != nil {
		out.Job = &k8sJobOutput{
			Active:         resource.Job.Active,
			Succeeded:      resource.Job.Succeeded,
			Failed:         resource.Job.Failed,
			Completions:    resource.Job.Completions,
			Parallelism:    resource.Job.Parallelism,
			StartTime:      formatTimePtr(resource.Job.StartTime),
			CompletionTime: formatTimePtr(resource.Job.CompletionTime),
		}
	}
	if resource.CronJob != nil {
		out.CronJob = &k8sCronJobOutput{
			Schedule:          resource.CronJob.Schedule,
			TimeZone:          resource.CronJob.TimeZone,
			Suspend:           resource.CronJob.Suspend,
			ConcurrencyPolicy: resource.CronJob.ConcurrencyPolicy,
			LastScheduleTime:  formatTimePtr(resource.CronJob.LastScheduleTime),
			Active:            resource.CronJob.Active,
		}
	}
	return out
}

func containersToOutput(containers []k8s.Container) []k8sContainerOutput {
	if len(containers) == 0 {
		return nil
	}
	out := make([]k8sContainerOutput, 0, len(containers))
	for _, container := range containers {
		out = append(out, k8sContainerOutput{
			Name: container.Name, Image: container.Image, Ready: container.Ready,
			RestartCount: container.RestartCount, State: container.State, Reason: container.Reason,
		})
	}
	return out
}

func conditionsToOutput(conditions []k8s.PodCondition) []k8sPodConditionOutput {
	if len(conditions) == 0 {
		return nil
	}
	out := make([]k8sPodConditionOutput, 0, len(conditions))
	for _, condition := range conditions {
		out = append(out, k8sPodConditionOutput{
			Type: condition.Type, Status: condition.Status, Reason: condition.Reason, Message: condition.Message,
		})
	}
	return out
}

func eventToOutput(event k8s.Event) k8sEventOutput {
	return k8sEventOutput{
		Namespace:          event.Namespace,
		Type:               event.Type,
		Reason:             event.Reason,
		Message:            event.Message,
		Count:              event.Count,
		FirstTimestamp:     formatTimePtr(event.FirstTimestamp),
		LastTimestamp:      formatTimePtr(event.LastTimestamp),
		InvolvedKind:       event.InvolvedKind,
		InvolvedNamespace:  event.InvolvedNamespace,
		InvolvedName:       event.InvolvedName,
		InvolvedUID:        event.InvolvedUID,
		ReportingComponent: event.ReportingComponent,
	}
}
