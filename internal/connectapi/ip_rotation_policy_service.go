package connectapi

import (
	"context"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/iprotation/policy/automation"
	"github.com/orvice/neo-line/internal/store"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
)

// ipRotationPolicyAdminService is the Admin API surface of the automation
// policy: policy configuration, the explicit auto-authorization, the global and
// per-Server pause, human approval decisions and the redacted decision audit.
//
// Two boundaries are structural rather than conventional:
//
//   - Every method here requires an authenticated human session with the
//     permission mapped in ipRotationPolicyRequiredPermission; nothing is
//     reachable anonymously, and a token cannot stand in for a human because the
//     grantor/approver identity is the session's email.
//   - No method sends a provider request. Approving delegates to
//     automation.ApprovalService, which re-checks every guard and then submits
//     through the same executor entry point a manual rotation uses, so the
//     automation surface cannot grow a second, unguarded dispatch path.
type ipRotationPolicyAdminService struct {
	// store is the policy persistence. It is the narrow interface, not
	// store.Store, so the write methods this file must not call are not even in
	// scope.
	store store.IPRotationPolicyStore
	// approvals owns the whole "re-check every guard, consume the approval,
	// submit, compensate on failure" sequence. The handler only authenticates and
	// delegates.
	approvals *automation.ApprovalService
	// engine previews what a policy would do for one recorded event. It is the
	// same engine the background consumer runs, so a preview and a live pass can
	// never disagree.
	engine *automation.Engine
	// alerts reads the recorded alert event a preview names, so the preview can
	// refuse an event that does not belong to the Server it was asked about.
	alerts automation.AlertReader
	// operations reads the rotation config revision a grant's derived state is
	// computed against, and the operation an approval submitted.
	operations IPRotationPolicyOperations
	// clock is the shared clock used for derived auto-authorization states so the
	// API and the engine agree on "expired".
	clock func() time.Time
}

// IPRotationPolicyOperations is the read-only slice of the rotation store the
// policy surface needs. It is separate from the policy store because it belongs
// to a different aggregate: the policy API only ever reads the rotation config
// revision and an operation it already created, and never writes either.
type IPRotationPolicyOperations interface {
	GetIPRotationConfig(ctx context.Context, serverID string) (store.IPRotationConfig, error)
	GetIPRotationOperation(ctx context.Context, serverID, id string) (store.IPRotationOperation, error)
}

// ipRotationPolicy returns the policy surface, or a precise failed_precondition
// when this deployment has it switched off.
//
// A switched-off deployment must not answer with an empty policy list: that
// would read as "automation is configured and disabled", which is a materially
// different claim from "automation is not available here".
func (s *Service) ipRotationPolicy() (*ipRotationPolicyAdminService, error) {
	if s.ipRotationPolicySvc == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("ip rotation automation policy is not available in this deployment"))
	}
	return s.ipRotationPolicySvc, nil
}

// --- policy configuration ---

