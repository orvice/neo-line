package executor

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/httppost"
	"github.com/orvice/neo-line/internal/store"
)

const (
	oldIP = "203.0.113.10"
	newIP = "203.0.113.11"
)

func changedResult() iprotation.Result {
	return iprotation.Result{
		Outcome:    iprotation.OutcomeChanged,
		NewIP:      mustAddr(newIP),
		HTTPStatus: 200,
		Summary:    "provider reported a new public IPv4 address",
	}
}

func TestSubmitRequiresConfirmation(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	svc := newTestService(st, &fakeFactory{provider: &fakeProvider{}}, &fakeObserver{})

	if _, _, err := svc.Submit(context.Background(), SubmitRequest{
		ServerID: "tw1", IdempotencyKey: "key-00000001", ExpectedIP: oldIP,
		Actor: "admin@example.test",
	}); !errors.Is(err, errConfirmationRequired) {
		t.Fatalf("submit without confirmation: %v", err)
	}
	if len(st.ops) != 0 {
		t.Fatalf("operation was recorded without a confirmation")
	}
}

func TestPreflightReportsEveryBlocker(t *testing.T) {
	st := newFakeStore()
	svc := newTestService(st, &fakeFactory{}, &fakeObserver{})

	// No config, no server: only CONFIG_MISSING and CURRENT_IP_UNSET apply.
	st.servers["ghost"] = store.Server{ID: "ghost", Host: "ghost.test", Enabled: false}
	pf, err := svc.Preflight(context.Background(), "ghost", "admin@example.test", "api")
	if err != nil {
		t.Fatal(err)
	}
	if pf.Eligible {
		t.Fatal("preflight eligible without a config")
	}
	want := map[iprotation.PreflightIssue]bool{
		iprotation.PreflightConfigMissing:  true,
		iprotation.PreflightServerDisabled: true,
		iprotation.PreflightCurrentIPUnset: true,
	}
	for _, issue := range pf.Issues {
		delete(want, issue)
	}
	if len(want) != 0 {
		t.Fatalf("missing issues: %v (got %v)", want, pf.Issues)
	}
	if pf.ConfirmationID != "" {
		t.Error("ineligible preflight issued a confirmation")
	}
}

func TestPreflightDetectsInFlightAcrossRotationGroup(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, func(c *store.IPRotationConfig) { c.RotationGroup = "tw1-machine" })
	st.seed("tw1-alt", oldIP, func(c *store.IPRotationConfig) {
		c.RotationGroup = "tw1-machine"
		c.EndpointURL = "https://provider.example.test/rotate"
		c.EndpointHost = "provider.example.test"
	})
	svc := newTestService(st, &fakeFactory{provider: &fakeProvider{result: changedResult()}}, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")

	pf, err := svc.Preflight(context.Background(), "tw1-alt", "admin@example.test", "api")
	if err != nil {
		t.Fatal(err)
	}
	if pf.Eligible {
		t.Fatal("second logical entry of the same machine was eligible")
	}
	if pf.InFlightOperationID != op.ID {
		t.Fatalf("in-flight id = %q, want %q", pf.InFlightOperationID, op.ID)
	}
	var sawInFlight bool
	for _, i := range pf.Issues {
		if i == iprotation.PreflightOperationInFlight {
			sawInFlight = true
		}
	}
	if !sawInFlight {
		t.Fatalf("issues = %v", pf.Issues)
	}
}

func TestConfirmationIsSingleUse(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	svc := newTestService(st, &fakeFactory{provider: &fakeProvider{result: changedResult()}}, &fakeObserver{})
	pf, err := svc.Preflight(context.Background(), "tw1", "admin@example.test", "api")
	if err != nil || !pf.Eligible {
		t.Fatalf("preflight: %v %v", err, pf.Issues)
	}
	if _, _, err := svc.Submit(context.Background(), SubmitRequest{
		ServerID: "tw1", IdempotencyKey: "key-00000001", ExpectedIP: oldIP,
		ConfirmationID: pf.ConfirmationID, Actor: "admin@example.test",
	}); err != nil {
		t.Fatal(err)
	}
	// A second submit with a different key and the same confirmation must fail.
	if _, _, err := svc.Submit(context.Background(), SubmitRequest{
		ServerID: "tw1", IdempotencyKey: "key-00000002", ExpectedIP: oldIP,
		ConfirmationID: pf.ConfirmationID, Actor: "admin@example.test",
	}); !errors.Is(err, store.ErrIPRotationConfirmationInvalid) {
		t.Fatalf("confirmation reused: %v", err)
	}
}

func TestConfirmationRejectsChangedConfigRevision(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	svc := newTestService(st, &fakeFactory{provider: &fakeProvider{result: changedResult()}}, &fakeObserver{})
	pf, err := svc.Preflight(context.Background(), "tw1", "admin@example.test", "api")
	if err != nil || !pf.Eligible {
		t.Fatalf("preflight: %v %v", err, pf.Issues)
	}
	// The config changes between confirmation and submit.
	cfg := st.configs["tw1"]
	cfg.Revision++
	cfg.DDNSHostname = "tw1.example.test"
	st.configs["tw1"] = cfg

	if _, _, err := svc.Submit(context.Background(), SubmitRequest{
		ServerID: "tw1", IdempotencyKey: "key-00000001", ExpectedIP: oldIP,
		ConfirmationID: pf.ConfirmationID, Actor: "admin@example.test",
	}); !errors.Is(err, store.ErrIPRotationConfirmationInvalid) {
		t.Fatalf("stale revision accepted: %v", err)
	}
}

func TestSubmitIsIdempotentAndReplayReturnsOriginal(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	svc := newTestService(st, &fakeFactory{provider: &fakeProvider{result: changedResult()}}, &fakeObserver{})
	pf, err := svc.Preflight(context.Background(), "tw1", "admin@example.test", "api")
	if err != nil || !pf.Eligible {
		t.Fatalf("preflight: %v %v", err, pf.Issues)
	}
	req := SubmitRequest{
		ServerID: "tw1", IdempotencyKey: "key-00000001", ExpectedIP: oldIP,
		Reason: "maintenance", ConfirmationID: pf.ConfirmationID, Actor: "admin@example.test",
	}
	first, replayed, err := svc.Submit(context.Background(), req)
	if err != nil || replayed {
		t.Fatalf("first submit: %v replayed=%v", err, replayed)
	}
	second, replayed, err := svc.Submit(context.Background(), req)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !replayed || second.ID != first.ID {
		t.Fatalf("replay returned %q replayed=%v, want %q", second.ID, replayed, first.ID)
	}
	if len(st.ops) != 1 {
		t.Fatalf("replay created %d operations", len(st.ops))
	}
	// The same key with different parameters is a conflict, not a replay.
	req.Reason = "different"
	if _, _, err := svc.Submit(context.Background(), req); !errors.Is(err, store.ErrIPRotationIdempotencyConflict) {
		t.Fatalf("conflicting replay: %v", err)
	}
}

