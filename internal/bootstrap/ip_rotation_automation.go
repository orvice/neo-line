// Package bootstrap wires runtime components for the neo-line server
// entrypoint.
package bootstrap

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"time"

	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation/executor"
	"github.com/orvice/neo-line/internal/iprotation/policy/automation"
	"github.com/orvice/neo-line/internal/notify"
	"github.com/orvice/neo-line/internal/store"
)

// IPRotationAutomationConfig holds the runtime parameters of the automation
// policy engine that are not monitoring business configuration.
//
// Everything about what automation may do — the modes, match rules, guard
// windows, pauses and the explicit auto-authorization — lives in MongoDB, which
// stays the authority. Only cadence and the kill switch are here.
type IPRotationAutomationConfig struct {
	// Disabled turns the whole automation surface off: no consumer, no Connect
	// handlers (they answer failed_precondition) and no MCP tools.
	Disabled bool
	// PollIntervalSeconds is how often the consumer scans for new events when no
	// wakeup arrives. Zero uses 30s.
	PollIntervalSeconds int
	// BatchSize caps events evaluated per pass. Zero uses 50.
	BatchSize int32
}

// IPRotationAutomationRuntime holds the wired automation components.
//
// Every field is nil when the surface is switched off, so callers pass them
// straight to the API and MCP layers, which treat nil as "not available".
type IPRotationAutomationRuntime struct {
	Engine    *automation.Engine
	Approvals *automation.ApprovalService
	Consumer  *automation.Consumer
	// Sink is the non-blocking wakeup the webhook receiver may deliver into. It
	// performs no work itself: it signals the consumer and returns, so the HTTP
	// path can never be delayed by a policy read, a notification or a provider.
	Sink *automation.WakeupSink
	// Policies is the read-only projection the MCP tools are given.
	Policies store.IPRotationPolicyReadStore
}

// StartBackground runs the consumer until ctx is cancelled and reports its exit
// on done. A nil runtime (feature disabled) closes done immediately, so teardown
// never blocks.
func (r *IPRotationAutomationRuntime) StartBackground(ctx context.Context, done chan<- struct{}) {
	if r == nil || r.Consumer == nil {
		close(done)
		return
	}
	go func() {
		defer close(done)
		r.Consumer.Run(ctx)
	}()
}

// EngineOrNil returns the engine, or nil when automation is disabled. It is
// safe on a nil runtime so the composition root can call it unconditionally.
func (r *IPRotationAutomationRuntime) EngineOrNil() *automation.Engine {
	if r == nil {
		return nil
	}
	return r.Engine
}

// ApprovalsOrNil returns the approval service, or nil when automation is
// disabled.
func (r *IPRotationAutomationRuntime) ApprovalsOrNil() *automation.ApprovalService {
	if r == nil {
		return nil
	}
	return r.Approvals
}

// PoliciesOrNil returns the read-only policy projection, or nil when automation
// is disabled.
func (r *IPRotationAutomationRuntime) PoliciesOrNil() store.IPRotationPolicyReadStore {
	if r == nil {
		return nil
	}
	return r.Policies
}

// SinkOrNil returns the non-blocking wakeup sink, or nil when automation is
// disabled. A nil sink means the webhook receiver keeps its default no-op sink,
// which is correct: the receiver must never depend on automation being on.
func (r *IPRotationAutomationRuntime) SinkOrNil() *automation.WakeupSink {
	if r == nil {
		return nil
	}
	return r.Sink
}

// WakeupSinkSlot is the late-bound EventSink the webhook receiver is mounted
// with.
//
// The receiver is built before the automation engine (it must be able to record
// alerts even when automation is off), so the sink is installed at construction
// and filled once the consumer exists. Until then DeliverEvent does nothing,
// which is correct: the wakeup is an optimisation, and the consumer's periodic
// scan still finds every event.
//
// This is the entire coupling between the receiver and automation. DeliverEvent
// only signals; it never reads a policy, writes a database row, sends a
// notification or contacts a provider, so an inbound delivery can never be
// delayed or failed by automation.
type WakeupSinkSlot struct {
	sink *automation.WakeupSink
}

// NewWakeupSinkSlot builds an empty slot.
func NewWakeupSinkSlot() *WakeupSinkSlot { return &WakeupSinkSlot{} }

var _ grafanawebhook.EventSink = (*WakeupSinkSlot)(nil)

// Set installs the consumer's sink. A nil sink leaves the slot a no-op.
func (s *WakeupSinkSlot) Set(sink *automation.WakeupSink) { s.sink = sink }

// DeliverEvent signals the consumer and always succeeds. A webhook delivery must
// never be reported as failed because automation could not be scheduled: the
// event is already durably recorded, and a non-202 would invite a retry that only
// re-hits deduplication.
func (s *WakeupSinkSlot) DeliverEvent(ctx context.Context, event grafanawebhook.NormalizedAlertEvent) error {
	if s == nil || s.sink == nil {
		return nil
	}
	return s.sink.DeliverEvent(ctx, event)
}

// AutomationGuardSlot is the late-bound pre-dispatch guard the executor is
// built with.
//
// The wiring has a cycle: the engine submits through the executor, and the
// executor must re-check through the engine's guard immediately before its POST.
// The executor is constructed first (the engine needs it as a submitter), so the
// slot is installed at construction and filled once the engine exists.
//
// Before it is filled the slot refuses every automated operation, which is the
// safe answer: an automated POST whose authorization cannot be re-checked must
// not be sent. The manual path never consults the guard at all, so a manual
// rotation is unaffected either way.
type AutomationGuardSlot struct {
	guard executor.AutomationGuard
}

// NewAutomationGuardSlot builds an empty slot.
func NewAutomationGuardSlot() *AutomationGuardSlot { return &AutomationGuardSlot{} }

