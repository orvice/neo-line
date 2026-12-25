package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Collection and index names. Tests and operators refer to them; do not rename
// casually.
const (
	policyCollectionPolicies  = "ip_rotation_policies"
	policyCollectionGlobal    = "ip_rotation_policy_global"
	policyCollectionAutoAuth  = "ip_rotation_auto_authorizations"
	policyCollectionApprovals = "ip_rotation_approvals"
	policyCollectionEpisodes  = "ip_rotation_policy_episodes"
	policyCollectionDecisions = "ip_rotation_policy_decisions"

	policyIdxPoliciesServer        = "uniq_server_id"
	policyIdxAutoAuthServer        = "uniq_server_id"
	policyIdxApprovalID            = "uniq_id"
	policyIdxApprovalServerEpisode = "uniq_server_episode"
	policyIdxApprovalServerStatus  = "server_status_created_desc"
	policyIdxApprovalPendingExpiry = "pending_expires_at"
	policyIdxEpisodeServerEpisode  = "uniq_server_episode"
	policyIdxEpisodeServer         = "server_claimed_desc"
	policyIdxDecisionID            = "uniq_id"
	policyIdxDecisionServer        = "server_decided_desc"
	policyIdxDecisionEpisode       = "episode_decided_desc"

	// policyGlobalDocID is the fixed _id of the single global-pause document,
	// so the unique index and the upsert can never create a second one.
	policyGlobalDocID = "global"
)

var (
	// ErrIPRotationPolicyNotFound is returned when a Server has no policy. It is
	// distinct from mongo.ErrNoDocuments so callers outside the package do not
	// depend on the driver.
	ErrIPRotationPolicyNotFound = errors.New("ip rotation policy not found")
	// ErrIPRotationPolicyConflict is returned when a policy write lost an
	// optimistic-concurrency race; the caller should re-read and retry.
	ErrIPRotationPolicyConflict = errors.New("ip rotation policy was modified concurrently")
	// ErrIPRotationAutoAuthNotFound is returned when no grant exists.
	ErrIPRotationAutoAuthNotFound = errors.New("ip rotation auto authorization not found")
	// ErrIPRotationApprovalNotFound is returned when an approval id is unknown.
	ErrIPRotationApprovalNotFound = errors.New("ip rotation approval not found")
	// ErrIPRotationApprovalConflict is returned when an approval was decided by
	// another writer, or when its one execution was already claimed.
	ErrIPRotationApprovalConflict = errors.New("ip rotation approval was already decided or executed")
	// ErrIPRotationEpisodeClaimed is returned when (server_id, episode_id)
	// already has a claim, which is what makes a lifecycle at-most-once.
	ErrIPRotationEpisodeClaimed = errors.New("ip rotation policy episode was already claimed")
	// ErrIPRotationDecisionNotFound is returned when a decision id is unknown.
	ErrIPRotationDecisionNotFound = errors.New("ip rotation policy decision not found")
	// ErrIPRotationGlobalPauseConflict is returned when an emergency stop was
	// asked to match an expected revision that no longer holds.
	ErrIPRotationGlobalPauseConflict = errors.New("ip rotation global pause was modified concurrently")
)

func (s *MongoStore) policyPolicies() *mongo.Collection {
	return s.database.Collection(policyCollectionPolicies)
}
func (s *MongoStore) policyGlobal() *mongo.Collection {
	return s.database.Collection(policyCollectionGlobal)
}
func (s *MongoStore) policyAutoAuth() *mongo.Collection {
	return s.database.Collection(policyCollectionAutoAuth)
}
func (s *MongoStore) policyApprovals() *mongo.Collection {
	return s.database.Collection(policyCollectionApprovals)
}
func (s *MongoStore) policyEpisodes() *mongo.Collection {
	return s.database.Collection(policyCollectionEpisodes)
}
func (s *MongoStore) policyDecisions() *mongo.Collection {
	return s.database.Collection(policyCollectionDecisions)
}

