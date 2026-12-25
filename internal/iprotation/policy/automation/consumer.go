package automation

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/orvice/neo-line/internal/store"
)

// CursorStore persists the consumer's scan position. The cursor is a performance
// hint: correctness comes from the episode claim, so a lost, rewound or contended
// cursor only costs a rescan.
type CursorStore interface {
	GetIPRotationPolicyCursor(ctx context.Context) (store.IPRotationPolicyCursor, error)
	AdvanceIPRotationPolicyCursor(ctx context.Context, expectedRevision uint64, next store.IPRotationPolicyCursor) (store.IPRotationPolicyCursor, error)
}

// AscendingScanner is the consumer's event source.
//
// It is deliberately *not* grafanawebhook's ListAlertEvents: that is a descending
// paged query for the admin read API, and a watermark consumer scanning it would
// advance its watermark to the newest timestamp and then permanently skip every
// event older than the page it happened to receive. The store provides an
// ascending, compound-cursor scan instead, which is what a watermark consumer
// needs and what keeps the webhook package's read contract untouched.
type AscendingScanner interface {
	ScanIPRotationPolicyEvents(ctx context.Context, from store.IPRotationPolicyScanPosition, limit int64) (store.IPRotationPolicyScanPage, error)
}

// ConsumerConfig tunes the background consumer.
type ConsumerConfig struct {
	// PollInterval is how often a pass runs when nothing wakes it. Default 30s.
	PollInterval time.Duration
	// BatchSize caps events evaluated per pass. Default 50.
	BatchSize int32
	// Clock is overridable in tests.
	Clock func() time.Time
	// MaxPagesPerPass bounds how many pages one pass may read, so a large backlog
	// is drained over several passes instead of one unbounded pass. Default 20.
	MaxPagesPerPass int
}

// DefaultMaxPagesPerPass bounds one consumer pass when the caller sets none.
const DefaultMaxPagesPerPass = 20

// Consumer is the decoupled background worker: it scans recorded alert events in
// ascending order and hands each one to the engine.
//
// It is deliberately separate from the webhook receiver. The receiver persists an
// event and returns; this loop decides what, if anything, that event means. A slow
// provider, a paused policy or a failing notifier therefore cannot delay or fail
// an inbound delivery.
//
// # Cursor semantics
//
// The persisted cursor is (received_at, seen ids at that instant). A pass reads
// ascending from that position, so events are evaluated oldest-first: a `firing`
// is always decided before its `resolved`.
//
// The `seen` set is compared against the *initial* cursor position, never against
// the moving watermark, because an ascending scan revisits the boundary instant by
// design (it re-reads from the stored position). Comparing against the moving
// watermark would make the filter stop working the moment the first new event
// advanced it.
//
// A failed evaluation does not let the cursor pass it: the cursor stops at the
// newest event *before* the failure, so the failing event is retried next pass.
// Without that, one transient error would silently drop an event forever — and if
// the dropped event were a `resolved`, a pending approval would stay decidable for
// an alert that already recovered.
// Evaluator is the consumer's evaluation port. It is an interface so a failure
// injection test can make one specific event fail and prove the cursor does not pass
// it; the production value is always *Engine.
type Evaluator interface {
	Evaluate(ctx context.Context, eventID string) (Result, error)
}

type Consumer struct {
	engine  Evaluator
	scanner AscendingScanner
	cursor  CursorStore
	log     *slog.Logger
	cfg     ConsumerConfig
	// wake is a coalescing signal: many events arriving together cause one extra
	// pass, not one pass each.
	wake chan struct{}
}

// NewConsumer builds the consumer. cursor may be nil, in which case every pass
// scans from the beginning of the collection (correct but wasteful) — the engine
// still acts at most once per lifecycle.
func NewConsumer(engine Evaluator, scanner AscendingScanner, cursor CursorStore, logger *slog.Logger, cfg ConsumerConfig) *Consumer {
	if logger == nil {
		logger = slog.Default().With("component", "iprotation-automation-consumer")
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 30 * time.Second
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 50
	}
	if cfg.MaxPagesPerPass <= 0 {
		cfg.MaxPagesPerPass = DefaultMaxPagesPerPass
	}
	if cfg.Clock == nil {
		cfg.Clock = func() time.Time { return time.Now().UTC() }
	}
	return &Consumer{
		engine: engine, scanner: scanner, cursor: cursor,
		log: logger, cfg: cfg, wake: make(chan struct{}, 1),
	}
}

// Wake requests an immediate pass. It never blocks: the signal coalesces, so a
// burst of webhook deliveries cannot queue unbounded work. This is the only thing
// a webhook-path hook is allowed to do.
func (c *Consumer) Wake() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Run drives the consumer until ctx is cancelled.
func (c *Consumer) Run(ctx context.Context) {
	ticker := time.NewTicker(c.cfg.PollInterval)
	defer ticker.Stop()
	c.log.Info("ip rotation automation consumer started", "poll_interval", c.cfg.PollInterval.String())
	for {
		select {
		case <-ctx.Done():
			c.log.Info("ip rotation automation consumer stopped")
			return
		case <-ticker.C:
			c.RunOnce(ctx)
		case <-c.wake:
			c.RunOnce(ctx)
		}
	}
}

