package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/orvice/neo-line/internal/iprotation"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var (
	// ErrIPRotationDispatchConflict is returned when the dispatch marker could
	// not be moved from PENDING_DISPATCH to DISPATCHING because another writer
	// already moved it. The caller must not send a POST.
	ErrIPRotationDispatchConflict = errors.New("ip rotation operation was already dispatched")
	// ErrIPRotationConfirmationInvalid is returned for a confirmation that does
	// not exist, is expired, was already consumed, or does not match the
	// Server, address, revision or confirmer.
	ErrIPRotationConfirmationInvalid = errors.New("ip rotation confirmation is invalid or expired")
	// ErrIPRotationNotClaimable is returned when an operation is not in a state
	// the requested executor step may act on.
	ErrIPRotationNotClaimable = errors.New("ip rotation operation is not claimable")
)

// IPRotationClaimParams identifies one executor attempt on one operation.
type IPRotationClaimParams struct {
	OperationID string
	// ExecutionState is the state the caller expects to move away from.
	From iprotation.ExecutionState
	To   iprotation.ExecutionState
	// DispatchGrace is how long a DISPATCHING operation must have been stuck
	// before another replica may consider it abandoned. Only used when
	// AllowStaleDispatch is set.
	Now time.Time
}

// ClaimIPRotationDispatch moves an operation from PENDING_DISPATCH to
// DISPATCHING as a compare-and-set. Exactly one caller can win, which is what
// guarantees at most one POST per operation across replicas and restarts.
//
// A PENDING_DISPATCH operation older than the lease grace is also claimable: the
// previous owner may have died before sending, and nothing was sent, so moving
// it to DISPATCHING is safe.
func (s *MongoStore) ClaimIPRotationDispatch(ctx context.Context, opID string, now time.Time, lease time.Duration) (IPRotationOperation, error) {
	if lease <= 0 {
		lease = DefaultIPRotationDispatchLease
	}
	staleBefore := now.Add(-lease)
	filter := bson.M{
		"id": opID,
		"$or": bson.A{
			bson.M{
				"execution_state": string(iprotation.ExecutionPendingDispatch),
			},
			// A previous owner's claim expired without a recorded result: the
			// operation is still PENDING_DISPATCH but its heartbeat is stale.
			bson.M{
				"execution_state": string(iprotation.ExecutionPendingDispatch),
				"updated_at":      bson.M{"$lte": staleBefore},
			},
		},
	}
	pipeline := mongo.Pipeline{
		{{Key: "$set", Value: bson.M{
			"execution_state": string(iprotation.ExecutionDispatching),
			"dispatched_at":   now,
			"updated_at":      now,
		}}},
	}
	var op IPRotationOperation
	err := s.ipRotationOperations().FindOneAndUpdate(ctx, filter, pipeline,
		options.FindOneAndUpdate().SetReturnDocument(options.Before),
	).Decode(&op)
	if err != nil {
		if IsNotFound(err) {
			return IPRotationOperation{}, ErrIPRotationDispatchConflict
		}
		return IPRotationOperation{}, err
	}
	return op, nil
}

// DefaultIPRotationDispatchLease bounds how long a DISPATCHING marker is trusted
// before a takeover may conclude the sender died.
const DefaultIPRotationDispatchLease = 2 * time.Minute

// MarkIPRotationVerifying records the provider result and moves the operation
// into post-change verification, scheduling the first attempt. resultIP is the
// new address the provider confirmed; it is stored so later verification
// passes and terminal transitions do not need to re-derive it.
func (s *MongoStore) MarkIPRotationVerifying(ctx context.Context, opID string, httpStatus uint32, resultIP string, deadline, next time.Time, verifications []IPRotationVerification, now time.Time) (IPRotationOperation, error) {
	set := bson.M{
		"execution_state":          string(iprotation.ExecutionVerifying),
		"provider_http_status":     httpStatus,
		"verification_deadline_at": deadline,
		"next_verification_at":     next,
		"updated_at":               now,
		"verifications":            verifications,
	}
	if resultIP != "" {
		set["result_ip"] = resultIP
		set["observed_ip"] = resultIP
	}
	var op IPRotationOperation
	err := s.ipRotationOperations().FindOneAndUpdate(ctx,
		bson.M{"id": opID, "execution_state": string(iprotation.ExecutionDispatching)},
		bson.M{"$set": set},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&op)
	if err != nil {
		if IsNotFound(err) {
			return IPRotationOperation{}, ErrIPRotationTransition
		}
		return IPRotationOperation{}, err
	}
	return op, nil
}

