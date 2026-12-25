package automation

import (
	"context"

	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/executor"
	"github.com/orvice/neo-line/internal/store"
)

// ExecutorSubmitter adapts executor.Service to OperationSubmitter.
//
// It is a thin translation with no logic of its own: all the safety lives in the
// executor's submit path and in the store's uniqueness constraints. Keeping the
// adapter here (rather than making the engine import the executor) means the
// engine can be tested against a fake submitter with no provider wiring at all.
type ExecutorSubmitter struct {
	svc *executor.Service
}

// NewExecutorSubmitter wraps an executor service.
func NewExecutorSubmitter(svc *executor.Service) *ExecutorSubmitter {
	return &ExecutorSubmitter{svc: svc}
}

var _ OperationSubmitter = (*ExecutorSubmitter)(nil)

// SubmitAutomated records the operation through the executor's automated path.
func (s *ExecutorSubmitter) SubmitAutomated(ctx context.Context, req AutomatedSubmit) (SubmittedOperation, bool, error) {
	op, replayed, err := s.svc.SubmitAutomated(ctx, executor.AutomatedRequest{
		ServerID:       req.ServerID,
		Trigger:        iprotation.Trigger(req.Trigger),
		PolicyRevision: req.PolicyRevision,
		AlertEpisodeID: req.AlertEpisodeID,
		AlertEventID:   req.AlertEventID,
		ApprovalID:     req.ApprovalID,
		Actor:          req.Actor,
		AuthorizedBy:   req.AuthorizedBy,
		ExpectedIP:     req.ExpectedIP,
		Reason:         req.Reason,
	})
	if err != nil {
		return SubmittedOperation{}, false, err
	}
	return SubmittedOperation{ID: op.ID, Replayed: replayed}, replayed, nil
}

// StoreSubmitter records operations directly through the store, without an
// executor. It exists so the engine can be wired in a deployment that records
// operations but does not dispatch them, and so tests can exercise the engine
// without constructing a provider factory.
//
// It deliberately reproduces the executor's replay semantics (a matching
// idempotency key returns the original operation) because that is what makes a
// retried policy pass idempotent.
type StoreSubmitter struct {
	store interface {
		GetServer(ctx context.Context, id string) (store.Server, error)
		GetIPRotationConfig(ctx context.Context, serverID string) (store.IPRotationConfig, error)
		FindIPRotationOperationByIdempotencyKey(ctx context.Context, serverID, key string) (store.IPRotationOperation, error)
		CreateIPRotationOperation(ctx context.Context, op store.IPRotationOperation) (store.IPRotationOperation, bool, error)
	}
}

// NewStoreSubmitter wraps a store that implements the operation write path.
func NewStoreSubmitter(st interface {
	GetServer(ctx context.Context, id string) (store.Server, error)
	GetIPRotationConfig(ctx context.Context, serverID string) (store.IPRotationConfig, error)
	FindIPRotationOperationByIdempotencyKey(ctx context.Context, serverID, key string) (store.IPRotationOperation, error)
	CreateIPRotationOperation(ctx context.Context, op store.IPRotationOperation) (store.IPRotationOperation, bool, error)
}) *StoreSubmitter {
	return &StoreSubmitter{store: st}
}

var _ OperationSubmitter = (*StoreSubmitter)(nil)

// SubmitAutomated records the operation with the automated provenance.
func (s *StoreSubmitter) SubmitAutomated(ctx context.Context, req AutomatedSubmit) (SubmittedOperation, bool, error) {
	expected, err := iprotation.CanonicalIPv4(req.ExpectedIP)
	if err != nil {
		return SubmittedOperation{}, false, err
	}
	cfg, err := s.store.GetIPRotationConfig(ctx, req.ServerID)
	if err != nil {
		return SubmittedOperation{}, false, err
	}
	server, err := s.store.GetServer(ctx, req.ServerID)
	if err != nil {
		return SubmittedOperation{}, false, err
	}
	timeout := cfg.VerificationTimeoutSeconds
	if timeout == 0 {
		timeout = iprotation.DefaultVerificationTimeoutSeconds
	}
	actor := req.Actor
	if actor == "" {
		actor = "policy:automation"
	}
	op, replayed, err := s.store.CreateIPRotationOperation(ctx, store.IPRotationOperation{
		ServerID:       req.ServerID,
		IdempotencyKey: executor.AutomatedIdempotencyKey(req.AlertEpisodeID),
		SlotKey:        cfg.SlotKey(),
		Authorization: store.IPRotationAuthorization{
			Actor:                      actor,
			AuthorizedBy:               req.AuthorizedBy,
			Source:                     string(iprotation.SourcePolicy),
			Trigger:                    req.Trigger,
			Reason:                     req.Reason,
			ProviderKind:               cfg.ProviderKind,
			ConfigRevision:             cfg.Revision,
			EndpointHost:               cfg.EndpointHost,
			ServerHost:                 server.Host,
			ExpectedCurrentIP:          expected,
			DDNSHostname:               cfg.DDNSHostname,
			VerifyHTTPSHost:            cfg.VerifyHTTPSHost,
			VerificationTimeoutSeconds: timeout,
			PolicyRevision:             req.PolicyRevision,
			AlertEpisodeID:             req.AlertEpisodeID,
			AlertEventID:               req.AlertEventID,
			ApprovalID:                 req.ApprovalID,
		},
	})
	if err != nil {
		return SubmittedOperation{}, false, err
	}
	return SubmittedOperation{ID: op.ID, Replayed: replayed}, replayed, nil
}