func (s *Service) GetIPRotationPolicy(ctx context.Context, req *connect.Request[pb.GetIPRotationPolicyRequest]) (*connect.Response[pb.GetIPRotationPolicyResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.getIPRotationPolicy(ctx, req)
}

func (s *Service) ListIPRotationPolicies(ctx context.Context, req *connect.Request[pb.ListIPRotationPoliciesRequest]) (*connect.Response[pb.ListIPRotationPoliciesResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.listIPRotationPolicies(ctx, req)
}

func (s *Service) UpsertIPRotationPolicy(ctx context.Context, req *connect.Request[pb.UpsertIPRotationPolicyRequest]) (*connect.Response[pb.UpsertIPRotationPolicyResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.upsertIPRotationPolicy(ctx, req)
}

func (s *Service) DeleteIPRotationPolicy(ctx context.Context, req *connect.Request[pb.DeleteIPRotationPolicyRequest]) (*connect.Response[pb.DeleteIPRotationPolicyResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.deleteIPRotationPolicy(ctx, req)
}

func (s *Service) PauseIPRotationPolicy(ctx context.Context, req *connect.Request[pb.PauseIPRotationPolicyRequest]) (*connect.Response[pb.PauseIPRotationPolicyResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.pauseIPRotationPolicy(ctx, req)
}

// --- global pause ---

func (s *Service) GetIPRotationGlobalPause(ctx context.Context, req *connect.Request[pb.GetIPRotationGlobalPauseRequest]) (*connect.Response[pb.GetIPRotationGlobalPauseResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.getIPRotationGlobalPause(ctx, req)
}

func (s *Service) SetIPRotationGlobalPause(ctx context.Context, req *connect.Request[pb.SetIPRotationGlobalPauseRequest]) (*connect.Response[pb.SetIPRotationGlobalPauseResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.setIPRotationGlobalPause(ctx, req)
}

// --- explicit auto-authorization ---

func (s *Service) GrantIPRotationAutoAuthorization(ctx context.Context, req *connect.Request[pb.GrantIPRotationAutoAuthorizationRequest]) (*connect.Response[pb.GrantIPRotationAutoAuthorizationResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.grantIPRotationAutoAuthorization(ctx, req)
}

func (s *Service) RevokeIPRotationAutoAuthorization(ctx context.Context, req *connect.Request[pb.RevokeIPRotationAutoAuthorizationRequest]) (*connect.Response[pb.RevokeIPRotationAutoAuthorizationResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.revokeIPRotationAutoAuthorization(ctx, req)
}

func (s *Service) GetIPRotationAutoAuthorization(ctx context.Context, req *connect.Request[pb.GetIPRotationAutoAuthorizationRequest]) (*connect.Response[pb.GetIPRotationAutoAuthorizationResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.getIPRotationAutoAuthorization(ctx, req)
}

// --- approvals ---

func (s *Service) ListIPRotationApprovals(ctx context.Context, req *connect.Request[pb.ListIPRotationApprovalsRequest]) (*connect.Response[pb.ListIPRotationApprovalsResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.listIPRotationApprovals(ctx, req)
}

func (s *Service) GetIPRotationApproval(ctx context.Context, req *connect.Request[pb.GetIPRotationApprovalRequest]) (*connect.Response[pb.GetIPRotationApprovalResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.getIPRotationApproval(ctx, req)
}

func (s *Service) ApproveIPRotationApproval(ctx context.Context, req *connect.Request[pb.ApproveIPRotationApprovalRequest]) (*connect.Response[pb.ApproveIPRotationApprovalResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.approveIPRotationApproval(ctx, req)
}

func (s *Service) RejectIPRotationApproval(ctx context.Context, req *connect.Request[pb.RejectIPRotationApprovalRequest]) (*connect.Response[pb.RejectIPRotationApprovalResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.rejectIPRotationApproval(ctx, req)
}

// --- preview and audit ---

func (s *Service) DryRunIPRotationPolicy(ctx context.Context, req *connect.Request[pb.DryRunIPRotationPolicyRequest]) (*connect.Response[pb.DryRunIPRotationPolicyResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.dryRunIPRotationPolicy(ctx, req)
}

func (s *Service) ListIPRotationPolicyDecisions(ctx context.Context, req *connect.Request[pb.ListIPRotationPolicyDecisionsRequest]) (*connect.Response[pb.ListIPRotationPolicyDecisionsResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.listIPRotationPolicyDecisions(ctx, req)
}

func (s *Service) GetIPRotationPolicyDecision(ctx context.Context, req *connect.Request[pb.GetIPRotationPolicyDecisionRequest]) (*connect.Response[pb.GetIPRotationPolicyDecisionResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.getIPRotationPolicyDecision(ctx, req)
}

func (s *Service) ListIPRotationPolicyEpisodes(ctx context.Context, req *connect.Request[pb.ListIPRotationPolicyEpisodesRequest]) (*connect.Response[pb.ListIPRotationPolicyEpisodesResponse], error) {
	svc, err := s.ipRotationPolicy()
	if err != nil {
		return nil, err
	}
	return svc.listIPRotationPolicyEpisodes(ctx, req)
}

// --- implementations ---

func (a *ipRotationPolicyAdminService) now() time.Time {
	if a.clock == nil {
		return time.Now().UTC()
	}
	return a.clock().UTC()
}

func (a *ipRotationPolicyAdminService) getIPRotationPolicy(ctx context.Context, req *connect.Request[pb.GetIPRotationPolicyRequest]) (*connect.Response[pb.GetIPRotationPolicyResponse], error) {
	serverID := strings.TrimSpace(req.Msg.GetServerId())
	if serverID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id is required"))
	}
	p, err := a.store.GetIPRotationPolicy(ctx, serverID)
	if err != nil {
		if errors.Is(err, store.ErrIPRotationPolicyNotFound) {
			// No policy document is a valid state and means DISABLED. Returning it
			// as unset rather than as an error lets a client render "not
			// configured" without guessing from an error code.
			return connect.NewResponse(&pb.GetIPRotationPolicyResponse{}), nil
		}
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.GetIPRotationPolicyResponse{Policy: ipRotationPolicyToProto(p, a.now())}), nil
}

func (a *ipRotationPolicyAdminService) listIPRotationPolicies(ctx context.Context, req *connect.Request[pb.ListIPRotationPoliciesRequest]) (*connect.Response[pb.ListIPRotationPoliciesResponse], error) {
	items, next, err := a.store.ListIPRotationPolicies(ctx, pageLimit(req.Msg.GetPageSize()), req.Msg.GetPageToken())
	if err != nil {
		return nil, toConnectError(err)
	}
	out := &pb.ListIPRotationPoliciesResponse{NextPageToken: next}
	now := a.now()
	for _, p := range items {
		out.Policies = append(out.Policies, ipRotationPolicyToProto(p, now))
	}
	return connect.NewResponse(out), nil
}

func (a *ipRotationPolicyAdminService) upsertIPRotationPolicy(ctx context.Context, req *connect.Request[pb.UpsertIPRotationPolicyRequest]) (*connect.Response[pb.UpsertIPRotationPolicyResponse], error) {
	if req.Msg.GetPolicy() == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("policy is required"))
	}
	p, expectedRevision, err := ipRotationPolicyFromProto(req.Msg.GetPolicy())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	// Pause attribution is server-owned.
	//
	// A pause is an auditable human act, so "who paused it" must come from the
	// authenticated session, never from the request body. Otherwise any holder of
	// `configure` could record a pause against someone else's name, and the audit
	// trail would name the wrong person. PauseIPRotationPolicy already binds the
	// session; this closes the same hole on the general upsert path, which can also
	// set paused.
	//
	// A routine update of an already-paused policy keeps the original attribution
	// unless the caller explicitly pauses it again, so editing an unrelated field
	// does not rewrite who paused it.
	if p.Paused {
		session, ok := sessionFromContext(ctx)
		if !ok {
			return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("missing session"))
		}
		existing, gerr := a.store.GetIPRotationPolicy(ctx, p.ServerID)
		alreadyPaused := gerr == nil && existing.Paused
		switch {
		case alreadyPaused:
			// Keep the original attribution and instant: this update did not cause the
			// pause.
			p.PausedBy = existing.PausedBy
			p.PausedAt = existing.PausedAt
			if strings.TrimSpace(p.PauseReason) == "" {
				p.PauseReason = existing.PauseReason
			}
		default:
			// A fresh pause: attribute it to the authenticated caller.
			p.PausedBy = session.Email
		}
	}
	saved, err := a.store.UpsertIPRotationPolicy(ctx, p, expectedRevision)
	if err != nil {
		return nil, ipRotationPolicyError(err)
	}
	return connect.NewResponse(&pb.UpsertIPRotationPolicyResponse{Policy: ipRotationPolicyToProto(saved, a.now())}), nil
}

func (a *ipRotationPolicyAdminService) deleteIPRotationPolicy(ctx context.Context, req *connect.Request[pb.DeleteIPRotationPolicyRequest]) (*connect.Response[pb.DeleteIPRotationPolicyResponse], error) {
	serverID := strings.TrimSpace(req.Msg.GetServerId())
	if serverID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id is required"))
	}
	if err := a.store.DeleteIPRotationPolicy(ctx, serverID); err != nil {
		return nil, ipRotationPolicyError(err)
	}
	return connect.NewResponse(&pb.DeleteIPRotationPolicyResponse{}), nil
}

func (a *ipRotationPolicyAdminService) pauseIPRotationPolicy(ctx context.Context, req *connect.Request[pb.PauseIPRotationPolicyRequest]) (*connect.Response[pb.PauseIPRotationPolicyResponse], error) {
	serverID := strings.TrimSpace(req.Msg.GetServerId())
	if serverID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id is required"))
	}
	session, ok := sessionFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("missing session"))
	}
	saved, err := a.store.SetIPRotationPolicyPaused(ctx, serverID, req.Msg.GetPaused(), session.Email, req.Msg.GetReason())
	if err != nil {
		return nil, ipRotationPolicyError(err)
	}
	return connect.NewResponse(&pb.PauseIPRotationPolicyResponse{Policy: ipRotationPolicyToProto(saved, a.now())}), nil
}

func (a *ipRotationPolicyAdminService) getIPRotationGlobalPause(ctx context.Context, _ *connect.Request[pb.GetIPRotationGlobalPauseRequest]) (*connect.Response[pb.GetIPRotationGlobalPauseResponse], error) {
	pause, err := a.store.GetIPRotationGlobalPause(ctx)
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.GetIPRotationGlobalPauseResponse{Pause: ipRotationGlobalPauseToProto(pause)}), nil
}

func (a *ipRotationPolicyAdminService) setIPRotationGlobalPause(ctx context.Context, req *connect.Request[pb.SetIPRotationGlobalPauseRequest]) (*connect.Response[pb.SetIPRotationGlobalPauseResponse], error) {
	session, ok := sessionFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("missing session"))
	}
	pause, err := a.store.SetIPRotationGlobalPause(ctx, req.Msg.GetPaused(), session.Email, req.Msg.GetReason(), req.Msg.GetExpectedRevision())
	if err != nil {
		return nil, ipRotationPolicyError(err)
	}
	return connect.NewResponse(&pb.SetIPRotationGlobalPauseResponse{Pause: ipRotationGlobalPauseToProto(pause)}), nil
}

func (a *ipRotationPolicyAdminService) grantIPRotationAutoAuthorization(ctx context.Context, req *connect.Request[pb.GrantIPRotationAutoAuthorizationRequest]) (*connect.Response[pb.GrantIPRotationAutoAuthorizationResponse], error) {
	serverID := strings.TrimSpace(req.Msg.GetServerId())
	if serverID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id is required"))
	}
	session, ok := sessionFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("missing session"))
	}
	expiresAt := tsToTimePtr(req.Msg.GetExpiresAt())
	grant, err := a.store.GrantIPRotationAutoAuthorization(ctx, serverID, session.Email, expiresAt, req.Msg.GetReason())
	if err != nil {
		return nil, ipRotationPolicyError(err)
	}
	return connect.NewResponse(&pb.GrantIPRotationAutoAuthorizationResponse{
		Authorization: a.autoAuthorizationToProto(ctx, grant),
	}), nil
}

func (a *ipRotationPolicyAdminService) revokeIPRotationAutoAuthorization(ctx context.Context, req *connect.Request[pb.RevokeIPRotationAutoAuthorizationRequest]) (*connect.Response[pb.RevokeIPRotationAutoAuthorizationResponse], error) {
	serverID := strings.TrimSpace(req.Msg.GetServerId())
	if serverID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id is required"))
	}
	session, ok := sessionFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("missing session"))
	}
	grant, err := a.store.RevokeIPRotationAutoAuthorization(ctx, serverID, session.Email, req.Msg.GetReason())
	if err != nil {
		return nil, ipRotationPolicyError(err)
	}
	return connect.NewResponse(&pb.RevokeIPRotationAutoAuthorizationResponse{
		Authorization: a.autoAuthorizationToProto(ctx, grant),
	}), nil
}