func TestExecuteSendsExactlyOnePostAndVerifies(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	provider := &fakeProvider{result: changedResult()}
	svc := newTestService(st, &fakeFactory{provider: provider}, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")

	svc.RunOnce(context.Background())

	if got := provider.submitCount(); got != 1 {
		t.Fatalf("POSTs sent = %d, want 1", got)
	}
	got, err := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != string(iprotation.StatusChanged) {
		t.Fatalf("status = %s (%s), want changed", got.Status, got.Summary)
	}
	if got.ResultIP != newIP {
		t.Fatalf("result_ip = %q", got.ResultIP)
	}
	// A second pass must not send another POST.
	svc.RunOnce(context.Background())
	if got := provider.submitCount(); got != 1 {
		t.Fatalf("POSTs after second pass = %d, want 1", got)
	}
	if cur, _ := st.GetIPRotationCurrentIP(context.Background(), "tw1"); cur.Address != newIP || cur.State != "confirmed" {
		t.Fatalf("current ip = %+v", cur)
	}
}

func TestConcurrentExecuteSendsOnePost(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	provider := &fakeProvider{result: changedResult()}
	factory := &fakeFactory{provider: provider}
	svc := newTestService(st, factory, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")

	// Two replicas each build their own candidate and race on the claim. The
	// store's compare-and-set is what makes only one win.
	const replicas = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < replicas; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			svc.execute(context.Background(), store.IPRotationDispatchCandidate{
				Operation: op, Config: st.configs["tw1"],
			})
		}()
	}
	close(start)
	wg.Wait()

	if got := provider.submitCount(); got != 1 {
		t.Fatalf("concurrent POSTs = %d, want exactly 1", got)
	}
}

func TestPreconditionChangeBlocksPost(t *testing.T) {
	cases := map[string]struct {
		mutate func(*fakeStore)
		code   iprotation.ErrorCode
	}{
		"config revision changed": {
			mutate: func(f *fakeStore) {
				cfg := f.configs["tw1"]
				cfg.Revision++
				f.configs["tw1"] = cfg
			},
			code: iprotation.ErrCodeConfigChanged,
		},
		"config disabled": {
			mutate: func(f *fakeStore) {
				cfg := f.configs["tw1"]
				cfg.Enabled = false
				f.configs["tw1"] = cfg
			},
			code: iprotation.ErrCodeConfigChanged,
		},
		"config deleted": {
			mutate: func(f *fakeStore) {
				delete(f.configs, "tw1")
			},
			code: iprotation.ErrCodeConfigChanged,
		},
		"address changed": {
			mutate: func(f *fakeStore) {
				f.states["tw1"] = store.IPRotationCurrentIP{ServerID: "tw1", Address: "203.0.113.99", State: "confirmed"}
			},
			code: iprotation.ErrCodeCurrentIPChanged,
		},
		"address no longer confirmed": {
			mutate: func(f *fakeStore) {
				f.states["tw1"] = store.IPRotationCurrentIP{ServerID: "tw1", Address: oldIP, State: "unverified"}
			},
			code: iprotation.ErrCodeCurrentIPChanged,
		},
		"state unreadable": {
			mutate: func(f *fakeStore) {
				f.failGetState = errors.New("mongo unavailable")
			},
			code: iprotation.ErrCodeResultUnverifiable,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			st := newFakeStore()
			st.seed("tw1", oldIP, nil)
			provider := &fakeProvider{result: changedResult()}
			svc := newTestService(st, &fakeFactory{provider: provider}, &fakeObserver{})
			op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")
			tc.mutate(st)

			svc.RunOnce(context.Background())

			if got := provider.submitCount(); got != 0 {
				t.Fatalf("POST sent despite %s", name)
			}
			got, err := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != string(iprotation.StatusFailed) {
				t.Fatalf("status = %s, want failed", got.Status)
			}
			if got.ErrorCode != string(tc.code) {
				t.Fatalf("error code = %s, want %s", got.ErrorCode, tc.code)
			}
		})
	}
}

func TestProviderUnchangedIsNotSuccess(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	provider := &fakeProvider{result: iprotation.Result{
		Outcome: iprotation.OutcomeUnchanged, ErrorCode: iprotation.ErrCodeIPNotChanged,
		HTTPStatus: 200, Summary: "provider reported the same public IPv4 address",
	}}
	svc := newTestService(st, &fakeFactory{provider: provider}, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")
	svc.RunOnce(context.Background())

	got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusUnchanged) {
		t.Fatalf("status = %s, want unchanged", got.Status)
	}
	if cur, _ := st.GetIPRotationCurrentIP(context.Background(), "tw1"); cur.Address != oldIP || cur.State != "confirmed" {
		t.Fatalf("current ip = %+v", cur)
	}
}

func TestProviderUnknownBlocksNewRotations(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	provider := &fakeProvider{result: iprotation.Result{
		Outcome: iprotation.OutcomeUnknown, ErrorCode: iprotation.ErrCodeProviderTimeout,
		Summary: "timed out waiting for provider response; result unknown",
	}}
	svc := newTestService(st, &fakeFactory{provider: provider}, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")
	svc.RunOnce(context.Background())

	got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusOutcomeUnknown) {
		t.Fatalf("status = %s, want outcome_unknown", got.Status)
	}
	if cur, _ := st.GetIPRotationCurrentIP(context.Background(), "tw1"); cur.State != "unverified" {
		t.Fatalf("state = %s, want unverified", cur.State)
	}
	// The unknown outcome still holds the slot.
	pf, err := svc.Preflight(context.Background(), "tw1", "admin@example.test", "api")
	if err != nil {
		t.Fatal(err)
	}
	if pf.Eligible {
		t.Fatal("preflight eligible while an unknown outcome is unresolved")
	}
	// And it is never resent.
	svc.RunOnce(context.Background())
	if got := provider.submitCount(); got != 1 {
		t.Fatalf("POSTs = %d, want 1", got)
	}
}

func TestDDNSVerificationRetriesThenSucceeds(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, func(c *store.IPRotationConfig) { c.DDNSHostname = "tw1.example.test" })
	provider := &fakeProvider{result: changedResult()}
	obs := &fakeObserver{dns: map[string][]string{}, httpsErr: map[string]error{}}
	obs.setDNS("tw1.example.test", oldIP)
	svc := newTestService(st, &fakeFactory{provider: provider}, obs)
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")

	svc.RunOnce(context.Background())
	got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusAccepted) || got.ExecutionState != string(iprotation.ExecutionVerifying) {
		t.Fatalf("after first pass: status=%s exec=%s", got.Status, got.ExecutionState)
	}
	if provider.submitCount() != 1 {
		t.Fatal("expected exactly one POST")
	}

	// DDNS converges, and the next attempt passes.
	obs.setDNS("tw1.example.test", newIP)
	st.advance(11 * time.Second)
	svc.RunOnce(context.Background())
	got, _ = st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusChanged) {
		t.Fatalf("status = %s (%s), want changed", got.Status, got.Summary)
	}
	if provider.submitCount() != 1 {
		t.Fatalf("verification sent another POST: %d", provider.submitCount())
	}
}

