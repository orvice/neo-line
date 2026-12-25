package connectapi

import (
	"context"

	"connectrpc.com/connect"
	"github.com/orvice/neo-line/internal/k8s"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
)

// The Kubernetes write RPCs. Like the read handlers, these only translate: the
// shared k8s.Service owns authorization, the resource_version precondition, the
// read-back and the audit row.

func (s *Service) UpdateWorkloadImage(ctx context.Context, req *connect.Request[pb.UpdateWorkloadImageRequest]) (*connect.Response[pb.UpdateWorkloadImageResponse], error) {
	principal, err := consoleK8sPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	target := req.Msg.GetTarget()
	outcome, err := s.k8sService().UpdateWorkloadImage(ctx, principal, k8s.UpdateWorkloadImageInput{
		ClusterID:       target.GetClusterId(),
		Namespace:       target.GetNamespace(),
		Name:            target.GetName(),
		Kind:            req.Msg.GetKind(),
		ResourceVersion: target.GetResourceVersion(),
		ContainerName:   req.Msg.GetContainerName(),
		Image:           req.Msg.GetImage(),
	})
	if err != nil {
		return nil, toK8sConnectError(err)
	}
	return connect.NewResponse(&pb.UpdateWorkloadImageResponse{
		Outcome: workloadOutcomeToProto(outcome),
		Changes: changesToProto(outcome.Changes),
	}), nil
}

func (s *Service) ScaleWorkload(ctx context.Context, req *connect.Request[pb.ScaleWorkloadRequest]) (*connect.Response[pb.ScaleWorkloadResponse], error) {
	principal, err := consoleK8sPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	target := req.Msg.GetTarget()
	outcome, err := s.k8sService().ScaleWorkload(ctx, principal, k8s.ScaleWorkloadInput{
		ClusterID:       target.GetClusterId(),
		Namespace:       target.GetNamespace(),
		Name:            target.GetName(),
		Kind:            req.Msg.GetKind(),
		ResourceVersion: target.GetResourceVersion(),
		Replicas:        req.Msg.GetReplicas(),
	})
	if err != nil {
		return nil, toK8sConnectError(err)
	}
	return connect.NewResponse(&pb.ScaleWorkloadResponse{
		Outcome: workloadOutcomeToProto(outcome),
		Changes: changesToProto(outcome.Changes),
	}), nil
}

func (s *Service) RestartWorkload(ctx context.Context, req *connect.Request[pb.RestartWorkloadRequest]) (*connect.Response[pb.RestartWorkloadResponse], error) {
	principal, err := consoleK8sPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	target := req.Msg.GetTarget()
	outcome, err := s.k8sService().RestartWorkload(ctx, principal, k8s.RestartWorkloadInput{
		ClusterID:       target.GetClusterId(),
		Namespace:       target.GetNamespace(),
		Name:            target.GetName(),
		Kind:            req.Msg.GetKind(),
		ResourceVersion: target.GetResourceVersion(),
	})
	if err != nil {
		return nil, toK8sConnectError(err)
	}
	return connect.NewResponse(&pb.RestartWorkloadResponse{
		Outcome: workloadOutcomeToProto(outcome),
		Changes: changesToProto(outcome.Changes),
	}), nil
}

func (s *Service) UpdateIngress(ctx context.Context, req *connect.Request[pb.UpdateIngressRequest]) (*connect.Response[pb.UpdateIngressResponse], error) {
	principal, err := consoleK8sPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	target := req.Msg.GetTarget()
	route := req.Msg.GetRoute()
	outcome, err := s.k8sService().UpdateIngress(ctx, principal, k8s.UpdateIngressInput{
		ClusterID:       target.GetClusterId(),
		Namespace:       target.GetNamespace(),
		Name:            target.GetName(),
		ResourceVersion: target.GetResourceVersion(),
		Rules:           ingressRulesFromProto(route.GetRules()),
		TLS:             ingressTLSFromProto(route.GetTls()),
	})
	if err != nil {
		return nil, toK8sConnectError(err)
	}
	return connect.NewResponse(&pb.UpdateIngressResponse{
		Outcome: ingressOutcomeToProto(outcome),
		Changes: changesToProto(outcome.Changes),
	}), nil
}