func (a *ipRotationPolicyAdminService) getIPRotationAutoAuthorization(ctx context.Context, req *connect.Request[pb.GetIPRotationAutoAuthorizationRequest]) (*connect.Response[pb.GetIPRotationAutoAuthorizationResponse], error) {
	serverID := strings.TrimSpace(req.Msg.GetServerId())
	if serverID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id is required"))
	}
	grant, err := a.store.GetIPRotationAutoAuthorization(ctx, serverID)
	if err != nil {
		if errors.Is(err, store.ErrIPRotationAutoAuthNotFound) {
			// Never granted is a valid state; unset means "no grant".
			return connect.NewResponse(&pb.GetIPRotationAutoAuthorizationResponse{}), nil
		}
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.GetIPRotationAutoAuthorizationResponse{
		Authorization: a.autoAuthorizationToProto(ctx, grant),
	}), nil
}

func (a *ipRotationPolicyAdminService) listIPRotationApprovals(ctx context.Context, req *connect.Request[pb.ListIPRotationApprovalsRequest]) (*connect.Response[pb.ListIPRotationApprovalsResponse], error) {
	filter := store.IPRotationApprovalFilter{
		ServerID: strings.TrimSpace(req.Msg.GetServerId()),
		Status:   policy.ApprovalStatusFromProto(req.Msg.GetStatus()),
	}
	if req.Msg.GetStatus() != pb.IPRotationApprovalStatus_IP_ROTATION_APPROVAL_STATUS_UNSPECIFIED && filter.Status == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("unknown approval status"))
	}
	items, next, err := a.store.ListIPRotationApprovals(ctx, filter, pageLimit(req.Msg.GetPageSize()), req.Msg.GetPageToken())
	if err != nil {
		return nil, toConnectError(err)
	}
	out := &pb.ListIPRotationApprovalsResponse{NextPageToken: next}
	now := a.now()
	for _, approval := range items {
		out.Approvals = append(out.Approvals, ipRotationApprovalToProto(approval, now))
	}
	return connect.NewResponse(out), nil
}

