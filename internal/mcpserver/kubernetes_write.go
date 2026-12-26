package mcpserver

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/k8s"
)

// The Kubernetes write tools. Each is one call that validates, submits, reads back
// and audits — the MCP contract is "single call, single commit", so there is no
// separate confirm step here. The console gets its confirmation from the UI; MCP
// callers get it from the tool's own description and the required
// resource_version.
//
// Every write tool requires resource_version. A caller that has not read the object
// cannot write it, which is the point: a blind write is exactly the silent
// overwrite this feature must not allow.

const (
	updateWorkloadImageToolName = "k8s_update_workload_image"
	scaleWorkloadToolName       = "k8s_scale_workload"
	restartWorkloadToolName     = "k8s_restart_workload"
	updateIngressToolName       = "k8s_update_ingress"
)

// registerKubernetesWriteTools adds the write tools. Like the read tools, they are
// present whenever the domain service is wired, including before the first cluster
// is created from the console.
func (t *tools) registerKubernetesWriteTools(srv *mcp.Server) {
	if t.kubernetes == nil {
		return
	}

	addServiceAuditedTool(srv, &mcp.Tool{
		Name: updateWorkloadImageToolName,
		Description: "Change one container's image in a Deployment, StatefulSet or DaemonSet pod template. " +
			"resource_version is REQUIRED and must be the version you last read; a stale version is refused with a conflict " +
			"that reports the current version, and nothing is overwritten automatically. " +
			"The response separates the API acceptance from the object's current state: rollout progress is what it is now, " +
			"not a promise that the rollout finished.",
	}, t.updateK8sWorkloadImage)

	addServiceAuditedTool(srv, &mcp.Tool{
		Name: scaleWorkloadToolName,
		Description: "Set the replica count of a Deployment or StatefulSet. resource_version is REQUIRED. " +
			"replicas must be between 0 and 1000. A DaemonSet is refused: its replica count follows the node count. " +
			"The response reports replica progress at read-back time, which may still be converging.",
	}, t.scaleK8sWorkload)

	addServiceAuditedTool(srv, &mcp.Tool{
		Name: restartWorkloadToolName,
		Description: "Trigger a rolling restart of a Deployment, StatefulSet or DaemonSet by setting the " +
			"kubectl.kubernetes.io/restartedAt annotation on its pod template. resource_version is REQUIRED. " +
			"The response reports rollout progress at read-back time; the restart is accepted, not finished.",
	}, t.restartK8sWorkload)

	addServiceAuditedTool(srv, &mcp.Tool{
		Name: updateIngressToolName,
		Description: "Replace an existing Ingress's routing rules and TLS references. resource_version is REQUIRED. " +
			"rules replaces spec.rules and tls replaces spec.tls; annotations, labels, ingressClassName and the default " +
			"backend are preserved. TLS entries carry a Secret name only — the Secret is never read. " +
			"This does not create or delete an Ingress, and the response reports the routing actually stored, not that " +
			"traffic has switched.",
	}, t.updateK8sIngress)
}

// ---- shared write argument shape ----

// k8sWriteTarget is the target and concurrency block every write tool takes.
type k8sWriteTarget struct {
	ClusterID       string `json:"cluster_id" jsonschema:"the kubernetes cluster id; required"`
	Namespace       string `json:"namespace" jsonschema:"the resource namespace; required"`
	Name            string `json:"name" jsonschema:"the resource name; required"`
	ResourceVersion string `json:"resource_version" jsonschema:"REQUIRED: the resource_version you read before deciding to change it; a stale value is refused with a conflict"`
}

// k8sWriteOutcome is the shared write result shape.
type k8sWriteOutcome struct {
	Accepted           bool               `json:"accepted"`
	ResourceVersion    string             `json:"resource_version,omitempty"`
	Generation         int64              `json:"generation,omitempty"`
	ObservedGeneration int64              `json:"observed_generation,omitempty"`
	Object             *k8sResourceOutput `json:"object,omitempty"`
	Rollout            *k8sRolloutOutput  `json:"rollout,omitempty"`
	// TrafficVerified is always false: this API never claims request traffic has
	// switched.
	TrafficVerified bool   `json:"traffic_verified"`
	Note            string `json:"note,omitempty"`
}

type k8sRolloutOutput struct {
	DesiredReplicas    int32  `json:"desired_replicas"`
	UpdatedReplicas    int32  `json:"updated_replicas"`
	ReadyReplicas      int32  `json:"ready_replicas"`
	AvailableReplicas  int32  `json:"available_replicas"`
	Status             string `json:"status,omitempty"`
	Generation         int64  `json:"generation,omitempty"`
	ObservedGeneration int64  `json:"observed_generation,omitempty"`
}

type k8sFieldChangeOutput struct {
	Field  string `json:"field"`
	Before string `json:"before"`
	After  string `json:"after"`
}

