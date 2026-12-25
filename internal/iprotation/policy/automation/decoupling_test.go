package automation

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/store"
)

// The wakeup sink is the only coupling the webhook receiver may have with
// automation. These tests pin its two guarantees: it never fails a delivery, and
// it never performs the action itself.

// countingWaker records how many wakeups were requested.
type countingWaker struct {
	calls int32
}

func (w *countingWaker) Wake() { atomic.AddInt32(&w.calls, 1) }

func (w *countingWaker) count() int { return int(atomic.LoadInt32(&w.calls)) }

// A wakeup must never be reported as a failed delivery, whatever the consumer's
// state. A webhook delivery already succeeded once the event was persisted; making
// it look failed would invite a retry that deduplicates and re-notifies nobody.
func TestWakeupSinkNeverReportsFailure(t *testing.T) {
	w := &countingWaker{}
	sink := NewWakeupSink(w)
	ctx := context.Background()
	for i := 0; i < 100; i++ {
		if err := sink.DeliverEvent(ctx, grafanawebhook.NormalizedAlertEvent{EventID: "gaev_x"}); err != nil {
			t.Fatalf("wakeup %d reported an error: %v", i, err)
		}
	}
	if got := w.count(); got != 100 {
		t.Errorf("wakeups = %d, want 100", got)
	}
	// A cancelled context must not matter either: the signal is not I/O.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := sink.DeliverEvent(cancelled, grafanawebhook.NormalizedAlertEvent{EventID: "gaev_y"}); err != nil {
		t.Errorf("a cancelled context must not fail the wakeup: %v", err)
	}
}

// A nil waker is a valid deployment (periodic scanning only) and must be inert.
func TestWakeupSinkNilWakerIsInert(t *testing.T) {
	var sink *WakeupSink
	if err := sink.DeliverEvent(context.Background(), grafanawebhook.NormalizedAlertEvent{}); err != nil {
		t.Errorf("a nil sink must be inert: %v", err)
	}
	sink = NewWakeupSink(nil)
	if err := sink.DeliverEvent(context.Background(), grafanawebhook.NormalizedAlertEvent{}); err != nil {
		t.Errorf("a nil waker must be inert: %v", err)
	}
}

// The sink must satisfy the receiver's EventSink contract, which is what lets the
// webhook path use it without importing this package's internals.
func TestWakeupSinkSatisfiesReceiverContract(t *testing.T) {
	var _ grafanawebhook.EventSink = NewWakeupSink(&countingWaker{})
}

// Delivering an event to the sink must not itself evaluate, notify or submit: the
// action belongs to the consumer, on its own goroutine.
func TestWakeupSinkPerformsNoAction(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
	w.seedGrant("tw1", "admin@example.test")
	w.seedFiringAlert("tw1", "gaep_w", "gaev_w", "HighCPU", testNow.Add(-5*time.Second))
	engine := newTestEngine(w)

	cursor := &fakeCursor{}
	consumer := NewConsumer(engine, w, cursor, nil, ConsumerConfig{
		BatchSize: 100, Clock: func() time.Time { return w.now },
	})
	sink := NewWakeupSink(consumer)

	event := w.events["gaev_w"]
	if err := sink.DeliverEvent(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	// Nothing has happened yet: the wakeup only queued a pass.
	if got := w.operationCount(); got != 0 {
		t.Errorf("operations = %d, want 0 before the consumer runs", got)
	}
	if w.postCount != 0 {
		t.Errorf("provider requests = %d, want 0", w.postCount)
	}
	// Running the pass does the work.
	consumer.RunOnce(context.Background())
	if got := w.operationCount(); got != 1 {
		t.Errorf("operations = %d, want 1 after the pass", got)
	}
}

// Wake must coalesce: a burst of deliveries must not queue unbounded work.
func TestWakeCoalesces(t *testing.T) {
	w := newFakeWorld(testNow)
	engine := newTestEngine(w)
	consumer := NewConsumer(engine, w, &fakeCursor{}, nil, ConsumerConfig{})
	// Many wakes with no pass in between must fill the single slot at most.
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			consumer.Wake()
		}()
	}
	wg.Wait()
	if got := len(consumer.wake); got > 1 {
		t.Errorf("queued wakeups = %d, want at most 1 (the signal must coalesce)", got)
	}
}