// workloadOutcomeToProto converts a workload write outcome.
func workloadOutcomeToProto(outcome k8s.WorkloadWriteOutcome) *pb.KubernetesWriteOutcome {
	out := &pb.KubernetesWriteOutcome{
		Accepted:           outcome.Accepted,
		ResourceVersion:    outcome.ResourceVersion,
		Generation:         outcome.Generation,
		ObservedGeneration: outcome.ObservedGeneration,
		Object:             resourceToProto(outcome.Object),
		Rollout: &pb.KubernetesRolloutStatus{
			DesiredReplicas:    outcome.Rollout.DesiredReplicas,
			UpdatedReplicas:    outcome.Rollout.UpdatedReplicas,
			ReadyReplicas:      outcome.Rollout.ReadyReplicas,
			AvailableReplicas:  outcome.Rollout.AvailableReplicas,
			Status:             outcome.Rollout.Status,
			Generation:         outcome.Rollout.Generation,
			ObservedGeneration: outcome.Rollout.ObservedGeneration,
		},
		// The contract is explicit: this API never claims traffic has switched.
		TrafficVerified: false,
		Note:            acceptedVersusObservedNote,
	}
	return out
}

// ingressOutcomeToProto converts an Ingress write outcome. It carries no rollout
// block because an Ingress has no replicas to roll.
func ingressOutcomeToProto(outcome k8s.IngressWriteOutcome) *pb.KubernetesWriteOutcome {
	return &pb.KubernetesWriteOutcome{
		Accepted:        outcome.Accepted,
		ResourceVersion: outcome.ResourceVersion,
		Generation:      outcome.Generation,
		Object:          resourceToProto(outcome.Object),
		TrafficVerified: false,
		Note:            acceptedVersusObservedNote,
	}
}

// acceptedVersusObservedNote states the distinction in the response itself, so a
// caller rendering it cannot drop the caveat.
const acceptedVersusObservedNote = "the API server accepted this change; the object fields show its current stored state. " +
	"A workload rollout may still be in progress and an ingress change does not mean request traffic has switched. " +
	"Verify traffic and rollout completion separately."

// changesToProto converts the change set.
func changesToProto(changes []k8s.FieldChange) []*pb.KubernetesFieldChange {
	if len(changes) == 0 {
		return nil
	}
	out := make([]*pb.KubernetesFieldChange, 0, len(changes))
	for _, change := range changes {
		out = append(out, &pb.KubernetesFieldChange{
			Field:  change.Field,
			Before: change.Before,
			After:  change.After,
		})
	}
	return out
}

// ingressRulesFromProto converts request rules to the domain type.
func ingressRulesFromProto(rules []*pb.KubernetesIngressRule) []k8s.IngressRule {
	if len(rules) == 0 {
		return nil
	}
	out := make([]k8s.IngressRule, 0, len(rules))
	for _, rule := range rules {
		paths := make([]k8s.IngressPath, 0, len(rule.GetPaths()))
		for _, path := range rule.GetPaths() {
			paths = append(paths, k8s.IngressPath{
				Path:     path.GetPath(),
				PathType: path.GetPathType(),
				Backend: k8s.IngressBackend{
					ServiceName:     path.GetBackend().GetServiceName(),
					ServicePort:     path.GetBackend().GetServicePort(),
					ServicePortName: path.GetBackend().GetServicePortName(),
				},
			})
		}
		out = append(out, k8s.IngressRule{Host: rule.GetHost(), Paths: paths})
	}
	return out
}

// ingressTLSFromProto converts request TLS blocks to the domain type.
func ingressTLSFromProto(blocks []*pb.KubernetesIngressTLS) []k8s.IngressTLS {
	if len(blocks) == 0 {
		return nil
	}
	out := make([]k8s.IngressTLS, 0, len(blocks))
	for _, block := range blocks {
		out = append(out, k8s.IngressTLS{
			Hosts:      block.GetHosts(),
			SecretName: block.GetSecretName(),
		})
	}
	return out
}
