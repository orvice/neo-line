package policy

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

func mustPolicy(t *testing.T, p Policy) Policy {
	t.Helper()
	out, err := NormalizePolicy(p, testNow)
	if err != nil {
		t.Fatalf("NormalizePolicy: %v", err)
	}
	return out
}

// A Server with no policy is DISABLED. The zero value of the domain type must
// never be an enabling value, because "absent" and "allow" must not coincide.
func TestZeroPolicyIsDisabledAndNotActionable(t *testing.T) {
	var zero Policy
	if zero.Mode != "" {
		t.Fatalf("zero Mode = %q, want empty", zero.Mode)
	}
	if zero.Actionable() {
		t.Error("the zero policy must not be actionable")
	}
	if zero.Match.Empty() != true {
		t.Error("the zero policy must have empty (non-matching) rules")
	}
	if zero.Match.Matches(AlertFacts{AlertName: "anything"}) {
		t.Error("empty rules must never match")
	}
	p := mustPolicy(t, Policy{ServerID: "tw1"})
	if p.Mode != ModeDisabled {
		t.Errorf("default mode = %q, want %q", p.Mode, ModeDisabled)
	}
	if p.Actionable() {
		t.Error("a defaulted policy must not be actionable")
	}
	if p.MaxEventAgeSeconds != DefaultMaxEventAgeSeconds {
		t.Errorf("max_event_age_seconds = %d, want %d", p.MaxEventAgeSeconds, DefaultMaxEventAgeSeconds)
	}
	if p.ApprovalTTLSeconds != DefaultApprovalTTLSeconds {
		t.Errorf("approval_ttl_seconds = %d, want %d", p.ApprovalTTLSeconds, DefaultApprovalTTLSeconds)
	}
	if p.RequireIPTrackerHealthy {
		t.Error("require_ip_tracker_healthy must default to false")
	}
	if p.Paused {
		t.Error("a new policy must not be paused")
	}
}

// Every mode must be representable and validated; an unknown mode is refused so
// a typo can never silently become DISABLED (which would hide a misconfiguration)
// or, worse, an acting mode.
func TestModeValidation(t *testing.T) {
	for _, m := range Modes {
		if !m.Valid() {
			t.Errorf("%q must be valid", m)
		}
		if _, err := NormalizePolicy(Policy{ServerID: "tw1", Mode: m}, testNow); err != nil {
			t.Errorf("mode %q: %v", m, err)
		}
	}
	if _, err := NormalizePolicy(Policy{ServerID: "tw1", Mode: "automatic!"}, testNow); !errors.Is(err, ErrInvalidPolicy) {
		t.Errorf("unknown mode: %v", err)
	}
	if ModeDisabled.RequiresAction() || ModeNotifyOnly.RequiresAction() {
		t.Error("disabled and notify_only must not require action")
	}
	if !ModeRequireApproval.RequiresAction() || !ModeAutomatic.RequiresAction() {
		t.Error("require_approval and automatic must require action")
	}
	// TW1/VN1/PH1 style: a policy that only names a Server stays disabled and
	// therefore cannot act.
	for _, sid := range []string{"tw1", "vn1", "ph1"} {
		p := mustPolicy(t, Policy{ServerID: sid})
		if p.Mode != ModeDisabled || p.Actionable() {
			t.Errorf("%s must be disabled by default, got %q", sid, p.Mode)
		}
	}
}