// k8sWorkloadWriteOutput is the result of a workload write tool.
type k8sWorkloadWriteOutput struct {
	Outcome k8sWriteOutcome        `json:"outcome"`
	Changes []k8sFieldChangeOutput `json:"changes,omitempty"`
}

// k8sIngressWriteOutput is the result of the ingress write tool.
type k8sIngressWriteOutput struct {
	Outcome k8sWriteOutcome        `json:"outcome"`
	Changes []k8sFieldChangeOutput `json:"changes,omitempty"`
}

// ---- k8s_update_workload_image ----

type updateK8sWorkloadImageInput struct {
	Target        k8sWriteTarget `json:"target" jsonschema:"the write target and required resource_version"`
	Kind          string         `json:"kind" jsonschema:"Deployment, StatefulSet or DaemonSet"`
	ContainerName string         `json:"container_name" jsonschema:"the container to change; must exist in the pod template"`
	Image         string         `json:"image" jsonschema:"the new container image reference"`
}

func (t *tools) updateK8sWorkloadImage(ctx context.Context, _ *mcp.CallToolRequest, in updateK8sWorkloadImageInput) (*mcp.CallToolResult, k8sWorkloadWriteOutput, error) {
	outcome, err := t.kubernetes.UpdateWorkloadImage(ctx, mcpK8sPrincipal(ctx), k8s.UpdateWorkloadImageInput{
		ClusterID:       in.Target.ClusterID,
		Namespace:       in.Target.Namespace,
		Name:            in.Target.Name,
		Kind:            in.Kind,
		ResourceVersion: in.Target.ResourceVersion,
		ContainerName:   in.ContainerName,
		Image:           in.Image,
	})
	if err != nil {
		return nil, k8sWorkloadWriteOutput{}, mapK8sError(err)
	}
	return nil, k8sWorkloadWriteOutput{
		Outcome: workloadWriteOutcomeToOutput(outcome),
		Changes: changesToOutput(outcome.Changes),
	}, nil
}

// ---- k8s_scale_workload ----

type scaleK8sWorkloadInput struct {
	Target   k8sWriteTarget `json:"target" jsonschema:"the write target and required resource_version"`
	Kind     string         `json:"kind" jsonschema:"Deployment or StatefulSet; DaemonSet is refused"`
	Replicas int32          `json:"replicas" jsonschema:"the desired replica count, 0-1000"`
}

func (t *tools) scaleK8sWorkload(ctx context.Context, _ *mcp.CallToolRequest, in scaleK8sWorkloadInput) (*mcp.CallToolResult, k8sWorkloadWriteOutput, error) {
	outcome, err := t.kubernetes.ScaleWorkload(ctx, mcpK8sPrincipal(ctx), k8s.ScaleWorkloadInput{
		ClusterID:       in.Target.ClusterID,
		Namespace:       in.Target.Namespace,
		Name:            in.Target.Name,
		Kind:            in.Kind,
		ResourceVersion: in.Target.ResourceVersion,
		Replicas:        in.Replicas,
	})
	if err != nil {
		return nil, k8sWorkloadWriteOutput{}, mapK8sError(err)
	}
	return nil, k8sWorkloadWriteOutput{
		Outcome: workloadWriteOutcomeToOutput(outcome),
		Changes: changesToOutput(outcome.Changes),
	}, nil
}

// ---- k8s_restart_workload ----

type restartK8sWorkloadInput struct {
	Target k8sWriteTarget `json:"target" jsonschema:"the write target and required resource_version"`
	Kind   string         `json:"kind" jsonschema:"Deployment, StatefulSet or DaemonSet"`
}

func (t *tools) restartK8sWorkload(ctx context.Context, _ *mcp.CallToolRequest, in restartK8sWorkloadInput) (*mcp.CallToolResult, k8sWorkloadWriteOutput, error) {
	outcome, err := t.kubernetes.RestartWorkload(ctx, mcpK8sPrincipal(ctx), k8s.RestartWorkloadInput{
		ClusterID:       in.Target.ClusterID,
		Namespace:       in.Target.Namespace,
		Name:            in.Target.Name,
		Kind:            in.Kind,
		ResourceVersion: in.Target.ResourceVersion,
	})
	if err != nil {
		return nil, k8sWorkloadWriteOutput{}, mapK8sError(err)
	}
	return nil, k8sWorkloadWriteOutput{
		Outcome: workloadWriteOutcomeToOutput(outcome),
		Changes: changesToOutput(outcome.Changes),
	}, nil
}

// ---- k8s_update_ingress ----

type updateK8sIngressInput struct {
	Target k8sWriteTarget         `json:"target" jsonschema:"the write target and required resource_version"`
	Rules  []k8sIngressRuleOutput `json:"rules" jsonschema:"the full replacement rule set; at least one rule is required"`
	TLS    []k8sIngressTLSOutput  `json:"tls,omitempty" jsonschema:"the full replacement TLS reference set; secret names only"`
}

