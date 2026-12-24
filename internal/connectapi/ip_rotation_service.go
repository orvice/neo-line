package connectapi

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/executor"
	"github.com/orvice/neo-line/internal/store"
	pb "github.com/orvice/neo-line/pkg/proto/neoline/v1"
)

// ipRotationAdminService is the API surface for manual public-IPv4 rotation.
// Procedures are separated server-side into view, configure, and execute
// permissions (see ipRotationRequiredPermission). Viewing a Server's public
// status never grants the ability to view, configure, or execute a rotation.
type ipRotationAdminService struct {
	store store.Store
	exec  *executor.Service
}

func (s *Service) ipRotation() (*ipRotationAdminService, error) {
	if s.ipRotationExec == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("ip rotation is not available in this deployment"))
	}
	return &ipRotationAdminService{store: s.store, exec: s.ipRotationExec}, nil
}

func (s *Service) GetIPRotationConfig(ctx context.Context, req *connect.Request[pb.GetIPRotationConfigRequest]) (*connect.Response[pb.GetIPRotationConfigResponse], error) {
	svc, err := s.ipRotation()
	if err != nil {
		return nil, err
	}
	return svc.GetIPRotationConfig(ctx, req)
}

func (s *Service) UpsertIPRotationConfig(ctx context.Context, req *connect.Request[pb.UpsertIPRotationConfigRequest]) (*connect.Response[pb.UpsertIPRotationConfigResponse], error) {
	svc, err := s.ipRotation()
	if err != nil {
		return nil, err
	}
	return svc.UpsertIPRotationConfig(ctx, req)
}

func (s *Service) DeleteIPRotationConfig(ctx context.Context, req *connect.Request[pb.DeleteIPRotationConfigRequest]) (*connect.Response[pb.DeleteIPRotationConfigResponse], error) {
	svc, err := s.ipRotation()
	if err != nil {
		return nil, err
	}
	return svc.DeleteIPRotationConfig(ctx, req)
}

func (s *Service) SetIPRotationCurrentIP(ctx context.Context, req *connect.Request[pb.SetIPRotationCurrentIPRequest]) (*connect.Response[pb.SetIPRotationCurrentIPResponse], error) {
	svc, err := s.ipRotation()
	if err != nil {
		return nil, err
	}
	return svc.SetIPRotationCurrentIP(ctx, req)
}

func (s *Service) PreflightIPRotation(ctx context.Context, req *connect.Request[pb.PreflightIPRotationRequest]) (*connect.Response[pb.PreflightIPRotationResponse], error) {
	svc, err := s.ipRotation()
	if err != nil {
		return nil, err
	}
	return svc.PreflightIPRotation(ctx, req)
}

func (s *Service) SubmitIPRotation(ctx context.Context, req *connect.Request[pb.SubmitIPRotationRequest]) (*connect.Response[pb.SubmitIPRotationResponse], error) {
	svc, err := s.ipRotation()
	if err != nil {
		return nil, err
	}
	return svc.SubmitIPRotation(ctx, req)
}

func (s *Service) GetIPRotationOperation(ctx context.Context, req *connect.Request[pb.GetIPRotationOperationRequest]) (*connect.Response[pb.GetIPRotationOperationResponse], error) {
	svc, err := s.ipRotation()
	if err != nil {
		return nil, err
	}
	return svc.GetIPRotationOperation(ctx, req)
}

func (s *Service) ListIPRotationOperations(ctx context.Context, req *connect.Request[pb.ListIPRotationOperationsRequest]) (*connect.Response[pb.ListIPRotationOperationsResponse], error) {
	svc, err := s.ipRotation()
	if err != nil {
		return nil, err
	}
	return svc.ListIPRotationOperations(ctx, req)
}

func (s *Service) ResolveIPRotationOperation(ctx context.Context, req *connect.Request[pb.ResolveIPRotationOperationRequest]) (*connect.Response[pb.ResolveIPRotationOperationResponse], error) {
	svc, err := s.ipRotation()
	if err != nil {
		return nil, err
	}
	return svc.ResolveIPRotationOperation(ctx, req)
}