func TestPolicyWindowBounds(t *testing.T) {
	cases := []struct {
		name        string
		eventAge    uint32
		approvalTTL uint32
		wantErr     bool
	}{
		{"defaults", 0, 0, false},
		{"min", MinMaxEventAgeSeconds, MinApprovalTTLSeconds, false},
		{"max", MaxMaxEventAgeSeconds, MaxApprovalTTLSeconds, false},
		{"event age too small", MinMaxEventAgeSeconds - 1, 0, true},
		{"event age too large", MaxMaxEventAgeSeconds + 1, 0, true},
		{"approval ttl too small", 0, MinApprovalTTLSeconds - 1, true},
		{"approval ttl too large", 0, MaxApprovalTTLSeconds + 1, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := NormalizePolicy(Policy{
				ServerID: "tw1", MaxEventAgeSeconds: c.eventAge, ApprovalTTLSeconds: c.approvalTTL,
			}, testNow)
			if c.wantErr && !errors.Is(err, ErrInvalidPolicy) {
				t.Fatalf("want ErrInvalidPolicy, got %v", err)
			}
			if !c.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestPolicyRequiresServerID(t *testing.T) {
	if _, err := NormalizePolicy(Policy{}, testNow); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("empty server_id: %v", err)
	}
	if _, err := NormalizePolicy(Policy{ServerID: "has space"}, testNow); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("invalid server_id: %v", err)
	}
}

// Match rules are the whitelist. An empty set matches nothing; a configured set
// requires every configured category to match.
func TestMatchRulesFailClosedAndNarrow(t *testing.T) {
	if (MatchRules{}).Matches(AlertFacts{AlertName: "x", RuleUID: "y"}) {
		t.Error("empty rules must not match")
	}
	rules := MatchRules{AlertNames: []string{"HighCPU"}, MatchLabels: map[string]string{"node": "tw1"}}
	ok := AlertFacts{AlertName: "HighCPU", Labels: map[string]string{"node": "tw1", "extra": "ignored"}}
	if !rules.Matches(ok) {
		t.Error("a fully matching alert must match")
	}
	// Alert names are matched case-insensitively, as Grafana label values are
	// compared in practice; a label value is matched exactly.
	if !rules.Matches(AlertFacts{AlertName: "highcpu", Labels: map[string]string{"node": "tw1"}}) {
		t.Error("alert name matching must be case-insensitive")
	}
	for _, bad := range []AlertFacts{
		{AlertName: "Other", Labels: map[string]string{"node": "tw1"}},
		{AlertName: "HighCPU", Labels: map[string]string{"node": "vn1"}},
		{AlertName: "HighCPU"},
	} {
		if rules.Matches(bad) {
			t.Errorf("alert %+v must not match", bad)
		}
	}
	// Adding a category only ever narrows the set.
	narrowed := MatchRules{
		AlertNames: []string{"HighCPU"}, MatchLabels: map[string]string{"node": "tw1"},
		RuleUIDs: []string{"rule-1"},
	}
	if narrowed.Matches(ok) {
		t.Error("an added rule_uids category must exclude an alert without it")
	}
	if !narrowed.Matches(AlertFacts{
		AlertName: "HighCPU", RuleUID: "rule-1", Labels: map[string]string{"node": "tw1"},
	}) {
		t.Error("the narrowed set must still match a fully matching alert")
	}
}

func TestMatchRulesNormalization(t *testing.T) {
	p := mustPolicy(t, Policy{
		ServerID: "tw1",
		Match: MatchRules{
			AlertNames:  []string{" b ", "a", "a"},
			RuleUIDs:    []string{"r2", "r1"},
			MatchLabels: map[string]string{" node ": " tw1 "},
		},
	})
	if got := strings.Join(p.Match.AlertNames, ","); got != "a,b" {
		t.Errorf("alert_names = %q, want sorted de-duplicated a,b", got)
	}
	if got := strings.Join(p.Match.RuleUIDs, ","); got != "r1,r2" {
		t.Errorf("rule_uids = %q, want r1,r2", got)
	}
	if p.Match.MatchLabels["node"] != "tw1" {
		t.Errorf("match_labels not trimmed: %+v", p.Match.MatchLabels)
	}
	// An empty match value is refused rather than dropped: a rule set that names
	// nothing is a configuration mistake, and silently narrowing it would make the
	// policy mean less than what was written.
	if _, err := NormalizePolicy(Policy{ServerID: "tw1", Match: MatchRules{AlertNames: []string{"a", "  "}}}, testNow); !errors.Is(err, ErrInvalidPolicy) {
		t.Errorf("empty alert_names entry: %v", err)
	}
	// Over-long lists are refused rather than silently truncated, so a policy
	// never means less than what was written.
	tooMany := make([]string, MaxMatchValues+1)
	for i := range tooMany {
		tooMany[i] = "v" + strings.Repeat("x", i%10)
	}
	if _, err := NormalizePolicy(Policy{ServerID: "tw1", Match: MatchRules{AlertNames: tooMany}}, testNow); !errors.Is(err, ErrInvalidPolicy) {
		t.Errorf("over-long alert_names: %v", err)
	}
	longLabel := strings.Repeat("x", MaxMatchTokenLen+1)
	if _, err := NormalizePolicy(Policy{ServerID: "tw1", Match: MatchRules{MatchLabels: map[string]string{longLabel: "v"}}}, testNow); !errors.Is(err, ErrInvalidPolicy) {
		t.Errorf("over-long label key: %v", err)
	}
}

// Pausing must never lose the configured mode or rules, and resuming must clear
// the pause metadata so it cannot describe a pause that is not in effect.
func TestPolicyPausePreservesConfiguration(t *testing.T) {
	p := mustPolicy(t, Policy{
		ServerID: "tw1", Mode: ModeAutomatic,
		Match: MatchRules{AlertNames: []string{"HighCPU"}},
	})
	paused := p
	paused.Paused = true
	paused.PausedBy = "admin@example.test"
	paused.PauseReason = "maintenance window"
	pausedOut, err := NormalizePolicy(paused, testNow.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !pausedOut.Paused || pausedOut.PausedBy != "admin@example.test" {
		t.Errorf("pause metadata lost: %+v", pausedOut)
	}
	if pausedOut.Mode != ModeAutomatic || len(pausedOut.Match.AlertNames) != 1 {
		t.Errorf("pause must preserve mode and rules: %+v", pausedOut)
	}
	if pausedOut.PausedAt == nil || !pausedOut.PausedAt.Equal(testNow.Add(time.Hour)) {
		t.Errorf("paused_at not set: %v", pausedOut.PausedAt)
	}
	if pausedOut.Actionable() {
		t.Error("a paused policy must not be actionable")
	}
	// Resuming restores the exact previous behaviour.
	resumed := pausedOut
	resumed.Paused = false
	resumedOut, err := NormalizePolicy(resumed, testNow.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if resumedOut.Paused || resumedOut.PausedBy != "" || resumedOut.PausedAt != nil || resumedOut.PauseReason != "" {
		t.Errorf("resume must clear pause metadata: %+v", resumedOut)
	}
	if !resumedOut.Actionable() {
		t.Error("a resumed automatic policy with rules must be actionable")
	}
	if resumedOut.Mode != ModeAutomatic || len(resumedOut.Match.AlertNames) != 1 {
		t.Error("resume must preserve mode and rules")
	}
	if _, err := NormalizePolicy(Policy{ServerID: "tw1", Paused: true}, testNow); !errors.Is(err, ErrInvalidPolicy) {
		t.Error("a pause without paused_by must be refused")
	}
}

func TestNotifyGroupIDsNormalization(t *testing.T) {
	p := mustPolicy(t, Policy{ServerID: "tw1", NotifyGroupIDs: []string{" ntf_b ", "ntf_a", "ntf_a"}})
	if got := strings.Join(p.NotifyGroupIDs, ","); got != "ntf_a,ntf_b" {
		t.Errorf("notify_group_ids = %q, want sorted de-duplicated", got)
	}
	if _, err := NormalizePolicy(Policy{ServerID: "tw1", NotifyGroupIDs: []string{"has space"}}, testNow); !errors.Is(err, ErrInvalidPolicy) {
		t.Errorf("invalid notify group id: %v", err)
	}
	tooMany := make([]string, MaxNotifyGroupIDs+1)
	for i := range tooMany {
		tooMany[i] = "ntf_" + strings.Repeat("a", i%5)
	}
	if _, err := NormalizePolicy(Policy{ServerID: "tw1", NotifyGroupIDs: tooMany}, testNow); !errors.Is(err, ErrInvalidPolicy) {
		t.Errorf("over-long notify_group_ids: %v", err)
	}
}

// require_ip_tracker_healthy is only meaningful for an acting mode; a disabled
// or notify-only policy must not carry it, so a later mode change cannot inherit
// an accidental gate.
func TestIPTrackerGateOnlyForActingModes(t *testing.T) {
	for _, m := range []Mode{ModeDisabled, ModeNotifyOnly} {
		p := mustPolicy(t, Policy{ServerID: "tw1", Mode: m, RequireIPTrackerHealthy: true})
		if p.RequireIPTrackerHealthy {
			t.Errorf("mode %q must clear require_ip_tracker_healthy", m)
		}
	}
	for _, m := range []Mode{ModeRequireApproval, ModeAutomatic} {
		p := mustPolicy(t, Policy{ServerID: "tw1", Mode: m, RequireIPTrackerHealthy: true})
		if !p.RequireIPTrackerHealthy {
			t.Errorf("mode %q must keep require_ip_tracker_healthy", m)
		}
	}
}

// The auto-authorization is orthogonal to mode: revoking it must never touch the
// policy's mode or rules, and it must fail closed immediately.
func TestAutoAuthorizationState(t *testing.T) {
	base := AutoAuthorization{
		ServerID: "tw1", GrantedBy: "admin@example.test", GrantedAt: testNow,
		BoundConfigRevision: 7,
	}
	if got := base.State(7, testNow); got != AutoAuthActive {
		t.Errorf("state = %q, want active", got)
	}
	if !base.Active(7, testNow) {
		t.Error("a live grant must be active")
	}
	// A zero grant is missing, never active.
	var zero AutoAuthorization
	if got := zero.State(7, testNow); got != AutoAuthMissing {
		t.Errorf("zero grant state = %q, want missing", got)
	}
	if zero.Active(0, testNow) {
		t.Error("an absent grant must never authorize")
	}
	revokedAt := testNow
	revoked := base
	revoked.RevokedAt = &revokedAt
	if got := revoked.State(7, testNow); got != AutoAuthRevoked {
		t.Errorf("revoked state = %q", got)
	}
	expiredAt := testNow.Add(-time.Second)
	expired := base
	expired.ExpiresAt = &expiredAt
	if got := expired.State(7, testNow); got != AutoAuthExpired {
		t.Errorf("expired state = %q", got)
	}
	// A config change invalidates the grant immediately, without rewriting it.
	if got := base.State(8, testNow); got != AutoAuthRevisionMismatch {
		t.Errorf("revision mismatch state = %q", got)
	}
	// The reason code vocabulary must agree with the state.
	for _, st := range AutoAuthorizationStates {
		if !st.Valid() {
			t.Errorf("%q must be valid", st)
		}
		if st != AutoAuthActive && st.ReasonCode() == ReasonAllowed {
			t.Errorf("%q must not map to allowed", st)
		}
	}
	if AutoAuthActive.ReasonCode() != ReasonAllowed {
		t.Error("active must map to allowed")
	}
}

func TestNormalizeGrant(t *testing.T) {
	future := testNow.Add(time.Hour)
	g, err := NormalizeGrant(AutoAuthorization{
		ServerID: " tw1 ", GrantedBy: " admin@example.test ", ExpiresAt: &future, Reason: "approved by CAB",
	}, 5, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if g.ServerID != "tw1" || g.GrantedBy != "admin@example.test" {
		t.Errorf("grant not normalized: %+v", g)
	}
	if g.BoundConfigRevision != 5 {
		t.Errorf("bound_config_revision = %d, want 5", g.BoundConfigRevision)
	}
	if g.Revision != 1 {
		t.Errorf("revision = %d, want 1", g.Revision)
	}
	if !g.GrantedAt.Equal(testNow) {
		t.Errorf("granted_at = %v", g.GrantedAt)
	}
	if g.State(5, testNow) != AutoAuthActive {
		t.Error("a fresh grant must be active")
	}
	// A grant without a rotation config cannot bind anything.
	if _, err := NormalizeGrant(AutoAuthorization{ServerID: "tw1", GrantedBy: "a@b.c"}, 0, testNow); !errors.Is(err, ErrInvalidAutoAuthorization) {
		t.Errorf("zero config revision: %v", err)
	}
	past := testNow.Add(-time.Hour)
	if _, err := NormalizeGrant(AutoAuthorization{ServerID: "tw1", GrantedBy: "a@b.c", ExpiresAt: &past}, 1, testNow); !errors.Is(err, ErrInvalidAutoAuthorization) {
		t.Errorf("past expiry: %v", err)
	}
	if _, err := NormalizeGrant(AutoAuthorization{ServerID: "tw1"}, 1, testNow); !errors.Is(err, ErrInvalidAutoAuthorization) {
		t.Errorf("missing granted_by: %v", err)
	}
}

func TestNormalizeRevoke(t *testing.T) {
	g := AutoAuthorization{ServerID: "tw1", GrantedBy: "admin@example.test", BoundConfigRevision: 1, Revision: 3}
	revoked, err := NormalizeRevoke(g, "second@example.test", testNow)
	if err != nil {
		t.Fatal(err)
	}
	if revoked.RevokedAt == nil || revoked.RevokedBy != "second@example.test" {
		t.Errorf("revocation not recorded: %+v", revoked)
	}
	if revoked.Revision != 4 {
		t.Errorf("revision = %d, want 4", revoked.Revision)
	}
	// Revoking twice is idempotent and keeps the original revoker, so a retry
	// never rewrites history.
	again, err := NormalizeRevoke(revoked, "third@example.test", testNow.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if again.RevokedBy != "second@example.test" || again.Revision != revoked.Revision {
		t.Errorf("second revoke rewrote history: %+v", again)
	}
	if _, err := NormalizeRevoke(AutoAuthorization{}, "a@b.c", testNow); !errors.Is(err, ErrInvalidAutoAuthorization) {
		t.Error("revoking a missing grant must be refused")
	}
	if _, err := NormalizeRevoke(g, "  ", testNow); !errors.Is(err, ErrInvalidAutoAuthorization) {
		t.Error("revoking without an actor must be refused")
	}
}

func TestGlobalPause(t *testing.T) {
	p, err := NormalizeGlobalPause(GlobalPause{Paused: true, PausedBy: "admin@example.test", Reason: "incident"}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Paused || p.PausedAt == nil {
		t.Errorf("pause not recorded: %+v", p)
	}
	resumed, err := NormalizeGlobalPause(GlobalPause{Paused: false, PausedBy: "admin@example.test"}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Paused || resumed.PausedBy != "" || resumed.PausedAt != nil {
		t.Errorf("resume must clear metadata: %+v", resumed)
	}
	if _, err := NormalizeGlobalPause(GlobalPause{Paused: true}, testNow); !errors.Is(err, ErrInvalidPolicy) {
		t.Error("pausing without an actor must be refused")
	}
}

// The approval state machine has exactly one non-terminal state and four
// terminal ones; no other move is legal.
func TestApprovalStateMachine(t *testing.T) {
	for _, to := range ApprovalStatuses {
		want := to != ApprovalPending
		if got := CanTransitionApproval(ApprovalPending, to); got != want {
			t.Errorf("pending -> %q = %t, want %t", to, got, want)
		}
	}
	for _, from := range []ApprovalStatus{ApprovalApproved, ApprovalRejected, ApprovalExpired, ApprovalCancelled} {
		if !from.Terminal() {
			t.Errorf("%q must be terminal", from)
		}
		for _, to := range ApprovalStatuses {
			if CanTransitionApproval(from, to) {
				t.Errorf("%q -> %q must be illegal", from, to)
			}
		}
	}
	if ApprovalPending.Terminal() {
		t.Error("pending must not be terminal")
	}
	for _, st := range ApprovalStatuses {
		if !st.Valid() {
			t.Errorf("%q must be valid", st)
		}
	}
	if ApprovalStatus("bogus").Valid() {
		t.Error("an unknown status must be invalid")
	}
}

func TestNormalizeApprovalCreation(t *testing.T) {
	ttl := 15 * time.Minute
	a, err := NormalizeApproval(Approval{
		ID: "iprap_1", ServerID: "tw1", EpisodeID: "gaep_1", EventID: "gaev_1",
		PolicyRevision: 3, ConfigRevision: 4, ExpectedCurrentIP: "203.0.113.9",
		AlertSummary: "HighCPU on tw1",
	}, ttl, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != ApprovalPending {
		t.Errorf("status = %q, want pending", a.Status)
	}
	if !a.ExpiresAt.Equal(testNow.Add(ttl)) {
		t.Errorf("expires_at = %v", a.ExpiresAt)
	}
	if a.ExpectedCurrentIP != "203.0.113.9" {
		t.Errorf("expected_current_ip = %q", a.ExpectedCurrentIP)
	}
	if !a.Decidable(testNow) || a.Expired(testNow) {
		t.Error("a fresh approval must be decidable and not expired")
	}
	if a.Decidable(testNow.Add(ttl)) || !a.Expired(testNow.Add(ttl)) {
		t.Error("an approval at its expiry must be expired, not decidable")
	}
	// A private or invalid address is refused: the approval must assert a real
	// public IPv4.
	for _, bad := range []string{"", "10.0.0.1", "not-an-ip"} {
		if _, err := NormalizeApproval(Approval{
			ID: "iprap_1", ServerID: "tw1", EpisodeID: "gaep_1", EventID: "gaev_1",
			ConfigRevision: 1, ExpectedCurrentIP: bad,
		}, ttl, testNow); !errors.Is(err, ErrInvalidApproval) {
			t.Errorf("expected_current_ip %q: %v", bad, err)
		}
	}
	if _, err := NormalizeApproval(Approval{
		ID: "iprap_1", ServerID: "tw1", EpisodeID: "gaep_1", EventID: "gaev_1",
		ConfigRevision: 0, ExpectedCurrentIP: "203.0.113.9",
	}, ttl, testNow); !errors.Is(err, ErrInvalidApproval) {
		t.Errorf("zero config revision: %v", err)
	}
	if _, err := NormalizeApproval(Approval{
		ID: "iprap_1", ServerID: "tw1", EpisodeID: "gaep_1", EventID: "gaev_1",
		ConfigRevision: 1, ExpectedCurrentIP: "203.0.113.9",
	}, 0, testNow); !errors.Is(err, ErrInvalidApproval) {
		t.Errorf("zero ttl: %v", err)
	}
}

func TestNormalizeDecision(t *testing.T) {
	a, err := NormalizeApproval(Approval{
		ID: "iprap_1", ServerID: "tw1", EpisodeID: "gaep_1", EventID: "gaev_1",
		ConfigRevision: 1, ExpectedCurrentIP: "203.0.113.9",
	}, 10*time.Minute, testNow)
	if err != nil {
		t.Fatal(err)
	}
	d, err := NormalizeDecision(a, ApprovalApproved, " admin@example.test ", "looks good", testNow.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if d.To != ApprovalApproved || d.Actor != "admin@example.test" {
		t.Errorf("decision = %+v", d)
	}
	// An expired request cannot be approved: the caller must settle it instead.
	if _, err := NormalizeDecision(a, ApprovalApproved, "a@b.c", "", a.ExpiresAt); !errors.Is(err, ErrInvalidApproval) {
		t.Errorf("approving at expiry: %v", err)
	}
	if _, err := NormalizeDecision(a, ApprovalExpired, "a@b.c", "", testNow); !errors.Is(err, ErrInvalidApproval) {
		t.Error("only approved/rejected are decisions")
	}
	if _, err := NormalizeDecision(a, ApprovalApproved, "  ", "", testNow); !errors.Is(err, ErrInvalidApproval) {
		t.Error("a decision needs an actor")
	}
	decided := a
	decided.Status = ApprovalApproved
	if _, err := NormalizeDecision(decided, ApprovalRejected, "a@b.c", "", testNow); !errors.Is(err, ErrInvalidApproval) {
		t.Error("a decided approval must not be decided again")
	}
}

func TestNormalizeClaim(t *testing.T) {
	c, err := NormalizeClaim(EpisodeClaim{
		ID: "iprec_1", ServerID: "tw1", EpisodeID: "gaep_1", EventID: "gaev_1",
		Outcome: OutcomeApprovalPending, PolicyRevision: 2,
	}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if !c.ClaimedAt.Equal(testNow) || !c.UpdatedAt.Equal(testNow) {
		t.Errorf("claim timestamps: %+v", c)
	}
	if _, err := NormalizeClaim(EpisodeClaim{ID: "iprec_1", ServerID: "tw1", EpisodeID: "gaep_1", EventID: "gaev_1", Outcome: "bogus"}, testNow); !errors.Is(err, ErrInvalidClaim) {
		t.Error("an unknown outcome must be refused")
	}
	for _, missing := range []EpisodeClaim{
		{ID: "iprec_1", EpisodeID: "gaep_1", EventID: "gaev_1", Outcome: OutcomeBlocked},
		{ID: "iprec_1", ServerID: "tw1", EventID: "gaev_1", Outcome: OutcomeBlocked},
		{ID: "iprec_1", ServerID: "tw1", EpisodeID: "gaep_1", Outcome: OutcomeBlocked},
	} {
		if _, err := NormalizeClaim(missing, testNow); !errors.Is(err, ErrInvalidClaim) {
			t.Errorf("incomplete claim %+v: %v", missing, err)
		}
	}
}

// The decision audit must never persist raw alert text: a summary carrying a
// URL, a bearer token or a secret-looking pair comes out redacted and capped.
func TestDecisionSummaryIsRedacted(t *testing.T) {
	raw := "HighCPU on tw1 calling https://provider.example.test/rotate?token=SUPERSECRET with " +
		"Authorization: Bearer abcdefghijklmnop api_key=ABCDEFGH12345678 " + strings.Repeat("z", 400)
	d, err := NormalizeDecisionRecord(Decision{
		ID: "iprpd_1", ServerID: "tw1", Mode: ModeAutomatic,
		Outcome: OutcomeBlocked, ReasonCode: ReasonAutoAuthRevoked, Summary: raw,
	}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{
		"SUPERSECRET", "abcdefghijklmnop", "ABCDEFGH12345678",
		"https://provider.example.test", "rotate?token",
	} {
		if strings.Contains(d.Summary, leak) {
			t.Errorf("summary leaked %q: %q", leak, d.Summary)
		}
	}
	if len([]rune(d.Summary)) > MaxSummaryLen {
		t.Errorf("summary length %d exceeds %d", len([]rune(d.Summary)), MaxSummaryLen)
	}
	if d.Summary == "" {
		t.Error("summary must keep the non-secret remainder")
	}
	// The same redaction applies to a pause reason an operator typed.
	p := mustPolicy(t, Policy{
		ServerID: "tw1", Paused: true, PausedBy: "admin@example.test",
		PauseReason: "paused because Bearer abcdefghijklmnop leaked in https://x.test/?token=SECRET",
	})
	for _, leak := range []string{"abcdefghijklmnop", "token=SECRET", "https://x.test"} {
		if strings.Contains(p.PauseReason, leak) {
			t.Errorf("pause reason leaked %q: %q", leak, p.PauseReason)
		}
	}
}

func TestNormalizeDecisionRecordValidation(t *testing.T) {
	valid := Decision{
		ID: "iprpd_1", ServerID: "tw1", Mode: ModeNotifyOnly,
		Outcome: OutcomeNotified, ReasonCode: ReasonAllowed,
	}
	if _, err := NormalizeDecisionRecord(valid, testNow); err != nil {
		t.Fatalf("valid record: %v", err)
	}
	for name, mutate := range map[string]func(*Decision){
		"missing id":       func(d *Decision) { d.ID = "" },
		"missing server":   func(d *Decision) { d.ServerID = "" },
		"unknown mode":     func(d *Decision) { d.Mode = "bogus" },
		"unknown outcome":  func(d *Decision) { d.Outcome = "bogus" },
		"unknown reason":   func(d *Decision) { d.ReasonCode = "bogus" },
		"invalid expected": func(d *Decision) { d.ExpectedCurrentIP = "10.0.0.1" },
	} {
		d := valid
		mutate(&d)
		if _, err := NormalizeDecisionRecord(d, testNow); !errors.Is(err, ErrInvalidDecision) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A zero mode defaults to disabled rather than failing, because "no policy"
	// is a legitimate decision to record.
	d := valid
	d.Mode = ""
	out, err := NormalizeDecisionRecord(d, testNow)
	if err != nil || out.Mode != ModeDisabled {
		t.Errorf("zero mode: %v %q", err, out.Mode)
	}
}

func TestEngineStateBlockedReasonOrder(t *testing.T) {
	live := AutoAuthorization{
		ServerID: "tw1", GrantedBy: "admin@example.test", GrantedAt: testNow, BoundConfigRevision: 3,
	}
	base := EngineState{
		HasPolicy: true,
		Policy: Policy{
			ServerID: "tw1", Mode: ModeAutomatic,
			Match: MatchRules{AlertNames: []string{"HighCPU"}},
		},
		AutoAuth: live, ConfigRevision: 3, Now: testNow,
	}
	if code, blocked := base.BlockedReason(); blocked {
		t.Fatalf("a fully authorized state must not be blocked, got %q", code)
	}
	if !base.AllowAction() {
		t.Error("AllowAction must agree with BlockedReason")
	}
	cases := []struct {
		name   string
		mutate func(*EngineState)
		want   ReasonCode
	}{
		{"global pause wins", func(s *EngineState) { s.GlobalPause.Paused = true }, ReasonGlobalPaused},
		{"missing policy", func(s *EngineState) { s.HasPolicy = false }, ReasonPolicyMissing},
		{"disabled", func(s *EngineState) { s.Policy.Mode = ModeDisabled }, ReasonPolicyDisabled},
		{"paused", func(s *EngineState) { s.Policy.Paused = true }, ReasonPolicyPaused},
		{"empty rules", func(s *EngineState) { s.Policy.Match = MatchRules{} }, ReasonNoMatchRules},
		{"no auto auth", func(s *EngineState) { s.AutoAuth = AutoAuthorization{} }, ReasonAutoAuthMissing},
		{"revoked", func(s *EngineState) {
			at := testNow
			s.AutoAuth.RevokedAt = &at
		}, ReasonAutoAuthRevoked},
		{"expired", func(s *EngineState) {
			at := testNow.Add(-time.Minute)
			s.AutoAuth.ExpiresAt = &at
		}, ReasonAutoAuthExpired},
		{"revision mismatch", func(s *EngineState) { s.ConfigRevision = 4 }, ReasonAutoAuthRevisionMismatch},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := base
			c.mutate(&s)
			code, blocked := s.BlockedReason()
			if !blocked || code != c.want {
				t.Fatalf("BlockedReason = %q,%t; want %q,true", code, blocked, c.want)
			}
			if s.AllowAction() {
				t.Error("AllowAction must be false")
			}
		})
	}
	// notify_only needs no auto-authorization, because it never acts.
	notify := base
	notify.Policy.Mode = ModeNotifyOnly
	notify.AutoAuth = AutoAuthorization{}
	if code, blocked := notify.BlockedReason(); blocked {
		t.Errorf("notify_only must not require an auto-authorization, got %q", code)
	}
	// require_approval likewise needs no auto-authorization.
	approval := base
	approval.Policy.Mode = ModeRequireApproval
	approval.AutoAuth = AutoAuthorization{}
	if code, blocked := approval.BlockedReason(); blocked {
		t.Errorf("require_approval must not require an auto-authorization, got %q", code)
	}
}

// A policy must never reflect rule values or a typed reason through a stray log
// line or fmt verb.
func TestPolicyStringIsAuditSafe(t *testing.T) {
	p := mustPolicy(t, Policy{
		ServerID: "tw1", Mode: ModeAutomatic,
		Match:          MatchRules{AlertNames: []string{"SENSITIVE-ALERT-NAME"}},
		NotifyGroupIDs: []string{"ntf_a"},
	})
	for _, verb := range []string{"%v", "%+v", "%s", "%#v"} {
		out := fmt.Sprintf(verb, p)
		if strings.Contains(out, "SENSITIVE-ALERT-NAME") {
			t.Errorf("%s leaked a match rule: %s", verb, out)
		}
	}
}
