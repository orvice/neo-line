package bootstrap

import (
	"context"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/store"
)

func boolPtr(v bool) *bool { return &v }

func TestIPHistoryConfigEnabledDefaultsToTrue(t *testing.T) {
	cases := []struct {
		name string
		cfg  IPHistoryConfig
		want bool
	}{
		{name: "nil means enabled", cfg: IPHistoryConfig{}, want: true},
		{name: "explicit true", cfg: IPHistoryConfig{Enabled: boolPtr(true)}, want: true},
		{name: "explicit false", cfg: IPHistoryConfig{Enabled: boolPtr(false)}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.EnabledOrDefault(); got != tc.want {
				t.Fatalf("EnabledOrDefault() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestInitIPHistoryReturnsNilWhenDisabled(t *testing.T) {
	runtime, err := InitIPHistory(IPHistoryConfig{Enabled: boolPtr(false)}, nil, nil)
	if err != nil {
		t.Fatalf("a disabled worker must not fail startup: %v", err)
	}
	if runtime != nil {
		t.Fatal("a disabled worker must not build a runtime")
	}
	// The runtime's lifecycle helpers must tolerate nil receivers, because
	// main.go starts and tears down unconditionally.
	runtime.StartBackground(context.Background())
	runtime.Teardown(context.Background())
}

func TestInitIPHistoryRequiresAStore(t *testing.T) {
	if _, err := InitIPHistory(IPHistoryConfig{}, nil, nil); err == nil {
		t.Fatal("a nil store must be rejected")
	}
}

func TestInitIPHistoryBuildsAWorker(t *testing.T) {
	// A configured nameserver keeps the test away from /etc/resolv.conf, and
	// nothing resolves during construction.
	runtime, err := InitIPHistory(IPHistoryConfig{
		DNSServers:               []string{"192.0.2.53:53"},
		RetentionDays:            30,
		DNSTimeoutSeconds:        1,
		MinSampleIntervalSeconds: 30,
		MaxSampleIntervalSeconds: 600,
		PollIntervalSeconds:      1,
		LeaseDurationSeconds:     30,
	}, &store.MongoStore{}, nil)
	if err != nil {
		t.Fatalf("init ip history: %v", err)
	}
	if runtime == nil || runtime.Manager == nil {
		t.Fatal("an enabled worker must build a manager")
	}
	// The configured window is carried into the schedule.
	schedule := runtime.Manager.Schedule()
	if schedule.MinInterval != 30*time.Second {
		t.Fatalf("min interval = %v, want the configured 30s", schedule.MinInterval)
	}
	if schedule.MaxInterval != 10*time.Minute {
		t.Fatalf("max interval = %v, want the configured 10m", schedule.MaxInterval)
	}
	// The configured retention window is carried into the engine too, so the
	// explicit cleanup pass agrees with the TTL index.
	if got := runtime.Retention().DaysOrDefault(); got != 30 {
		t.Fatalf("retention = %d days, want the configured 30", got)
	}
	if got := runtime.Retention().Days; got != 30 {
		t.Fatalf("raw retention days = %d, want 30", got)
	}
	// Teardown of a never-started worker returns immediately.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	runtime.Teardown(ctx)
}

func TestInitIPHistoryRejectsBadNameserver(t *testing.T) {
	_, err := InitIPHistory(IPHistoryConfig{DNSServers: []string{"not-an-ip"}}, &store.MongoStore{}, nil)
	if err == nil {
		t.Fatal("an invalid nameserver must fail startup")
	}
}

func TestInitIPHistoryDefaultsToTheSystemResolver(t *testing.T) {
	// Reading the real /etc/resolv.conf is a local file read, not a network
	// call, and this environment provides one. Skip when it is absent so the
	// suite stays portable.
	runtime, err := InitIPHistory(IPHistoryConfig{}, &store.MongoStore{}, nil)
	if err != nil {
		t.Skipf("no usable system resolver configuration: %v", err)
	}
	if runtime == nil || runtime.Manager == nil {
		t.Fatal("an enabled worker must build a manager")
	}
	schedule := runtime.Manager.Schedule()
	if schedule.MinInterval != 60*time.Second || schedule.MaxInterval != 300*time.Second {
		t.Fatalf("default schedule = %+v, want 60s..300s", schedule)
	}
	// Without an explicit window the engine keeps the agreed 365-day default.
	if got := runtime.Retention().DaysOrDefault(); got != 365 {
		t.Fatalf("default retention = %d days, want 365", got)
	}
}

// TestIPHistoryRuntimeShutdownOrderIsNotDeadlocking is the B5 regression at the
// wiring layer.
//
// The production teardown must stop admission, cancel the worker context so the
// poll loop can observe Done, and only then wait. Waiting before cancelling
// deadlocks for the whole timeout, because the loop is tracked by the worker's
// task WaitGroup and never exits on its own.
func TestIPHistoryRuntimeShutdownOrderIsNotDeadlocking(t *testing.T) {
	runtime, err := InitIPHistory(IPHistoryConfig{
		DNSServers:           []string{"192.0.2.53:53"},
		PollIntervalSeconds:  1,
		LeaseDurationSeconds: 30,
	}, &store.MongoStore{}, nil)
	if err != nil {
		t.Fatalf("init ip history: %v", err)
	}

	workerCtx, cancelWorker := context.WithCancel(context.Background())
	runtime.StartBackground(workerCtx)

	// Production order from cmd/server/main.go: stop claiming, cancel the loop,
	// then tear down.
	start := time.Now()
	runtime.StopClaiming()
	cancelWorker()

	teardownCtx, teardownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	runtime.Teardown(teardownCtx)
	elapsed := time.Since(start)
	teardownErr := teardownCtx.Err()
	teardownCancel()

	if teardownErr != nil {
		t.Fatalf("Teardown timed out after %v: the poll loop was never cancelled "+
			"(B5: waiting before cancelling deadlocks)", elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("shutdown took %v, want a prompt return", elapsed)
	}
}

// TestIPHistoryRuntimeTeardownIsNilSafe keeps the unconditional call sites safe
// when the worker is disabled.
func TestIPHistoryRuntimeTeardownIsNilSafe(t *testing.T) {
	var runtime *IPHistoryRuntime
	runtime.StopClaiming()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	runtime.Teardown(ctx)
	runtime.StartBackground(ctx)
}