// policyIndexes is the storage contract of the automation policy. The three
// unique indexes are the safety story, not an optimisation:
//
//   - one policy per Server (uniq_server_id);
//   - one approval request per (server_id, episode_id), so a lifecycle can never
//     produce two requests even under a concurrent race;
//   - one claim per (server_id, episode_id), which is what makes "at most one
//     action per alert lifecycle" a database guarantee rather than an
//     application convention.
func policyIndexes() []struct {
	coll    func(*MongoStore) *mongo.Collection
	indexes []mongo.IndexModel
} {
	return []struct {
		coll    func(*MongoStore) *mongo.Collection
		indexes []mongo.IndexModel
	}{
		{
			coll: (*MongoStore).policyPolicies,
			indexes: []mongo.IndexModel{{
				Keys:    bson.D{{Key: "server_id", Value: 1}},
				Options: options.Index().SetUnique(true).SetName(policyIdxPoliciesServer),
			}},
		},
		{
			coll: (*MongoStore).policyGlobal,
			// No index is created here: the single global-pause document is
			// guaranteed by its fixed _id, which MongoDB already indexes uniquely.
			// Declaring a unique index on _id is rejected by the server.
			indexes: nil,
		},
		{
			coll: (*MongoStore).policyAutoAuth,
			indexes: []mongo.IndexModel{{
				Keys:    bson.D{{Key: "server_id", Value: 1}},
				Options: options.Index().SetUnique(true).SetName(policyIdxAutoAuthServer),
			}},
		},
		{
			coll: (*MongoStore).policyApprovals,
			indexes: []mongo.IndexModel{
				{
					Keys:    bson.D{{Key: "id", Value: 1}},
					Options: options.Index().SetUnique(true).SetName(policyIdxApprovalID),
				},
				{
					Keys:    bson.D{{Key: "server_id", Value: 1}, {Key: "episode_id", Value: 1}},
					Options: options.Index().SetUnique(true).SetName(policyIdxApprovalServerEpisode),
				},
				{
					Keys:    bson.D{{Key: "server_id", Value: 1}, {Key: "status", Value: 1}, {Key: "created_at", Value: -1}},
					Options: options.Index().SetName(policyIdxApprovalServerStatus),
				},
				{
					// Partial so the index stays tiny: only pending requests can
					// expire, and a decided one must never be swept.
					Keys: bson.D{{Key: "expires_at", Value: 1}},
					Options: options.Index().SetName(policyIdxApprovalPendingExpiry).
						SetPartialFilterExpression(bson.M{"status": string(policy.ApprovalPending)}),
				},
			},
		},
		{
			coll: (*MongoStore).policyEpisodes,
			indexes: []mongo.IndexModel{
				{
					Keys:    bson.D{{Key: "server_id", Value: 1}, {Key: "episode_id", Value: 1}},
					Options: options.Index().SetUnique(true).SetName(policyIdxEpisodeServerEpisode),
				},
				{
					Keys:    bson.D{{Key: "server_id", Value: 1}, {Key: "claimed_at", Value: -1}},
					Options: options.Index().SetName(policyIdxEpisodeServer),
				},
			},
		},
		{
			coll: (*MongoStore).policyDecisions,
			indexes: []mongo.IndexModel{
				{
					Keys:    bson.D{{Key: "id", Value: 1}},
					Options: options.Index().SetUnique(true).SetName(policyIdxDecisionID),
				},
				{
					Keys:    bson.D{{Key: "server_id", Value: 1}, {Key: "decided_at", Value: -1}},
					Options: options.Index().SetName(policyIdxDecisionServer),
				},
				{
					Keys:    bson.D{{Key: "episode_id", Value: 1}, {Key: "decided_at", Value: -1}},
					Options: options.Index().SetName(policyIdxDecisionEpisode),
				},
			},
		},
	}
}

// EnsureIPRotationPolicyIndexes creates the indexes of the automation policy
// collections. It is idempotent and safe to run on every start.
func (s *MongoStore) EnsureIPRotationPolicyIndexes(ctx context.Context) error {
	for _, set := range policyIndexes() {
		if len(set.indexes) == 0 {
			continue
		}
		if _, err := set.coll(s).Indexes().CreateMany(ctx, set.indexes); err != nil {
			return err
		}
	}
	return nil
}

// EnsureIPRotationPolicyCursorIndexes creates the cursor collection's indexes.
// The cursor is a single fixed-_id document, so only the timestamp index used by
// operators to inspect consumer lag is created.
func (s *MongoStore) EnsureIPRotationPolicyCursorIndexes(ctx context.Context) error {
	_, err := s.policyCursor().Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "received_at", Value: -1}},
		Options: options.Index().SetName("received_at_desc"),
	})
	return err
}