func (a *ipRotationPolicyAdminService) getIPRotationApproval(ctx context.Context, req *connect.Request[pb.GetIPRotationApprovalRequest]) (*connect.Response[pb.GetIPRotationApprovalResponse], error) {
	id := strings.TrimSpace(req.Msg.GetId())
	if id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("id is required"))
	}
	approval, err := a.store.GetIPRotationApproval(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrIPRotationApprovalNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("approval not found"))
		}
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.GetIPRotationApprovalResponse{
		Approval: ipRotationApprovalToProto(approval, a.now()),
	}), nil
}

func (a *ipRotationPolicyAdminService) approveIPRotationApproval(ctx context.Context, req *connect.Request[pb.ApproveIPRotationApprovalRequest]) (*connect.Response[pb.ApproveIPRotationApprovalResponse], error) {
	id := strings.TrimSpace(req.Msg.GetId())
	if id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("id is required"))
	}
	session, ok := sessionFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("missing session"))
	}
	if a.approvals == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("ip rotation automation policy is not available in this deployment"))
	}
	// Validate the asserted address here rather than letting the domain layer
	// return a bare error: a caller who typed the wrong address needs
	// invalid_argument, not internal. The domain layer still re-checks the match,
	// so this is a message-quality improvement, not the safety boundary.
	if raw := strings.TrimSpace(req.Msg.GetExpectedCurrentIp()); raw != "" {
		canonical, err := iprotation.CanonicalIPv4(raw)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("expected_current_ip must be a valid IPv4 address"))
		}
		approval, err := a.store.GetIPRotationApproval(ctx, id)
		if err != nil {
			return nil, ipRotationApprovalError(err)
		}
		if canonical != approval.ExpectedCurrentIP {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				errors.New("expected_current_ip does not match the address frozen on the approval request"))
		}
	}
	res, err := a.approvals.Approve(ctx, automation.ApproveRequest{
		ApprovalID: id,
		Actor:      session.Email,
		ExpectedIP: req.Msg.GetExpectedCurrentIp(),
		Reason:     req.Msg.GetReason(),
	})
	if err != nil {
		return nil, ipRotationApprovalError(err)
	}
	out := &pb.ApproveIPRotationApprovalResponse{
		Approval: ipRotationApprovalToProto(res.Approval, a.now()),
	}
	if res.Operation.ID != "" {
		op, oerr := a.operationProto(ctx, res.Approval.ServerID, res.Operation.ID)
		if oerr != nil {
			return nil, oerr
		}
		out.Operation = op
	}
	if res.Decision.ID != "" {
		out.Decision = ipRotationPolicyDecisionToProto(res.Decision)
	}
	return connect.NewResponse(out), nil
}

