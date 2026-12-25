package executor

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/store"
)

// AutomatedRequest is one policy-engine submission. It carries the frozen
// provenance the storage layer requires for an automated trigger, so an
// automated operation can never exist without an audit trail pointing back to
// the policy revision and the alert lifecycle that produced it.
type AutomatedRequest struct {
	ServerID string
	// Trigger is TriggerAutomatic (an explicit auto-authorization allowed it) or
	// TriggerApproval (a human approved it).
	Trigger iprotation.Trigger
	// PolicyRevision is the IPRotationPolicy revision the decision was made under.
	PolicyRevision uint64
	// AlertEpisodeID / AlertEventID identify the Grafana alert lifecycle and
	// transition. The episode id also derives the idempotency key.
	AlertEpisodeID string
	AlertEventID   string
	// ApprovalID is required for TriggerApproval and forbidden otherwise.
	ApprovalID string
	// Actor is the identity recorded as the operation's actor. AuthorizedBy is
	// the human who authorized it: the approver for TriggerApproval, and for
	// TriggerAutomatic the admin who granted the auto-authorization.
	Actor        string
	AuthorizedBy string
	ExpectedIP   string
	Reason       string
}

// AutomatedIdempotencyKey derives the deterministic idempotency key of one alert
// episode. Deriving it from the episode id (rather than accepting one from the
// caller) is what makes a retried policy pass replay the original operation
// instead of creating a second one: the store's unique
// (server_id, idempotency_key) index refuses the duplicate.
func AutomatedIdempotencyKey(episodeID string) string {
	// The key must be 8-128 chars of [A-Za-z0-9_-]; episode ids are
	// gaep_<24 hex>, which already fits, but the prefix keeps the origin obvious
	// in the stored history.
	key := "auto_" + strings.TrimSpace(episodeID)
	if len(key) > 128 {
		key = key[:128]
	}
	return key
}