// GetIPRotationPolicy returns the Server's policy, or
// ErrIPRotationPolicyNotFound. A missing document means the mode is disabled.
func (s *MongoStore) GetIPRotationPolicy(ctx context.Context, serverID string) (policy.Policy, error) {
	var p policy.Policy
	err := s.policyPolicies().FindOne(ctx, bson.M{"server_id": serverID}).Decode(&p)
	if IsNotFound(err) {
		return policy.Policy{}, ErrIPRotationPolicyNotFound
	}
	return p, err
}

// ListIPRotationPolicies returns policies newest first.
func (s *MongoStore) ListIPRotationPolicies(ctx context.Context, limit int64, pageToken string) ([]policy.Policy, string, error) {
	return findPage[policy.Policy](ctx, s.policyPolicies(), bson.M{}, limit, pageToken,
		bson.D{{Key: "updated_at", Value: -1}, {Key: "_id", Value: -1}})
}

// UpsertIPRotationPolicy creates or replaces a Server's policy.
//
// expectedRevision is the optimistic-concurrency token: zero creates, and any
// other value replaces exactly that revision. A create that races an existing
// document, or a replace that races a newer revision, returns
// ErrIPRotationPolicyConflict. Every successful write bumps Revision.
func (s *MongoStore) UpsertIPRotationPolicy(ctx context.Context, p policy.Policy, expectedRevision uint64) (policy.Policy, error) {
	now := time.Now().UTC()
	p, err := policy.NormalizePolicy(p, now)
	if err != nil {
		return policy.Policy{}, err
	}
	ok, err := s.serverExists(ctx, p.ServerID)
	if err != nil {
		return policy.Policy{}, err
	}
	if !ok {
		return policy.Policy{}, ErrInvalidServerIDs
	}
	if len(p.NotifyGroupIDs) > 0 {
		if err := s.validateNotifyGroupIDs(ctx, p.NotifyGroupIDs); err != nil {
			return policy.Policy{}, err
		}
	}
	if expectedRevision == 0 {
		p.Revision = 1
		if _, err := s.policyPolicies().InsertOne(ctx, p); err != nil {
			if mongo.IsDuplicateKeyError(err) {
				return policy.Policy{}, ErrIPRotationPolicyConflict
			}
			return policy.Policy{}, err
		}
		return p, nil
	}
	existing, err := s.GetIPRotationPolicy(ctx, p.ServerID)
	if err != nil {
		return policy.Policy{}, err
	}
	p.Revision = expectedRevision + 1
	p.CreatedAt = existing.CreatedAt
	res, err := s.policyPolicies().ReplaceOne(ctx, bson.M{"server_id": p.ServerID, "revision": expectedRevision}, p)
	if err != nil {
		return policy.Policy{}, err
	}
	if res.MatchedCount == 0 {
		return policy.Policy{}, ErrIPRotationPolicyConflict
	}
	return p, nil
}

// DeleteIPRotationPolicy removes a Server's policy. Approvals, claims and
// decisions are history and are kept. Deleting a policy is equivalent to
// disabling it: nothing is acted on afterwards.
func (s *MongoStore) DeleteIPRotationPolicy(ctx context.Context, serverID string) error {
	res, err := s.policyPolicies().DeleteOne(ctx, bson.M{"server_id": serverID})
	if err != nil {
		return err
	}
	if res.DeletedCount == 0 {
		return ErrIPRotationPolicyNotFound
	}
	return nil
}

// SetIPRotationPolicyPaused pauses or resumes one Server's policy. Pausing keeps
// mode and match rules intact, so resuming restores the exact previous
// behaviour.
func (s *MongoStore) SetIPRotationPolicyPaused(ctx context.Context, serverID string, paused bool, actor, reason string) (policy.Policy, error) {
	p, err := s.GetIPRotationPolicy(ctx, serverID)
	if err != nil {
		return policy.Policy{}, err
	}
	now := time.Now().UTC()
	p.Paused = paused
	p.PausedBy = actor
	p.PauseReason = reason
	p.PausedAt = nil
	next, err := policy.NormalizePolicy(p, now)
	if err != nil {
		return policy.Policy{}, err
	}
	next.Revision = p.Revision + 1
	next.CreatedAt = p.CreatedAt
	res, err := s.policyPolicies().ReplaceOne(ctx, bson.M{"server_id": serverID, "revision": p.Revision}, next)
	if err != nil {
		return policy.Policy{}, err
	}
	if res.MatchedCount == 0 {
		return policy.Policy{}, ErrIPRotationPolicyConflict
	}
	return next, nil
}