func (a *ipRotationPolicyAdminService) rejectIPRotationApproval(ctx context.Context, req *connect.Request[pb.RejectIPRotationApprovalRequest]) (*connect.Response[pb.RejectIPRotationApprovalResponse], error) {
	id := strings.TrimSpace(req.Msg.GetId())
	if id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("id is required"))
	}
	session, ok := sessionFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("missing session"))
	}
	if a.approvals == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("ip rotation automation policy is not available in this deployment"))
	}
	approval, err := a.approvals.Reject(ctx, id, session.Email, req.Msg.GetReason())
	if err != nil {
		return nil, ipRotationApprovalError(err)
	}
	return connect.NewResponse(&pb.RejectIPRotationApprovalResponse{
		Approval: ipRotationApprovalToProto(approval, a.now()),
	}), nil
}

// dryRunIPRotationPolicy previews one recorded event. It writes nothing, sends
// nothing and cannot be used to make anything happen: the same pipeline the
// consumer runs is executed read-only.
func (a *ipRotationPolicyAdminService) dryRunIPRotationPolicy(ctx context.Context, req *connect.Request[pb.DryRunIPRotationPolicyRequest]) (*connect.Response[pb.DryRunIPRotationPolicyResponse], error) {
	eventID := strings.TrimSpace(req.Msg.GetEventId())
	if eventID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("event_id is required"))
	}
	if a.engine == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("ip rotation automation policy is not available in this deployment"))
	}
	// server_id is accepted for client symmetry with the rest of the surface, but
	// the event itself is the authority on which Server it belongs to: previewing
	// "this event against that Server" would let a caller probe a policy with an
	// alert it never matched.
	if want := strings.TrimSpace(req.Msg.GetServerId()); want != "" {
		if a.alerts == nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				errors.New("ip rotation automation policy is not available in this deployment"))
		}
		event, err := a.alerts.GetAlertEvent(ctx, eventID)
		if err != nil {
			return nil, ipRotationPolicyError(err)
		}
		if event.ServerID != want {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				errors.New("the event does not belong to the requested server"))
		}
	}
	decision, err := a.engine.DryRun(ctx, eventID)
	if err != nil {
		return nil, ipRotationPolicyError(err)
	}
	return connect.NewResponse(&pb.DryRunIPRotationPolicyResponse{
		Decision: ipRotationPolicyDecisionToProto(decision),
	}), nil
}