func (a *ipRotationAdminService) GetIPRotationConfig(ctx context.Context, req *connect.Request[pb.GetIPRotationConfigRequest]) (*connect.Response[pb.GetIPRotationConfigResponse], error) {
	serverID := strings.TrimSpace(req.Msg.GetServerId())
	if serverID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id is required"))
	}
	out := &pb.GetIPRotationConfigResponse{}
	cfg, err := a.store.GetIPRotationConfig(ctx, serverID)
	switch {
	case err == nil:
		out.Config = ipRotationConfigToProto(cfg)
	case store.IsNotFound(err):
		// A Server with no config is a valid state, not an error.
	default:
		return nil, toConnectError(err)
	}
	cur, err := a.store.GetIPRotationCurrentIP(ctx, serverID)
	if err != nil {
		return nil, toConnectError(err)
	}
	out.CurrentIp = ipRotationCurrentIPToProto(cur)
	return connect.NewResponse(out), nil
}

func (a *ipRotationAdminService) UpsertIPRotationConfig(ctx context.Context, req *connect.Request[pb.UpsertIPRotationConfigRequest]) (*connect.Response[pb.UpsertIPRotationConfigResponse], error) {
	if req.Msg.GetConfig() == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("config is required"))
	}
	cfg, err := ipRotationConfigFromProto(req.Msg.GetConfig(), req.Msg.GetSecrets())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if cfg.EndpointURL != "" {
		if err := a.exec.ValidateEndpoint(cfg.EndpointURL); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}
	if cfg.VerifyHTTPSURL != "" {
		if err := a.exec.ValidateVerificationURL(cfg.VerifyHTTPSURL); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}
	saved, err := a.store.UpsertIPRotationConfig(ctx, cfg)
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.UpsertIPRotationConfigResponse{Config: ipRotationConfigToProto(saved)}), nil
}

func (a *ipRotationAdminService) DeleteIPRotationConfig(ctx context.Context, req *connect.Request[pb.DeleteIPRotationConfigRequest]) (*connect.Response[pb.DeleteIPRotationConfigResponse], error) {
	if err := a.store.DeleteIPRotationConfig(ctx, req.Msg.GetServerId()); err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.DeleteIPRotationConfigResponse{}), nil
}

func (a *ipRotationAdminService) SetIPRotationCurrentIP(ctx context.Context, req *connect.Request[pb.SetIPRotationCurrentIPRequest]) (*connect.Response[pb.SetIPRotationCurrentIPResponse], error) {
	cur, err := a.store.SetIPRotationCurrentIP(ctx, req.Msg.GetServerId(), req.Msg.GetAddress())
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.SetIPRotationCurrentIPResponse{CurrentIp: ipRotationCurrentIPToProto(cur)}), nil
}

func (a *ipRotationAdminService) PreflightIPRotation(ctx context.Context, req *connect.Request[pb.PreflightIPRotationRequest]) (*connect.Response[pb.PreflightIPRotationResponse], error) {
	session, ok := sessionFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("missing session"))
	}
	pf, err := a.exec.Preflight(ctx, req.Msg.GetServerId(), session.Email, "api")
	if err != nil {
		if store.IsNotFound(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
		}
		return nil, toConnectError(err)
	}
	out := &pb.PreflightIPRotationResponse{
		Eligible:                   pf.Eligible,
		CurrentIp:                  ipRotationCurrentIPToProto(pf.CurrentIP),
		InFlightOperationId:        pf.InFlightOperationID,
		CheckedAt:                  timeToTS(pf.CheckedAt),
		ConfirmationId:             pf.ConfirmationID,
		ConfirmationExpiresAt:      timeToTS(pf.ConfirmationExpiresAt),
		ExpectedPreviousIp:         pf.ExpectedPreviousIP,
		TargetEndpointHost:         pf.TargetEndpointHost,
		DdnsHostname:               pf.DDNSHostname,
		VerifyHttpsHost:            pf.VerifyHTTPSHost,
		VerificationTimeoutSeconds: pf.VerificationTimeoutSeconds,
		ImpactSummary:              pf.ImpactSummary,
	}
	if pf.Config.ServerID != "" {
		out.Config = ipRotationConfigToProto(pf.Config)
	}
	for _, issue := range pf.Issues {
		out.Issues = append(out.Issues, ipRotationPreflightIssueToProto(issue))
	}
	return connect.NewResponse(out), nil
}

