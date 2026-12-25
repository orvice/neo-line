package store_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/grafanawebhook"
	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/store"
)

// Scenario 1 of the acceptance matrix: default-off and unauthorized interception.
//
// This is the guarantee the whole feature rests on: a Server with no explicit
// policy, a disabled policy, or an automatic policy without a live explicit
// auto-authorization must never rotate. TW1 / VN1 / PH1 are the concrete instances,
// so the three are exercised by name.
func TestAcceptance01DefaultOffAndUnauthorizedIsIntercepted(t *testing.T) {
	cases := []struct {
		name string
		// setup installs whatever policy/authorization state the case needs.
		setup func(h *accHarness, serverID string)
		// wantReason is the decision reason the engine must record.
		wantReason policy.ReasonCode
	}{
		{
			name:       "no policy at all is disabled",
			setup:      func(*accHarness, string) {},
			wantReason: policy.ReasonPolicyMissing,
		},
		{
			name: "explicitly disabled policy",
			setup: func(h *accHarness, serverID string) {
				h.seedPolicy(accActingPolicy(serverID, policy.ModeDisabled))
			},
			wantReason: policy.ReasonPolicyDisabled,
		},
		{
			name: "automatic without any auto-authorization",
			setup: func(h *accHarness, serverID string) {
				h.seedPolicy(accActingPolicy(serverID, policy.ModeAutomatic))
			},
			wantReason: policy.ReasonAutoAuthMissing,
		},
		{
			name: "automatic with a revoked auto-authorization",
			setup: func(h *accHarness, serverID string) {
				h.seedPolicy(accActingPolicy(serverID, policy.ModeAutomatic))
				h.seedGrant(serverID, "admin@example.test")
				if _, err := h.store.RevokeIPRotationAutoAuthorization(context.Background(), serverID, "admin@example.test", "matrix"); err != nil {
					h.t.Fatalf("revoke: %v", err)
				}
			},
			wantReason: policy.ReasonAutoAuthRevoked,
		},
	}

	// The three protected Servers are exercised by name, because "TW1/VN1/PH1 stay
	// off" is the literal requirement. Each is seeded with the id the firing fixture
	// resolves to, so the same delivery drives the case.
	for _, protected := range []string{"tw1", "vn1", "ph1"} {
		for _, c := range cases {
			t.Run(protected+"/"+c.name, func(t *testing.T) {
				h := newAccHarness(t)
				// The Server is named for the protected host and carries the id the
				// fixture resolves to, so both the human label and the wire identity
				// are the protected one.
				h.seedServerNamed(accServerID, protected, nil)
				c.setup(h, accServerID)

				h.deliverFiring()
				h.settle()

				h.assertNoPost(protected + "/" + c.name)
				if got := h.operationCount(); got != 0 {
					t.Fatalf("operations = %d, want 0", got)
				}
				// A refusal must be auditable with a stable reason.
				if reasons := accReasons(h.decisions()); !reasons[c.wantReason] {
					t.Fatalf("decision reasons = %v, want %q", accReasonList(h.decisions()), c.wantReason)
				}
				h.assertNoLeak(protected + "/" + c.name)
			})
		}
	}
}