func (a *ipRotationPolicyAdminService) listIPRotationPolicyDecisions(ctx context.Context, req *connect.Request[pb.ListIPRotationPolicyDecisionsRequest]) (*connect.Response[pb.ListIPRotationPolicyDecisionsResponse], error) {
	items, next, err := a.store.ListIPRotationPolicyDecisions(ctx,
		strings.TrimSpace(req.Msg.GetServerId()), strings.TrimSpace(req.Msg.GetEpisodeId()),
		pageLimit(req.Msg.GetPageSize()), req.Msg.GetPageToken())
	if err != nil {
		return nil, toConnectError(err)
	}
	out := &pb.ListIPRotationPolicyDecisionsResponse{NextPageToken: next}
	for _, d := range items {
		out.Decisions = append(out.Decisions, ipRotationPolicyDecisionToProto(d))
	}
	return connect.NewResponse(out), nil
}

func (a *ipRotationPolicyAdminService) getIPRotationPolicyDecision(ctx context.Context, req *connect.Request[pb.GetIPRotationPolicyDecisionRequest]) (*connect.Response[pb.GetIPRotationPolicyDecisionResponse], error) {
	id := strings.TrimSpace(req.Msg.GetId())
	if id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("id is required"))
	}
	d, err := a.store.GetIPRotationPolicyDecision(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrIPRotationDecisionNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("decision not found"))
		}
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.GetIPRotationPolicyDecisionResponse{
		Decision: ipRotationPolicyDecisionToProto(d),
	}), nil
}

func (a *ipRotationPolicyAdminService) listIPRotationPolicyEpisodes(ctx context.Context, req *connect.Request[pb.ListIPRotationPolicyEpisodesRequest]) (*connect.Response[pb.ListIPRotationPolicyEpisodesResponse], error) {
	items, next, err := a.store.ListIPRotationPolicyEpisodes(ctx,
		strings.TrimSpace(req.Msg.GetServerId()), pageLimit(req.Msg.GetPageSize()), req.Msg.GetPageToken())
	if err != nil {
		return nil, toConnectError(err)
	}
	out := &pb.ListIPRotationPolicyEpisodesResponse{NextPageToken: next}
	for _, c := range items {
		out.Claims = append(out.Claims, ipRotationPolicyEpisodeClaimToProto(c))
	}
	return connect.NewResponse(out), nil
}

// operationProto reads the operation an approval submitted, so the response
// carries the accepted attempt rather than only its id. A failure to read it is
// not an approval failure: the approval and the operation already exist, so the
// caller gets the approval and can poll the operation separately.
func (a *ipRotationPolicyAdminService) operationProto(ctx context.Context, serverID, operationID string) (*pb.IPRotationOperation, error) {
	op, err := a.operations.GetIPRotationOperation(ctx, serverID, operationID)
	if err != nil {
		return nil, toConnectError(err)
	}
	return ipRotationOperationToProto(op), nil
}

// autoAuthorizationToProto reports the grant with its derived state against the
// live config revision, so a revoked, expired or revision-mismatched grant is
// visibly inactive rather than silently "present".
func (a *ipRotationPolicyAdminService) autoAuthorizationToProto(ctx context.Context, grant policy.AutoAuthorization) *pb.IPRotationAutoAuthorization {
	var configRevision uint64
	if cfg, err := a.operations.GetIPRotationConfig(ctx, grant.ServerID); err == nil {
		configRevision = cfg.Revision
	}
	now := a.now()
	out := &pb.IPRotationAutoAuthorization{
		ServerId:            grant.ServerID,
		GrantedBy:           grant.GrantedBy,
		GrantedAt:           timeToTS(grant.GrantedAt),
		ExpiresAt:           timeToTSPtr(grant.ExpiresAt),
		RevokedAt:           timeToTSPtr(grant.RevokedAt),
		RevokedBy:           grant.RevokedBy,
		RevokeReason:        grant.RevokeReason,
		BoundConfigRevision: grant.BoundConfigRevision,
		Reason:              grant.Reason,
		State:               grant.State(configRevision, now).Proto(),
		Revision:            grant.Revision,
	}
	return out
}

