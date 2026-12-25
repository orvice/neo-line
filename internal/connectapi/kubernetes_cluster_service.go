package connectapi

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"
	"github.com/orvice/neo-line/internal/k8s"
	"github.com/orvice/neo-line/internal/store"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
)

// KubernetesClusterService is the admin surface that manages cluster
// connections. Every method resolves its caller through the shared Principal and
// then requires the console admin role; the auth interceptor enforces the same
// rule before the handler runs, so a non-admin call is refused twice — once
// structurally, once defensively.
//
// The handlers only translate messages. Validation, verification, persistence,
// the registry refresh and the audit row all live in k8s.ClusterManager, so this
// surface and any future entrypoint cannot diverge on what a save means.

// clusterManager returns the manager, or a zero-value one whose methods all fail
// closed with ErrRegistryNotConfigured.
//
// A zero-value manager is used rather than returning a connect error here so the
// handler's error path is the same whether the surface is unwired or the caller
// is unauthorized: the domain service is the single place that decides.
func (s *Service) clusterManager() *k8s.ClusterManager {
	if s.kubernetesClusters != nil {
		return s.kubernetesClusters
	}
	return k8s.NewClusterManager(nil, nil, nil)
}

// ListKubernetesClusters returns every stored cluster, including disabled and
// unusable ones: this is the management view.
func (s *Service) ListKubernetesClusters(ctx context.Context, _ *connect.Request[pb.ListKubernetesClustersRequest]) (*connect.Response[pb.ListKubernetesClustersResponse], error) {
	principal, err := consoleAdminPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	views, err := s.clusterManager().ListClusters(ctx, principal)
	if err != nil {
		return nil, toKubernetesClusterConnectError(err)
	}
	out := &pb.ListKubernetesClustersResponse{Clusters: make([]*pb.KubernetesClusterConfig, 0, len(views))}
	for _, view := range views {
		out.Clusters = append(out.Clusters, clusterViewToProto(view))
	}
	return connect.NewResponse(out), nil
}

// GetKubernetesCluster returns one cluster's management view.
func (s *Service) GetKubernetesCluster(ctx context.Context, req *connect.Request[pb.GetKubernetesClusterRequest]) (*connect.Response[pb.GetKubernetesClusterResponse], error) {
	principal, err := consoleAdminPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	view, err := s.clusterManager().GetCluster(ctx, principal, req.Msg.GetClusterId())
	if err != nil {
		return nil, toKubernetesClusterConnectError(err)
	}
	return connect.NewResponse(&pb.GetKubernetesClusterResponse{Cluster: clusterViewToProto(view)}), nil
}

// CreateKubernetesCluster validates, verifies and stores a new cluster.
func (s *Service) CreateKubernetesCluster(ctx context.Context, req *connect.Request[pb.CreateKubernetesClusterRequest]) (*connect.Response[pb.CreateKubernetesClusterResponse], error) {
	principal, err := consoleAdminPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	input, err := clusterInputFromCreate(req.Msg)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	view, err := s.clusterManager().CreateCluster(ctx, principal, input)
	if err != nil {
		return nil, toKubernetesClusterConnectError(err)
	}
	return connect.NewResponse(&pb.CreateKubernetesClusterResponse{Cluster: clusterViewToProto(view)}), nil
}

// UpdateKubernetesCluster applies a metadata change, a rotation or both.
func (s *Service) UpdateKubernetesCluster(ctx context.Context, req *connect.Request[pb.UpdateKubernetesClusterRequest]) (*connect.Response[pb.UpdateKubernetesClusterResponse], error) {
	principal, err := consoleAdminPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	input, err := clusterInputFromUpdate(req.Msg)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	view, err := s.clusterManager().UpdateCluster(ctx, principal, req.Msg.GetClusterId(), input)
	if err != nil {
		return nil, toKubernetesClusterConnectError(err)
	}
	return connect.NewResponse(&pb.UpdateKubernetesClusterResponse{Cluster: clusterViewToProto(view)}), nil
}