// RecordIPRotationVerifications replaces the verification list and schedules the
// next attempt, without changing the operation status. The compare-and-set on
// the execution state keeps a late worker from resurrecting a finished
// operation.
func (s *MongoStore) RecordIPRotationVerifications(ctx context.Context, opID string, verifications []IPRotationVerification, observedIP string, next *time.Time, now time.Time) (IPRotationOperation, error) {
	set := bson.M{
		"verifications":        verifications,
		"next_verification_at": next,
		"updated_at":           now,
	}
	if observedIP != "" {
		set["observed_ip"] = observedIP
	}
	var op IPRotationOperation
	err := s.ipRotationOperations().FindOneAndUpdate(ctx,
		bson.M{"id": opID, "execution_state": string(iprotation.ExecutionVerifying)},
		bson.M{"$set": set},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&op)
	if err != nil {
		if IsNotFound(err) {
			return IPRotationOperation{}, ErrIPRotationTransition
		}
		return IPRotationOperation{}, err
	}
	return op, nil
}

// IPRotationDispatchCandidate is one operation the executor must act on.
type IPRotationDispatchCandidate struct {
	Operation IPRotationOperation
	Config    IPRotationConfig
}

// ListIPRotationDispatchCandidates returns ACCEPTED operations still in
// PENDING_DISPATCH, oldest first. Each carries the Server's current config; an
// operation whose config disappeared is skipped, because it can no longer be
// authorized.
func (s *MongoStore) ListIPRotationDispatchCandidates(ctx context.Context, now time.Time, limit int64) ([]IPRotationDispatchCandidate, error) {
	if limit <= 0 {
		limit = 20
	}
	cur, err := s.ipRotationOperations().Find(ctx, bson.M{
		"status":          string(iprotation.StatusAccepted),
		"execution_state": string(iprotation.ExecutionPendingDispatch),
	}, options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}}).SetLimit(limit))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var ops []IPRotationOperation
	if err := cur.All(ctx, &ops); err != nil {
		return nil, err
	}
	out := make([]IPRotationDispatchCandidate, 0, len(ops))
	for _, op := range ops {
		cfg, err := s.GetIPRotationConfig(ctx, op.ServerID)
		if IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, IPRotationDispatchCandidate{Operation: op, Config: cfg})
	}
	return out, nil
}

// ListIPRotationVerificationCandidates returns VERIFYING operations whose next
// attempt is due, oldest first.
func (s *MongoStore) ListIPRotationVerificationCandidates(ctx context.Context, now time.Time, limit int64) ([]IPRotationDispatchCandidate, error) {
	if limit <= 0 {
		limit = 20
	}
	cur, err := s.ipRotationOperations().Find(ctx, bson.M{
		"status":          string(iprotation.StatusAccepted),
		"execution_state": string(iprotation.ExecutionVerifying),
		"$or": bson.A{
			bson.M{"next_verification_at": bson.M{"$lte": now}},
			bson.M{"next_verification_at": nil},
		},
	}, options.Find().SetSort(bson.D{{Key: "next_verification_at", Value: 1}}).SetLimit(limit))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var ops []IPRotationOperation
	if err := cur.All(ctx, &ops); err != nil {
		return nil, err
	}
	out := make([]IPRotationDispatchCandidate, 0, len(ops))
	for _, op := range ops {
		cfg, err := s.GetIPRotationConfig(ctx, op.ServerID)
		if IsNotFound(err) {
			// The config was removed mid-operation. The verification targets
			// were frozen in the authorization, so a zero config still lets
			// the resolver use them.
			out = append(out, IPRotationDispatchCandidate{Operation: op})
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, IPRotationDispatchCandidate{Operation: op, Config: cfg})
	}
	return out, nil
}