// --- conversions ---

func ipRotationPolicyToProto(p policy.Policy, now time.Time) *pb.IPRotationPolicy {
	out := &pb.IPRotationPolicy{
		ServerId:                p.ServerID,
		Mode:                    p.Mode.Proto(),
		MaxEventAgeSeconds:      p.MaxEventAgeSeconds,
		ApprovalTtlSeconds:      p.ApprovalTTLSeconds,
		NotifyGroupIds:          append([]string(nil), p.NotifyGroupIDs...),
		RequireIpTrackerHealthy: p.RequireIPTrackerHealthy,
		Paused:                  p.Paused,
		PausedBy:                p.PausedBy,
		PausedAt:                timeToTSPtr(p.PausedAt),
		PauseReason:             p.PauseReason,
		Revision:                p.Revision,
		CreatedAt:               timeToTS(p.CreatedAt),
		UpdatedAt:               timeToTS(p.UpdatedAt),
		Actionable:              p.Actionable(),
	}
	if !p.Match.Empty() {
		out.Match = &pb.IPRotationPolicyMatchRules{
			AlertNames:  append([]string(nil), p.Match.AlertNames...),
			RuleUids:    append([]string(nil), p.Match.RuleUIDs...),
			MatchLabels: copyStringMap(p.Match.MatchLabels),
		}
	}
	return out
}

// ipRotationPolicyFromProto validates and converts a policy write. Output-only
// fields (created_at, updated_at, actionable) are ignored, so a client cannot
// claim a policy acted when it did not.
func ipRotationPolicyFromProto(msg *pb.IPRotationPolicy) (policy.Policy, uint64, error) {
	serverID := strings.TrimSpace(msg.GetServerId())
	if serverID == "" {
		return policy.Policy{}, 0, errors.New("policy.server_id is required")
	}
	mode := policy.ModeFromProto(msg.GetMode())
	if mode == "" {
		return policy.Policy{}, 0, errors.New("policy.mode is required")
	}
	p := policy.Policy{
		ServerID:                serverID,
		Mode:                    mode,
		MaxEventAgeSeconds:      msg.GetMaxEventAgeSeconds(),
		ApprovalTTLSeconds:      msg.GetApprovalTtlSeconds(),
		NotifyGroupIDs:          append([]string(nil), msg.GetNotifyGroupIds()...),
		RequireIPTrackerHealthy: msg.GetRequireIpTrackerHealthy(),
		Paused:                  msg.GetPaused(),
		PausedBy:                msg.GetPausedBy(),
		PauseReason:             msg.GetPauseReason(),
	}
	if match := msg.GetMatch(); match != nil {
		p.Match = policy.MatchRules{
			AlertNames:  append([]string(nil), match.GetAlertNames()...),
			RuleUIDs:    append([]string(nil), match.GetRuleUids()...),
			MatchLabels: copyStringMap(match.GetMatchLabels()),
		}
	}
	return p, msg.GetRevision(), nil
}

func ipRotationGlobalPauseToProto(p policy.GlobalPause) *pb.IPRotationGlobalPause {
	return &pb.IPRotationGlobalPause{
		Paused:    p.Paused,
		PausedBy:  p.PausedBy,
		PausedAt:  timeToTSPtr(p.PausedAt),
		Reason:    p.Reason,
		Revision:  p.Revision,
		UpdatedAt: timeToTS(p.UpdatedAt),
	}
}

func ipRotationApprovalToProto(a policy.Approval, now time.Time) *pb.IPRotationApprovalRequest {
	return &pb.IPRotationApprovalRequest{
		Id:                a.ID,
		ServerId:          a.ServerID,
		EpisodeId:         a.EpisodeID,
		EventId:           a.EventID,
		PolicyRevision:    a.PolicyRevision,
		ConfigRevision:    a.ConfigRevision,
		ExpectedCurrentIp: a.ExpectedCurrentIP,
		AlertSummary:      a.AlertSummary,
		Status:            a.Status.Proto(),
		ExpiresAt:         timeToTS(a.ExpiresAt),
		CreatedAt:         timeToTS(a.CreatedAt),
		UpdatedAt:         timeToTS(a.UpdatedAt),
		DecidedBy:         a.DecidedBy,
		DecidedAt:         timeToTSPtr(a.DecidedAt),
		DecisionReason:    a.DecisionReason,
		OperationId:       a.OperationID,
		Decidable:         a.Decidable(now),
	}
}

