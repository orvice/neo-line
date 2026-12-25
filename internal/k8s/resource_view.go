package k8s

import "time"

// The view types below are the domain's own representation of a Kubernetes
// resource. They exist so the entrypoints (Connect and MCP) map one stable shape
// instead of each reaching into client-go structs, and so the "what may be
// exposed" decision is made once, here, rather than twice.
//
// Every field is deliberately chosen. Anything that could carry configuration
// material — Secret contents, environment variable values, service account
// tokens, kubeconfig paths — has no field at all, so it cannot be added to a
// response by accident.

// ResourceSummary is the list-row view.
type ResourceSummary struct {
	Kind            Kind
	Name            string
	Namespace       string
	UID             string
	ResourceVersion string
	Generation      int64
	CreatedAt       time.Time
	Labels          map[string]string
	// Status is a derived, human-readable summary such as "3/3 ready".
	Status string
	// Images lists the container images declared by the resource.
	Images []string
	// NodeName is set for pods only.
	NodeName string
}

// Container is one container's read-only state.
type Container struct {
	Name         string
	Image        string
	Ready        bool
	RestartCount int32
	// State is "running", "waiting", "terminated" or "unknown".
	State string
	// Reason explains a waiting or terminated state.
	Reason string
}

// PodCondition is one pod condition.
type PodCondition struct {
	Type    string
	Status  string
	Reason  string
	Message string
}

// WorkloadDetail covers Deployment, StatefulSet and DaemonSet.
type WorkloadDetail struct {
	Containers        []Container
	DesiredReplicas   int32
	ReadyReplicas     int32
	AvailableReplicas int32
	UpdatedReplicas   int32
	Strategy          string
	Selector          string
	// RolloutStatus is "complete", "in_progress", "failed" or "unknown".
	RolloutStatus string
	// RestartedAt is the pod template's kubectl.kubernetes.io/restartedAt value.
	//
	// It lives on the pod template, not the object's own metadata, so it is not part
	// of Resource.Annotations. Exposing it here is what lets a client show the
	// previous value in a restart confirmation without re-deriving where the server
	// wrote it.
	RestartedAt string
}

// PodDetail is the pod-specific detail block.
type PodDetail struct {
	Phase          string
	NodeName       string
	PodIP          string
	HostIP         string
	Containers     []Container
	InitContainers []Container
	Conditions     []PodCondition
	QOSClass       string
	RestartCount   int32
	OwnerKind      string
	OwnerName      string
}

// ServicePort is one service port mapping.
type ServicePort struct {
	Name       string
	Protocol   string
	Port       int32
	TargetPort int32
	NodePort   int32
}

// ServiceDetail is the Service-specific detail block.
type ServiceDetail struct {
	Type                string
	ClusterIP           string
	ExternalIPs         []string
	Ports               []ServicePort
	Selector            map[string]string
	LoadBalancerIngress []string
}

// IngressBackend is one ingress backend reference.
type IngressBackend struct {
	ServiceName     string
	ServicePort     int32
	ServicePortName string
}

// IngressPath is one path rule.
type IngressPath struct {
	Path     string
	PathType string
	Backend  IngressBackend
}

// IngressRule is one host rule.
type IngressRule struct {
	Host  string
	Paths []IngressPath
}

// IngressTLS is one TLS block. SecretName is a reference only: the Secret is
// never read, so its contents cannot leak.
type IngressTLS struct {
	Hosts      []string
	SecretName string
}

// IngressDetail is the Ingress-specific detail block.
type IngressDetail struct {
	IngressClassName    string
	Rules               []IngressRule
	TLS                 []IngressTLS
	LoadBalancerIngress []string
}

// NodeCondition is one node condition.
type NodeCondition struct {
	Type    string
	Status  string
	Reason  string
	Message string
}

// NodeAddress is one node address.
type NodeAddress struct {
	Type    string
	Address string
}

// NodeDetail is the Node-specific detail block.
type NodeDetail struct {
	Ready            bool
	KubeletVersion   string
	OSImage          string
	ContainerRuntime string
	Conditions       []NodeCondition
	Addresses        []NodeAddress
	CapacityCPU      string
	CapacityMemory   string
	CapacityPods     string
	Unschedulable    bool
}

// NamespaceDetail is the Namespace-specific detail block.
type NamespaceDetail struct {
	Phase string
}

// JobDetail is the Job-specific detail block.
type JobDetail struct {
	Active         int32
	Succeeded      int32
	Failed         int32
	Completions    int32
	Parallelism    int32
	StartTime      *time.Time
	CompletionTime *time.Time
}

// CronJobDetail is the CronJob-specific detail block.
type CronJobDetail struct {
	Schedule          string
	TimeZone          string
	Suspend           bool
	ConcurrencyPolicy string
	LastScheduleTime  *time.Time
	Active            int32
}

// Resource is the detail view. Exactly one kind-specific block is populated,
// matching Summary.Kind.
type Resource struct {
	Summary ResourceSummary
	// Annotations is filtered: entries whose keys suggest configuration material
	// are dropped before the value ever leaves this package.
	Annotations map[string]string
	Workload    *WorkloadDetail
	Pod         *PodDetail
	Service     *ServiceDetail
	Ingress     *IngressDetail
	Node        *NodeDetail
	Namespace   *NamespaceDetail
	Job         *JobDetail
	CronJob     *CronJobDetail
	// RelatedPods is the pods a workload owns, resolved through the controller
	// ownership chain.
	RelatedPods []ResourceSummary
}

// Event is one Kubernetes Event, reduced to the fields an operator reads.
type Event struct {
	Namespace          string
	Type               string
	Reason             string
	Message            string
	Count              int32
	FirstTimestamp     *time.Time
	LastTimestamp      *time.Time
	InvolvedKind       string
	InvolvedNamespace  string
	InvolvedName       string
	InvolvedUID        string
	ReportingComponent string
}

// PodLogs is one container log read.
type PodLogs struct {
	PodName   string
	Container string
	Previous  bool
	Content   string
	// Truncated reports whether the byte cap was hit, so a caller knows the log
	// is incomplete rather than genuinely short.
	Truncated bool
	ByteSize  int64
	LineCount int32
}