// DeleteKubernetesCluster removes a cluster connection.
func (s *Service) DeleteKubernetesCluster(ctx context.Context, req *connect.Request[pb.DeleteKubernetesClusterRequest]) (*connect.Response[pb.DeleteKubernetesClusterResponse], error) {
	principal, err := consoleAdminPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.clusterManager().DeleteCluster(ctx, principal, req.Msg.GetClusterId()); err != nil {
		return nil, toKubernetesClusterConnectError(err)
	}
	return connect.NewResponse(&pb.DeleteKubernetesClusterResponse{}), nil
}

// TestKubernetesClusterConnection probes a draft, a saved cluster or an edit.
func (s *Service) TestKubernetesClusterConnection(ctx context.Context, req *connect.Request[pb.TestKubernetesClusterConnectionRequest]) (*connect.Response[pb.TestKubernetesClusterConnectionResponse], error) {
	principal, err := consoleAdminPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	input := clusterInputFromTest(req.Msg)
	result, err := s.clusterManager().TestConnection(ctx, principal, req.Msg.GetClusterId(), input)
	if err != nil {
		// A failed probe is a reportable result, not a transport failure: the
		// caller asked whether the cluster is reachable and the answer is "no,
		// and here is the controlled reason". Only a validation or authorization
		// failure is an RPC error.
		if errors.Is(err, k8s.ErrClusterVerificationFailed) || isClusterProbeFailure(err) {
			return connect.NewResponse(&pb.TestKubernetesClusterConnectionResponse{
				Reachable:    false,
				ServerHost:   result.Probe.ServerHost,
				ErrorSummary: k8s.SafeErrorText(err),
			}), nil
		}
		return nil, toKubernetesClusterConnectError(err)
	}
	return connect.NewResponse(testResultToProto(result)), nil
}

// ParseKubeconfigContexts returns the contexts a submitted kubeconfig offers.
func (s *Service) ParseKubeconfigContexts(ctx context.Context, req *connect.Request[pb.ParseKubeconfigContextsRequest]) (*connect.Response[pb.ParseKubeconfigContextsResponse], error) {
	principal, err := consoleAdminPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	// The parse is a pure function, but it is still gated on the admin role: a
	// context list describes a cluster's endpoint, which is management data.
	if err := principal.AuthorizeManagement(); err != nil {
		return nil, toKubernetesClusterConnectError(err)
	}
	contexts, err := k8s.ParseKubeconfigContexts(req.Msg.GetKubeconfig())
	if err != nil {
		return nil, toKubernetesClusterConnectError(err)
	}
	out := &pb.ParseKubeconfigContextsResponse{
		CurrentContext: contexts.CurrentContext,
		Contexts:       make([]*pb.KubeconfigContextSummary, 0, len(contexts.Names)),
	}
	for _, name := range contexts.Names {
		out.Contexts = append(out.Contexts, &pb.KubeconfigContextSummary{
			Name:       name,
			ServerHost: contexts.ServerHostFor(name),
		})
	}
	return connect.NewResponse(out), nil
}

// consoleAdminPrincipal builds the Principal for the calling console session.
//
// It is a distinct helper from consoleK8sPrincipal because the management surface
// requires a role the Kubernetes ladder does not: a k8s_operator is a legitimate
// caller for KubernetesService and must not reach this one.
func consoleAdminPrincipal(ctx context.Context) (k8s.Principal, error) {
	session, ok := sessionFromContext(ctx)
	if !ok {
		return k8s.Principal{}, connect.NewError(connect.CodeUnauthenticated, errors.New("missing bearer token"))
	}
	return k8s.ConsolePrincipal(session), nil
}

// isClusterProbeFailure reports whether err is a probe failure rather than a
// request or authorization failure.
//
// The distinction decides whether the caller gets a result describing an
// unreachable cluster or an RPC error: "the cluster is down" is an answer, while
// "your credential is malformed" is a bad request.
func isClusterProbeFailure(err error) bool {
	for _, sentinel := range []error{
		k8s.ErrClusterAPIUnauthorized,
		k8s.ErrClusterAPIForbidden,
		k8s.ErrClusterAPIUnavailable,
		k8s.ErrClusterAPIRejected,
	} {
		if errors.Is(err, sentinel) {
			return true
		}
	}
	return false
}