// Scenario 1 (continued): an MCP token must never launder a rotation. The MCP
// submit path requires a human confirmation, and the automation policy must not
// become a side door around it.
//
// This is asserted at the level the requirement is about: even with an automatic
// policy AND a live auto-authorization, the pre-dispatch guard is what stands
// between a recorded operation and a POST, and a manual MCP submit still needs a
// human confirmation. Here we prove the store-level rule directly: an operation
// claiming the policy source must carry automation provenance, and the manual
// sources cannot claim an automated trigger.
func TestAcceptance01MCPCannotLaunderThroughAutomation(t *testing.T) {
	h := newAccHarness(t)
	h.seedServer(accServerID, nil)
	h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
	h.seedGrant(accServerID, "admin@example.test")

	ctx := context.Background()

	// A manual (api/mcp) operation cannot declare an automated trigger: the store
	// refuses it outright, so an MCP submit cannot pretend to be the policy engine.
	_, _, err := h.store.CreateIPRotationOperation(ctx, store.IPRotationOperation{
		ServerID: accServerID, IdempotencyKey: "mcp-launder-01",
		Authorization: store.IPRotationAuthorization{
			Actor: "mcp:ci-bot", AuthorizedBy: "admin@example.test", Source: "mcp",
			Trigger: string(iprotation.TriggerAutomatic), PolicyRevision: 1,
			AlertEpisodeID: "gaep_launder01", AlertEventID: "gaev_launder01",
			ProviderKind: "http_post", ExpectedCurrentIP: accOldIP,
		},
	})
	if err == nil {
		t.Fatal("an MCP-sourced operation must not be able to claim the automatic trigger")
	}

	// And an automated operation cannot be created without the frozen provenance,
	// so it can never exist without an audit trail back to a policy decision.
	_, _, err = h.store.CreateIPRotationOperation(ctx, store.IPRotationOperation{
		ServerID: accServerID, IdempotencyKey: "policy-noprov-01",
		Authorization: store.IPRotationAuthorization{
			Actor: "policy:automation", Source: "policy",
			Trigger: string(iprotation.TriggerAutomatic), PolicyRevision: 0,
			ProviderKind: "http_post", ExpectedCurrentIP: accOldIP,
		},
	})
	if err == nil {
		t.Fatal("an automated operation without policy provenance must be refused")
	}

	// Nothing was recorded and nothing was sent.
	if got := h.operationCount(); got != 0 {
		t.Fatalf("operations = %d, want 0", got)
	}
	h.assertNoPost("mcp-laundering")
}

// Scenario 10 of the acceptance matrix: the webhook receiver is fully decoupled.
//
// A delivery must return 202 immediately even when the provider is broken and the
// automation path is paused, and the inbound request must never itself contact the
// provider. Only the background consumer and the executor act, asynchronously.
func TestAcceptance10WebhookReceiverIsDecoupled(t *testing.T) {
	t.Run("provider failing and automation paused", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")
		// A broken provider would make any synchronous call slow and fail.
		h.setProviderMode(accProviderServerError)
		// And automation is globally paused, so nothing may act at all.
		if _, err := h.store.SetIPRotationGlobalPause(context.Background(), true, "admin@example.test", "matrix", 0); err != nil {
			t.Fatalf("global pause: %v", err)
		}

		start := time.Now()
		code := h.deliver(accFixture(t, "firing_server_id.json"), true)
		elapsed := time.Since(start)

		if code != http.StatusAccepted {
			t.Fatalf("webhook status = %d, want 202", code)
		}
		// The handler must not wait for any automation work. A generous bound keeps
		// this from being flaky on a loaded machine while still catching a
		// synchronous policy read or provider call, which take orders of magnitude
		// longer.
		if elapsed > 5*time.Second {
			t.Fatalf("webhook took %v; it must not block on automation", elapsed)
		}
		// The event is durably recorded...
		if got := len(h.events()); got != 1 {
			t.Fatalf("events = %d, want 1", got)
		}
		// ...and the inbound path contacted the provider zero times.
		h.assertNoPost("inbound decoupling")
		if got := h.operationCount(); got != 0 {
			t.Fatalf("operations = %d, want 0 before any consumer pass", got)
		}

		// Running the consumer while paused still acts on nothing.
		h.settle()
		h.assertNoPost("paused after inbound")
	})

	t.Run("unauthenticated delivery is rejected without touching automation", func(t *testing.T) {
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")

		if code := h.deliver(accFixture(t, "firing_server_id.json"), false); code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated status = %d, want 401", code)
		}
		h.settle()
		h.assertNoPost("unauthenticated delivery")
		if got := len(h.events()); got != 0 {
			t.Fatalf("events = %d, want 0 (an unauthorized delivery must not be recorded)", got)
		}
	})

	t.Run("a valid delivery still rotates once through the background path", func(t *testing.T) {
		// The complement of the decoupling claim: the same inbound request, with
		// nothing blocking, does produce exactly one POST — but only after the
		// background passes run, never during the request.
		h := newAccHarness(t)
		h.seedServer(accServerID, nil)
		h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
		h.seedGrant(accServerID, "admin@example.test")

		if code := h.deliver(accFixture(t, "firing_server_id.json"), true); code != http.StatusAccepted {
			t.Fatalf("webhook status = %d, want 202", code)
		}
		h.assertNoPost("inbound only")
		h.settle()
		h.assertOnePost("background dispatch")
	})
}

