package store

import (
	"context"
	"errors"
	"time"

	"github.com/orvice/neo-line/internal/iprotation/policy"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// policyCollectionCursor holds the automation consumer's scan position.
const policyCollectionCursor = "ip_rotation_policy_consumer_cursor"

// policyCursorDocID is the fixed _id of the single cursor document. There is one
// consumer position per deployment: the cursor is a *hint* that bounds how much
// history a pass scans, never the correctness mechanism. Correctness comes from
// the unique (server_id, episode_id) claim, so a lost or rewound cursor costs
// repeated scans but can never cause a second action.
const policyCursorDocID = "consumer"

// IPRotationPolicyCursor is the consumer's persisted scan position: the
// received_at watermark of the newest event it has finished evaluating, plus
// the event ids already seen at exactly that timestamp.
//
// received_at is used rather than the event's own starts_at because the
// consumer scans by ingestion order, and the webhook receiver never backdates
// received_at. Event ids at the boundary timestamp are tracked because several
// events can share a received_at value; without them a pass could either skip
// an event or rescan one forever.
type IPRotationPolicyCursor struct {
	// ReceivedAt is the watermark. Zero means "start from the beginning".
	ReceivedAt time.Time `bson:"received_at,omitempty" json:"received_at,omitempty"`
	// SeenAtWatermark holds the event ids already evaluated at ReceivedAt.
	SeenAtWatermark []string `bson:"seen_at_watermark,omitempty" json:"seen_at_watermark,omitempty"`
	// Revision is a compare-and-set token, so two replicas cannot both advance
	// the cursor from the same position.
	Revision  uint64    `bson:"revision" json:"revision"`
	UpdatedAt time.Time `bson:"updated_at,omitempty" json:"updated_at,omitempty"`
}

func (s *MongoStore) policyCursor() *mongo.Collection {
	return s.database.Collection(policyCollectionCursor)
}

// GetIPRotationPolicyCursor returns the persisted scan position. A missing
// document yields the zero cursor, which means "scan from the beginning".
func (s *MongoStore) GetIPRotationPolicyCursor(ctx context.Context) (IPRotationPolicyCursor, error) {
	var c IPRotationPolicyCursor
	err := s.policyCursor().FindOne(ctx, bson.M{"_id": policyCursorDocID}).Decode(&c)
	if IsNotFound(err) {
		return IPRotationPolicyCursor{}, nil
	}
	return c, err
}

// AdvanceIPRotationPolicyCursor moves the scan position forward.
//
// The write is a compare-and-set on the revision the caller read, so two
// replicas racing the same pass cannot both win: the loser re-reads and simply
// rescans, which is harmless because re-evaluating an already claimed episode is
// a no-op. The watermark never moves backwards.
func (s *MongoStore) AdvanceIPRotationPolicyCursor(ctx context.Context, expectedRevision uint64, next IPRotationPolicyCursor) (IPRotationPolicyCursor, error) {
	now := time.Now().UTC()
	next.Revision = expectedRevision + 1
	next.UpdatedAt = now
	next.ReceivedAt = next.ReceivedAt.UTC()
	// Keep the boundary list bounded and deterministic; a stale boundary can only
	// cause a rescan, never a missed event.
	if len(next.SeenAtWatermark) > 256 {
		next.SeenAtWatermark = next.SeenAtWatermark[:256]
	}
	set := bson.M{
		"received_at":       next.ReceivedAt,
		"seen_at_watermark": next.SeenAtWatermark,
		"revision":          next.Revision,
		"updated_at":        next.UpdatedAt,
	}
	if expectedRevision == 0 {
		res, err := s.policyCursor().UpdateOne(ctx,
			bson.M{"_id": policyCursorDocID, "revision": bson.M{"$exists": false}},
			bson.M{"$set": set},
			options.UpdateOne().SetUpsert(true),
		)
		if err != nil {
			if mongo.IsDuplicateKeyError(err) {
				return IPRotationPolicyCursor{}, ErrIPRotationPolicyCursorConflict
			}
			return IPRotationPolicyCursor{}, err
		}
		if res.MatchedCount == 0 && res.UpsertedCount == 0 {
			return IPRotationPolicyCursor{}, ErrIPRotationPolicyCursorConflict
		}
		return next, nil
	}
	res, err := s.policyCursor().UpdateOne(ctx,
		bson.M{"_id": policyCursorDocID, "revision": expectedRevision},
		bson.M{"$set": set},
	)
	if err != nil {
		return IPRotationPolicyCursor{}, err
	}
	if res.MatchedCount == 0 {
		return IPRotationPolicyCursor{}, ErrIPRotationPolicyCursorConflict
	}
	return next, nil
}

// ErrIPRotationPolicyCursorConflict is returned when another replica advanced
// the scan position first. The caller re-reads and continues; nothing is lost.
var ErrIPRotationPolicyCursorConflict = errors.New("ip rotation policy consumer cursor was advanced concurrently")

// ReopenIPRotationApproval returns an approved-but-unexecuted approval to pending.
//
// It exists for exactly one situation: the approval was consumed, then recording
// the operation failed. Leaving it approved would show an approved rotation that
// never happened and can never be retried; leaving it rejected would be a lie. The
// compare-and-set requires status=approved and an empty operation_id, so it can
// never resurrect a request that already produced an operation, and it can never
// override a human decision.
func (s *MongoStore) ReopenIPRotationApproval(ctx context.Context, id string) (policy.Approval, error) {
	now := time.Now().UTC()
	var updated policy.Approval
	err := s.policyApprovals().FindOneAndUpdate(ctx,
		bson.M{
			"id":           id,
			"status":       string(policy.ApprovalApproved),
			"operation_id": bson.M{"$in": bson.A{nil, ""}},
		},
		bson.M{
			"$set": bson.M{
				"status":          string(policy.ApprovalPending),
				"decided_by":      "",
				"decided_at":      nil,
				"decision_reason": "",
				"updated_at":      now,
			},
		},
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

// CancelIPRotationApproval settles a pending approval as cancelled.
//
// It exists for the one lifecycle transition that must not need a human: when a
// resolved alert arrives, an approval created for that episode can never be
// legitimately approved, so it is cancelled rather than left decidable. The
// compare-and-set requires status=pending, so a human decision that already
// happened is never overwritten.
func (s *MongoStore) CancelIPRotationApproval(ctx context.Context, id, reason string) (policy.Approval, error) {
	now := time.Now().UTC()
	var updated policy.Approval
	err := s.policyApprovals().FindOneAndUpdate(ctx,
		bson.M{"id": id, "status": string(policy.ApprovalPending)},
		bson.M{"$set": bson.M{
			"status":          string(policy.ApprovalCancelled),
			"decision_reason": redactApprovalReason(reason),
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

// CancelPendingIPRotationApprovalForEpisode cancels the pending approval of one
// alert lifecycle, if any. It reports whether a request was actually cancelled,
// so the caller only writes an audit record when something changed.
func (s *MongoStore) CancelPendingIPRotationApprovalForEpisode(ctx context.Context, serverID, episodeID, reason string) (policy.Approval, bool, error) {
	a, err := s.FindIPRotationApprovalByEpisode(ctx, serverID, episodeID)
	if err != nil {
		if errors.Is(err, ErrIPRotationApprovalNotFound) {
			return policy.Approval{}, false, nil
		}
		return policy.Approval{}, false, err
	}
	if a.Status != policy.ApprovalPending {
		return a, false, nil
	}
	cancelled, err := s.CancelIPRotationApproval(ctx, a.ID, reason)
	if err != nil {
		if errors.Is(err, ErrIPRotationApprovalConflict) {
			// A human decided it first; that decision stands.
			return a, false, nil
		}
		return policy.Approval{}, false, err
	}
	return cancelled, true, nil
}
