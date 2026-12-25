package store

import (
	"context"
	"time"

	"github.com/orvice/neo-line/internal/iprotation/policy"
)

// IPRotationPolicyStore is the automation policy surface the Connect Admin API
// and the read-only MCP tools need.
//
// It is deliberately not part of Store. Only the two automation surfaces touch
// these collections, and keeping them in a narrow interface means the MCP layer
// can be handed a read-only view of exactly the methods it is allowed to use:
// the write methods that must never be reachable from a token are enumerated
// here, in one place, rather than being discoverable by widening Store.
type IPRotationPolicyStore interface {
	GetIPRotationPolicy(ctx context.Context, serverID string) (policy.Policy, error)
	ListIPRotationPolicies(ctx context.Context, limit int64, pageToken string) ([]policy.Policy, string, error)
	UpsertIPRotationPolicy(ctx context.Context, p policy.Policy, expectedRevision uint64) (policy.Policy, error)
	DeleteIPRotationPolicy(ctx context.Context, serverID string) error
	SetIPRotationPolicyPaused(ctx context.Context, serverID string, paused bool, actor, reason string) (policy.Policy, error)

	GetIPRotationGlobalPause(ctx context.Context) (policy.GlobalPause, error)
	SetIPRotationGlobalPause(ctx context.Context, paused bool, actor, reason string, expectedRevision uint64) (policy.GlobalPause, error)

	GetIPRotationAutoAuthorization(ctx context.Context, serverID string) (policy.AutoAuthorization, error)
	GrantIPRotationAutoAuthorization(ctx context.Context, serverID, grantedBy string, expiresAt *time.Time, reason string) (policy.AutoAuthorization, error)
	RevokeIPRotationAutoAuthorization(ctx context.Context, serverID, revokedBy, reason string) (policy.AutoAuthorization, error)

	ListIPRotationApprovals(ctx context.Context, filter IPRotationApprovalFilter, limit int64, pageToken string) ([]policy.Approval, string, error)
	GetIPRotationApproval(ctx context.Context, id string) (policy.Approval, error)

	ListIPRotationPolicyDecisions(ctx context.Context, serverID, episodeID string, limit int64, pageToken string) ([]policy.Decision, string, error)
	GetIPRotationPolicyDecision(ctx context.Context, id string) (policy.Decision, error)

	ListIPRotationPolicyEpisodes(ctx context.Context, serverID string, limit int64, pageToken string) ([]policy.EpisodeClaim, string, error)
}

var _ IPRotationPolicyStore = (*MongoStore)(nil)

// IPRotationPolicyReadStore is the read-only projection of the automation
// policy store.
//
// It exists so the MCP layer can be handed something that has no write method at
// all, rather than the wide IPRotationPolicyStore plus a convention that it must
// not call the writes. A token-driven surface that can grant an auto-authorization
// or approve an approval would defeat the entire human-in-the-loop design, so the
// guarantee is made by the type, not by discipline.
type IPRotationPolicyReadStore interface {
	GetIPRotationPolicy(ctx context.Context, serverID string) (policy.Policy, error)
	GetIPRotationGlobalPause(ctx context.Context) (policy.GlobalPause, error)
	GetIPRotationAutoAuthorization(ctx context.Context, serverID string) (policy.AutoAuthorization, error)
	ListIPRotationApprovals(ctx context.Context, filter IPRotationApprovalFilter, limit int64, pageToken string) ([]policy.Approval, string, error)
	GetIPRotationApproval(ctx context.Context, id string) (policy.Approval, error)
	ListIPRotationPolicyDecisions(ctx context.Context, serverID, episodeID string, limit int64, pageToken string) ([]policy.Decision, string, error)
	ListIPRotationPolicyEpisodes(ctx context.Context, serverID string, limit int64, pageToken string) ([]policy.EpisodeClaim, string, error)
	// GetIPRotationConfig is read-only here and is needed to derive whether a
	// grant is still active against the live config revision.
	GetIPRotationConfig(ctx context.Context, serverID string) (IPRotationConfig, error)
}

