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

func (s *Service) ListMcpTokens(ctx context.Context, _ *connect.Request[pb.ListMcpTokensRequest]) (*connect.Response[pb.ListMcpTokensResponse], error) {
	tokens, err := s.store.ListMcpTokens(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	out := &pb.ListMcpTokensResponse{}
	for _, t := range tokens {
		out.Tokens = append(out.Tokens, mcpTokenToProto(t))
	}
	return connect.NewResponse(out), nil
}

func (s *Service) CreateMcpToken(ctx context.Context, req *connect.Request[pb.CreateMcpTokenRequest]) (*connect.Response[pb.CreateMcpTokenResponse], error) {
	name := strings.TrimSpace(req.Msg.GetName())
	if name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name is required"))
	}

	// Validate the requested Kubernetes grant before the token exists, so a
	// rejected value never leaves a token behind at an unintended permission.
	permission, clusters, err := normalizeK8sGrant(req.Msg.GetK8SPermission(), req.Msg.GetAllowedClusters())
	if err != nil {
		return nil, err
	}

	token, plaintext, err := s.store.CreateMcpToken(ctx, name)
	if err != nil {
		return nil, toConnectError(err)
	}
	// A grant is applied as a second step because the create call predates this
	// field. If it fails the token is removed again rather than returned at
	// "none" while the operator believes it was granted access.
	if permission != "" {
		updated, err := s.store.UpdateMcpTokenK8sAccess(ctx, token.ID, permission, clusters)
		if err != nil {
			if delErr := s.store.DeleteMcpToken(ctx, token.ID); delErr != nil {
				// The token exists at "none": fail closed and say so.
				return nil, connect.NewError(connect.CodeInternal, errors.New("token created without kubernetes access and could not be rolled back"))
			}
			return nil, toConnectError(err)
		}
		token = updated
	}
	return connect.NewResponse(&pb.CreateMcpTokenResponse{
		Token:  mcpTokenToProto(token),
		Secret: plaintext,
	}), nil
}

func (s *Service) DeleteMcpToken(ctx context.Context, req *connect.Request[pb.DeleteMcpTokenRequest]) (*connect.Response[pb.DeleteMcpTokenResponse], error) {
	if err := s.store.DeleteMcpToken(ctx, req.Msg.GetTokenId()); err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.DeleteMcpTokenResponse{}), nil
}

// UpdateMcpTokenK8SAccess replaces a token's Kubernetes permission and cluster
// allowlist. It is admin-only through requiresAdmin (McpTokenService), so a
// Kubernetes viewer cannot widen its own access.
func (s *Service) UpdateMcpTokenK8SAccess(ctx context.Context, req *connect.Request[pb.UpdateMcpTokenK8SAccessRequest]) (*connect.Response[pb.UpdateMcpTokenK8SAccessResponse], error) {
	tokenID := strings.TrimSpace(req.Msg.GetTokenId())
	if tokenID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("token_id is required"))
	}
	permission, clusters, err := normalizeK8sGrantRequired(req.Msg.GetK8SPermission(), req.Msg.GetAllowedClusters())
	if err != nil {
		return nil, err
	}
	token, err := s.store.UpdateMcpTokenK8sAccess(ctx, tokenID, permission, clusters)
	if err != nil {
		return nil, k8sAccessUpdateError(err)
	}
	return connect.NewResponse(&pb.UpdateMcpTokenK8SAccessResponse{Token: mcpTokenToProto(token)}), nil
}

// normalizeK8sGrant validates an optional grant from a create request. An empty
// permission means "no grant": the token keeps the fail-closed default and the
// cluster list is ignored, because a cluster list without a permission grants
// nothing and storing it would be misleading.
func normalizeK8sGrant(rawPermission string, rawClusters []string) (string, []string, error) {
	permission := strings.TrimSpace(rawPermission)
	if permission == "" {
		return "", nil, nil
	}
	return normalizeK8sGrantRequired(permission, rawClusters)
}

// normalizeK8sGrantRequired validates a grant that must be present.
func normalizeK8sGrantRequired(rawPermission string, rawClusters []string) (string, []string, error) {
	permission, err := k8s.ParsePermission(rawPermission)
	if err != nil {
		return "", nil, connect.NewError(connect.CodeInvalidArgument, errors.New(`k8s_permission must be "none", "read" or "write"`))
	}
	clusters := normalizeGrantClusters(rawClusters)
	if permission != k8s.PermissionNone && len(clusters) == 0 {
		// A permission with no cluster is inert, and an operator reading the token
		// list would reasonably assume otherwise. Refuse rather than store it.
		return "", nil, connect.NewError(connect.CodeInvalidArgument, errors.New("allowed_clusters must name at least one cluster when k8s_permission is read or write"))
	}
	return string(permission), clusters, nil
}

// normalizeGrantClusters trims and de-duplicates the requested allowlist.
func normalizeGrantClusters(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, c := range raw {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	return out
}

// k8sAccessUpdateError converts a store validation error for the grant fields.
func k8sAccessUpdateError(err error) error {
	if errors.Is(err, store.ErrMcpTokenK8sPermissionInvalid) {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	return toConnectError(err)
}
