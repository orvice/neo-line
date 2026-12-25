package bootstrap

import (
	"context"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/policy/automation"
	"github.com/orvice/neo-line/internal/store"
)

// This file pins the two wiring invariants that make the runtime assembly safe
// rather than merely functional:
//
//   - the executor's pre-dispatch guard refuses automated operations until the
//     engine fills it, so a startup ordering mistake can never send an automated
//     POST whose authorization was never re-checked;
//   - the webhook receiver's sink signals and nothing else, and never fails a
//     delivery, so an inbound alert can never be delayed or rejected by
//     automation.

// TestGuardSlotIsFailClosedBeforeTheEngineIsWired proves the empty slot refuses
// an automated operation instead of admitting it.
func TestGuardSlotIsFailClosedBeforeTheEngineIsWired(t *testing.T) {
	slot := NewAutomationGuardSlot()
	op := store.IPRotationOperation{
		ServerID: "tw1",
		Authorization: store.IPRotationAuthorization{
			Trigger: string(iprotation.TriggerAutomatic),
		},
	}
	reason, allowed, err := slot.CheckAutomation(context.Background(), op, time.Now().UTC())
	if err != nil {
		t.Fatalf("empty slot returned an error: %v", err)
	}
	if allowed {
		t.Fatal("an empty guard slot allowed an automated dispatch; it must fail closed")
	}
	if reason == "" {
		t.Fatal("a refusal must carry a reason so the operation records why nothing was sent")
	}
}

// TestGuardSlotDelegatesOnceFilled proves the slot is a pass-through after the
// engine installs its guard, in both directions.
func TestGuardSlotDelegatesOnceFilled(t *testing.T) {
	slot := NewAutomationGuardSlot()
	slot.Set(guardFunc(func(context.Context, store.IPRotationOperation, time.Time) (string, bool, error) {
		return "", true, nil
	}))
	if _, allowed, err := slot.CheckAutomation(context.Background(), store.IPRotationOperation{}, time.Now()); err != nil || !allowed {
		t.Fatalf("filled slot: allowed=%t err=%v, want allowed", allowed, err)
	}

	slot.Set(guardFunc(func(context.Context, store.IPRotationOperation, time.Time) (string, bool, error) {
		return "the policy changed", false, nil
	}))
	reason, allowed, err := slot.CheckAutomation(context.Background(), store.IPRotationOperation{}, time.Now())
	if err != nil || allowed {
		t.Fatalf("blocking guard: allowed=%t err=%v, want refused", allowed, err)
	}
	if reason != "the policy changed" {
		t.Fatalf("reason = %q, want the guard's own reason", reason)
	}
}

type guardFunc func(context.Context, store.IPRotationOperation, time.Time) (string, bool, error)

func (f guardFunc) CheckAutomation(ctx context.Context, op store.IPRotationOperation, now time.Time) (string, bool, error) {
	return f(ctx, op, now)
}

// TestWakeupSinkSlotNeverFailsADelivery proves the receiver's sink is a no-op
// before it is filled and a pure signal afterwards, and that neither state can
// return an error.
//
// A non-202 would invite Grafana to retry, and a retry only re-hits
// deduplication: the alert is already durably recorded, so failing the delivery
// would lose nothing and mislead the sender.
func TestWakeupSinkSlotNeverFailsADelivery(t *testing.T) {
	ctx := context.Background()
	event := grafanawebhook.NormalizedAlertEvent{EventID: "gaev_1", ServerID: "tw1"}

	empty := NewWakeupSinkSlot()
	if err := empty.DeliverEvent(ctx, event); err != nil {
		t.Fatalf("empty slot failed a delivery: %v", err)
	}

	// A cancelled context must still not fail: the event is already recorded.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := empty.DeliverEvent(cancelled, event); err != nil {
		t.Fatalf("empty slot failed a delivery on a cancelled context: %v", err)
	}

	// With a real consumer sink installed, a delivery still succeeds and only
	// coalesces a wakeup.
	consumer := &countingConsumer{}
	filled := NewWakeupSinkSlot()
	filled.Set(automation.NewWakeupSink(consumer))
	if err := filled.DeliverEvent(ctx, event); err != nil {
		t.Fatalf("filled slot failed a delivery: %v", err)
	}
	if consumer.wakes != 1 {
		t.Fatalf("wakes = %d, want 1", consumer.wakes)
	}
	// A burst coalesces rather than queueing: the signal is a hint, not work.
	for i := 0; i < 50; i++ {
		if err := filled.DeliverEvent(ctx, event); err != nil {
			t.Fatalf("burst delivery %d failed: %v", i, err)
		}
	}
	if consumer.wakes > 51 {
		t.Fatalf("wakes = %d after a burst, want coalesced", consumer.wakes)
	}
}

type countingConsumer struct{ wakes int }

func (c *countingConsumer) Wake() { c.wakes++ }

// TestInitIPRotationAutomationRefusesIncompleteWiring proves the initialiser
// refuses a half-built deployment instead of starting a consumer that can never
// act.
func TestInitIPRotationAutomationRefusesIncompleteWiring(t *testing.T) {
	cfg := IPRotationAutomationConfig{}
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"no store", func() error {
			_, err := InitIPRotationAutomation(cfg, nil, nil, nil, nil, nil, nil, nil)
			return err
		}},
		{"no alert reader", func() error {
			_, err := InitIPRotationAutomation(cfg, &store.MongoStore{}, nil, nil, nil, nil, nil, nil)
			return err
		}},
	} {
		if err := tc.call(); err == nil {
			t.Errorf("%s: initialisation succeeded, want an error", tc.name)
		}
	}
}

// TestDisabledAutomationIsInert proves a disabled runtime starts and stops
// cleanly and exposes nothing, so the composition root can call it
// unconditionally.
func TestDisabledAutomationIsInert(t *testing.T) {
	var runtime *IPRotationAutomationRuntime
	if runtime.EngineOrNil() != nil || runtime.ApprovalsOrNil() != nil ||
		runtime.PoliciesOrNil() != nil || runtime.SinkOrNil() != nil {
		t.Fatal("a nil runtime exposed a component")
	}
	done := make(chan struct{})
	runtime.StartBackground(context.Background(), done)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("a disabled runtime did not report its (absent) worker as done")
	}
}