// GetIPRotationGlobalPause returns the global pause document. A missing document
// means "not paused", which is the safe default: no emergency stop has been
// requested.
func (s *MongoStore) GetIPRotationGlobalPause(ctx context.Context) (policy.GlobalPause, error) {
	var p policy.GlobalPause
	err := s.policyGlobal().FindOne(ctx, bson.M{"_id": policyGlobalDocID}).Decode(&p)
	if IsNotFound(err) {
		return policy.GlobalPause{}, nil
	}
	return p, err
}

// SetIPRotationGlobalPause pauses or resumes automation for every Server.
//
// An emergency stop must never fail because of a concurrent edit, so
// expectedRevision is optional: zero means "whatever it is now". A non-zero
// value is honoured as a compare-and-set for callers that want it.
//
// With expectedRevision == 0 the write is a single atomic upsert with $inc, not a
// read-modify-write retry loop. That distinction is the whole point: an emergency
// stop pressed by several operators at once must not fail, and a bounded retry
// loop over a CAS can exhaust under contention and tell one of them the stop
// failed. An unconditional $inc cannot conflict at all, and it still records one
// revision bump per successful stop.
func (s *MongoStore) SetIPRotationGlobalPause(ctx context.Context, paused bool, actor, reason string, expectedRevision uint64) (policy.GlobalPause, error) {
	if expectedRevision == 0 {
		return s.setGlobalPauseUnconditional(ctx, paused, actor, reason)
	}
	// A caller that supplied a revision asked for a real compare-and-set, so a
	// lost race is reported rather than papered over. One attempt is enough: the
	// retry loop only ever existed to protect the no-revision emergency path.
	next, err := s.setGlobalPauseOnce(ctx, paused, actor, reason, expectedRevision)
	if err != nil {
		return policy.GlobalPause{}, err
	}
	return next, nil
}

// setGlobalPauseUnconditional writes the pause document without a revision
// precondition, so concurrent emergency stops all succeed.
func (s *MongoStore) setGlobalPauseUnconditional(ctx context.Context, paused bool, actor, reason string) (policy.GlobalPause, error) {
	now := time.Now().UTC()
	next, err := policy.NormalizeGlobalPause(policy.GlobalPause{
		Paused: paused, PausedBy: actor, Reason: reason,
	}, now)
	if err != nil {
		return policy.GlobalPause{}, err
	}
	update := bson.M{
		"$set": bson.M{
			"paused":     next.Paused,
			"paused_by":  next.PausedBy,
			"paused_at":  next.PausedAt,
			"reason":     next.Reason,
			"updated_at": next.UpdatedAt,
		},
		"$inc": bson.M{"revision": 1},
	}
	var stored policy.GlobalPause
	err = s.policyGlobal().FindOneAndUpdate(ctx,
		bson.M{"_id": policyGlobalDocID},
		update,
		options.FindOneAndUpdate().SetUpsert(true).SetReturnDocument(options.After),
	).Decode(&stored)
	if err != nil {
		// Two concurrent upserts of the same fixed _id can race on the insert; the
		// loser retries against the now-existing document, where $inc always
		// applies.
		if mongo.IsDuplicateKeyError(err) {
			err = s.policyGlobal().FindOneAndUpdate(ctx,
				bson.M{"_id": policyGlobalDocID},
				update,
				options.FindOneAndUpdate().SetReturnDocument(options.After),
			).Decode(&stored)
		}
		if err != nil {
			return policy.GlobalPause{}, err
		}
	}
	// NormalizeGlobalPause fills PausedAt from the clock; the stored value is the
	// authority for everything else, so return it as read back.
	return stored, nil
}

// setGlobalPauseOnce performs a real compare-and-set for a caller that supplied a
// revision. It is only reachable with a non-zero expectedRevision; the emergency
// path never gets here.
func (s *MongoStore) setGlobalPauseOnce(ctx context.Context, paused bool, actor, reason string, expectedRevision uint64) (policy.GlobalPause, error) {
	current, err := s.GetIPRotationGlobalPause(ctx)
	if err != nil {
		return policy.GlobalPause{}, err
	}
	if current.Revision != expectedRevision {
		return policy.GlobalPause{}, ErrIPRotationGlobalPauseConflict
	}
	next, err := policy.NormalizeGlobalPause(policy.GlobalPause{
		Paused: paused, PausedBy: actor, Reason: reason,
	}, time.Now().UTC())
	if err != nil {
		return policy.GlobalPause{}, err
	}
	next.Revision = current.Revision + 1
	res, err := s.policyGlobal().ReplaceOne(ctx,
		bson.M{"_id": policyGlobalDocID, "revision": current.Revision},
		bson.M{
			"_id":        policyGlobalDocID,
			"paused":     next.Paused,
			"paused_by":  next.PausedBy,
			"paused_at":  next.PausedAt,
			"reason":     next.Reason,
			"revision":   next.Revision,
			"updated_at": next.UpdatedAt,
		},
	)
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return policy.GlobalPause{}, ErrIPRotationGlobalPauseConflict
		}
		return policy.GlobalPause{}, err
	}
	if res.MatchedCount == 0 {
		return policy.GlobalPause{}, ErrIPRotationGlobalPauseConflict
	}
	return next, nil
}