func (t *tools) updateK8sIngress(ctx context.Context, _ *mcp.CallToolRequest, in updateK8sIngressInput) (*mcp.CallToolResult, k8sIngressWriteOutput, error) {
	outcome, err := t.kubernetes.UpdateIngress(ctx, mcpK8sPrincipal(ctx), k8s.UpdateIngressInput{
		ClusterID:       in.Target.ClusterID,
		Namespace:       in.Target.Namespace,
		Name:            in.Target.Name,
		ResourceVersion: in.Target.ResourceVersion,
		Rules:           ingressRulesFromOutput(in.Rules),
		TLS:             ingressTLSFromOutput(in.TLS),
	})
	if err != nil {
		return nil, k8sIngressWriteOutput{}, mapK8sError(err)
	}
	return nil, k8sIngressWriteOutput{
		Outcome: ingressWriteOutcomeToOutput(outcome),
		Changes: changesToOutput(outcome.Changes),
	}, nil
}

// ---- conversions ----

// workloadWriteOutcomeToOutput converts a workload write outcome.
func workloadWriteOutcomeToOutput(outcome k8s.WorkloadWriteOutcome) k8sWriteOutcome {
	object := resourceToOutput(outcome.Object)
	return k8sWriteOutcome{
		Accepted:           outcome.Accepted,
		ResourceVersion:    outcome.ResourceVersion,
		Generation:         outcome.Generation,
		ObservedGeneration: outcome.ObservedGeneration,
		Object:             &object,
		Rollout: &k8sRolloutOutput{
			DesiredReplicas:    outcome.Rollout.DesiredReplicas,
			UpdatedReplicas:    outcome.Rollout.UpdatedReplicas,
			ReadyReplicas:      outcome.Rollout.ReadyReplicas,
			AvailableReplicas:  outcome.Rollout.AvailableReplicas,
			Status:             outcome.Rollout.Status,
			Generation:         outcome.Rollout.Generation,
			ObservedGeneration: outcome.Rollout.ObservedGeneration,
		},
		// Always false, and stated in the note: this API never claims traffic has
		// switched.
		TrafficVerified: false,
		Note:            writeOutcomeNote,
	}
}

// ingressWriteOutcomeToOutput converts an Ingress write outcome.
func ingressWriteOutcomeToOutput(outcome k8s.IngressWriteOutcome) k8sWriteOutcome {
	object := resourceToOutput(outcome.Object)
	return k8sWriteOutcome{
		Accepted:        outcome.Accepted,
		ResourceVersion: outcome.ResourceVersion,
		Generation:      outcome.Generation,
		Object:          &object,
		TrafficVerified: false,
		Note:            writeOutcomeNote,
	}
}

// writeOutcomeNote is the accepted-versus-observed caveat, carried in the response
// so a caller cannot render the outcome without it.
const writeOutcomeNote = "the API server accepted this change; object fields show the current stored state. " +
	"A rollout may still be in progress and an ingress change does not mean request traffic has switched."

// changesToOutput converts the change set.
func changesToOutput(changes []k8s.FieldChange) []k8sFieldChangeOutput {
	if len(changes) == 0 {
		return nil
	}
	out := make([]k8sFieldChangeOutput, 0, len(changes))
	for _, change := range changes {
		out = append(out, k8sFieldChangeOutput{Field: change.Field, Before: change.Before, After: change.After})
	}
	return out
}

// ingressRulesFromOutput converts request rules to the domain type.
func ingressRulesFromOutput(rules []k8sIngressRuleOutput) []k8s.IngressRule {
	if len(rules) == 0 {
		return nil
	}
	out := make([]k8s.IngressRule, 0, len(rules))
	for _, rule := range rules {
		paths := make([]k8s.IngressPath, 0, len(rule.Paths))
		for _, path := range rule.Paths {
			backend := k8s.IngressBackend{}
			if path.Backend != nil {
				backend = k8s.IngressBackend{
					ServiceName:     path.Backend.ServiceName,
					ServicePort:     path.Backend.ServicePort,
					ServicePortName: path.Backend.ServicePortName,
				}
			}
			paths = append(paths, k8s.IngressPath{
				Path:     path.Path,
				PathType: path.PathType,
				Backend:  backend,
			})
		}
		out = append(out, k8s.IngressRule{Host: rule.Host, Paths: paths})
	}
	return out
}

// ingressTLSFromOutput converts request TLS blocks to the domain type.
func ingressTLSFromOutput(blocks []k8sIngressTLSOutput) []k8s.IngressTLS {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]k8s.IngressTLS, 0, len(blocks))
	for _, block := range blocks {
		out = append(out, k8s.IngressTLS{Hosts: block.Hosts, SecretName: block.SecretName})
	}
	return out
}