func (a *ipRotationAdminService) SubmitIPRotation(ctx context.Context, req *connect.Request[pb.SubmitIPRotationRequest]) (*connect.Response[pb.SubmitIPRotationResponse], error) {
	session, ok := sessionFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("missing session"))
	}
	op, replayed, err := a.exec.Submit(ctx, executor.SubmitRequest{
		ServerID:       req.Msg.GetServerId(),
		IdempotencyKey: req.Msg.GetIdempotencyKey(),
		ExpectedIP:     req.Msg.GetExpectedCurrentIp(),
		Reason:         req.Msg.GetReason(),
		ConfirmationID: req.Msg.GetConfirmationId(),
		Actor:          session.Email,
		AuthorizedBy:   session.Email,
		Source:         "api",
	})
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.SubmitIPRotationResponse{
		Operation: ipRotationOperationToProto(op),
		Replayed:  replayed,
	}), nil
}

func (a *ipRotationAdminService) GetIPRotationOperation(ctx context.Context, req *connect.Request[pb.GetIPRotationOperationRequest]) (*connect.Response[pb.GetIPRotationOperationResponse], error) {
	op, err := a.store.GetIPRotationOperation(ctx, req.Msg.GetServerId(), req.Msg.GetOperationId())
	if err != nil {
		if store.IsNotFound(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("operation not found"))
		}
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.GetIPRotationOperationResponse{Operation: ipRotationOperationToProto(op)}), nil
}

func (a *ipRotationAdminService) ListIPRotationOperations(ctx context.Context, req *connect.Request[pb.ListIPRotationOperationsRequest]) (*connect.Response[pb.ListIPRotationOperationsResponse], error) {
	ops, next, err := a.store.ListIPRotationOperations(ctx, req.Msg.GetServerId(), pageLimit(req.Msg.GetPageSize()), req.Msg.GetPageToken())
	if err != nil {
		return nil, toConnectError(err)
	}
	out := &pb.ListIPRotationOperationsResponse{NextPageToken: next}
	for _, op := range ops {
		out.Operations = append(out.Operations, ipRotationOperationToProto(op))
	}
	return connect.NewResponse(out), nil
}

// ResolveIPRotationOperation is the manual, read-only check-in. It never sends a
// POST; it observes the address (or takes an admin-supplied one) and settles the
// operation from that evidence, or marks an unverifiable outcome_unknown
// operation as recovery_failed to release the slot while keeping current IP
// unverified.
func (a *ipRotationAdminService) ResolveIPRotationOperation(ctx context.Context, req *connect.Request[pb.ResolveIPRotationOperationRequest]) (*connect.Response[pb.ResolveIPRotationOperationResponse], error) {
	if req.Msg.GetMarkRecoveryFailed() {
		if strings.TrimSpace(req.Msg.GetObservedIp()) != "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("observed_ip and mark_recovery_failed are mutually exclusive"))
		}
		op, err := a.exec.GiveUpUnknown(ctx, req.Msg.GetServerId(), req.Msg.GetOperationId())
		if err != nil {
			switch {
			case errors.Is(err, executor.ErrDispatchInFlight):
				return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("a provider request may still be in flight for this operation; wait for its lease to expire before resolving it"))
			case errors.Is(err, executor.ErrNotExecutable):
				return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("operation is not eligible to be marked as recovery_failed"))
			}
			if store.IsNotFound(err) {
				return nil, connect.NewError(connect.CodeNotFound, errors.New("operation not found"))
			}
			return nil, toConnectError(err)
		}
		return connect.NewResponse(&pb.ResolveIPRotationOperationResponse{
			Operation: ipRotationOperationToProto(op),
			Resolved:  true,
		}), nil
	}
	op, resolved, err := a.exec.ResolveOutcome(ctx, req.Msg.GetServerId(), req.Msg.GetOperationId(), req.Msg.GetObservedIp(), req.Msg.GetConfirmObservedIp())
	if err != nil {
		switch {
		case errors.Is(err, executor.ErrDispatchInFlight):
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("a provider request may still be in flight for this operation; wait for its lease to expire before resolving it"))
		case errors.Is(err, executor.ErrNotDispatched):
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("this operation never sent its provider request, so the address cannot have changed"))
		case errors.Is(err, executor.ErrNotExecutable):
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("operation is not awaiting resolution"))
		}
		if store.IsNotFound(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("operation not found"))
		}
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&pb.ResolveIPRotationOperationResponse{
		Operation: ipRotationOperationToProto(op),
		Resolved:  resolved,
	}), nil
}