// SubmitAutomated records a policy-engine operation without a human confirmation.
//
// It shares every invariant with the manual path: the same rotation slot
// (uniq_inflight_per_slot), the same (server_id, idempotency_key) uniqueness, and
// the same current-IP precondition. What differs is provenance: the operation
// records the automated trigger, the policy revision and the alert identity, and
// it is created with no preflight confirmation because the caller has already
// proven the explicit authorization that stands in for it.
//
// Nothing is sent here. The executor loop performs the POST, after
// preconditionFailure re-checks that the authorization is still live.
func (s *Service) SubmitAutomated(ctx context.Context, req AutomatedRequest) (store.IPRotationOperation, bool, error) {
	if strings.TrimSpace(req.ServerID) == "" {
		return store.IPRotationOperation{}, false, errors.New("server_id is required")
	}
	if req.Trigger != iprotation.TriggerAutomatic && req.Trigger != iprotation.TriggerApproval {
		return store.IPRotationOperation{}, false, errors.New("an automated submit requires the automatic or approval trigger")
	}
	if req.Trigger == iprotation.TriggerApproval {
		if strings.TrimSpace(req.ApprovalID) == "" {
			return store.IPRotationOperation{}, false, errors.New("approval_id is required for the approval trigger")
		}
	} else if strings.TrimSpace(req.ApprovalID) != "" {
		return store.IPRotationOperation{}, false, errors.New("approval_id is only valid for the approval trigger")
	}
	episodeID := strings.TrimSpace(req.AlertEpisodeID)
	eventID := strings.TrimSpace(req.AlertEventID)
	if episodeID == "" || eventID == "" {
		return store.IPRotationOperation{}, false, errors.New("alert_episode_id and alert_event_id are required")
	}
	authorizedBy := strings.TrimSpace(req.AuthorizedBy)
	if authorizedBy == "" {
		return store.IPRotationOperation{}, false, errors.New("authorized_by is required")
	}
	expected, err := iprotation.CanonicalIPv4(req.ExpectedIP)
	if err != nil {
		return store.IPRotationOperation{}, false, err
	}
	key := AutomatedIdempotencyKey(episodeID)
	if err := iprotation.ValidateIdempotencyKey(key); err != nil {
		return store.IPRotationOperation{}, false, err
	}

	// A replay is answered before any state is read, exactly like the manual
	// path: a retried pass must not fail because the config moved on.
	if existing, replayed, err := s.findAutomatedReplay(ctx, req.ServerID, key, expected, req.Reason); err != nil {
		return store.IPRotationOperation{}, false, err
	} else if replayed {
		return existing, true, nil
	}

	cfg, err := s.store.GetIPRotationConfig(ctx, req.ServerID)
	if err != nil {
		return store.IPRotationOperation{}, false, err
	}
	server, err := s.store.GetServer(ctx, req.ServerID)
	if err != nil {
		return store.IPRotationOperation{}, false, err
	}
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = "policy:automation"
	}
	op := store.IPRotationOperation{
		ServerID:       req.ServerID,
		IdempotencyKey: key,
		SlotKey:        cfg.SlotKey(),
		Authorization: store.IPRotationAuthorization{
			Actor:                      actor,
			AuthorizedBy:               authorizedBy,
			Source:                     string(iprotation.SourcePolicy),
			Trigger:                    string(req.Trigger),
			Reason:                     req.Reason,
			ProviderKind:               cfg.ProviderKind,
			ConfigRevision:             cfg.Revision,
			EndpointHost:               cfg.EndpointHost,
			ServerHost:                 server.Host,
			ExpectedCurrentIP:          expected,
			DDNSHostname:               cfg.DDNSHostname,
			VerifyHTTPSHost:            cfg.VerifyHTTPSHost,
			VerificationTimeoutSeconds: cfg.VerificationTimeoutSeconds,
			PolicyRevision:             req.PolicyRevision,
			AlertEpisodeID:             episodeID,
			AlertEventID:               eventID,
			ApprovalID:                 strings.TrimSpace(req.ApprovalID),
		},
	}
	if op.Authorization.VerificationTimeoutSeconds == 0 {
		op.Authorization.VerificationTimeoutSeconds = iprotation.DefaultVerificationTimeoutSeconds
	}
	created, replayed, err := s.store.CreateIPRotationOperation(ctx, op)
	if err != nil {
		return store.IPRotationOperation{}, false, err
	}
	if !replayed {
		s.log.Info("automated ip rotation operation recorded",
			"server_id", created.ServerID, "operation_id", created.ID,
			"trigger", string(req.Trigger), "policy_revision", req.PolicyRevision,
			"episode_id", episodeID)
	}
	return created, replayed, nil
}

func (s *Service) findAutomatedReplay(ctx context.Context, serverID, key, expected, reason string) (store.IPRotationOperation, bool, error) {
	hash := iprotation.RequestHash(serverID, expected, iprotation.SanitizeReason(reason))
	op, err := s.store.FindIPRotationOperationByIdempotencyKey(ctx, serverID, key)
	if err != nil {
		if isNotFound(err) {
			return store.IPRotationOperation{}, false, nil
		}
		return store.IPRotationOperation{}, false, err
	}
	if op.RequestHash != hash {
		return store.IPRotationOperation{}, false, store.ErrIPRotationIdempotencyConflict
	}
	return op, true, nil
}

// AutomationGuard is the policy engine's pre-dispatch re-check. The executor
// calls it immediately before claiming the dispatch marker, with the operation
// it is about to send. A non-empty reason means "do not send".
//
// It is an interface rather than a direct dependency so the executor stays
// unaware of the policy package, and so the manual path (which has no guard) is
// byte-for-byte unchanged.
type AutomationGuard interface {
	// CheckAutomation returns a redacted reason and whether the operation may
	// still be dispatched. It must be side-effect free apart from recording its
	// own audit, and must never send a provider request.
	CheckAutomation(ctx context.Context, op store.IPRotationOperation, now time.Time) (reason string, allowed bool, err error)
}

// WithAutomationGuard installs the pre-dispatch policy re-check.
func WithAutomationGuard(g AutomationGuard) ServiceOption {
	return func(s *Service) { s.automationGuard = g }
}

// ServiceOption configures a Service after construction. It exists so the
// automation guard can be added without changing the existing New signature and
// therefore without touching any manual-path call site.
type ServiceOption func(*Service)