// clusterInputFromCreate converts a create request.
func clusterInputFromCreate(msg *pb.CreateKubernetesClusterRequest) (k8s.ClusterInput, error) {
	if msg == nil {
		return k8s.ClusterInput{}, errors.New("request is required")
	}
	if strings.TrimSpace(msg.GetId()) == "" {
		return k8s.ClusterInput{}, errors.New("id is required")
	}
	if strings.TrimSpace(msg.GetName()) == "" {
		return k8s.ClusterInput{}, errors.New("name is required")
	}
	if strings.TrimSpace(msg.GetAuthType()) == "" {
		return k8s.ClusterInput{}, errors.New("auth_type is required")
	}
	input := clusterInputFromConnection(msg.GetConnection())
	input.ID = strings.TrimSpace(msg.GetId())
	input.Name = strings.TrimSpace(msg.GetName())
	input.AuthType = strings.TrimSpace(msg.GetAuthType())
	input.Enabled = msg.GetEnabled()
	input.KubeconfigContext = strings.TrimSpace(msg.GetKubeconfigContext())
	return input, nil
}

// clusterInputFromUpdate converts an update request.
func clusterInputFromUpdate(msg *pb.UpdateKubernetesClusterRequest) (k8s.ClusterInput, error) {
	if msg == nil {
		return k8s.ClusterInput{}, errors.New("request is required")
	}
	if strings.TrimSpace(msg.GetClusterId()) == "" {
		return k8s.ClusterInput{}, errors.New("cluster_id is required")
	}
	if strings.TrimSpace(msg.GetAuthType()) == "" {
		return k8s.ClusterInput{}, errors.New("auth_type is required")
	}
	input := clusterInputFromConnection(msg.GetConnection())
	input.ID = strings.TrimSpace(msg.GetClusterId())
	input.Name = strings.TrimSpace(msg.GetName())
	input.AuthType = strings.TrimSpace(msg.GetAuthType())
	input.Enabled = msg.GetEnabled()
	input.KubeconfigContext = strings.TrimSpace(msg.GetKubeconfigContext())
	return input, nil
}

// clusterInputFromTest converts a test request.
//
// Unlike create and update it never rejects a missing field: a test may legitimately
// supply only the credential being rotated, with everything else falling back to
// the stored record.
func clusterInputFromTest(msg *pb.TestKubernetesClusterConnectionRequest) k8s.ClusterInput {
	if msg == nil {
		return k8s.ClusterInput{}
	}
	input := clusterInputFromConnection(msg.GetConnection())
	input.AuthType = strings.TrimSpace(msg.GetAuthType())
	input.KubeconfigContext = strings.TrimSpace(msg.GetKubeconfigContext())
	return input
}

// clusterInputFromConnection copies the credential fields.
//
// The api_server value becomes ServerHost, the spec's redacted endpoint field: it
// is validated and reduced to scheme://host by the connection builder, so an
// operator-supplied path or query never reaches a stored record.
//
// insecure_skip_tls_verify is copied as a pointer so its presence survives: nil
// means the caller did not mention it, which on an update keeps the stored
// setting. Coercing it to a bool here would lose exactly the distinction the
// proto's optional keyword exists to carry.
func clusterInputFromConnection(conn *pb.KubernetesClusterConnection) k8s.ClusterInput {
	if conn == nil {
		return k8s.ClusterInput{}
	}
	return k8s.ClusterInput{
		ServerHost:            strings.TrimSpace(conn.GetApiServer()),
		InsecureSkipTLSVerify: conn.InsecureSkipTlsVerify,
		Kubeconfig:            conn.GetKubeconfig(),
		CACert:                conn.GetCaCert(),
		BearerToken:           conn.GetBearerToken(),
		ClientCert:            conn.GetClientCert(),
		ClientKey:             conn.GetClientKey(),
	}
}