func TestDDNSNeverConvergesIsServiceUnrecovered(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, func(c *store.IPRotationConfig) {
		c.DDNSHostname = "tw1.example.test"
		c.VerificationTimeoutSeconds = 30
		c.VerificationIntervalSeconds = 5
	})
	provider := &fakeProvider{result: changedResult()}
	obs := &fakeObserver{dns: map[string][]string{"tw1.example.test": {oldIP}}, httpsErr: map[string]error{}}
	svc := newTestService(st, &fakeFactory{provider: provider}, obs)
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")

	for i := 0; i < 10; i++ {
		st.advance(10 * time.Second)
		svc.RunOnce(context.Background())
		got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
		if got.Status == string(iprotation.StatusServiceUnrecovered) {
			if got.ErrorCode != string(iprotation.ErrCodeDDNSNotConverged) {
				t.Fatalf("error code = %s", got.ErrorCode)
			}
			if got.ResultIP != newIP {
				t.Fatalf("result_ip = %q, want the observed new address", got.ResultIP)
			}
			if provider.submitCount() != 1 {
				t.Fatalf("POSTs = %d", provider.submitCount())
			}
			return
		}
	}
	t.Fatal("DDNS never converging never reported service_unrecovered")
}

func TestHTTPSFailureIsServiceUnrecovered(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, func(c *store.IPRotationConfig) {
		c.VerifyHTTPSURL = "https://tw1.example.test/health"
		c.VerifyHTTPSHost = "tw1.example.test"
		c.VerificationTimeoutSeconds = 30
		c.VerificationIntervalSeconds = 5
	})
	provider := &fakeProvider{result: changedResult()}
	obs := &fakeObserver{dns: map[string][]string{}, httpsErr: map[string]error{}}
	obs.setHTTPS("https://tw1.example.test/health", errors.New("x509: certificate signed by unknown authority"))
	svc := newTestService(st, &fakeFactory{provider: provider}, obs)
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")

	for i := 0; i < 10; i++ {
		st.advance(10 * time.Second)
		svc.RunOnce(context.Background())
		got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
		if got.Status == string(iprotation.StatusServiceUnrecovered) {
			if got.ErrorCode != string(iprotation.ErrCodeServiceUnhealthy) {
				t.Fatalf("error code = %s", got.ErrorCode)
			}
			return
		}
	}
	t.Fatal("a failing HTTPS check never reported service_unrecovered")
}

func TestCrashedDispatchIsResolvedByObservationNotResent(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, func(c *store.IPRotationConfig) { c.DDNSHostname = "tw1.example.test" })
	provider := &fakeProvider{result: changedResult()}
	obs := &fakeObserver{dns: map[string][]string{}, httpsErr: map[string]error{}}
	svc := newTestService(st, &fakeFactory{provider: provider}, obs)
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")

	// Simulate a crash after the dispatch marker was written but before any
	// result: the operation sits in DISPATCHING with a stale marker.
	if _, err := st.ClaimIPRotationDispatch(context.Background(), op.ID, st.now, time.Minute); err != nil {
		t.Fatal(err)
	}
	obs.setDNS("tw1.example.test", newIP)
	st.advance(3 * time.Minute)

	svc.RunOnce(context.Background())

	if got := provider.submitCount(); got != 0 {
		t.Fatalf("a crashed dispatch was resent: %d POSTs", got)
	}
	got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusChanged) {
		t.Fatalf("status = %s (%s), want changed from observation", got.Status, got.Summary)
	}
	if got.ResultIP != newIP {
		t.Fatalf("result_ip = %q", got.ResultIP)
	}
	if !strings.Contains(got.Summary, "recovered after interruption") {
		t.Fatalf("summary = %q", got.Summary)
	}
}

func TestCrashedDispatchWithoutObservationStaysBlocked(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil) // no DDNS target, nothing observable
	provider := &fakeProvider{result: changedResult()}
	svc := newTestService(st, &fakeFactory{provider: provider}, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")
	if _, err := st.ClaimIPRotationDispatch(context.Background(), op.ID, st.now, time.Minute); err != nil {
		t.Fatal(err)
	}
	st.advance(3 * time.Minute)
	svc.RunOnce(context.Background())

	if provider.submitCount() != 0 {
		t.Fatal("resent a crashed dispatch")
	}
	got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusAccepted) {
		t.Fatalf("status = %s, want still accepted (blocking)", got.Status)
	}
}