// GetIPRotationAutoAuthorization returns the Server's grant, or
// ErrIPRotationAutoAuthNotFound. The returned value is the stored grant; its
// live state is derived with policy.AutoAuthorization.State.
func (s *MongoStore) GetIPRotationAutoAuthorization(ctx context.Context, serverID string) (policy.AutoAuthorization, error) {
	var a policy.AutoAuthorization
	err := s.policyAutoAuth().FindOne(ctx, bson.M{"server_id": serverID}).Decode(&a)
	if IsNotFound(err) {
		return policy.AutoAuthorization{}, ErrIPRotationAutoAuthNotFound
	}
	return a, err
}

// GrantIPRotationAutoAuthorization records or replaces the explicit permission
// ModeAutomatic needs, bound to the Server's current IPRotationConfig revision.
//
// Granting replaces any previous grant, including a revoked one: the new grant
// always binds the live config revision, so a config change in between can never
// be silently authorised by an old decision.
func (s *MongoStore) GrantIPRotationAutoAuthorization(ctx context.Context, serverID, grantedBy string, expiresAt *time.Time, reason string) (policy.AutoAuthorization, error) {
	cfg, err := s.GetIPRotationConfig(ctx, serverID)
	if err != nil {
		if IsNotFound(err) {
			return policy.AutoAuthorization{}, fmt.Errorf("%w: the Server has no rotation config", policy.ErrInvalidAutoAuthorization)
		}
		return policy.AutoAuthorization{}, err
	}
	now := time.Now().UTC()
	grant, err := policy.NormalizeGrant(policy.AutoAuthorization{
		ServerID: serverID, GrantedBy: grantedBy, ExpiresAt: expiresAt, Reason: reason,
	}, cfg.Revision, now)
	if err != nil {
		return policy.AutoAuthorization{}, err
	}
	if existing, gerr := s.GetIPRotationAutoAuthorization(ctx, serverID); gerr == nil {
		grant.Revision = existing.Revision + 1
	} else if !errors.Is(gerr, ErrIPRotationAutoAuthNotFound) {
		return policy.AutoAuthorization{}, gerr
	}
	if _, err := s.policyAutoAuth().ReplaceOne(ctx, bson.M{"server_id": serverID}, grant,
		options.Replace().SetUpsert(true)); err != nil {
		return policy.AutoAuthorization{}, err
	}
	return grant, nil
}

// RevokeIPRotationAutoAuthorization revokes the Server's grant. Revoking twice is
// idempotent and keeps the original revoker, so an operator retry never rewrites
// history. Revoking a grant that does not exist returns
// ErrIPRotationAutoAuthNotFound.
func (s *MongoStore) RevokeIPRotationAutoAuthorization(ctx context.Context, serverID, revokedBy, reason string) (policy.AutoAuthorization, error) {
	existing, err := s.GetIPRotationAutoAuthorization(ctx, serverID)
	if err != nil {
		return policy.AutoAuthorization{}, err
	}
	now := time.Now().UTC()
	next, err := policy.NormalizeRevoke(existing, revokedBy, now)
	if err != nil {
		return policy.AutoAuthorization{}, err
	}
	if next.RevokeReason == "" {
		next.RevokeReason = iprotation.RedactSummary(reason)
	}
	if _, err := s.policyAutoAuth().ReplaceOne(ctx, bson.M{"server_id": serverID}, next); err != nil {
		return policy.AutoAuthorization{}, err
	}
	return next, nil
}

