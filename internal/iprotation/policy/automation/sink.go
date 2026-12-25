package automation

import (
	"context"

	"github.com/orvice/neo-line/internal/grafanawebhook"
)

// Waker is the narrow "request a pass soon" surface the consumer exposes.
type Waker interface {
	Wake()
}

// WakeupSink is a grafanawebhook.EventSink that does nothing but request an
// automation pass.
//
// This is the entire permitted coupling between the webhook receiver and the
// automation engine. The receiver calls DeliverEvent after it has durably recorded
// an event; this sink then signals the consumer, which does the actual evaluation
// on its own goroutine. DeliverEvent therefore never blocks on a policy read, a
// notification, a database write beyond the signal, or a provider call, and it can
// never fail a delivery: Wake is non-blocking and always succeeds.
//
// The wakeup is an optimisation, not a correctness requirement. If the sink is
// absent, dropped or the process restarts, the consumer's periodic scan still
// finds every event. Nothing is lost by ignoring a wakeup.
type WakeupSink struct {
	waker Waker
}

// NewWakeupSink builds the sink. A nil waker yields a sink that does nothing,
// which is a valid deployment (periodic scanning only).
func NewWakeupSink(w Waker) *WakeupSink { return &WakeupSink{waker: w} }

var _ grafanawebhook.EventSink = (*WakeupSink)(nil)

// DeliverEvent signals the consumer. It never returns an error: a webhook
// delivery must never be reported as failed because automation could not be
// scheduled.
func (s *WakeupSink) DeliverEvent(ctx context.Context, event grafanawebhook.NormalizedAlertEvent) error {
	if s == nil || s.waker == nil {
		return nil
	}
	s.waker.Wake()
	return nil
}
