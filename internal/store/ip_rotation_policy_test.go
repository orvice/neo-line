package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/iprotation"
)

// prepareIPRotationOperation is the only gate between a caller and a persisted
// operation, so the trigger/source rules are asserted here without a database.
//
// The manual path must stay byte-for-byte what it was: no automation provenance,
// api/mcp source only. The automated triggers must require the frozen provenance
// the policy engine always has, and must never be reachable through the api/mcp
// sources a public caller can name.
func TestPrepareOperationTriggerRules(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	base := func() IPRotationOperation {
		return IPRotationOperation{
			ServerID:       "tw1",
			IdempotencyKey: "idem-key-0001",
			Authorization: IPRotationAuthorization{
				Actor:             "admin@example.test",
				ProviderKind:      "http_post",
				ExpectedCurrentIP: "203.0.113.9",
			},
		}
	}
	t.Run("manual defaults are unchanged", func(t *testing.T) {
		op, err := prepareIPRotationOperation(base(), now)
		if err != nil {
			t.Fatal(err)
		}
		a := op.Authorization
		if a.Trigger != string(iprotation.TriggerManual) {
			t.Errorf("trigger = %q, want manual", a.Trigger)
		}
		if a.Source != string(iprotation.SourceAPI) {
			t.Errorf("source = %q, want api", a.Source)
		}
		if a.PolicyRevision != 0 || a.AlertEpisodeID != "" || a.AlertEventID != "" || a.ApprovalID != "" {
			t.Errorf("a manual operation must carry no provenance: %+v", a)
		}
		if op.Status != string(iprotation.StatusAccepted) {
			t.Errorf("status = %q", op.Status)
		}
	})
	t.Run("manual rejects provenance", func(t *testing.T) {
		for name, mutate := range map[string]func(*IPRotationAuthorization){
			"policy revision": func(a *IPRotationAuthorization) { a.PolicyRevision = 3 },
			"episode":         func(a *IPRotationAuthorization) { a.AlertEpisodeID = "gaep_abc12345" },
			"event":           func(a *IPRotationAuthorization) { a.AlertEventID = "gaev_abc12345" },
			"approval":        func(a *IPRotationAuthorization) { a.ApprovalID = "iprap_abc12345" },
		} {
			op := base()
			op.Authorization.Trigger = string(iprotation.TriggerManual)
			mutate(&op.Authorization)
			if _, err := prepareIPRotationOperation(op, now); !errors.Is(err, ErrIPRotationInvalidRequest) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
	t.Run("automatic requires provenance and the policy source", func(t *testing.T) {
		op := base()
		op.Authorization.Trigger = string(iprotation.TriggerAutomatic)
		if _, err := prepareIPRotationOperation(op, now); !errors.Is(err, ErrIPRotationInvalidRequest) {
			t.Fatalf("missing provenance: %v", err)
		}
		op.Authorization.PolicyRevision = 2
		op.Authorization.AlertEpisodeID = "gaep_abc12345"
		op.Authorization.AlertEventID = "gaev_abc12345"
		prepared, err := prepareIPRotationOperation(op, now)
		if err != nil {
			t.Fatal(err)
		}
		if prepared.Authorization.Source != string(iprotation.SourcePolicy) {
			t.Errorf("source = %q, want policy", prepared.Authorization.Source)
		}
		// The api and mcp sources belong to human entry points; naming one with an
		// automated trigger must be refused, so a public submit cannot claim to be
		// the policy engine.
		for _, src := range []iprotation.SubmitSource{iprotation.SourceAPI, iprotation.SourceMCP} {
			op := base()
			op.Authorization.Trigger = string(iprotation.TriggerAutomatic)
			op.Authorization.PolicyRevision = 2
			op.Authorization.AlertEpisodeID = "gaep_abc12345"
			op.Authorization.AlertEventID = "gaev_abc12345"
			op.Authorization.Source = string(src)
			if _, err := prepareIPRotationOperation(op, now); !errors.Is(err, ErrIPRotationInvalidRequest) {
				t.Errorf("source %q: %v", src, err)
			}
		}
	})
	t.Run("approval requires an approval id", func(t *testing.T) {
		op := base()
		op.Authorization.Trigger = string(iprotation.TriggerApproval)
		op.Authorization.PolicyRevision = 2
		op.Authorization.AlertEpisodeID = "gaep_abc12345"
		op.Authorization.AlertEventID = "gaev_abc12345"
		if _, err := prepareIPRotationOperation(op, now); !errors.Is(err, ErrIPRotationInvalidRequest) {
			t.Fatalf("missing approval id: %v", err)
		}
		op.Authorization.ApprovalID = "iprap_abc12345"
		prepared, err := prepareIPRotationOperation(op, now)
		if err != nil {
			t.Fatal(err)
		}
		if prepared.Authorization.ApprovalID != "iprap_abc12345" {
			t.Errorf("approval id lost: %+v", prepared.Authorization)
		}
	})
	t.Run("unknown trigger and source are refused", func(t *testing.T) {
		op := base()
		op.Authorization.Trigger = "grafana"
		if _, err := prepareIPRotationOperation(op, now); !errors.Is(err, ErrIPRotationInvalidRequest) {
			t.Errorf("unknown trigger: %v", err)
		}
		op = base()
		op.Authorization.Source = "policy"
		if _, err := prepareIPRotationOperation(op, now); !errors.Is(err, ErrIPRotationInvalidRequest) {
			t.Errorf("policy source with a manual trigger: %v", err)
		}
		op = base()
		op.Authorization.Source = "webhook"
		if _, err := prepareIPRotationOperation(op, now); !errors.Is(err, ErrIPRotationInvalidRequest) {
			t.Errorf("unknown source: %v", err)
		}
	})
	t.Run("provenance ids must be identifier shaped", func(t *testing.T) {
		for _, bad := range []string{"has space", "gaep_", strings.Repeat("a", 129), "gaep_../../etc/passwd", "gaep_<script>"} {
			op := base()
			op.Authorization.Trigger = string(iprotation.TriggerAutomatic)
			op.Authorization.PolicyRevision = 2
			op.Authorization.AlertEpisodeID = bad
			op.Authorization.AlertEventID = "gaev_abc12345"
			if _, err := prepareIPRotationOperation(op, now); !errors.Is(err, ErrIPRotationInvalidRequest) {
				t.Errorf("episode id %q: %v", bad, err)
			}
		}
	})
}

// The slot, current-IP and idempotency invariants must be identical for an
// automated trigger: nothing about automation may relax the manual path.
func TestPrepareOperationAutomatedKeepsManualInvariants(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	mk := func(trigger iprotation.Trigger) IPRotationOperation {
		return IPRotationOperation{
			ServerID:       "tw1",
			IdempotencyKey: "idem-key-0001",
			Authorization: IPRotationAuthorization{
				Actor: "policy:automation", ProviderKind: "http_post", ExpectedCurrentIP: "203.0.113.9",
				Trigger: string(trigger), PolicyRevision: 2,
				AlertEpisodeID: "gaep_abc12345", AlertEventID: "gaev_abc12345", ApprovalID: "iprap_abc12345",
			},
		}
	}
	manual, err := prepareIPRotationOperation(mk(iprotation.TriggerManual), now)
	if err != nil {
		// The manual operation must not carry provenance, so build it cleanly.
		op := mk(iprotation.TriggerManual)
		op.Authorization.PolicyRevision = 0
		op.Authorization.AlertEpisodeID, op.Authorization.AlertEventID, op.Authorization.ApprovalID = "", "", ""
		manual, err = prepareIPRotationOperation(op, now)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, trigger := range []iprotation.Trigger{iprotation.TriggerAutomatic, iprotation.TriggerApproval} {
		auto, err := prepareIPRotationOperation(mk(trigger), now)
		if err != nil {
			t.Fatalf("%s: %v", trigger, err)
		}
		if auto.SlotKey != manual.SlotKey {
			t.Errorf("%s slot key = %q, want %q", trigger, auto.SlotKey, manual.SlotKey)
		}
		if auto.Status != manual.Status || auto.ExecutionState != manual.ExecutionState {
			t.Errorf("%s status/execution_state = %q/%q, want %q/%q",
				trigger, auto.Status, auto.ExecutionState, manual.Status, manual.ExecutionState)
		}
		if auto.PreviousIP != manual.PreviousIP || auto.RequestHash != manual.RequestHash {
			t.Errorf("%s changed the previous IP or the request hash", trigger)
		}
	}
}

// An automated operation must never be accepted with a non-public or malformed
// expected IP either: the trigger does not change what counts as a valid IP.
func TestPrepareOperationAutomatedRejectsInvalidIP(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	for _, bad := range []string{"", "10.0.0.1", "192.168.1.1", "not-an-ip"} {
		op := IPRotationOperation{
			ServerID:       "tw1",
			IdempotencyKey: "idem-key-0001",
			Authorization: IPRotationAuthorization{
				Actor: "policy:automation", ProviderKind: "http_post", ExpectedCurrentIP: bad,
				Trigger: string(iprotation.TriggerAutomatic), PolicyRevision: 2,
				AlertEpisodeID: "gaep_abc12345", AlertEventID: "gaev_abc12345",
			},
		}
		if _, err := prepareIPRotationOperation(op, now); !errors.Is(err, ErrIPRotationInvalidRequest) {
			t.Errorf("expected IP %q: %v", bad, err)
		}
	}
}