// PullNotifyGroupFromPolicies removes a deleted NotifyGroup id from every
// policy. It mirrors what DeleteNotifyGroup does for monitor groups and managed
// certificates: the reference is pulled so a stale id can never silently swallow
// a notification.
func (s *MongoStore) PullNotifyGroupFromPolicies(ctx context.Context, notifyGroupID string) error {
	_, err := s.policyPolicies().UpdateMany(ctx,
		bson.M{"notify_group_ids": notifyGroupID},
		bson.M{"$pull": bson.M{"notify_group_ids": notifyGroupID}, "$inc": bson.M{"revision": 1}},
	)
	return err
}

// CreateIPRotationApproval records one pending approval request. The unique
// (server_id, episode_id) index makes a second request for the same alert
// lifecycle impossible; the caller sees ErrIPRotationEpisodeClaimed.
func (s *MongoStore) CreateIPRotationApproval(ctx context.Context, a policy.Approval) (policy.Approval, error) {
	now := time.Now().UTC()
	// Assign the id before normalization: NormalizeApproval rejects an empty id, so
	// generating it afterwards would be unreachable code.
	if strings.TrimSpace(a.ID) == "" {
		a.ID = "iprap_" + uuid.NewString()
	}
	ttl := time.Duration(0)
	if !a.ExpiresAt.IsZero() {
		ttl = a.ExpiresAt.Sub(now)
	}
	normalized, err := policy.NormalizeApproval(a, ttl, now)
	if err != nil {
		return policy.Approval{}, err
	}
	if _, err := s.policyApprovals().InsertOne(ctx, normalized); err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return policy.Approval{}, ErrIPRotationEpisodeClaimed
		}
		return policy.Approval{}, err
	}
	return normalized, nil
}

// GetIPRotationApproval returns one approval request, settling an expired
// pending request to ApprovalExpired on the way out so the audit always explains
// why a request stopped being decidable.
func (s *MongoStore) GetIPRotationApproval(ctx context.Context, id string) (policy.Approval, error) {
	var a policy.Approval
	err := s.policyApprovals().FindOne(ctx, bson.M{"id": id}).Decode(&a)
	if IsNotFound(err) {
		return policy.Approval{}, ErrIPRotationApprovalNotFound
	}
	if err != nil {
		return policy.Approval{}, err
	}
	return s.settleExpiredApproval(ctx, a), nil
}

// FindIPRotationApprovalByEpisode returns the approval of one alert lifecycle,
// or ErrIPRotationApprovalNotFound.
func (s *MongoStore) FindIPRotationApprovalByEpisode(ctx context.Context, serverID, episodeID string) (policy.Approval, error) {
	var a policy.Approval
	err := s.policyApprovals().FindOne(ctx, bson.M{"server_id": serverID, "episode_id": episodeID}).Decode(&a)
	if IsNotFound(err) {
		return policy.Approval{}, ErrIPRotationApprovalNotFound
	}
	if err != nil {
		return policy.Approval{}, err
	}
	return s.settleExpiredApproval(ctx, a), nil
}

// settleExpiredApproval writes the ApprovalExpired terminal state for a pending
// request that is past its expiry. The write is a compare-and-set on
// (status=pending, expires_at<=now) so two readers cannot both settle it and a
// concurrently approved request is never overwritten.
func (s *MongoStore) settleExpiredApproval(ctx context.Context, a policy.Approval) policy.Approval {
	now := time.Now().UTC()
	if !a.Expired(now) {
		return a
	}
	var updated policy.Approval
	err := s.policyApprovals().FindOneAndUpdate(ctx,
		bson.M{"id": a.ID, "status": string(policy.ApprovalPending), "expires_at": bson.M{"$lte": now}},
		bson.M{"$set": bson.M{
			"status":     string(policy.ApprovalExpired),
			"updated_at": now,
		}},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&updated)
	if err != nil {
		// The request was decided concurrently; the stored value is authoritative
		// and the caller re-reads it on its next access.
		return a
	}
	return updated
}

// ListIPRotationApprovals returns approval requests newest first, optionally
// filtered by Server and status.
func (s *MongoStore) ListIPRotationApprovals(ctx context.Context, filter IPRotationApprovalFilter, limit int64, pageToken string) ([]policy.Approval, string, error) {
	query := bson.M{}
	if filter.ServerID != "" {
		query["server_id"] = filter.ServerID
	}
	if filter.Status != "" {
		query["status"] = string(filter.Status)
	}
	items, next, err := findPage[policy.Approval](ctx, s.policyApprovals(), query, limit, pageToken,
		bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: -1}})
	if err != nil {
		return nil, "", err
	}
	now := time.Now().UTC()
	for i := range items {
		if items[i].Expired(now) {
			items[i] = s.settleExpiredApproval(ctx, items[i])
		}
	}
	return items, next, nil
}

