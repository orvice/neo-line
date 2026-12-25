package automation

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/store"
)

// CursorStore persists the consumer's scan position. The cursor is a performance
// hint: correctness comes from the episode claim, so a lost, rewound or contended
// cursor only costs a rescan.
type CursorStore interface {
	GetIPRotationPolicyCursor(ctx context.Context) (store.IPRotationPolicyCursor, error)
	AdvanceIPRotationPolicyCursor(ctx context.Context, expectedRevision uint64, next store.IPRotationPolicyCursor) (store.IPRotationPolicyCursor, error)
}

// ConsumerConfig tunes the background consumer.
type ConsumerConfig struct {
	// PollInterval is how often a pass runs when nothing wakes it. Default 30s.
	PollInterval time.Duration
	// BatchSize caps events evaluated per pass. Default 50.
	BatchSize int32
	// Clock is overridable in tests.
	Clock func() time.Time
}

// Consumer is the decoupled background worker: it scans recorded alert events and
// hands each one to the engine.
//
// It is deliberately separate from the webhook receiver. The receiver persists an
// event and returns; this loop decides what, if anything, that event means. A slow
// provider, a paused policy or a failing notifier therefore cannot delay or fail
// an inbound delivery.
type Consumer struct {
	engine  *Engine
	scanner EventScanner
	cursor  CursorStore
	log     *slog.Logger
	cfg     ConsumerConfig
	// wake is a coalescing signal: many events arriving together cause one extra
	// pass, not one pass each.
	wake chan struct{}
}

// NewConsumer builds the consumer. cursor may be nil, in which case every pass
// scans from the beginning of the retention window (correct but wasteful) — the
// engine still acts at most once per lifecycle.
func NewConsumer(engine *Engine, scanner EventScanner, cursor CursorStore, logger *slog.Logger, cfg ConsumerConfig) *Consumer {
	if logger == nil {
		logger = slog.Default().With("component", "iprotation-automation-consumer")
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 30 * time.Second
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 50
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

// RunOnce performs one scan pass. It is exported so tests can drive it
// deterministically, and so an operator can trigger a pass on demand.
//
// A failure to advance the cursor is logged but never loses work: the next pass
// rescans the same window, and re-evaluating an already claimed episode is a
// no-op.
func (c *Consumer) RunOnce(ctx context.Context) {
	cursor := store.IPRotationPolicyCursor{}
	if c.cursor != nil {
		read, err := c.cursor.GetIPRotationPolicyCursor(ctx)
		if err != nil {
			c.log.Error("could not read the automation cursor; scanning from the retention start", "error", err.Error())
		} else {
			cursor = read
		}
	}
	seen := make(map[string]struct{}, len(cursor.SeenAtWatermark))
	for _, id := range cursor.SeenAtWatermark {
		seen[id] = struct{}{}
	}
	filter := grafanawebhook.AlertEventFilter{}
	if !cursor.ReceivedAt.IsZero() {
		// Re-read the boundary instant inclusively; ids at exactly that timestamp
		// are filtered by the seen set below.
		from := cursor.ReceivedAt
		filter.From = &from
	}
	events, _, err := c.scanner.ListAlertEvents(ctx, filter, c.cfg.BatchSize, "")
	if err != nil {
		c.log.Error("automation scan failed", "error", err.Error())
		return
	}
	if len(events) == 0 {
		return
	}
	watermark := cursor.ReceivedAt
	boundary := append([]string(nil), cursor.SeenAtWatermark...)
	evaluated := 0
	for _, event := range events {
		if !watermark.IsZero() && event.ReceivedAt.Equal(watermark) {
			if _, already := seen[event.EventID]; already {
				continue
			}
		}
		res, err := c.engine.Evaluate(ctx, event.EventID)
		if err != nil {
			// A single unreadable event must not stall the whole scan: log it and
			// continue, so one poison event cannot stop every other alert.
			c.log.Error("automation evaluation failed",
				"event_id", event.EventID, "server_id", event.ServerID, "error", err.Error())
			continue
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
	if evaluated == 0 || c.cursor == nil {
		return
	}
	next := store.IPRotationPolicyCursor{ReceivedAt: watermark, SeenAtWatermark: boundary}
	if _, err := c.cursor.AdvanceIPRotationPolicyCursor(ctx, cursor.Revision, next); err != nil {
		if errors.Is(err, store.ErrIPRotationPolicyCursorConflict) {
			// Another replica advanced it; the next pass re-reads. Nothing is lost.
			c.log.Debug("automation cursor advanced by another replica")
			return
		}
		c.log.Error("could not advance the automation cursor", "error", err.Error())
	}
}

func appendUnique(list []string, id string) []string {
	for _, v := range list {
		if v == id {
			return list
		}
	}
	return append(list, id)
}