// Scenario 11 of the acceptance matrix: the dry run is accurate and side-effect
// free, and no durable artefact leaks a credential, endpoint URL or raw header.
func TestAcceptance11DryRunAndRedaction(t *testing.T) {
	h := newAccHarness(t)
	h.seedServer(accServerID, nil)
	h.seedPolicy(accActingPolicy(accServerID, policy.ModeAutomatic))
	h.seedGrant(accServerID, "admin@example.test")

	// Deliver a payload whose headers carry secrets, so the redaction assertion has
	// something real to look for.
	body := accFixture(t, "sensitive_headers.json")
	if code := h.deliver(body, true); code != http.StatusAccepted {
		t.Fatalf("sensitive_headers webhook status = %d, want 202", code)
	}
	h.deliverFiring()

	firingID := h.firingEventID()

	// The preview must reach the same conclusion a live pass would...
	preview, err := h.engine.DryRun(context.Background(), firingID)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if preview.Outcome != policy.OutcomeExecuted {
		t.Fatalf("preview outcome = %q, want executed (reason %q)", preview.Outcome, preview.ReasonCode)
	}
	if !preview.DryRun {
		t.Fatal("the preview must be marked as a dry run")
	}
	// ...while writing nothing at all.
	if got := h.operationCount(); got != 0 {
		t.Fatalf("operations = %d, want 0 after a dry run", got)
	}
	if got := len(h.approvalsList()); got != 0 {
		t.Fatalf("approvals = %d, want 0 after a dry run", got)
	}
	if got := len(h.decisions()); got != 0 {
		t.Fatalf("decisions = %d, want 0 (a dry run must not write audit)", got)
	}
	if got := h.notificationCount(); got != 0 {
		t.Fatalf("notifications = %d, want 0 after a dry run", got)
	}
	if cur, err := h.store.GetIPRotationPolicyEpisode(context.Background(), accServerID, h.episodeIDOf(firingID)); err == nil {
		t.Fatalf("a dry run must not claim the episode, got %+v", cur)
	}
	h.assertNoPost("dry run")

	// The live pass now agrees, proving the preview was accurate rather than merely
	// conservative.
	live, err := h.engine.Evaluate(context.Background(), firingID)
	if err != nil {
		t.Fatalf("live evaluate: %v", err)
	}
	if live.Outcome != preview.Outcome {
		t.Fatalf("live outcome %q != preview %q", live.Outcome, preview.Outcome)
	}
	h.dispatchOnce()
	h.assertOnePost("live after preview")

	// No durable artefact may carry a secret, an endpoint URL or a raw header.
	h.assertNoLeak("dry run and redaction")
}

// --- assertion helpers ---

func accReasons(decisions []policy.Decision) map[policy.ReasonCode]bool {
	out := make(map[policy.ReasonCode]bool, len(decisions))
	for _, d := range decisions {
		out[d.ReasonCode] = true
	}
	return out
}

func accReasonList(decisions []policy.Decision) []policy.ReasonCode {
	out := make([]policy.ReasonCode, 0, len(decisions))
	for _, d := range decisions {
		out = append(out, d.ReasonCode)
	}
	return out
}

var _ = grafanawebhook.WebhookPath