// RunOnce performs one scan pass, paging forward until it catches up or reaches
// its page budget. It is exported so tests can drive it deterministically, and so
// an operator can trigger a pass on demand.
func (c *Consumer) RunOnce(ctx context.Context) {
	cursor := store.IPRotationPolicyCursor{}
	if c.cursor != nil {
		read, err := c.cursor.GetIPRotationPolicyCursor(ctx)
		if err != nil {
			c.log.Error("could not read the automation cursor; scanning from the beginning", "error", err.Error())
		} else {
			cursor = read
		}
	}
	// The boundary instant the stored cursor sits on. Its ids are already decided,
	// so they are skipped. This is captured once: the moving position below must
	// not affect it.
	boundaryAt := cursor.ReceivedAt
	seen := make(map[string]struct{}, len(cursor.SeenAtWatermark))
	for _, id := range cursor.SeenAtWatermark {
		seen[id] = struct{}{}
	}

	position := store.IPRotationPolicyScanPosition{ReceivedAt: cursor.ReceivedAt, EventID: lastSeenID(cursor.SeenAtWatermark)}
	// Watermark tracks the newest event that has been fully accounted for: either
	// evaluated, or skipped because it was already decided. It never moves past a
	// failure.
	watermark := cursor.ReceivedAt
	var boundary []string
	if !cursor.ReceivedAt.IsZero() {
		// Only the ids at exactly the boundary instant survive as the boundary set;
		// anything older is subsumed by the timestamp.
		boundary = append([]string(nil), cursor.SeenAtWatermark...)
	}
	evaluated := 0
	pages := 0
	stop := false

	for !stop && pages < c.cfg.MaxPagesPerPass {
		page, err := c.scanner.ScanIPRotationPolicyEvents(ctx, position, int64(c.cfg.BatchSize))
		if err != nil {
			c.log.Error("automation scan failed", "error", err.Error())
			break
		}
		pages++
		if len(page.Events) == 0 {
			break
		}
		for _, event := range page.Events {
			// Skip events already decided at the boundary instant. The comparison is
			// against boundaryAt, not the moving watermark.
			if !boundaryAt.IsZero() && event.ReceivedAt.Equal(boundaryAt) {
				if _, already := seen[event.EventID]; already {
					continue
				}
			}
			res, err := c.engine.Evaluate(ctx, event.EventID)
			if err != nil {
				// Do not let the cursor pass a failure: stop here so the next pass
				// retries this event. Continuing would silently drop it forever.
				c.log.Error("automation evaluation failed; the cursor will not pass this event",
					"event_id", event.EventID, "server_id", event.ServerID, "error", err.Error())
				stop = true
				break
			}
			evaluated++
			c.log.Info("automation evaluated an alert event",
				"event_id", event.EventID, "server_id", event.ServerID,
				"outcome", string(res.Outcome), "duplicate", res.Duplicate)
			if watermark.IsZero() || event.ReceivedAt.After(watermark) {
				watermark = event.ReceivedAt
				boundary = nil
			}
			if event.ReceivedAt.Equal(watermark) {
				boundary = appendUnique(boundary, event.EventID)
			}
		}
		if stop || !page.More {
			break
		}
		// Resume strictly after the last event of this page. The compound position
		// means a page ending mid-timestamp resumes at the next event id rather than
		// looping on the timestamp.
		position = page.Next
	}

	if evaluated == 0 || c.cursor == nil {
		return
	}
	next := store.IPRotationPolicyCursor{ReceivedAt: watermark, SeenAtWatermark: boundary}
	if _, err := c.cursor.AdvanceIPRotationPolicyCursor(ctx, cursor.Revision, next); err != nil {
		if errors.Is(err, store.ErrIPRotationPolicyCursorConflict) {
			// Another replica advanced it; the next pass re-reads. Nothing is lost,
			// because a re-evaluated lifecycle is a no-op.
			c.log.Debug("automation cursor advanced by another replica")
			return
		}
		c.log.Error("could not advance the automation cursor", "error", err.Error())
	}
}

// lastSeenID returns the greatest id in the boundary set, which is where the
// ascending scan resumes. The set is small (ids sharing one timestamp), so a linear
// maximum is fine.
func lastSeenID(ids []string) string {
	var max string
	for _, id := range ids {
		if id > max {
			max = id
		}
	}
	return max
}

func appendUnique(list []string, id string) []string {
	for _, v := range list {
		if v == id {
			return list
		}
	}
	return append(list, id)
}
