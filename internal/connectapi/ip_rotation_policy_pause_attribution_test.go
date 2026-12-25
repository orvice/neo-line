package connectapi

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	neolinev1 "github.com/orvice/neo-line/pkg/proto/neoline/v1"
)

// B3 (Phase C review): the general policy upsert must not let a caller forge the
// pause attribution.
//
// PauseIPRotationPolicy binds the actor to the authenticated session, but the general
// upsert path can also set paused — and it used to trust the client's paused_by
// verbatim. That let any holder of `configure` record a pause against someone else's
// name, so the audit trail named the wrong person. A pause is an auditable human act,
// so its attribution must come from the session, never the request body.
func TestUpsertPolicyCannotForgePausedBy(t *testing.T) {
	ctx := context.Background()
	h := newPolicyHarness(t)

	// A configurator creates an already-paused policy and names a victim.
	forged := withAuth(&neolinev1.UpsertIPRotationPolicyRequest{Policy: &neolinev1.IPRotationPolicy{
		ServerId: "tw1",
		Mode:     neolinev1.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_NOTIFY_ONLY,
		Match:    &neolinev1.IPRotationPolicyMatchRules{AlertNames: []string{"PublicIPUnreachable"}},
		Paused:   true,
		// The forged attribution: a real-looking admin who did not do this.
		PausedBy:    "fake-admin@corp.example",
		PauseReason: "pretending an admin paused this",
	}}, "rot-config")

	created, err := h.client.UpsertIPRotationPolicy(ctx, forged)
	if err != nil {
		t.Fatalf("create paused policy: %v", err)
	}
	if got := created.Msg.GetPolicy().GetPausedBy(); got != "rot-config@example.com" {
		t.Fatalf("paused_by = %q, want the session email (the forged value must be ignored)", got)
	}
	if got := created.Msg.GetPolicy().GetPausedBy(); got == "fake-admin@corp.example" {
		t.Fatal("the caller successfully forged the pause attribution")
	}

	// A routine update of the already-paused policy keeps the original attribution, so
	// editing an unrelated field does not rewrite who paused it.
	existing, err := h.store.GetIPRotationPolicy(ctx, "tw1")
	if err != nil {
		t.Fatalf("get policy: %v", err)
	}
	originalPausedBy := existing.PausedBy

	routine := withAuth(&neolinev1.UpsertIPRotationPolicyRequest{Policy: &neolinev1.IPRotationPolicy{
		ServerId: "tw1",
		Mode:     neolinev1.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_NOTIFY_ONLY,
		Match:    &neolinev1.IPRotationPolicyMatchRules{AlertNames: []string{"PublicIPUnreachable", "DiskFull"}},
		Revision: existing.Revision,
		Paused:   true,
		// The client does not resend paused_by, and must not be rejected for it.
	}}, "admin")

	updated, err := h.client.UpsertIPRotationPolicy(ctx, routine)
	if err != nil {
		t.Fatalf("routine update of a paused policy: %v", err)
	}
	if got := updated.Msg.GetPolicy().GetPausedBy(); got != originalPausedBy {
		t.Fatalf("paused_by = %q, want the original %q (an unrelated edit must not rewrite it)",
			got, originalPausedBy)
	}

	// Unpausing through the upsert path clears the attribution, so a resumed policy
	// cannot still claim someone paused it.
	resumed, err := h.client.UpsertIPRotationPolicy(ctx, withAuth(&neolinev1.UpsertIPRotationPolicyRequest{Policy: &neolinev1.IPRotationPolicy{
		ServerId: "tw1",
		Mode:     neolinev1.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_NOTIFY_ONLY,
		Match:    &neolinev1.IPRotationPolicyMatchRules{AlertNames: []string{"PublicIPUnreachable"}},
		Revision: updated.Msg.GetPolicy().GetRevision(),
		Paused:   false,
	}}, "admin"))
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if resumed.Msg.GetPolicy().GetPaused() {
		t.Fatal("the policy must be resumed")
	}
	if got := resumed.Msg.GetPolicy().GetPausedBy(); got != "" {
		t.Fatalf("paused_by = %q, want empty after resuming", got)
	}
}

// A pause attempted without a session must be refused rather than silently recorded
// against nobody.
func TestUpsertPausedPolicyRequiresSession(t *testing.T) {
	ctx := context.Background()
	h := newPolicyHarness(t)
	// An empty token is rejected by the auth interceptor before the handler runs, so
	// the observable outcome is unauthenticated.
	_, err := h.client.UpsertIPRotationPolicy(ctx, withAuth(&neolinev1.UpsertIPRotationPolicyRequest{Policy: &neolinev1.IPRotationPolicy{
		ServerId: "tw1",
		Mode:     neolinev1.IPRotationPolicyMode_IP_ROTATION_POLICY_MODE_NOTIFY_ONLY,
		Match:    &neolinev1.IPRotationPolicyMatchRules{AlertNames: []string{"PublicIPUnreachable"}},
		Paused:   true,
	}}, ""))
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("err = %v, want unauthenticated", err)
	}
}