// ipRotationConfigFromProto validates and converts a config write. The write-only
// secrets (endpoint URL, verification URL) come from the secrets message; the
// read fields (endpoint_configured, endpoint_host, revision, timestamps) are
// output-only and ignored.
func ipRotationConfigFromProto(msg *pb.IPRotationConfig, secrets *pb.IPRotationConfigSecrets) (store.IPRotationConfig, error) {
	serverID := strings.TrimSpace(msg.GetServerId())
	if serverID == "" {
		return store.IPRotationConfig{}, errors.New("config.server_id is required")
	}
	kind := iprotation.ProviderKindFromProto(msg.GetProviderKind())
	cfg := store.IPRotationConfig{
		ServerID:                    serverID,
		Enabled:                     msg.GetEnabled(),
		ProviderKind:                string(kind),
		CredentialRef:               strings.TrimSpace(msg.GetCredentialRef()),
		TimeoutSeconds:              msg.GetTimeoutSeconds(),
		SuccessStatusCodes:          append([]uint32(nil), msg.GetSuccessStatusCodes()...),
		ResponseIPField:             msg.GetResponseIpField(),
		DDNSHostname:                strings.TrimSpace(msg.GetDdnsHostname()),
		RotationGroup:               strings.TrimSpace(msg.GetRotationGroup()),
		VerificationTimeoutSeconds:  msg.GetVerificationTimeoutSeconds(),
		VerificationIntervalSeconds: msg.GetVerificationIntervalSeconds(),
	}
	if cfg.ProviderKind == "" {
		cfg.ProviderKind = string(iprotation.ProviderHTTPPost)
	}
	if secrets != nil {
		cfg.EndpointURL = strings.TrimSpace(secrets.GetEndpointUrl())
		cfg.ClearVerifyHTTPSURL = secrets.GetClearVerifyHttpsUrl()
		if cfg.ClearVerifyHTTPSURL {
			cfg.VerifyHTTPSURL = ""
		} else {
			cfg.VerifyHTTPSURL = strings.TrimSpace(secrets.GetVerifyHttpsUrl())
		}
	}
	return cfg, nil
}

func ipRotationConfigToProto(cfg store.IPRotationConfig) *pb.IPRotationConfig {
	return &pb.IPRotationConfig{
		ServerId:                    cfg.ServerID,
		Enabled:                     cfg.Enabled,
		ProviderKind:                iprotation.ProviderKind(cfg.ProviderKind).Proto(),
		EndpointConfigured:          cfg.EndpointConfigured(),
		EndpointHost:                cfg.EndpointHost,
		CredentialRef:               cfg.CredentialRef,
		TimeoutSeconds:              cfg.TimeoutSeconds,
		SuccessStatusCodes:          append([]uint32(nil), cfg.SuccessStatusCodes...),
		ResponseIpField:             cfg.ResponseIPField,
		Revision:                    cfg.Revision,
		CreatedAt:                   timeToTS(cfg.CreatedAt),
		UpdatedAt:                   timeToTS(cfg.UpdatedAt),
		DdnsHostname:                cfg.DDNSHostname,
		RotationGroup:               cfg.RotationGroup,
		VerifyHttpsConfigured:       cfg.VerifyHTTPSConfigured(),
		VerifyHttpsHost:             cfg.VerifyHTTPSHost,
		VerificationTimeoutSeconds:  cfg.VerificationTimeoutSeconds,
		VerificationIntervalSeconds: cfg.VerificationIntervalSeconds,
	}
}

func ipRotationCurrentIPToProto(cur store.IPRotationCurrentIP) *pb.IPRotationCurrentIP {
	out := &pb.IPRotationCurrentIP{
		ServerId:        cur.ServerID,
		Address:         cur.Address,
		State:           iprotation.IPState(cur.State).Proto(),
		LastOperationId: cur.LastOperationID,
	}
	if !cur.ObservedAt.IsZero() {
		out.ObservedAt = timeToTS(cur.ObservedAt)
	}
	return out
}