func TestManualResolveUnknownDoesNotResend(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	provider := &fakeProvider{result: iprotation.Result{
		Outcome: iprotation.OutcomeUnknown, ErrorCode: iprotation.ErrCodeProviderTimeout,
		Summary: "timed out",
	}}
	svc := newTestService(st, &fakeFactory{provider: provider}, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")
	svc.RunOnce(context.Background())

	updated, resolved, err := svc.ResolveOutcome(context.Background(), "tw1", op.ID, newIP, true)
	if err != nil {
		t.Fatal(err)
	}
	if !resolved {
		t.Fatal("manual resolution did not resolve")
	}
	if updated.Status != string(iprotation.StatusChanged) {
		t.Fatalf("status = %s", updated.Status)
	}
	if provider.submitCount() != 1 {
		t.Fatalf("manual resolution resent the POST: %d", provider.submitCount())
	}
}

func TestManualResolveUnchangedClearsSlot(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	provider := &fakeProvider{result: iprotation.Result{
		Outcome: iprotation.OutcomeUnknown, ErrorCode: iprotation.ErrCodeProviderTimeout,
		Summary: "timed out",
	}}
	svc := newTestService(st, &fakeFactory{provider: provider}, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")
	svc.RunOnce(context.Background())

	updated, resolved, err := svc.ResolveOutcome(context.Background(), "tw1", op.ID, oldIP, true)
	if err != nil {
		t.Fatal(err)
	}
	if !resolved || updated.Status != string(iprotation.StatusUnchanged) {
		t.Fatalf("status = %s resolved=%v", updated.Status, resolved)
	}
	if cur, _ := st.GetIPRotationCurrentIP(context.Background(), "tw1"); cur.State != "confirmed" || cur.Address != oldIP {
		t.Fatalf("current ip = %+v", cur)
	}
}

func TestProviderConstructionFailureIsDefinite(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	provider := &fakeProvider{result: changedResult()}
	svc := newTestService(st, &fakeFactory{provider: provider, err: httppost.ErrCredentialUnavailable}, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")

	svc.RunOnce(context.Background())
	if provider.submitCount() != 0 {
		t.Fatal("POST sent without a provider")
	}
	got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusFailed) {
		t.Fatalf("status = %s", got.Status)
	}
	if got.ErrorCode != string(iprotation.ErrCodeCredentialUnavailable) {
		t.Fatalf("error code = %s", got.ErrorCode)
	}
	if cur, _ := st.GetIPRotationCurrentIP(context.Background(), "tw1"); cur.State != "confirmed" || cur.Address != oldIP {
		t.Fatalf("current ip = %+v", cur)
	}
}

func TestCrossServerIsolation(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	st.seed("vn1", "198.51.100.20", nil)
	provider := &fakeProvider{result: changedResult()}
	svc := newTestService(st, &fakeFactory{provider: provider}, &fakeObserver{})

	tw := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")
	vn := confirmed(t, svc, st, "vn1", "key-00000002", "198.51.100.20", "")
	if tw.ID == vn.ID {
		t.Fatal("operations share an id")
	}
	svc.RunOnce(context.Background())
	if provider.submitCount() != 2 {
		t.Fatalf("POSTs = %d, want 2 (one per server)", provider.submitCount())
	}
	twOp, _ := st.GetIPRotationOperation(context.Background(), "tw1", tw.ID)
	vnOp, _ := st.GetIPRotationOperation(context.Background(), "vn1", vn.ID)
	if twOp.Status != string(iprotation.StatusChanged) || vnOp.Status != string(iprotation.StatusChanged) {
		t.Fatalf("statuses = %s / %s", twOp.Status, vnOp.Status)
	}
	// Reading one Server's operation by id from the other must fail.
	if _, err := st.GetIPRotationOperation(context.Background(), "vn1", tw.ID); err == nil {
		t.Fatal("cross-server operation read succeeded")
	}
}

func TestSummaryNeverCarriesSecrets(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	provider := &fakeProvider{result: iprotation.Result{
		Outcome:    iprotation.OutcomeUnchanged,
		ErrorCode:  iprotation.ErrCodeProviderRejected,
		HTTPStatus: 403,
		Summary:    "provider rejected the request with HTTP 403",
	}}
	svc := newTestService(st, &fakeFactory{provider: provider}, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")
	svc.RunOnce(context.Background())
	got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	for _, secret := range []string{"provider.example.test", "token", "Bearer"} {
		if strings.Contains(got.Summary, secret) {
			t.Fatalf("summary leaks %q: %q", secret, got.Summary)
		}
	}
}

func TestMCPSubmitNamesTheConfirmingHuman(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	svc := newTestService(st, &fakeFactory{provider: &fakeProvider{result: changedResult()}}, &fakeObserver{})

	// MCP preflight is read-only and never mints an execution confirmation.
	mcpPF, err := svc.Preflight(context.Background(), "tw1", "human@example.test", "mcp")
	if err != nil || !mcpPF.Eligible {
		t.Fatalf("mcp preflight: %v %v", err, mcpPF.Issues)
	}
	if mcpPF.ConfirmationID != "" {
		t.Fatalf("mcp preflight minted a confirmation id: %q", mcpPF.ConfirmationID)
	}

	// Only an authenticated human admin session (source=api) creates a live
	// confirmation that MCP can consume on that human's behalf.
	pf, err := svc.Preflight(context.Background(), "tw1", "human@example.test", "api")
	if err != nil || !pf.Eligible || pf.ConfirmationID == "" {
		t.Fatalf("api preflight: %v %v id=%q", err, pf.Issues, pf.ConfirmationID)
	}
	op, _, err := svc.Submit(context.Background(), SubmitRequest{
		ServerID: "tw1", IdempotencyKey: "key-00000001", ExpectedIP: oldIP,
		ConfirmationID: pf.ConfirmationID,
		Actor:          "mcp:ci-bot", AuthorizedBy: "human@example.test", Source: "mcp",
	})
	if err != nil {
		t.Fatal(err)
	}
	if op.Authorization.AuthorizedBy != "human@example.test" || op.Authorization.Actor != "mcp:ci-bot" {
		t.Fatalf("authorization = %+v", op.Authorization)
	}
	if op.Authorization.Source != "mcp" {
		t.Fatalf("source = %q", op.Authorization.Source)
	}
}

func TestImpactSummaryStatesTheEffect(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, func(c *store.IPRotationConfig) {
		c.DDNSHostname = "tw1.example.test"
		c.VerifyHTTPSURL = "https://tw1.example.test/health"
		c.VerifyHTTPSHost = "tw1.example.test"
	})
	svc := newTestService(st, &fakeFactory{provider: &fakeProvider{}}, &fakeObserver{})
	pf, err := svc.Preflight(context.Background(), "tw1", "admin@example.test", "api")
	if err != nil || !pf.Eligible {
		t.Fatalf("preflight: %v %v", err, pf.Issues)
	}
	for _, want := range []string{oldIP, "provider.example.test", "tw1.example.test", "公网 IPv4"} {
		if !strings.Contains(pf.ImpactSummary, want) {
			t.Errorf("impact summary missing %q: %s", want, pf.ImpactSummary)
		}
	}
}

// Regression: a manual resolve must not release the slot while the one allowed
// POST may still be running, or a second rotation could start on the same
// machine.
func TestResolveRefusesWhileDispatchMayBeInFlight(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	provider := &fakeProvider{result: changedResult()}
	svc := newTestService(st, &fakeFactory{provider: provider}, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")

	// Claim the dispatch marker without recording a result: this is exactly the
	// window where provider.Submit may be running.
	if _, err := st.ClaimIPRotationDispatch(context.Background(), op.ID, st.now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.ResolveOutcome(context.Background(), "tw1", op.ID, newIP, true); !errors.Is(err, ErrDispatchInFlight) {
		t.Fatalf("resolve during an in-flight dispatch: %v, want ErrDispatchInFlight", err)
	}
	// The operation still holds the slot, so a new rotation is blocked.
	pf, err := svc.Preflight(context.Background(), "tw1", "admin@example.test", "api")
	if err != nil {
		t.Fatal(err)
	}
	if pf.Eligible {
		t.Fatal("slot was released while a POST may still be in flight")
	}
	// After the lease expires, resolution is allowed and still sends no POST.
	st.advance(2 * time.Minute)
	updated, resolved, err := svc.ResolveOutcome(context.Background(), "tw1", op.ID, newIP, true)
	if err != nil {
		t.Fatal(err)
	}
	if !resolved || updated.Status != string(iprotation.StatusChanged) {
		t.Fatalf("status = %s resolved=%v", updated.Status, resolved)
	}
	if provider.submitCount() != 0 {
		t.Fatalf("resolution sent a POST: %d", provider.submitCount())
	}
}

// Regression: an operation that never sent its POST cannot have changed the
// address, so resolving it as "changed" is a false success.
func TestResolveRefusesChangeWhenNeverDispatched(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	svc := newTestService(st, &fakeFactory{provider: &fakeProvider{}}, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")

	// execution_state is pending_dispatch: nothing was sent.
	if _, _, err := svc.ResolveOutcome(context.Background(), "tw1", op.ID, newIP, true); !errors.Is(err, ErrNotDispatched) {
		t.Fatalf("resolve of an unsent operation: %v, want ErrNotDispatched", err)
	}
	// The unchanged observation is accepted and reports "unchanged".
	updated, resolved, err := svc.ResolveOutcome(context.Background(), "tw1", op.ID, oldIP, true)
	if err != nil {
		t.Fatal(err)
	}
	if !resolved || updated.Status != string(iprotation.StatusUnchanged) {
		t.Fatalf("status = %s resolved=%v", updated.Status, resolved)
	}
	if updated.ErrorCode != string(iprotation.ErrCodeExecutionNotDispatched) {
		t.Fatalf("error code = %s", updated.ErrorCode)
	}
}

// Regression: a failed provider-acceptance check must never be promoted to
// passed, which would report success without a valid provider outcome.
func TestVerificationNeverPromotesFailedAcceptance(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	svc := newTestService(st, &fakeFactory{provider: &fakeProvider{result: changedResult()}}, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")
	// Force the operation into verifying with a failed acceptance check, as a
	// corrupted or partially-written record could.
	if _, err := st.ClaimIPRotationDispatch(context.Background(), op.ID, st.now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MarkIPRotationVerifying(context.Background(), op.ID, 0, newIP,
		st.now.Add(30*time.Second), st.now, []store.IPRotationVerification{
			{Kind: string(iprotation.VerificationProviderAccepted), State: string(iprotation.VerificationFailed)},
			{Kind: string(iprotation.VerificationPublicIPChanged), State: string(iprotation.VerificationPassed)},
			{Kind: string(iprotation.VerificationDDNSConverged), State: string(iprotation.VerificationSkipped)},
			{Kind: string(iprotation.VerificationServiceRecovered), State: string(iprotation.VerificationSkipped)},
		}, st.now); err != nil {
		t.Fatal(err)
	}

	svc.RunOnce(context.Background())
	got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status == string(iprotation.StatusChanged) {
		t.Fatalf("a failed provider acceptance was reported as success: %s", got.Summary)
	}

	// Once the window expires it settles as service_unrecovered, not changed.
	st.advance(2 * time.Minute)
	svc.RunOnce(context.Background())
	got, _ = st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusServiceUnrecovered) {
		t.Fatalf("status = %s, want service_unrecovered", got.Status)
	}
}

// Regression: a missing verification deadline must not become a sliding window
// that retries forever.
func TestMissingDeadlineStillTerminates(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, func(c *store.IPRotationConfig) { c.DDNSHostname = "tw1.example.test" })
	obs := &fakeObserver{dns: map[string][]string{"tw1.example.test": {oldIP}}, httpsErr: map[string]error{}}
	svc := newTestService(st, &fakeFactory{provider: &fakeProvider{result: changedResult()}}, obs)
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")
	if _, err := st.ClaimIPRotationDispatch(context.Background(), op.ID, st.now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MarkIPRotationVerifying(context.Background(), op.ID, 200, newIP,
		st.now.Add(30*time.Second), st.now, []store.IPRotationVerification{
			{Kind: string(iprotation.VerificationProviderAccepted), State: string(iprotation.VerificationPassed)},
			{Kind: string(iprotation.VerificationPublicIPChanged), State: string(iprotation.VerificationPassed)},
			{Kind: string(iprotation.VerificationDDNSConverged), State: string(iprotation.VerificationPending)},
			{Kind: string(iprotation.VerificationServiceRecovered), State: string(iprotation.VerificationSkipped)},
		}, st.now); err != nil {
		t.Fatal(err)
	}
	// Simulate a record whose deadline was never written.
	st.mu.Lock()
	o := st.ops[op.ID]
	o.VerificationDeadlineAt = nil
	st.ops[op.ID] = o
	st.mu.Unlock()

	for i := 0; i < 5; i++ {
		svc.RunOnce(context.Background())
		got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
		if got.Status != string(iprotation.StatusAccepted) {
			if got.Status != string(iprotation.StatusServiceUnrecovered) {
				t.Fatalf("status = %s, want service_unrecovered", got.Status)
			}
			return
		}
		st.advance(10 * time.Second)
	}
	t.Fatal("an operation with no verification deadline never terminated")
}

// Regression: a submit whose confirmer differs from the preflight's confirmer
// must be refused, so an MCP caller cannot attribute a rotation to someone else.
func TestSubmitRejectsDifferentConfirmer(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	svc := newTestService(st, &fakeFactory{provider: &fakeProvider{result: changedResult()}}, &fakeObserver{})
	pf, err := svc.Preflight(context.Background(), "tw1", "human@example.test", "api")
	if err != nil || !pf.Eligible {
		t.Fatalf("preflight: %v %v", err, pf.Issues)
	}
	_, _, err = svc.Submit(context.Background(), SubmitRequest{
		ServerID: "tw1", IdempotencyKey: "key-00000001", ExpectedIP: oldIP,
		ConfirmationID: pf.ConfirmationID,
		Actor:          "mcp:bot", AuthorizedBy: "someone-else@example.test", Source: "mcp",
	})
	if !errors.Is(err, store.ErrIPRotationConfirmationInvalid) {
		t.Fatalf("submit with a different confirmer: %v, want confirmation invalid", err)
	}
}

// P0-1: provider_accepted is passed ONLY for configured success status codes;
// 3xx/4xx/pre-connect/call-error are failed, 5xx/unconfigured-2xx/post-connect
// are inconclusive; public_ip_changed is failed on OutcomeUnchanged.
func TestVerificationsForAllProviderOutcomes(t *testing.T) {
	verifState := func(vs []store.IPRotationVerification, kind iprotation.VerificationKind) string {
		for _, v := range vs {
			if v.Kind == string(kind) {
				return v.State
			}
		}
		return ""
	}

	cases := []struct {
		name          string
		result        iprotation.Result
		submitErr     error
		wantStatus    iprotation.Status
		wantAccepted  iprotation.VerificationState
		wantIPChanged iprotation.VerificationState
	}{
		{
			name: "403 rejected",
			result: iprotation.Result{
				Outcome: iprotation.OutcomeUnchanged, ErrorCode: iprotation.ErrCodeProviderRejected,
				HTTPStatus: 403, Summary: "provider rejected the request with HTTP 403",
			},
			wantStatus:    iprotation.StatusFailed,
			wantAccepted:  iprotation.VerificationFailed,
			wantIPChanged: iprotation.VerificationFailed,
		},
		{
			name: "302 redirect rejected",
			result: iprotation.Result{
				Outcome: iprotation.OutcomeUnchanged, ErrorCode: iprotation.ErrCodeProviderRejected,
				HTTPStatus: 302, Summary: "provider responded with HTTP 302; redirects are not followed",
			},
			wantStatus:    iprotation.StatusFailed,
			wantAccepted:  iprotation.VerificationFailed,
			wantIPChanged: iprotation.VerificationFailed,
		},
		{
			name: "pre-connect dial/TLS error",
			result: iprotation.Result{
				Outcome: iprotation.OutcomeUnchanged, ErrorCode: iprotation.ErrCodeProviderUnreachable,
				HTTPStatus: 0, Summary: "TLS handshake failed; request not sent",
			},
			wantStatus:    iprotation.StatusFailed,
			wantAccepted:  iprotation.VerificationFailed,
			wantIPChanged: iprotation.VerificationFailed,
		},
		{
			name: "500 internal server error",
			result: iprotation.Result{
				Outcome: iprotation.OutcomeUnknown, ErrorCode: iprotation.ErrCodeResultUnverifiable,
				HTTPStatus: 500, Summary: "provider failed with HTTP 500; result unknown",
			},
			wantStatus:    iprotation.StatusOutcomeUnknown,
			wantAccepted:  iprotation.VerificationInconclusive,
			wantIPChanged: iprotation.VerificationInconclusive,
		},
		{
			name: "unconfigured 202 status",
			result: iprotation.Result{
				Outcome: iprotation.OutcomeUnknown, ErrorCode: iprotation.ErrCodeResultUnverifiable,
				HTTPStatus: 202, Summary: "provider responded with HTTP 202, which is not a configured success code; result unknown",
			},
			wantStatus:    iprotation.StatusOutcomeUnknown,
			wantAccepted:  iprotation.VerificationInconclusive,
			wantIPChanged: iprotation.VerificationInconclusive,
		},
		{
			name: "post-connect timeout",
			result: iprotation.Result{
				Outcome: iprotation.OutcomeUnknown, ErrorCode: iprotation.ErrCodeProviderTimeout,
				HTTPStatus: 0, Summary: "timed out waiting for provider response; result unknown",
			},
			wantStatus:    iprotation.StatusOutcomeUnknown,
			wantAccepted:  iprotation.VerificationInconclusive,
			wantIPChanged: iprotation.VerificationInconclusive,
		},
		{
			name:          "provider submit Go error",
			submitErr:     errors.New("unexpected provider fault"),
			wantStatus:    iprotation.StatusOutcomeUnknown,
			wantAccepted:  iprotation.VerificationFailed,
			wantIPChanged: iprotation.VerificationInconclusive,
		},
		{
			name: "configured 200 ip unchanged",
			result: iprotation.Result{
				Outcome: iprotation.OutcomeUnchanged, ErrorCode: iprotation.ErrCodeIPNotChanged,
				HTTPStatus: 200, Summary: "provider reported the same public IPv4 address",
			},
			wantStatus:    iprotation.StatusUnchanged,
			wantAccepted:  iprotation.VerificationPassed,
			wantIPChanged: iprotation.VerificationFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newFakeStore()
			st.seed("tw1", oldIP, nil)
			provider := &fakeProvider{result: tc.result, err: tc.submitErr}
			svc := newTestService(st, &fakeFactory{provider: provider}, &fakeObserver{})
			op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")
			svc.RunOnce(context.Background())

			got, err := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != string(tc.wantStatus) {
				t.Fatalf("status = %s, want %s", got.Status, tc.wantStatus)
			}
			if gotAcc := verifState(got.Verifications, iprotation.VerificationProviderAccepted); gotAcc != string(tc.wantAccepted) {
				t.Fatalf("provider_accepted = %q, want %q", gotAcc, tc.wantAccepted)
			}
			if gotIP := verifState(got.Verifications, iprotation.VerificationPublicIPChanged); gotIP != string(tc.wantIPChanged) {
				t.Fatalf("public_ip_changed = %q, want %q", gotIP, tc.wantIPChanged)
			}
		})
	}
}

// P0-2: a replica seeing a precondition failure after another replica already
// claimed DISPATCHING must not abort the in-flight operation or release the slot.
func TestPreconditionFailureCannotInterruptDispatching(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	svc := newTestService(st, &fakeFactory{provider: &fakeProvider{result: changedResult()}}, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")

	// Replica A claims DISPATCHING.
	if _, err := st.ClaimIPRotationDispatch(context.Background(), op.ID, st.now, time.Minute); err != nil {
		t.Fatal(err)
	}
	// Config revision changes while Replica A is inside provider.Submit.
	cfg := st.configs["tw1"]
	cfg.Revision++
	st.configs["tw1"] = cfg

	// Replica B still holds the stale PENDING_DISPATCH candidate and runs execute.
	err := svc.execute(context.Background(), store.IPRotationDispatchCandidate{Operation: op, Config: cfg})
	if !errors.Is(err, ErrNotExecutable) {
		t.Fatalf("stale replica execute = %v, want ErrNotExecutable", err)
	}
	got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusAccepted) || got.ExecutionState != string(iprotation.ExecutionDispatching) {
		t.Fatalf("in-flight dispatch was clobbered: status=%s exec=%s", got.Status, got.ExecutionState)
	}
	if _, inFlightErr := st.FindIPRotationInFlightForSlot(context.Background(), "server:tw1"); inFlightErr != nil {
		t.Fatalf("slot was released prematurely: %v", inFlightErr)
	}
}

// P0-2: an operation whose confirmation expired between Submit and dispatch is
// refused with confirmation_expired and sends no POST.
func TestExpiredConfirmationRefusedBeforeDispatch(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	provider := &fakeProvider{result: changedResult()}
	svc := newTestService(st, &fakeFactory{provider: provider}, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")

	// Advance past the 2-minute confirmation TTL before RunOnce dispatches.
	st.advance(3 * time.Minute)
	svc.RunOnce(context.Background())

	if provider.submitCount() != 0 {
		t.Fatalf("POST sent for expired confirmation: %d", provider.submitCount())
	}
	got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusFailed) || got.ErrorCode != string(iprotation.ErrCodeConfirmationExpired) {
		t.Fatalf("got status=%s code=%s, want failed/confirmation_expired", got.Status, got.ErrorCode)
	}
}

// P0-2: a CAS loser in CompleteIPRotationOperation never pollutes current_ip.
func TestCompleteCASLoserDoesNotPolluteCurrentIP(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	svc := newTestService(st, &fakeFactory{provider: &fakeProvider{result: changedResult()}}, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")
	svc.RunOnce(context.Background())

	// Operation is already changed -> newIP. A stale completion trying to mark
	// outcome_unknown or failed must lose CAS and leave current_ip intact.
	if _, err := st.CompleteIPRotationOperation(context.Background(), store.IPRotationCompletion{
		OperationID: op.ID, ServerID: "tw1", To: iprotation.StatusOutcomeUnknown, Now: st.now,
	}); !errors.Is(err, store.ErrIPRotationTransition) {
		t.Fatalf("stale completion err = %v, want ErrIPRotationTransition", err)
	}
	cur, _ := st.GetIPRotationCurrentIP(context.Background(), "tw1")
	if cur.Address != newIP || cur.State != string(iprotation.IPStateConfirmed) {
		t.Fatalf("current_ip polluted: %+v", cur)
	}
}

// P0-3: after a crash, seeing previous_ip once on DDNS must NOT release the slot
// as unchanged/execution_not_dispatched; it retries across the verification
// window and moves to outcome_unknown if unchanged by the deadline.
func TestCrashedDispatchSeeingPreviousIPRetriesThenOutcomeUnknown(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, func(c *store.IPRotationConfig) {
		c.DDNSHostname = "tw1.example.test"
		c.VerificationTimeoutSeconds = 30
		c.VerificationIntervalSeconds = 5
	})
	provider := &fakeProvider{result: changedResult()}
	obs := &fakeObserver{dns: map[string][]string{"tw1.example.test": {oldIP}}, httpsErr: map[string]error{}}
	svc := newTestService(st, &fakeFactory{provider: provider}, obs)
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")

	if _, err := st.ClaimIPRotationDispatch(context.Background(), op.ID, st.now, time.Minute); err != nil {
		t.Fatal(err)
	}
	st.advance(2 * time.Minute)
	svc.RunOnce(context.Background())

	got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusAccepted) || got.ExecutionState != string(iprotation.ExecutionVerifying) {
		t.Fatalf("after first recovery check: status=%s exec=%s, want accepted/verifying (slot held)", got.Status, got.ExecutionState)
	}
	if pf, _ := svc.Preflight(context.Background(), "tw1", "admin@example.test", "api"); pf.Eligible {
		t.Fatal("slot released while crashed dispatch is still within observation window")
	}

	// Expire the verification window while DDNS still returns previous_ip.
	st.advance(time.Minute)
	svc.RunOnce(context.Background())

	got, _ = st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusOutcomeUnknown) {
		t.Fatalf("after window expiry: status=%s, want outcome_unknown", got.Status)
	}
	if cur, _ := st.GetIPRotationCurrentIP(context.Background(), "tw1"); cur.State != string(iprotation.IPStateUnverified) {
		t.Fatalf("current_ip = %+v, want unverified", cur)
	}
	if provider.submitCount() != 0 {
		t.Fatalf("crashed dispatch resent POST: %d", provider.submitCount())
	}
}

// P0-3: crashed dispatch sees previous_ip first, then DDNS propagates to newIP,
// then HTTPS fails once before succeeding -> settles as changed with 0 POSTs.
func TestCrashedDispatchRetriesDDNSAndHTTPSBeforeChanging(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, func(c *store.IPRotationConfig) {
		c.DDNSHostname = "tw1.example.test"
		c.VerifyHTTPSURL = "https://tw1.example.test/health"
		c.VerifyHTTPSHost = "tw1.example.test"
		c.VerificationTimeoutSeconds = 60
		c.VerificationIntervalSeconds = 5
	})
	provider := &fakeProvider{result: changedResult()}
	obs := &fakeObserver{
		dns:      map[string][]string{"tw1.example.test": {oldIP}},
		httpsErr: map[string]error{"https://tw1.example.test/health": errors.New("connection refused")},
	}
	svc := newTestService(st, &fakeFactory{provider: provider}, obs)
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")
	if _, err := st.ClaimIPRotationDispatch(context.Background(), op.ID, st.now, time.Minute); err != nil {
		t.Fatal(err)
	}
	// Pass 1: lease expired, DDNS still oldIP -> enters verifying, does NOT call HTTPS yet.
	st.advance(2 * time.Minute)
	svc.RunOnce(context.Background())
	if obs.httpsN != 0 {
		t.Fatalf("HTTPS checked before IP changed: %d", obs.httpsN)
	}

	// Pass 2: DDNS now points to newIP, HTTPS fails -> stays verifying.
	obs.setDNS("tw1.example.test", newIP)
	st.advance(10 * time.Second)
	svc.RunOnce(context.Background())
	got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusAccepted) || got.ExecutionState != string(iprotation.ExecutionVerifying) {
		t.Fatalf("pass 2: status=%s exec=%s, want accepted/verifying", got.Status, got.ExecutionState)
	}
	if obs.httpsN != 1 {
		t.Fatalf("HTTPS attempts = %d, want 1", obs.httpsN)
	}

	// Pass 3: HTTPS recovers -> settles as changed!
	obs.setHTTPS("https://tw1.example.test/health", nil)
	st.advance(10 * time.Second)
	svc.RunOnce(context.Background())
	got, _ = st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusChanged) || got.ResultIP != newIP {
		t.Fatalf("pass 3: status=%s result_ip=%q (%s)", got.Status, got.ResultIP, got.Summary)
	}
	if provider.submitCount() != 0 {
		t.Fatalf("POSTs = %d, want 0", provider.submitCount())
	}
}