// IPRotationApprovalFilter narrows an approval list. The zero value lists every
// request.
type IPRotationApprovalFilter struct {
	ServerID string
	Status   policy.ApprovalStatus
}

// DecideIPRotationApproval moves a pending approval to approved or rejected as a
// compare-and-set, so exactly one human decision can ever win.
//
// The filter requires status=pending and an unexpired expires_at: a request that
// expired between the caller's read and this write is refused instead of being
// executed on a stale approval.
func (s *MongoStore) DecideIPRotationApproval(ctx context.Context, id, actor, reason string, to policy.ApprovalStatus) (policy.Approval, error) {
	current, err := s.GetIPRotationApproval(ctx, id)
	if err != nil {
		return policy.Approval{}, err
	}
	now := time.Now().UTC()
	decision, err := policy.NormalizeDecision(current, to, actor, reason, now)
	if err != nil {
		return policy.Approval{}, err
	}
	var updated policy.Approval
	err = s.policyApprovals().FindOneAndUpdate(ctx,
		bson.M{"id": id, "status": string(policy.ApprovalPending), "expires_at": bson.M{"$gt": now}},
		bson.M{"$set": bson.M{
			"status":          string(decision.To),
			"decided_by":      decision.Actor,
			"decided_at":      now,
			"decision_reason": decision.Reason,
			"updated_at":      now,
		}},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&updated)
	if IsNotFound(err) {
		return policy.Approval{}, ErrIPRotationApprovalConflict
	}
	if err != nil {
		return policy.Approval{}, err
	}
	return updated, nil
}

// ClaimIPRotationApprovalExecution marks an approved approval as executed by
// attaching the operation id, as a compare-and-set that also requires
// operation_id to be empty. Exactly one caller can win, which is what keeps one
// approval to one operation.
func (s *MongoStore) ClaimIPRotationApprovalExecution(ctx context.Context, id, operationID string) (policy.Approval, error) {
	if strings.TrimSpace(operationID) == "" {
		return policy.Approval{}, errors.New("operation_id is required")
	}
	var updated policy.Approval
	err := s.policyApprovals().FindOneAndUpdate(ctx,
		bson.M{
			"id":           id,
			"status":       string(policy.ApprovalApproved),
			"operation_id": bson.M{"$in": bson.A{nil, ""}},
		},
		bson.M{"$set": bson.M{"operation_id": operationID, "updated_at": time.Now().UTC()}},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&updated)
	if IsNotFound(err) {
		return policy.Approval{}, ErrIPRotationApprovalConflict
	}
	if err != nil {
		return policy.Approval{}, err
	}
	return updated, nil
}

// ClaimIPRotationPolicyEpisode records the at-most-once claim of one alert
// lifecycle on one Server.
//
// The unique (server_id, episode_id) index is the authority: the first writer
// wins and every other writer, in this process or another replica, gets
// ErrIPRotationEpisodeClaimed. No in-process lock is involved.
func (s *MongoStore) ClaimIPRotationPolicyEpisode(ctx context.Context, c policy.EpisodeClaim) (policy.EpisodeClaim, error) {
	if c.ID == "" {
		c.ID = "iprec_" + uuid.NewString()
	}
	normalized, err := policy.NormalizeClaim(c, time.Now().UTC())
	if err != nil {
		return policy.EpisodeClaim{}, err
	}
	if _, err := s.policyEpisodes().InsertOne(ctx, normalized); err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return policy.EpisodeClaim{}, ErrIPRotationEpisodeClaimed
		}
		return policy.EpisodeClaim{}, err
	}
	return normalized, nil
}

// GetIPRotationPolicyEpisode returns the claim of one alert lifecycle, or
// mongo.ErrNoDocuments.
func (s *MongoStore) GetIPRotationPolicyEpisode(ctx context.Context, serverID, episodeID string) (policy.EpisodeClaim, error) {
	var c policy.EpisodeClaim
	err := s.policyEpisodes().FindOne(ctx, bson.M{"server_id": serverID, "episode_id": episodeID}).Decode(&c)
	return c, err
}