func ipRotationOperationToProto(op store.IPRotationOperation) *pb.IPRotationOperation {
	out := &pb.IPRotationOperation{
		Id:                 op.ID,
		ServerId:           op.ServerID,
		IdempotencyKey:     op.IdempotencyKey,
		Status:             iprotation.Status(op.Status).Proto(),
		Authorization:      ipRotationAuthorizationToProto(op.Authorization),
		PreviousIp:         op.PreviousIP,
		ResultIp:           op.ResultIP,
		ProviderHttpStatus: op.ProviderHTTPStatus,
		ErrorCode:          iprotation.ErrorCode(op.ErrorCode).Proto(),
		Summary:            op.Summary,
		CreatedAt:          timeToTS(op.CreatedAt),
		UpdatedAt:          timeToTS(op.UpdatedAt),
		ExecutionState:     iprotation.ExecutionState(op.ExecutionState).Proto(),
		ObservedIp:         op.ObservedIP,
	}
	if op.FinishedAt != nil {
		out.FinishedAt = timeToTS(*op.FinishedAt)
	}
	if op.DispatchedAt != nil {
		out.DispatchedAt = timeToTS(*op.DispatchedAt)
	}
	if op.VerificationDeadlineAt != nil {
		out.VerificationDeadlineAt = timeToTS(*op.VerificationDeadlineAt)
	}
	if op.NextVerificationAt != nil {
		out.NextVerificationAt = timeToTS(*op.NextVerificationAt)
	}
	for _, v := range op.Verifications {
		out.Verifications = append(out.Verifications, &pb.IPRotationVerification{
			Kind:          iprotation.VerificationKind(v.Kind).Proto(),
			State:         iprotation.VerificationState(v.State).Proto(),
			Attempts:      v.Attempts,
			LastCheckedAt: timeToTS(v.LastCheckedAt),
			Detail:        v.Detail,
		})
	}
	return out
}

func ipRotationAuthorizationToProto(a store.IPRotationAuthorization) *pb.IPRotationAuthorization {
	return &pb.IPRotationAuthorization{
		Actor:                      a.Actor,
		AuthorizedAt:               timeToTS(a.AuthorizedAt),
		Trigger:                    iprotation.Trigger(a.Trigger).Proto(),
		Reason:                     a.Reason,
		ProviderKind:               iprotation.ProviderKind(a.ProviderKind).Proto(),
		ConfigRevision:             a.ConfigRevision,
		EndpointHost:               a.EndpointHost,
		ServerHost:                 a.ServerHost,
		ExpectedCurrentIp:          a.ExpectedCurrentIP,
		AuthorizedBy:               a.AuthorizedBy,
		Source:                     a.Source,
		ConfirmationId:             a.ConfirmationID,
		DdnsHostname:               a.DDNSHostname,
		VerifyHttpsHost:            a.VerifyHTTPSHost,
		VerificationTimeoutSeconds: a.VerificationTimeoutSeconds,
	}
}

func ipRotationPreflightIssueToProto(issue iprotation.PreflightIssue) pb.IPRotationPreflightIssue {
	switch issue {
	case iprotation.PreflightConfigMissing:
		return pb.IPRotationPreflightIssue_IP_ROTATION_PREFLIGHT_ISSUE_CONFIG_MISSING
	case iprotation.PreflightConfigDisabled:
		return pb.IPRotationPreflightIssue_IP_ROTATION_PREFLIGHT_ISSUE_CONFIG_DISABLED
	case iprotation.PreflightConfigIncomplete:
		return pb.IPRotationPreflightIssue_IP_ROTATION_PREFLIGHT_ISSUE_CONFIG_INCOMPLETE
	case iprotation.PreflightServerDisabled:
		return pb.IPRotationPreflightIssue_IP_ROTATION_PREFLIGHT_ISSUE_SERVER_DISABLED
	case iprotation.PreflightCurrentIPUnset:
		return pb.IPRotationPreflightIssue_IP_ROTATION_PREFLIGHT_ISSUE_CURRENT_IP_UNSET
	case iprotation.PreflightCurrentIPUnverified:
		return pb.IPRotationPreflightIssue_IP_ROTATION_PREFLIGHT_ISSUE_CURRENT_IP_UNVERIFIED
	case iprotation.PreflightOperationInFlight:
		return pb.IPRotationPreflightIssue_IP_ROTATION_PREFLIGHT_ISSUE_OPERATION_IN_FLIGHT
	case iprotation.PreflightCredentialUnavailable:
		return pb.IPRotationPreflightIssue_IP_ROTATION_PREFLIGHT_ISSUE_CREDENTIAL_UNAVAILABLE
	}
	return pb.IPRotationPreflightIssue_IP_ROTATION_PREFLIGHT_ISSUE_UNSPECIFIED
}