// P0-3: provider returns configured 2xx with response_ip_field == "" and
// ddns_hostname + verify_https_url configured -> enters verifying, retries
// observation across the window, and settles as changed once DDNS + HTTPS pass.
func TestAccepted2xxWithoutResponseIPFieldVerifiesViaDDNSAndHTTPS(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, func(c *store.IPRotationConfig) {
		c.ResponseIPField = ""
		c.DDNSHostname = "tw1.example.test"
		c.VerifyHTTPSURL = "https://tw1.example.test/health"
		c.VerifyHTTPSHost = "tw1.example.test"
		c.VerificationTimeoutSeconds = 60
		c.VerificationIntervalSeconds = 5
	})
	provider := &fakeProvider{result: iprotation.Result{
		Outcome:    iprotation.OutcomeUnknown,
		HTTPStatus: 200,
		ErrorCode:  iprotation.ErrCodeResultUnverifiable,
		Summary:    "provider accepted the request but did not report the new address; verify independently",
	}}
	obs := &fakeObserver{
		dns:      map[string][]string{"tw1.example.test": {oldIP}},
		httpsErr: map[string]error{"https://tw1.example.test/health": errors.New("tls handshake timeout")},
	}
	svc := newTestService(st, &fakeFactory{provider: provider}, obs)
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")

	// Pass 1: POST accepted (200), enters verifying, DDNS still oldIP.
	svc.RunOnce(context.Background())
	got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusAccepted) || got.ExecutionState != string(iprotation.ExecutionVerifying) {
		t.Fatalf("pass 1: status=%s exec=%s, want accepted/verifying", got.Status, got.ExecutionState)
	}
	if provider.submitCount() != 1 {
		t.Fatalf("POSTs = %d, want 1", provider.submitCount())
	}

	// Pass 2: DDNS propagates to newIP, HTTPS still failing.
	obs.setDNS("tw1.example.test", newIP)
	st.advance(10 * time.Second)
	svc.RunOnce(context.Background())
	got, _ = st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusAccepted) {
		t.Fatalf("pass 2: status=%s, want accepted", got.Status)
	}

	// Pass 3: HTTPS succeeds -> changed!
	obs.setHTTPS("https://tw1.example.test/health", nil)
	st.advance(10 * time.Second)
	svc.RunOnce(context.Background())
	got, _ = st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
	if got.Status != string(iprotation.StatusChanged) || got.ResultIP != newIP {
		t.Fatalf("pass 3: status=%s result_ip=%q (%s)", got.Status, got.ResultIP, got.Summary)
	}
	if provider.submitCount() != 1 {
		t.Fatalf("POSTs = %d, want 1", provider.submitCount())
	}
}