// readOnlyIPRotationPolicy is the adapter returned by ReadOnlyIPRotationPolicy.
// It holds the wide policy store in an unexported field, so a caller that only
// receives the interface cannot reach the writes back through a type assertion.
type readOnlyIPRotationPolicy struct {
	policies IPRotationPolicyStore
	configs  interface {
		GetIPRotationConfig(ctx context.Context, serverID string) (IPRotationConfig, error)
	}
}

// ReadOnlyIPRotationPolicy projects st onto the read-only automation policy
// surface. It reports false when st has no policy store, which is the signal a
// caller uses to leave the read-only tools unregistered.
func ReadOnlyIPRotationPolicy(st Store) (IPRotationPolicyReadStore, bool) {
	if st == nil {
		return nil, false
	}
	policies, ok := IPRotationPolicyStoreOf(st)
	if !ok || policies == nil {
		return nil, false
	}
	configs, ok := st.(interface {
		GetIPRotationConfig(ctx context.Context, serverID string) (IPRotationConfig, error)
	})
	if !ok {
		return nil, false
	}
	return &readOnlyIPRotationPolicy{policies: policies, configs: configs}, true
}

func (r *readOnlyIPRotationPolicy) GetIPRotationPolicy(ctx context.Context, serverID string) (policy.Policy, error) {
	return r.policies.GetIPRotationPolicy(ctx, serverID)
}

func (r *readOnlyIPRotationPolicy) GetIPRotationGlobalPause(ctx context.Context) (policy.GlobalPause, error) {
	return r.policies.GetIPRotationGlobalPause(ctx)
}

func (r *readOnlyIPRotationPolicy) GetIPRotationAutoAuthorization(ctx context.Context, serverID string) (policy.AutoAuthorization, error) {
	return r.policies.GetIPRotationAutoAuthorization(ctx, serverID)
}

func (r *readOnlyIPRotationPolicy) ListIPRotationApprovals(ctx context.Context, filter IPRotationApprovalFilter, limit int64, pageToken string) ([]policy.Approval, string, error) {
	return r.policies.ListIPRotationApprovals(ctx, filter, limit, pageToken)
}

func (r *readOnlyIPRotationPolicy) GetIPRotationApproval(ctx context.Context, id string) (policy.Approval, error) {
	return r.policies.GetIPRotationApproval(ctx, id)
}

func (r *readOnlyIPRotationPolicy) ListIPRotationPolicyDecisions(ctx context.Context, serverID, episodeID string, limit int64, pageToken string) ([]policy.Decision, string, error) {
	return r.policies.ListIPRotationPolicyDecisions(ctx, serverID, episodeID, limit, pageToken)
}

func (r *readOnlyIPRotationPolicy) ListIPRotationPolicyEpisodes(ctx context.Context, serverID string, limit int64, pageToken string) ([]policy.EpisodeClaim, string, error) {
	return r.policies.ListIPRotationPolicyEpisodes(ctx, serverID, limit, pageToken)
}

func (r *readOnlyIPRotationPolicy) GetIPRotationConfig(ctx context.Context, serverID string) (IPRotationConfig, error) {
	return r.configs.GetIPRotationConfig(ctx, serverID)
}

var _ IPRotationPolicyReadStore = (*readOnlyIPRotationPolicy)(nil)

// IPRotationPolicyStoreOf returns the automation policy store behind st, looking
// through the status-view invalidation wrapper. Callers that hold a plain Store
// (the Connect API and the MCP layer do) use it to reach the narrow interface
// without widening Store itself.
func IPRotationPolicyStoreOf(st Store) (IPRotationPolicyStore, bool) {
	if p, ok := st.(IPRotationPolicyStore); ok {
		return p, true
	}
	if f, ok := st.(interface{ IPRotationPolicy() IPRotationPolicyStore }); ok {
		if p := f.IPRotationPolicy(); p != nil {
			return p, true
		}
	}
	return nil, false
}