var _ executor.AutomationGuard = (*AutomationGuardSlot)(nil)

// Set installs the engine's guard. It is called once, from the same goroutine
// that builds the engine, before the executor's loop starts.
func (s *AutomationGuardSlot) Set(g executor.AutomationGuard) { s.guard = g }

// CheckAutomation delegates to the installed guard, or refuses when none is
// installed yet.
func (s *AutomationGuardSlot) CheckAutomation(ctx context.Context, op store.IPRotationOperation, now time.Time) (string, bool, error) {
	if s == nil || s.guard == nil {
		return "the automation guard is not ready; request not sent", false, nil
	}
	return s.guard.CheckAutomation(ctx, op, now)
}

// InitIPRotationAutomation builds the automation engine, the approval service
// and the decoupled consumer.
//
// It returns a nil runtime without an error when the surface is disabled, so the
// caller can wire it unconditionally.
//
// The wiring enforces the two structural guarantees of the design:
//
//   - the engine and the approval service share one submitter, which is the
//     executor's automated path, so automation cannot grow a second dispatch
//     route;
//   - the executor gets the engine's guard, so every automated POST re-checks
//     its authorization immediately before it is sent. Without the guard the
//     executor refuses automated operations outright, which is why the guard is
//     installed here rather than left to a caller.
func InitIPRotationAutomation(
	cfg IPRotationAutomationConfig,
	mongoStore *store.MongoStore,
	alerts automation.AlertReader,
	scanner automation.EventScanner,
	exec *executor.Service,
	guardSlot *AutomationGuardSlot,
	sinkSlot *WakeupSinkSlot,
	logger *slog.Logger,
) (*IPRotationAutomationRuntime, error) {
	if cfg.Disabled {
		return nil, nil
	}
	if mongoStore == nil {
		return nil, fmt.Errorf("init ip rotation automation: mongo store is required")
	}
	if alerts == nil || scanner == nil {
		return nil, fmt.Errorf("init ip rotation automation: the alert reader and scanner are required")
	}
	if exec == nil {
		// Automation without an executor would record operations nobody dispatches.
		// Refusing here keeps "automatic" from silently meaning "recorded and
		// forgotten".
		return nil, fmt.Errorf("init ip rotation automation: the rotation executor is required")
	}
	if logger == nil {
		logger = slog.Default()
	}

	submitter := automation.NewExecutorSubmitter(exec)
	// The notifier reuses the existing NotifyGroup model and transports, so
	// automation inherits the delivery behaviour an operator already knows.
	notifier := automation.NewNotifyGroupNotifier(
		mongoStore,
		notify.New(nil, logger.With("component", "iprotation-automation-notify")),
		logger.With("component", "iprotation-automation-notify"),
	)
	engine := automation.New(
		alerts,
		mongoStore,
		mongoStore,
		submitter,
		automation.WithEventScanner(scanner),
		automation.WithNotifier(notifier),
		automation.WithTrackerReader(mongoStore),
		automation.WithLogger(logger.With("component", "iprotation-automation")),
	)
	approvals := automation.NewApprovalService(
		mongoStore, alerts, mongoStore, mongoStore, submitter,
		automation.WithTrackerReader(mongoStore),
		automation.WithLogger(logger.With("component", "iprotation-automation-approval")),
	)
	consumer := automation.NewConsumer(
		engine, scanner, mongoStore,
		logger.With("component", "iprotation-automation-consumer"),
		automation.ConsumerConfig{
			PollInterval: time.Duration(cfg.PollIntervalSeconds) * time.Second,
			BatchSize:    cfg.BatchSize,
		},
	)
	readOnly, ok := store.ReadOnlyIPRotationPolicy(mongoStore)
	if !ok {
		return nil, fmt.Errorf("init ip rotation automation: the policy store is not available")
	}
	// Fill the executor's guard now that the engine exists. This is the TOCTOU
	// closure: the guard re-reads the policy, the grant, the pause and the alert
	// lifecycle immediately before the POST.
	if guardSlot != nil {
		guardSlot.Set(engine.NewGuard())
	}
	// Install the consumer's wakeup sink so a freshly recorded alert can request
	// an immediate pass. The sink only signals; the periodic scan is what makes
	// the wakeup optional rather than load-bearing.
	if sinkSlot != nil {
		sinkSlot.Set(automation.NewWakeupSink(consumer))
	}
	log.Println("ip rotation automation policy enabled")
	return &IPRotationAutomationRuntime{
		Engine:    engine,
		Approvals: approvals,
		Consumer:  consumer,
		Sink:      automation.NewWakeupSink(consumer),
		Policies:  readOnly,
	}, nil
}

// EnsureIPRotationPolicyIndexes creates the automation policy indexes, including
// the consumer cursor's. It is idempotent.
func EnsureIPRotationPolicyIndexes(ctx context.Context, mongoStore *store.MongoStore) error {
	if mongoStore == nil {
		return fmt.Errorf("ensure ip rotation policy indexes: mongo store is required")
	}
	if err := mongoStore.EnsureIPRotationPolicyIndexes(ctx); err != nil {
		return fmt.Errorf("ensure ip rotation policy indexes: %w", err)
	}
	// The cursor collection is separate from the policy collections, so it needs
	// its own idempotent index call. Without it the consumer still works (the
	// cursor is a performance hint), but the collection would never be indexed.
	if err := mongoStore.EnsureIPRotationPolicyCursorIndexes(ctx); err != nil {
		return fmt.Errorf("ensure ip rotation policy cursor indexes: %w", err)
	}
	return nil
}

var _ automation.EventScanner = (*grafanawebhook.MongoStore)(nil)