// P1-6: MCP cannot self-authorize even if a source="mcp" confirmation exists.
func TestMCPCannotConsumeNonAPIConfirmation(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	svc := newTestService(st, &fakeFactory{provider: &fakeProvider{result: changedResult()}}, &fakeObserver{})

	// Directly inject a source="mcp" confirmation to prove Consume refuses it.
	c, err := st.CreateIPRotationConfirmation(context.Background(), store.IPRotationConfirmation{
		ID: "iprc_forged_mcp", ServerID: "tw1", ExpectedIP: oldIP, ConfigRevision: 1,
		SlotKey: "server:tw1", ConfirmedBy: "human@example.test", Source: "mcp",
		CreatedAt: st.now, ExpiresAt: st.now.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Submit(context.Background(), SubmitRequest{
		ServerID: "tw1", IdempotencyKey: "key-00000001", ExpectedIP: oldIP,
		ConfirmationID: c.ID, Actor: "mcp:bot", AuthorizedBy: "human@example.test", Source: "mcp",
	}); !errors.Is(err, store.ErrIPRotationConfirmationInvalid) {
		t.Fatalf("mcp confirmation accepted: %v", err)
	}
}

// P1-7: NetObserver.CheckHTTPS blocks private/loopback/metadata destinations by
// default and never follows redirects.
func TestNetObserverCheckHTTPSBlocksPrivateAndRedirects(t *testing.T) {
	var hits int
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/ok", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	// Default production NetObserver blocks loopback & cloud metadata without dialing.
	prod := NetObserver{}
	for _, target := range []string{
		srv.URL + "/ok",
		"https://169.254.169.254/latest/meta-data",
		"https://10.0.0.1/health",
	} {
		if err := prod.CheckHTTPS(context.Background(), target); !errors.Is(err, iprotation.ErrDestinationBlocked) {
			t.Fatalf("CheckHTTPS(%s) = %v, want ErrDestinationBlocked", target, err)
		}
	}
	if hits != 0 {
		t.Fatalf("blocked loopback server was contacted %d times", hits)
	}

	// Explicit AllowPrivateDestinations + trusted test CA succeeds on 200 and rejects 302.
	transport := srv.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    transport.TLSClientConfig.RootCAs,
	}
	simObs := NetObserver{
		AllowPrivateDestinations: true,
		HTTPClient: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	if err := simObs.CheckHTTPS(context.Background(), srv.URL+"/ok"); err != nil {
		t.Fatalf("CheckHTTPS(/ok) = %v", err)
	}
	if err := simObs.CheckHTTPS(context.Background(), srv.URL+"/redirect"); err == nil {
		t.Fatal("CheckHTTPS(/redirect) succeeded despite 302")
	}
}

// P1-7: production policy rejects http:// endpoints in Preflight, and
// ProviderFor error codes are mapped distinctly rather than always
// credential_unavailable.
func TestProductionPolicyRejectsInsecureHTTPAndDistinguishesBuildErrors(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, func(c *store.IPRotationConfig) {
		c.EndpointURL = "http://provider.example.test/rotate"
	})
	svc := newTestService(st, &fakeFactory{provider: &fakeProvider{}}, &fakeObserver{})
	pf, err := svc.Preflight(context.Background(), "tw1", "admin@example.test", "api")
	if err != nil {
		t.Fatal(err)
	}
	if pf.Eligible {
		t.Fatal("preflight accepted http:// endpoint under production policy")
	}

	cases := []struct {
		name     string
		buildErr error
		wantCode iprotation.ErrorCode
	}{
		{"insecure endpoint", httppost.ErrInsecureEndpoint, iprotation.ErrCodeProviderUnreachable},
		{"private endpoint", httppost.ErrEndpointNotPermitted, iprotation.ErrCodeProviderUnreachable},
		{"config revision changed", httppost.ErrConfigRevisionChanged, iprotation.ErrCodeConfigChanged},
		{"credential unavailable", httppost.ErrCredentialUnavailable, iprotation.ErrCodeCredentialUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newFakeStore()
			st.seed("tw1", oldIP, nil)
			svc := newTestService(st, &fakeFactory{err: tc.buildErr}, &fakeObserver{})
			op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")
			svc.RunOnce(context.Background())
			got, _ := st.GetIPRotationOperation(context.Background(), "tw1", op.ID)
			if got.Status != string(iprotation.StatusFailed) || got.ErrorCode != string(tc.wantCode) {
				t.Fatalf("got status=%s code=%s, want failed/%s", got.Status, got.ErrorCode, tc.wantCode)
			}
		})
	}
}

