package connectapi

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/orvice/neo-line/internal/k8s"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
)

// KubernetesService serves the console's Kubernetes surface. Every method
// resolves its caller through the shared Principal, so the console and the MCP
// endpoint cannot disagree about who may reach which cluster.
//
// The domain service (k8s.Service) owns authorization, auditing and the
// credential boundary; these handlers only translate messages.
func (s *Service) ListClusters(ctx context.Context, _ *connect.Request[pb.ListClustersRequest]) (*connect.Response[pb.ListClustersResponse], error) {
	principal, err := consoleK8sPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	infos, err := s.k8sService().ListClusters(ctx, principal)
	if err != nil {
		return nil, toK8sConnectError(err)
	}
	out := &pb.ListClustersResponse{Clusters: make([]*pb.KubernetesCluster, 0, len(infos))}
	for _, info := range infos {
		out.Clusters = append(out.Clusters, &pb.KubernetesCluster{
			Id:         info.ID,
			Name:       info.Name,
			ServerHost: info.ServerHost,
		})
	}
	return connect.NewResponse(out), nil
}

// consoleK8sPrincipal builds the Principal for the calling console session.
//
// A missing session is Unauthenticated rather than PermissionDenied: the shared
// auth interceptor normally rejects that case first, and this path exists only so
// the handler is safe if it is ever mounted without it.
func consoleK8sPrincipal(ctx context.Context) (k8s.Principal, error) {
	session, ok := sessionFromContext(ctx)
	if !ok {
		return k8s.Principal{}, connect.NewError(connect.CodeUnauthenticated, errors.New("missing bearer token"))
	}
	return k8s.ConsolePrincipal(session), nil
}

// k8sService returns the Kubernetes domain service. A nil service (the feature is
// unconfigured) still answers: the domain service then fails closed with a
// precise sentinel instead of the handler panicking.
func (s *Service) k8sService() *k8s.Service {
	if s.kubernetes != nil {
		return s.kubernetes
	}
	return k8s.NewService(nil)
}

// toK8sConnectError maps the Kubernetes sentinels onto Connect codes.
//
// The mapping distinguishes "you may not" from "there is no such cluster" only
// where that leaks nothing: an unknown cluster and a forbidden one both answer
// PermissionDenied, so the API cannot be used to enumerate clusters a caller may
// not see.
func toK8sConnectError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, k8s.ErrClusterIDRequired),
		errors.Is(err, k8s.ErrNamespaceRequired),
		errors.Is(err, k8s.ErrNamespaceNotApplicable),
		errors.Is(err, k8s.ErrPermissionInvalid),
		errors.Is(err, k8s.ErrKindUnsupported),
		errors.Is(err, k8s.ErrContainerNotFound),
		errors.Is(err, k8s.ErrWriteKindUnsupported),
		errors.Is(err, k8s.ErrResourceVersionRequired),
		errors.Is(err, k8s.ErrContainerNotInWorkload),
		errors.Is(err, k8s.ErrReplicasInvalid),
		errors.Is(err, k8s.ErrScaleDaemonSet),
		errors.Is(err, k8s.ErrIngressRouteInvalid),
		errors.Is(err, k8s.ErrWriteFieldUnchanged):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, k8s.ErrResourceVersionConflict):
		// Aborted is the canonical code for "a concurrency precondition failed".
		// The message names the object's current version so a caller can re-read
		// and retry deliberately; nothing is retried automatically.
		return connect.NewError(connect.CodeAborted, err)
	case errors.Is(err, k8s.ErrResourceNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, k8s.ErrPodLogsUnavailable):
		// The message explains why a log could not be read (no previous run, the
		// container is waiting) and carries no credential, so it is more useful
		// than a generic failure.
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, k8s.ErrPermissionDenied),
		errors.Is(err, k8s.ErrClusterUnknown),
		errors.Is(err, k8s.ErrClusterDisabled):
		return connect.NewError(connect.CodePermissionDenied, errors.New("kubernetes cluster access denied"))
	case errors.Is(err, k8s.ErrClusterAPIUnauthorized):
		// The cluster refused the deployment's credential. Unauthenticated is the
		// honest code: the caller's own session is fine, but the operation cannot
		// proceed until an operator fixes the kubeconfig. The message is a constant,
		// so nothing from the upstream error reaches the client.
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("kubernetes cluster rejected the configured credential"))
	case errors.Is(err, k8s.ErrClusterAPIForbidden):
		// The credential is valid but the cluster's RBAC forbids the operation.
		// This is a deployment-permission problem, not the caller's, so it is a
		// precondition failure rather than PermissionDenied — which would wrongly
		// suggest the caller could be granted access.
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("kubernetes cluster denied this operation for the configured credential"))
	case errors.Is(err, k8s.ErrClusterAPIUnavailable):
		return connect.NewError(connect.CodeUnavailable, errors.New("kubernetes cluster is unavailable"))
	case errors.Is(err, k8s.ErrClusterAPIRejected):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("kubernetes cluster rejected the request"))
	case errors.Is(err, k8s.ErrRegistryNotConfigured):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("kubernetes is not configured"))
	case errors.Is(err, k8s.ErrKubeconfigUnavailable),
		errors.Is(err, k8s.ErrKubeconfigInvalid),
		errors.Is(err, k8s.ErrContextNotFound),
		errors.Is(err, k8s.ErrCredentialUnavailable):
		// The sentinel text names no path and no credential, so it is safe to
		// return as-is and is more useful to an operator than a generic message.
		return connect.NewError(connect.CodeFailedPrecondition, err)
	default:
		return internalError(err)
	}
}