// The consumer must advance its cursor only past events it actually evaluated, and a
// cursor read failure must fall back to scanning rather than skipping work.
func TestConsumerCursorBehaviour(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeNotifyOnly))
	w.seedFiringAlert("tw1", "gaep_a1", "gaev_a1", "HighCPU", testNow.Add(-20*time.Second))
	w.seedFiringAlert("tw1", "gaep_a2", "gaev_a2", "HighCPU", testNow.Add(-10*time.Second))
	engine := newTestEngine(w)

	t.Run("advances past evaluated events", func(t *testing.T) {
		cursor := &fakeCursor{}
		c := NewConsumer(engine, w, cursor, nil, ConsumerConfig{
			BatchSize: 100, Clock: func() time.Time { return w.now },
		})
		c.RunOnce(context.Background())
		if cursor.cursor.Revision != 1 {
			t.Errorf("cursor revision = %d, want 1", cursor.cursor.Revision)
		}
		if !cursor.cursor.ReceivedAt.Equal(testNow.Add(-10 * time.Second)) {
			t.Errorf("watermark = %v, want the newest received_at", cursor.cursor.ReceivedAt)
		}
		if w.notificationCount() != 2 {
			t.Errorf("notifications = %d, want 2", w.notificationCount())
		}
	})

	t.Run("a contended cursor does not lose work", func(t *testing.T) {
		// Pre-advance the cursor so the consumer's advance conflicts.
		cursor := &fakeCursor{cursor: w.cursorSnapshot(5, testNow.Add(-20*time.Second))}
		c := NewConsumer(engine, w, cursor, nil, ConsumerConfig{
			BatchSize: 100, Clock: func() time.Time { return w.now },
		})
		before := w.notificationCount()
		c.RunOnce(context.Background())
		// The events at the boundary are rescanned and deduplicated, so no new
		// notifications appear, and nothing was lost.
		if got := w.notificationCount(); got != before {
			t.Errorf("notifications = %d, want %d (rescan must deduplicate)", got, before)
		}
	})
}

// cursorSnapshot builds a cursor value for tests that need a pre-existing position.
func (w *fakeWorld) cursorSnapshot(revision uint64, at time.Time) store.IPRotationPolicyCursor {
	return store.IPRotationPolicyCursor{ReceivedAt: at, Revision: revision}
}

// A submitter that always fails, used to prove the approval compensation path.
type failingSubmitter struct {
	calls int32
}

func (f *failingSubmitter) SubmitAutomated(context.Context, AutomatedSubmit) (SubmittedOperation, bool, error) {
	atomic.AddInt32(&f.calls, 1)
	return SubmittedOperation{}, false, errors.New("store unavailable")
}

// When no submitter is wired, an automatic decision must refuse rather than claim
// the episode and silently do nothing.
func TestAutomaticWithoutSubmitterRefuses(t *testing.T) {
	w := newFakeWorld(testNow)
	w.seedReadyServer("tw1")
	w.seedPolicy(actingPolicy("tw1", policy.ModeAutomatic))
	w.seedGrant("tw1", "admin@example.test")
	w.seedFiringAlert("tw1", "gaep_ns", "gaev_ns", "HighCPU", testNow.Add(-5*time.Second))
	// Engine built without a submitter.
	engine := New(w, w, w, nil,
		WithNotifier(w), WithTrackerReader(w), WithClock(func() time.Time { return w.now }),
	)

	if _, err := engine.Evaluate(context.Background(), "gaev_ns"); err == nil {
		t.Fatal("an automatic decision without a submitter must fail loudly")
	}
	// The claim was refunded, so the episode is not permanently consumed.
	if got := w.claimCount(); got != 0 {
		t.Errorf("claims = %d, want 0 after the refund", got)
	}
	if got := w.operationCount(); got != 0 {
		t.Errorf("operations = %d, want 0", got)
	}
}