// ReleaseIPRotationPolicyEpisodeClaim removes a claim that produced no action.
//
// It exists for exactly one situation: the action failed before anything was
// recorded (for example the operation insert hit a transient store error), so the
// episode never actually acted and must stay eligible. It is deliberately
// narrow — it deletes by id and is only called on paths that provably acted on
// nothing — because deleting a claim that did act would re-open the lifecycle for
// a second action.
func (s *MongoStore) ReleaseIPRotationPolicyEpisodeClaim(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	_, err := s.policyEpisodes().DeleteOne(ctx, bson.M{"id": id})
	return err
}

// ListIPRotationPolicyEpisodes returns a Server's claims newest first.
func (s *MongoStore) ListIPRotationPolicyEpisodes(ctx context.Context, serverID string, limit int64, pageToken string) ([]policy.EpisodeClaim, string, error) {
	query := bson.M{}
	if serverID != "" {
		query["server_id"] = serverID
	}
	return findPage[policy.EpisodeClaim](ctx, s.policyEpisodes(), query, limit, pageToken,
		bson.D{{Key: "claimed_at", Value: -1}, {Key: "_id", Value: -1}})
}

// AppendIPRotationPolicyDecision records one redacted decision audit entry.
func (s *MongoStore) AppendIPRotationPolicyDecision(ctx context.Context, d policy.Decision) (policy.Decision, error) {
	if d.ID == "" {
		d.ID = "iprpd_" + uuid.NewString()
	}
	normalized, err := policy.NormalizeDecisionRecord(d, time.Now().UTC())
	if err != nil {
		return policy.Decision{}, err
	}
	if _, err := s.policyDecisions().InsertOne(ctx, normalized); err != nil {
		return policy.Decision{}, err
	}
	return normalized, nil
}

// GetIPRotationPolicyDecision returns one decision audit entry.
func (s *MongoStore) GetIPRotationPolicyDecision(ctx context.Context, id string) (policy.Decision, error) {
	var d policy.Decision
	err := s.policyDecisions().FindOne(ctx, bson.M{"id": id}).Decode(&d)
	if IsNotFound(err) {
		return policy.Decision{}, ErrIPRotationDecisionNotFound
	}
	return d, err
}

// ListIPRotationPolicyDecisions returns decision audit entries newest first,
// optionally filtered by Server and alert lifecycle.
func (s *MongoStore) ListIPRotationPolicyDecisions(ctx context.Context, serverID, episodeID string, limit int64, pageToken string) ([]policy.Decision, string, error) {
	query := bson.M{}
	if serverID != "" {
		query["server_id"] = serverID
	}
	if episodeID != "" {
		query["episode_id"] = episodeID
	}
	return findPage[policy.Decision](ctx, s.policyDecisions(), query, limit, pageToken,
		bson.D{{Key: "decided_at", Value: -1}, {Key: "_id", Value: -1}})
}

// redactApprovalReason redacts and caps an operator- or system-supplied
// approval reason before it is persisted.
func redactApprovalReason(reason string) string {
	return iprotation.RedactSummary(reason)
}

// GetIPRotationPolicyEngineState assembles the complete "may automation act at
// all" snapshot for one Server: its policy (or the absence of one), the global
// pause, the auto-authorization and the live config revision. The evaluation
// engine reads it once per pass so every guard sees the same view.
func (s *MongoStore) GetIPRotationPolicyEngineState(ctx context.Context, serverID string, now time.Time) (policy.EngineState, error) {
	state := policy.EngineState{Now: now.UTC()}
	p, err := s.GetIPRotationPolicy(ctx, serverID)
	switch {
	case err == nil:
		state.Policy, state.HasPolicy = p, true
	case errors.Is(err, ErrIPRotationPolicyNotFound):
		state.Policy = policy.Policy{ServerID: serverID, Mode: policy.ModeDisabled}
	default:
		return policy.EngineState{}, err
	}
	gp, err := s.GetIPRotationGlobalPause(ctx)
	if err != nil {
		return policy.EngineState{}, err
	}
	state.GlobalPause = gp
	if cfg, cerr := s.GetIPRotationConfig(ctx, serverID); cerr == nil {
		state.ConfigRevision = cfg.Revision
	} else if !IsNotFound(cerr) {
		return policy.EngineState{}, cerr
	}
	if grant, gerr := s.GetIPRotationAutoAuthorization(ctx, serverID); gerr == nil {
		state.AutoAuth = grant
	} else if !errors.Is(gerr, ErrIPRotationAutoAuthNotFound) {
		return policy.EngineState{}, gerr
	}
	return state, nil
}