func ipRotationPolicyDecisionToProto(d policy.Decision) *pb.IPRotationPolicyDecision {
	return &pb.IPRotationPolicyDecision{
		Id:                d.ID,
		ServerId:          d.ServerID,
		EpisodeId:         d.EpisodeID,
		EventId:           d.EventID,
		Mode:              d.Mode.Proto(),
		DryRun:            d.DryRun,
		Outcome:           d.Outcome.Proto(),
		ReasonCode:        d.ReasonCode.Proto(),
		PolicyRevision:    d.PolicyRevision,
		ConfigRevision:    d.ConfigRevision,
		ExpectedCurrentIp: d.ExpectedCurrentIP,
		ApprovalId:        d.ApprovalID,
		OperationId:       d.OperationID,
		Summary:           d.Summary,
		DecidedAt:         timeToTS(d.DecidedAt),
	}
}

func ipRotationPolicyEpisodeClaimToProto(c policy.EpisodeClaim) *pb.IPRotationPolicyEpisodeClaim {
	return &pb.IPRotationPolicyEpisodeClaim{
		Id:             c.ID,
		ServerId:       c.ServerID,
		EpisodeId:      c.EpisodeID,
		EventId:        c.EventID,
		PolicyRevision: c.PolicyRevision,
		Outcome:        c.Outcome.Proto(),
		DecisionId:     c.DecisionID,
		ApprovalId:     c.ApprovalID,
		OperationId:    c.OperationID,
		ClaimedAt:      timeToTS(c.ClaimedAt),
		UpdatedAt:      timeToTS(c.UpdatedAt),
	}
}

// ipRotationPolicyError maps the policy layer's sentinels onto Connect codes.
// Every message is a fixed phrase: a store or validation detail must never
// reach a client, because the validation text can quote a rule value an operator
// typed.
func ipRotationPolicyError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, store.ErrIPRotationPolicyNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New("ip rotation policy not found"))
	case errors.Is(err, store.ErrIPRotationPolicyConflict), errors.Is(err, store.ErrIPRotationGlobalPauseConflict):
		return connect.NewError(connect.CodeAborted, errors.New("the ip rotation policy changed concurrently; re-read and retry"))
	case errors.Is(err, store.ErrIPRotationAutoAuthNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New("no auto authorization exists for this server"))
	case errors.Is(err, store.ErrIPRotationApprovalNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New("approval not found"))
	case errors.Is(err, store.ErrIPRotationApprovalConflict):
		return connect.NewError(connect.CodeAborted, errors.New("the approval was already decided or executed"))
	case errors.Is(err, store.ErrIPRotationEpisodeClaimed):
		return connect.NewError(connect.CodeAlreadyExists, errors.New("this alert lifecycle already had its one action"))
	case errors.Is(err, store.ErrIPRotationDecisionNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New("decision not found"))
	case errors.Is(err, policy.ErrInvalidPolicy):
		return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid ip rotation policy"))
	case errors.Is(err, policy.ErrInvalidAutoAuthorization):
		return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid ip rotation auto authorization"))
	case errors.Is(err, policy.ErrInvalidApproval):
		return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid ip rotation approval"))
	case errors.Is(err, store.ErrInvalidServerIDs):
		return connect.NewError(connect.CodeInvalidArgument, errors.New("unknown server"))
	case errors.Is(err, store.ErrInvalidNotifyGroupIDs):
		return connect.NewError(connect.CodeInvalidArgument, errors.New("unknown notify group"))
	case errors.Is(err, grafanawebhook.ErrEventNotFound), errors.Is(err, grafanawebhook.ErrEpisodeNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New("alert event not found"))
	default:
		return toConnectError(err)
	}
}

// ipRotationApprovalError maps the approval flow's outcome onto Connect codes.
//
// The distinctions matter to a client: "the approval can no longer be approved"
// is terminal (re-read it), while "a guard refused" is retryable once the guard
// clears, and the approval deliberately stays pending in that case.
func ipRotationApprovalError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, automation.ErrApprovalNotDecidable):
		return connect.NewError(connect.CodeFailedPrecondition,
			errors.New("the approval can no longer be approved: it was already decided, expired or cancelled"))
	case errors.Is(err, automation.ErrApprovalBlocked):
		return connect.NewError(connect.CodeFailedPrecondition,
			errors.New("a guard refused the approved rotation; the approval stays pending until the guard clears"))
	case errors.Is(err, store.ErrIPRotationApprovalNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New("approval not found"))
	case errors.Is(err, store.ErrIPRotationApprovalConflict):
		return connect.NewError(connect.CodeAborted, errors.New("the approval was already decided or executed"))
	default:
		return ipRotationPolicyError(err)
	}
}