// clusterViewToProto renders the redacted management view.
//
// It copies fields one by one rather than reflecting over the struct, so a field
// added to the view cannot reach a response without a deliberate line here.
func clusterViewToProto(view k8s.ClusterManagementView) *pb.KubernetesClusterConfig {
	out := &pb.KubernetesClusterConfig{
		Id:                    view.ID,
		Name:                  view.Name,
		AuthType:              view.AuthType,
		Enabled:               view.Enabled,
		ServerHost:            view.ServerHost,
		KubeconfigContext:     view.KubeconfigContext,
		InsecureSkipTlsVerify: view.InsecureSkipTLSVerify,
		CaConfigured:          view.CAConfigured,
		CredentialConfigured:  view.CredentialConfigured,
		Available:             view.Available,
		StatusError:           view.StatusError,
	}
	if view.LastVerifiedAt != nil {
		out.LastVerifiedAt = timeToTS(*view.LastVerifiedAt)
	}
	if !view.CreatedAt.IsZero() {
		out.CreatedAt = timeToTS(view.CreatedAt)
	}
	if !view.UpdatedAt.IsZero() {
		out.UpdatedAt = timeToTS(view.UpdatedAt)
	}
	return out
}

// testResultToProto renders a successful probe.
func testResultToProto(result k8s.ClusterTestResult) *pb.TestKubernetesClusterConnectionResponse {
	out := &pb.TestKubernetesClusterConnectionResponse{
		Reachable:     result.Probe.Reachable,
		ServerVersion: result.Probe.ServerVersion,
		ServerHost:    result.Probe.ServerHost,
	}
	if result.Probe.Reason != nil {
		out.ErrorSummary = k8s.SafeErrorText(result.Probe.Reason)
	}
	if result.VerifiedAt != nil {
		out.VerifiedAt = timeToTS(*result.VerifiedAt)
	}
	return out
}

// toKubernetesClusterConnectError maps the management sentinels onto Connect codes.
//
// Every message is a constant or a controlled sentinel's own text: a management
// error can otherwise carry a submitted value, and this text goes straight to the
// client.
func toKubernetesClusterConnectError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, k8s.ErrPermissionDenied):
		return connect.NewError(connect.CodePermissionDenied, errors.New("admin role required"))
	case errors.Is(err, k8s.ErrClusterNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New("kubernetes cluster not found"))
	case errors.Is(err, store.ErrKubernetesClusterIDTaken):
		return connect.NewError(connect.CodeAlreadyExists, errors.New("kubernetes cluster id already exists"))
	case errors.Is(err, k8s.ErrClusterIDRequired),
		errors.Is(err, store.ErrKubernetesClusterIDRequired),
		errors.Is(err, store.ErrKubernetesClusterNameRequired),
		errors.Is(err, k8s.ErrClusterIDInvalid),
		errors.Is(err, k8s.ErrClusterIDReserved),
		errors.Is(err, k8s.ErrAuthTypeInvalid),
		errors.Is(err, k8s.ErrAuthTypeConflict),
		errors.Is(err, k8s.ErrKubeconfigInvalid),
		errors.Is(err, k8s.ErrContextNotFound),
		errors.Is(err, k8s.ErrCredentialUnavailable),
		errors.Is(err, k8s.ErrKubeconfigTooLarge),
		errors.Is(err, k8s.ErrKubeconfigUnsafe),
		errors.Is(err, k8s.ErrAPIServerInvalid),
		errors.Is(err, k8s.ErrTLSConfigConflict),
		errors.Is(err, k8s.ErrCACertInvalid),
		errors.Is(err, k8s.ErrClientCertInvalid),
		errors.Is(err, k8s.ErrClusterCredentialRequired):
		// These sentinels are constant text naming no value, so they are safe to
		// return as-is and far more useful to an operator than a generic message.
		return connect.NewError(connect.CodeInvalidArgument, errors.New(k8s.SafeErrorText(err)))
	case errors.Is(err, k8s.ErrClusterVerificationFailed),
		errors.Is(err, k8s.ErrClusterAPIUnauthorized),
		errors.Is(err, k8s.ErrClusterAPIForbidden),
		errors.Is(err, k8s.ErrClusterAPIUnavailable),
		errors.Is(err, k8s.ErrClusterAPIRejected):
		// A create or rotation whose probe failed. FailedPrecondition is the honest
		// code: the request is well-formed, but the cluster would not answer, so
		// nothing was stored.
		return connect.NewError(connect.CodeFailedPrecondition, errors.New(k8s.SafeErrorText(err)))
	case errors.Is(err, k8s.ErrRegistryNotConfigured):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("kubernetes is not configured"))
	default:
		return internalError(err)
	}
}