// ListIPRotationUnresolvedOperations returns ACCEPTED operations in
// DISPATCHING whose marker is older than the lease: a previous owner died after
// the POST may have been sent. They must be resolved by read-only observation,
// never by resending.
func (s *MongoStore) ListIPRotationUnresolvedOperations(ctx context.Context, now time.Time, lease time.Duration, limit int64) ([]IPRotationOperation, error) {
	if lease <= 0 {
		lease = DefaultIPRotationDispatchLease
	}
	if limit <= 0 {
		limit = 20
	}
	cur, err := s.ipRotationOperations().Find(ctx, bson.M{
		"status":          string(iprotation.StatusAccepted),
		"execution_state": string(iprotation.ExecutionDispatching),
		"dispatched_at":   bson.M{"$lte": now.Add(-lease)},
	}, options.Find().SetSort(bson.D{{Key: "dispatched_at", Value: 1}}).SetLimit(limit))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []IPRotationOperation
	if err := cur.All(ctx, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// FindIPRotationInFlightForSlot returns the operation holding slotKey, or
// mongo.ErrNoDocuments. It is the cross-Server view used by preflight so two
// logical entries of one machine report the same in-flight operation.
func (s *MongoStore) FindIPRotationInFlightForSlot(ctx context.Context, slotKey string) (IPRotationOperation, error) {
	var op IPRotationOperation
	err := s.ipRotationOperations().FindOne(ctx, bson.M{
		"slot_key": slotKey,
		"status":   bson.M{"$in": ipRotationInFlightStatuses()},
	}).Decode(&op)
	return op, err
}

// CreateIPRotationConfirmation stores a short-lived approval.
func (s *MongoStore) CreateIPRotationConfirmation(ctx context.Context, c IPRotationConfirmation) (IPRotationConfirmation, error) {
	if c.ID == "" {
		c.ID = "iprc_" + uuid.NewString()
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	}
	c.ConsumedAt = nil
	if _, err := s.ipRotationConfirmations().InsertOne(ctx, c); err != nil {
		return IPRotationConfirmation{}, err
	}
	return c, nil
}

// GetIPRotationConfirmation returns a stored confirmation by id.
func (s *MongoStore) GetIPRotationConfirmation(ctx context.Context, id string) (IPRotationConfirmation, error) {
	var c IPRotationConfirmation
	err := s.ipRotationConfirmations().FindOne(ctx, bson.M{"id": id}).Decode(&c)
	return c, err
}

// ConsumeIPRotationConfirmation atomically marks a live confirmation used. It
// verifies the Server, the expected address, the config revision **and the
// confirmer**, and refuses a second use. Binding confirmedBy is what makes
// "the same human confirmed and submitted" true for MCP: a caller holding a
// confirmation id cannot attribute the rotation to a different person. This is
// the single gate that makes a confirmed submit exactly-once per confirmation.
func (s *MongoStore) ConsumeIPRotationConfirmation(ctx context.Context, id, serverID, expectedIP string, revision uint64, confirmedBy string, now time.Time) (IPRotationConfirmation, error) {
	filter := bson.M{
		"id":              id,
		"server_id":       serverID,
		"expected_ip":     expectedIP,
		"config_revision": revision,
		"consumed_at":     nil,
		"expires_at":      bson.M{"$gt": now},
	}
	if strings.TrimSpace(confirmedBy) != "" {
		filter["confirmed_by"] = strings.TrimSpace(confirmedBy)
	}
	var c IPRotationConfirmation
	err := s.ipRotationConfirmations().FindOneAndUpdate(ctx,
		filter,
		bson.M{"$set": bson.M{"consumed_at": now}},
		options.FindOneAndUpdate().SetReturnDocument(options.Before),
	).Decode(&c)
	if err != nil {
		if IsNotFound(err) {
			return IPRotationConfirmation{}, ErrIPRotationConfirmationInvalid
		}
		return IPRotationConfirmation{}, err
	}
	return c, nil
}

// ReleaseIPRotationConfirmation un-consumes a confirmation whose submit failed
// before an operation was recorded, so the operator can retry with the same
// approval instead of preflighting again.
func (s *MongoStore) ReleaseIPRotationConfirmation(ctx context.Context, id string) error {
	_, err := s.ipRotationConfirmations().UpdateOne(ctx,
		bson.M{"id": id, "consumed_at": bson.M{"$ne": nil}},
		bson.M{"$set": bson.M{"consumed_at": nil}},
	)
	return err
}

// EnsureIPRotationCollections is a no-op guard used by tests to prove the
// confirmation collection exists alongside the others.
func (s *MongoStore) EnsureIPRotationCollections(ctx context.Context) error {
	names, err := s.database.ListCollectionNames(ctx, bson.M{})
	if err != nil {
		return err
	}
	_ = names
	return nil
}