// P2-8: GiveUpUnknown transitions outcome_unknown (or lease-expired unobservable
// dispatching) to recovery_failed, releasing the slot while keeping current_ip
// unverified.
func TestGiveUpUnknownReleasesSlotAndKeepsIPUnverified(t *testing.T) {
	st := newFakeStore()
	st.seed("tw1", oldIP, nil)
	provider := &fakeProvider{result: iprotation.Result{
		Outcome: iprotation.OutcomeUnknown, ErrorCode: iprotation.ErrCodeProviderTimeout,
		Summary: "timed out",
	}}
	svc := newTestService(st, &fakeFactory{provider: provider}, &fakeObserver{})
	op := confirmed(t, svc, st, "tw1", "key-00000001", oldIP, "")
	svc.RunOnce(context.Background())

	got, err := svc.GiveUpUnknown(context.Background(), "tw1", op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != string(iprotation.StatusRecoveryFailed) || got.ErrorCode != string(iprotation.ErrCodeRecoveryExhausted) {
		t.Fatalf("status=%s code=%s", got.Status, got.ErrorCode)
	}
	if _, ferr := st.FindIPRotationInFlightForSlot(context.Background(), "server:tw1"); ferr == nil {
		t.Fatal("slot still held after recovery_failed")
	}
	if cur, _ := st.GetIPRotationCurrentIP(context.Background(), "tw1"); cur.State != string(iprotation.IPStateUnverified) {
		t.Fatalf("current_ip = %+v, want unverified", cur)
	}

	// Lease-expired unobservable dispatching can also be marked recovery_failed,
	// while a live lease refuses with ErrDispatchInFlight.
	st.states["tw1"] = store.IPRotationCurrentIP{ServerID: "tw1", Address: oldIP, State: string(iprotation.IPStateConfirmed)}
	op2 := confirmed(t, svc, st, "tw1", "key-00000002", oldIP, "")
	if _, err := st.ClaimIPRotationDispatch(context.Background(), op2.ID, st.now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GiveUpUnknown(context.Background(), "tw1", op2.ID); !errors.Is(err, ErrDispatchInFlight) {
		t.Fatalf("live dispatch GiveUpUnknown = %v, want ErrDispatchInFlight", err)
	}
	st.advance(2 * time.Minute)
	got2, err := svc.GiveUpUnknown(context.Background(), "tw1", op2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got2.Status != string(iprotation.StatusRecoveryFailed) {
		t.Fatalf("status = %s, want recovery_failed", got2.Status)
	}
}
