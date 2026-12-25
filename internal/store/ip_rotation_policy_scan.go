package store

import (
	"context"
	"time"

	"github.com/orvice/neo-line/internal/grafanawebhook"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// IPRotationPolicyScanPage is one page of the automation consumer's ascending scan.
type IPRotationPolicyScanPage struct {
	// Events are ordered by (received_at, event_id) ascending: the order a
	// watermark scan must consume them in.
	Events []grafanawebhook.NormalizedAlertEvent
	// Next is the position to resume from. A zero value means the scan reached the
	// end of the window.
	Next IPRotationPolicyScanPosition
	// More reports whether more events exist after Next.
	More bool
}

// IPRotationPolicyScanPosition is a resumable position in the ascending scan.
//
// It is a compound position, not just a timestamp: several events can share one
// received_at, so a timestamp alone cannot resume between them. That is precisely
// the case a batch boundary lands on when a burst of alerts is ingested at once.
type IPRotationPolicyScanPosition struct {
	// ReceivedAt is the received_at of the last event returned.
	ReceivedAt time.Time
	// EventID is the event_id of the last event returned, which breaks the tie
	// between events sharing ReceivedAt.
	EventID string
}

// IsZero reports whether the position is unset, meaning "scan from the beginning".
func (p IPRotationPolicyScanPosition) IsZero() bool { return p.ReceivedAt.IsZero() && p.EventID == "" }

// ScanIPRotationPolicyEvents returns up to limit recorded alert events in
// ascending (received_at, event_id) order, starting strictly after from.
//
// The automation consumer needs this and cannot use grafanawebhook's
// ListAlertEvents, which is a *descending* paged query for the admin read API: a
// watermark consumer scanning that would see the newest events first, advance its
// watermark to the newest timestamp, and then permanently skip everything older
// than the page it received. Keeping the ascending query here, rather than
// changing the webhook package, preserves that package's frozen read contract
// while giving the consumer the order it actually needs.
//
// The cursor is strictly-after, so the caller never re-reads the boundary event.
// That is what makes "same timestamp, more events than one page" terminate: each
// page advances the compound position by (received_at, event_id), so a page that
// ends in the middle of a timestamp run resumes at the next event id rather than
// looping on the timestamp.
func (s *MongoStore) ScanIPRotationPolicyEvents(ctx context.Context, from IPRotationPolicyScanPosition, limit int64) (IPRotationPolicyScanPage, error) {
	if limit <= 0 {
		limit = DefaultIPRotationPolicyScanLimit
	}
	if limit > MaxIPRotationPolicyScanLimit {
		limit = MaxIPRotationPolicyScanLimit
	}
	// MongoDB stores dates at millisecond precision, so a position carrying
	// sub-millisecond precision would compare wrongly against the stored values: an
	// event in the same millisecond would look strictly older than the position and be
	// skipped. Truncating makes the comparison consistent with what is actually stored.
	from.ReceivedAt = from.ReceivedAt.Truncate(time.Millisecond)
	query := bson.M{}
	if !from.IsZero() {
		// Strictly after the compound position: a later timestamp, or the same
		// timestamp with a greater event id.
		query["$or"] = bson.A{
			bson.M{"received_at": bson.M{"$gt": from.ReceivedAt}},
			bson.M{
				"received_at": from.ReceivedAt,
				"event_id":    bson.M{"$gt": from.EventID},
			},
		}
	}
	cur, err := s.database.Collection(grafanawebhook.CollectionEvents).Find(ctx, query,
		options.Find().
			// Ascending, the opposite of the admin read API's descending order.
			SetSort(bson.D{{Key: "received_at", Value: 1}, {Key: "event_id", Value: 1}}).
			// Read one extra document to learn whether another page exists without
			// a second query.
			SetLimit(limit+1),
	)
	if err != nil {
		return IPRotationPolicyScanPage{}, err
	}
	defer cur.Close(ctx)
	var events []grafanawebhook.NormalizedAlertEvent
	if err := cur.All(ctx, &events); err != nil {
		return IPRotationPolicyScanPage{}, err
	}
	page := IPRotationPolicyScanPage{}
	if int64(len(events)) > limit {
		page.More = true
		events = events[:limit]
	}
	page.Events = events
	if n := len(events); n > 0 {
		last := events[n-1]
		page.Next = IPRotationPolicyScanPosition{ReceivedAt: last.ReceivedAt, EventID: last.EventID}
	}
	return page, nil
}

// Consumer scan bounds. The limit is a page size, not a retention window: the
// consumer pages until it catches up.
const (
	// DefaultIPRotationPolicyScanLimit is the page size when the caller asks for
	// none.
	DefaultIPRotationPolicyScanLimit int64 = 100
	// MaxIPRotationPolicyScanLimit caps one page so a single query cannot pull an
	// unbounded result set.
	MaxIPRotationPolicyScanLimit int64 = 500
)
