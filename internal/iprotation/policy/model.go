package policy

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/orvice/neo-line/internal/iprotation"
)

// Bounds and defaults for the policy's numeric fields. They are exported so the
// API layer documents the same numbers the validator enforces.
const (
	// DefaultMaxEventAgeSeconds is how old a firing event may be and still be
	// acted on.
	DefaultMaxEventAgeSeconds uint32 = 300
	// MinMaxEventAgeSeconds and MaxMaxEventAgeSeconds bound that window.
	MinMaxEventAgeSeconds uint32 = 60
	MaxMaxEventAgeSeconds uint32 = 3600

	// DefaultApprovalTTLSeconds is how long an approval request stays decidable.
	DefaultApprovalTTLSeconds uint32 = 900
	// MinApprovalTTLSeconds and MaxApprovalTTLSeconds bound that window.
	MinApprovalTTLSeconds uint32 = 60
	MaxApprovalTTLSeconds uint32 = 86400

	// MaxMatchValues caps each repeated match list, so one policy cannot turn
	// into an unbounded query.
	MaxMatchValues = 64
	// MaxMatchLabels caps the label map.
	MaxMatchLabels = 32
	// MaxMatchTokenLen caps one match value or label key/value.
	MaxMatchTokenLen = 256
	// MaxNotifyGroupIDs caps the NotifyGroup references.
	MaxNotifyGroupIDs = 32
	// MaxSummaryLen caps a persisted decision or approval summary. It mirrors
	// iprotation.MaxSummaryLen so one rule covers every stored summary.
	MaxSummaryLen = iprotation.MaxSummaryLen
	// MaxReasonLen caps an operator-supplied pause or decision reason.
	MaxReasonLen = iprotation.MaxReasonLen
)

// Sentinel validation errors. Callers match with errors.Is; the API layer maps
// them to InvalidArgument.
var (
	// ErrInvalidPolicy wraps every policy field violation.
	ErrInvalidPolicy = errors.New("invalid ip rotation policy")
	// ErrInvalidApproval wraps every approval field or transition violation.
	ErrInvalidApproval = errors.New("invalid ip rotation approval")
	// ErrInvalidAutoAuthorization wraps every auto-authorization violation.
	ErrInvalidAutoAuthorization = errors.New("invalid ip rotation auto authorization")
	// ErrInvalidClaim wraps every episode claim violation.
	ErrInvalidClaim = errors.New("invalid ip rotation policy episode claim")
	// ErrInvalidDecision wraps every decision audit violation.
	ErrInvalidDecision = errors.New("invalid ip rotation policy decision")
)

// idTokenRE is the shared shape of every identifier this package accepts:
// Server ids, episode ids, event ids, approval ids and NotifyGroup ids.
var idTokenRE = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// MatchRules is the whitelist an alert must satisfy. An empty rule set matches
// nothing (fail-closed). Each configured category must match; within a category
// any single value matches. An unconfigured category is ignored, so adding a
// category only ever narrows the set.
type MatchRules struct {
	AlertNames  []string          `bson:"alert_names,omitempty" json:"alert_names,omitempty"`
	RuleUIDs    []string          `bson:"rule_uids,omitempty" json:"rule_uids,omitempty"`
	MatchLabels map[string]string `bson:"match_labels,omitempty" json:"match_labels,omitempty"`
}

// Empty reports whether no category is configured. Such a rule set never
// matches, which is the fail-closed default.
func (r MatchRules) Empty() bool {
	return len(r.AlertNames) == 0 && len(r.RuleUIDs) == 0 && len(r.MatchLabels) == 0
}

// AlertFacts is the narrow, already-sanitized view of a recorded alert that
// matching needs. It is a value type so the rules are testable without the
// Grafana contract package.
type AlertFacts struct {
	AlertName string
	RuleUID   string
	Labels    map[string]string
}

// Matches reports whether an alert satisfies every configured category. An
// empty rule set always returns false.
func (r MatchRules) Matches(f AlertFacts) bool {
	if r.Empty() {
		return false
	}
	if len(r.AlertNames) > 0 && !containsFold(r.AlertNames, f.AlertName) {
		return false
	}
	if len(r.RuleUIDs) > 0 && !containsFold(r.RuleUIDs, f.RuleUID) {
		return false
	}
	for k, want := range r.MatchLabels {
		if got, ok := f.Labels[k]; !ok || got != want {
			return false
		}
	}
	return true
}

func containsFold(haystack []string, needle string) bool {
	for _, v := range haystack {
		if strings.EqualFold(v, needle) {
			return true
		}
	}
	return false
}

// normalizeMatchRules trims, de-duplicates and sorts every match value so a
// stored rule set is canonical: two policies that mean the same thing are
// byte-identical, and the audit can compare revisions meaningfully.
func normalizeMatchRules(r MatchRules) (MatchRules, error) {
	out := MatchRules{}
	var err error
	if out.AlertNames, err = normalizeTokens(r.AlertNames, "alert_names"); err != nil {
		return MatchRules{}, err
	}
	if out.RuleUIDs, err = normalizeTokens(r.RuleUIDs, "rule_uids"); err != nil {
		return MatchRules{}, err
	}
	if len(r.MatchLabels) > 0 {
		if len(r.MatchLabels) > MaxMatchLabels {
			return MatchRules{}, fmt.Errorf("%w: match_labels has more than %d entries", ErrInvalidPolicy, MaxMatchLabels)
		}
		out.MatchLabels = make(map[string]string, len(r.MatchLabels))
		for k, v := range r.MatchLabels {
			key := strings.TrimSpace(k)
			val := strings.TrimSpace(v)
			if key == "" || len(key) > MaxMatchTokenLen || len(val) > MaxMatchTokenLen {
				return MatchRules{}, fmt.Errorf("%w: match_labels entry %q is empty or too long", ErrInvalidPolicy, key)
			}
			out.MatchLabels[key] = val
		}
	}
	return out, nil
}

func normalizeTokens(values []string, field string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	if len(values) > MaxMatchValues {
		return nil, fmt.Errorf("%w: %s has more than %d entries", ErrInvalidPolicy, field, MaxMatchValues)
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		t := strings.TrimSpace(v)
		if t == "" || len(t) > MaxMatchTokenLen {
			return nil, fmt.Errorf("%w: %s contains an empty or over-long value", ErrInvalidPolicy, field)
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	sort.Strings(out)
	return out, nil
}

// Policy is one Server's automation policy. A Server without a policy document
// is ModeDisabled.
//
// Pausing is a field of the policy rather than a delete, so a pause never loses
// the configured mode or match rules: resuming restores the exact previous
// behaviour.
type Policy struct {
	ServerID string     `bson:"server_id" json:"server_id"`
	Mode     Mode       `bson:"mode" json:"mode"`
	Match    MatchRules `bson:"match" json:"match"`
	// MaxEventAgeSeconds bounds how old a firing event may be. Default 300,
	// range 60-3600.
	MaxEventAgeSeconds uint32 `bson:"max_event_age_seconds" json:"max_event_age_seconds"`
	// ApprovalTTLSeconds bounds how long an approval stays decidable. Default
	// 900, range 60-86400.
	ApprovalTTLSeconds uint32 `bson:"approval_ttl_seconds" json:"approval_ttl_seconds"`
	// NotifyGroupIDs references existing NotifyGroups. Deleting a NotifyGroup
	// pulls its id from every policy.
	NotifyGroupIDs []string `bson:"notify_group_ids,omitempty" json:"notify_group_ids,omitempty"`
	// RequireIPTrackerHealthy adds an optional gate. Default false: a stale
	// tracker never blocks automation unless an operator asks for it.
	RequireIPTrackerHealthy bool `bson:"require_ip_tracker_healthy" json:"require_ip_tracker_healthy"`

	Paused      bool       `bson:"paused" json:"paused"`
	PausedBy    string     `bson:"paused_by,omitempty" json:"paused_by,omitempty"`
	PausedAt    *time.Time `bson:"paused_at,omitempty" json:"paused_at,omitempty"`
	PauseReason string     `bson:"pause_reason,omitempty" json:"pause_reason,omitempty"`

	// Revision increments on every write. Callers pass the revision they read
	// as an optimistic-concurrency token; zero means "create".
	Revision  uint64    `bson:"revision" json:"revision"`
	CreatedAt time.Time `bson:"created_at" json:"created_at"`
	UpdatedAt time.Time `bson:"updated_at" json:"updated_at"`
}

// Actionable reports whether this policy could act on a matching alert right
// now: the mode allows action, the policy is not paused and the match rules are
// non-empty. The global pause is deliberately not part of this value because it
// is a separate document; see EngineState.
func (p Policy) Actionable() bool {
	return p.Mode.RequiresAction() && !p.Paused && !p.Match.Empty()
}

// NormalizePolicy validates p and fills defaults. existing is the currently
// stored policy (zero when none) and is used for nothing but deciding whether a
// revision is required. The result is canonical and safe to persist.
//
// The rules are:
//   - server_id is required and must be a valid identifier;
//   - mode defaults to ModeDisabled and must be a known mode;
//   - the two windows get their defaults and are range-checked;
//   - match rules are trimmed, de-duplicated and sorted;
//   - notify_group_ids are trimmed, de-duplicated, sorted and capped;
//   - a paused policy must carry who paused it;
//   - a non-acting mode (disabled / notify_only) must not be granted an
//     auto-authorization by implication, so RequireIPTrackerHealthy is only
//     meaningful for acting modes and is cleared otherwise.
func NormalizePolicy(p Policy, now time.Time) (Policy, error) {
	if !idTokenRE.MatchString(strings.TrimSpace(p.ServerID)) {
		return Policy{}, fmt.Errorf("%w: server_id is required", ErrInvalidPolicy)
	}
	p.ServerID = strings.TrimSpace(p.ServerID)
	if p.Mode == "" {
		p.Mode = ModeDisabled
	}
	if !p.Mode.Valid() {
		return Policy{}, fmt.Errorf("%w: unknown mode %q", ErrInvalidPolicy, p.Mode)
	}
	var err error
	if p.MaxEventAgeSeconds, err = normalizeWindow(p.MaxEventAgeSeconds, DefaultMaxEventAgeSeconds, MinMaxEventAgeSeconds, MaxMaxEventAgeSeconds, "max_event_age_seconds"); err != nil {
		return Policy{}, err
	}
	if p.ApprovalTTLSeconds, err = normalizeWindow(p.ApprovalTTLSeconds, DefaultApprovalTTLSeconds, MinApprovalTTLSeconds, MaxApprovalTTLSeconds, "approval_ttl_seconds"); err != nil {
		return Policy{}, err
	}
	if p.Match, err = normalizeMatchRules(p.Match); err != nil {
		return Policy{}, err
	}
	if p.NotifyGroupIDs, err = normalizeIDs(p.NotifyGroupIDs, MaxNotifyGroupIDs, "notify_group_ids"); err != nil {
		return Policy{}, err
	}
	p.PausedBy = strings.TrimSpace(p.PausedBy)
	p.PauseReason = iprotation.RedactSummary(p.PauseReason)
	if p.Paused {
		if p.PausedBy == "" {
			return Policy{}, fmt.Errorf("%w: paused_by is required while paused", ErrInvalidPolicy)
		}
		if p.PausedAt == nil {
			at := now.UTC()
			p.PausedAt = &at
		}
	} else {
		// A resumed policy keeps no stale pause metadata, so "who paused it" can
		// never describe a pause that is no longer in effect.
		p.PausedBy, p.PausedAt, p.PauseReason = "", nil, ""
	}
	if !p.Mode.RequiresAction() {
		p.RequireIPTrackerHealthy = false
	}
	p.UpdatedAt = now.UTC()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = p.UpdatedAt
	}
	return p, nil
}

func normalizeWindow(v, def, min, max uint32, field string) (uint32, error) {
	if v == 0 {
		return def, nil
	}
	if v < min || v > max {
		return 0, fmt.Errorf("%w: %s must be between %d and %d", ErrInvalidPolicy, field, min, max)
	}
	return v, nil
}

func normalizeIDs(ids []string, max int, field string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > max {
		return nil, fmt.Errorf("%w: %s has more than %d entries", ErrInvalidPolicy, field, max)
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		t := strings.TrimSpace(id)
		if !idTokenRE.MatchString(t) {
			return nil, fmt.Errorf("%w: %s contains an invalid id", ErrInvalidPolicy, field)
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	sort.Strings(out)
	return out, nil
}

// AutoAuthorization is the explicit, revocable permission ModeAutomatic
// requires. It is stored separately from the policy so a revocation can never
// lose the configured match rules, and so the permission is always a distinct,
// auditable human act.
type AutoAuthorization struct {
	ServerID string `bson:"server_id" json:"server_id"`
	// GrantedBy is the human admin that granted it. A token or service account
	// is not a valid grantor.
	GrantedBy string    `bson:"granted_by" json:"granted_by"`
	GrantedAt time.Time `bson:"granted_at" json:"granted_at"`
	// ExpiresAt is optional. Unset means "until revoked or until the bound
	// config revision changes".
	ExpiresAt    *time.Time `bson:"expires_at,omitempty" json:"expires_at,omitempty"`
	RevokedAt    *time.Time `bson:"revoked_at,omitempty" json:"revoked_at,omitempty"`
	RevokedBy    string     `bson:"revoked_by,omitempty" json:"revoked_by,omitempty"`
	RevokeReason string     `bson:"revoke_reason,omitempty" json:"revoke_reason,omitempty"`
	// BoundConfigRevision is the IPRotationConfig.revision the grant was bound
	// to. Any config change bumps that revision and invalidates the grant.
	BoundConfigRevision uint64 `bson:"bound_config_revision" json:"bound_config_revision"`
	Reason              string `bson:"reason,omitempty" json:"reason,omitempty"`
	// Revision increments on every grant or revoke.
	Revision uint64 `bson:"revision" json:"revision"`
}

// State derives the current state of the grant against the live config revision
// and clock. A zero AutoAuthorization is reported as missing rather than
// active, so an absent document can never authorize anything.
func (a AutoAuthorization) State(configRevision uint64, now time.Time) AutoAuthorizationState {
	if a.ServerID == "" || a.GrantedBy == "" {
		return AutoAuthMissing
	}
	if a.RevokedAt != nil {
		return AutoAuthRevoked
	}
	if a.ExpiresAt != nil && !a.ExpiresAt.After(now) {
		return AutoAuthExpired
	}
	if a.BoundConfigRevision != configRevision {
		return AutoAuthRevisionMismatch
	}
	return AutoAuthActive
}

// Active reports whether the grant currently permits execution.
func (a AutoAuthorization) Active(configRevision uint64, now time.Time) bool {
	return a.State(configRevision, now) == AutoAuthActive
}

// NormalizeGrant validates a new grant. configRevision is the live
// IPRotationConfig revision the grant binds to.
func NormalizeGrant(a AutoAuthorization, configRevision uint64, now time.Time) (AutoAuthorization, error) {
	a.ServerID = strings.TrimSpace(a.ServerID)
	if !idTokenRE.MatchString(a.ServerID) {
		return AutoAuthorization{}, fmt.Errorf("%w: server_id is required", ErrInvalidAutoAuthorization)
	}
	a.GrantedBy = strings.TrimSpace(a.GrantedBy)
	if a.GrantedBy == "" {
		return AutoAuthorization{}, fmt.Errorf("%w: granted_by is required", ErrInvalidAutoAuthorization)
	}
	if a.ExpiresAt != nil {
		exp := a.ExpiresAt.UTC()
		if !exp.After(now) {
			return AutoAuthorization{}, fmt.Errorf("%w: expires_at must be in the future", ErrInvalidAutoAuthorization)
		}
		a.ExpiresAt = &exp
	}
	if configRevision == 0 {
		return AutoAuthorization{}, fmt.Errorf("%w: a rotation config is required before automation can be authorized", ErrInvalidAutoAuthorization)
	}
	a.BoundConfigRevision = configRevision
	a.GrantedAt = now.UTC()
	a.RevokedAt, a.RevokedBy, a.RevokeReason = nil, "", ""
	a.Reason = iprotation.RedactSummary(a.Reason)
	if a.Revision == 0 {
		a.Revision = 1
	}
	return a, nil
}

// NormalizeRevoke validates a revocation of an existing grant. Revoking an
// already revoked grant is idempotent and keeps the original revoker.
func NormalizeRevoke(a AutoAuthorization, revokedBy string, now time.Time) (AutoAuthorization, error) {
	if a.ServerID == "" {
		return AutoAuthorization{}, fmt.Errorf("%w: no auto authorization exists", ErrInvalidAutoAuthorization)
	}
	revokedBy = strings.TrimSpace(revokedBy)
	if revokedBy == "" {
		return AutoAuthorization{}, fmt.Errorf("%w: revoked_by is required", ErrInvalidAutoAuthorization)
	}
	if a.RevokedAt != nil {
		return a, nil
	}
	at := now.UTC()
	a.RevokedAt = &at
	a.RevokedBy = revokedBy
	a.Revision++
	return a, nil
}

// GlobalPause is the single-document emergency stop for every Server.
type GlobalPause struct {
	Paused    bool       `bson:"paused" json:"paused"`
	PausedBy  string     `bson:"paused_by,omitempty" json:"paused_by,omitempty"`
	PausedAt  *time.Time `bson:"paused_at,omitempty" json:"paused_at,omitempty"`
	Reason    string     `bson:"reason,omitempty" json:"reason,omitempty"`
	Revision  uint64     `bson:"revision" json:"revision"`
	UpdatedAt time.Time  `bson:"updated_at" json:"updated_at"`
}

// NormalizeGlobalPause validates a pause or resume. Resuming clears the pause
// metadata for the same reason a policy resume does.
func NormalizeGlobalPause(p GlobalPause, now time.Time) (GlobalPause, error) {
	p.PausedBy = strings.TrimSpace(p.PausedBy)
	p.Reason = iprotation.RedactSummary(p.Reason)
	if p.Paused {
		if p.PausedBy == "" {
			return GlobalPause{}, fmt.Errorf("%w: paused_by is required while paused", ErrInvalidPolicy)
		}
		at := now.UTC()
		p.PausedAt = &at
	} else {
		p.PausedBy, p.PausedAt, p.Reason = "", nil, ""
	}
	p.UpdatedAt = now.UTC()
	return p, nil
}

// Approval is one frozen human decision. Everything needed to execute is
// captured at creation time, so a later config change cannot silently retarget
// an approved rotation; every guard is re-checked at execution.
type Approval struct {
	ID        string `bson:"id" json:"id"`
	ServerID  string `bson:"server_id" json:"server_id"`
	EpisodeID string `bson:"episode_id" json:"episode_id"`
	EventID   string `bson:"event_id" json:"event_id"`
	// PolicyRevision and ConfigRevision are frozen when the request is created.
	PolicyRevision uint64 `bson:"policy_revision" json:"policy_revision"`
	ConfigRevision uint64 `bson:"config_revision" json:"config_revision"`
	// ExpectedCurrentIP is the IPv4 the approver is asserting is current.
	ExpectedCurrentIP string `bson:"expected_current_ip" json:"expected_current_ip"`
	// AlertSummary is redacted and truncated; never the raw payload.
	AlertSummary   string         `bson:"alert_summary,omitempty" json:"alert_summary,omitempty"`
	Status         ApprovalStatus `bson:"status" json:"status"`
	ExpiresAt      time.Time      `bson:"expires_at" json:"expires_at"`
	CreatedAt      time.Time      `bson:"created_at" json:"created_at"`
	UpdatedAt      time.Time      `bson:"updated_at" json:"updated_at"`
	DecidedBy      string         `bson:"decided_by,omitempty" json:"decided_by,omitempty"`
	DecidedAt      *time.Time     `bson:"decided_at,omitempty" json:"decided_at,omitempty"`
	DecisionReason string         `bson:"decision_reason,omitempty" json:"decision_reason,omitempty"`
	// OperationID is set once the approval's one execution was claimed.
	OperationID string `bson:"operation_id,omitempty" json:"operation_id,omitempty"`
}

// Decidable reports whether the approval can still be approved or rejected:
// it is pending and has not expired at now.
func (a Approval) Decidable(now time.Time) bool {
	return a.Status == ApprovalPending && a.ExpiresAt.After(now)
}

// Expired reports whether the approval is pending but past its expiry. The
// storage layer settles such a request to ApprovalExpired on the next read so
// the audit shows why it stopped being decidable.
func (a Approval) Expired(now time.Time) bool {
	return a.Status == ApprovalPending && !a.ExpiresAt.After(now)
}

// NormalizeApprovalCreation validates a new approval request and fills the
// timestamps. The caller supplies the frozen revisions, expected IP and the
// TTL the policy declared.
func NormalizeApproval(a Approval, ttl time.Duration, now time.Time) (Approval, error) {
	if strings.TrimSpace(a.ID) == "" || !idTokenRE.MatchString(a.ID) {
		return Approval{}, fmt.Errorf("%w: id is required", ErrInvalidApproval)
	}
	a.ServerID = strings.TrimSpace(a.ServerID)
	if !idTokenRE.MatchString(a.ServerID) {
		return Approval{}, fmt.Errorf("%w: server_id is required", ErrInvalidApproval)
	}
	a.EpisodeID = strings.TrimSpace(a.EpisodeID)
	if !idTokenRE.MatchString(a.EpisodeID) {
		return Approval{}, fmt.Errorf("%w: episode_id is required", ErrInvalidApproval)
	}
	a.EventID = strings.TrimSpace(a.EventID)
	if !idTokenRE.MatchString(a.EventID) {
		return Approval{}, fmt.Errorf("%w: event_id is required", ErrInvalidApproval)
	}
	ip, err := iprotation.CanonicalIPv4(a.ExpectedCurrentIP)
	if err != nil {
		return Approval{}, fmt.Errorf("%w: expected_current_ip: %v", ErrInvalidApproval, err)
	}
	a.ExpectedCurrentIP = ip
	if a.ConfigRevision == 0 {
		return Approval{}, fmt.Errorf("%w: config_revision is required", ErrInvalidApproval)
	}
	if ttl <= 0 {
		return Approval{}, fmt.Errorf("%w: approval ttl must be positive", ErrInvalidApproval)
	}
	a.AlertSummary = iprotation.RedactSummary(a.AlertSummary)
	a.Status = ApprovalPending
	a.CreatedAt = now.UTC()
	a.UpdatedAt = a.CreatedAt
	a.ExpiresAt = a.CreatedAt.Add(ttl)
	a.DecidedBy, a.DecidedAt, a.DecisionReason, a.OperationID = "", nil, "", ""
	return a, nil
}

// Decision is the result of validating an approval decision. It carries the
// target status and the actor so the caller can persist both atomically.
type ApprovalDecision struct {
	To     ApprovalStatus
	Actor  string
	Reason string
	Now    time.Time
}

// NormalizeDecision validates a decision against the approval's current state.
// Approving or rejecting an expired request fails with ReasonApprovalExpired so
// the caller can settle the document instead of silently executing it.
func NormalizeDecision(a Approval, to ApprovalStatus, actor, reason string, now time.Time) (ApprovalDecision, error) {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return ApprovalDecision{}, fmt.Errorf("%w: deciding actor is required", ErrInvalidApproval)
	}
	if to != ApprovalApproved && to != ApprovalRejected {
		return ApprovalDecision{}, fmt.Errorf("%w: an approval can only be approved or rejected", ErrInvalidApproval)
	}
	if !CanTransitionApproval(a.Status, to) {
		return ApprovalDecision{}, fmt.Errorf("%w: cannot move an approval from %s to %s", ErrInvalidApproval, a.Status, to)
	}
	if !a.ExpiresAt.After(now) {
		return ApprovalDecision{}, fmt.Errorf("%w: %s", ErrInvalidApproval, ReasonApprovalExpired)
	}
	return ApprovalDecision{To: to, Actor: actor, Reason: iprotation.RedactSummary(reason), Now: now.UTC()}, nil
}

// EpisodeClaim is the database-level at-most-once proof for one alert lifecycle
// on one Server. The unique (server_id, episode_id) index means concurrent
// replicas can never both act on the same alert episode.
type EpisodeClaim struct {
	ID        string `bson:"id" json:"id"`
	ServerID  string `bson:"server_id" json:"server_id"`
	EpisodeID string `bson:"episode_id" json:"episode_id"`
	// EventID is the transition that won the claim.
	EventID        string    `bson:"event_id" json:"event_id"`
	PolicyRevision uint64    `bson:"policy_revision" json:"policy_revision"`
	Outcome        Outcome   `bson:"outcome" json:"outcome"`
	DecisionID     string    `bson:"decision_id,omitempty" json:"decision_id,omitempty"`
	ApprovalID     string    `bson:"approval_id,omitempty" json:"approval_id,omitempty"`
	OperationID    string    `bson:"operation_id,omitempty" json:"operation_id,omitempty"`
	ClaimedAt      time.Time `bson:"claimed_at" json:"claimed_at"`
	UpdatedAt      time.Time `bson:"updated_at" json:"updated_at"`
}

// NormalizeClaim validates a new claim. The outcome is the conclusion the
// winner is about to persist; it is frozen on the claim so a later reader can
// tell "acted once" from "acted twice".
func NormalizeClaim(c EpisodeClaim, now time.Time) (EpisodeClaim, error) {
	c.ServerID = strings.TrimSpace(c.ServerID)
	if !idTokenRE.MatchString(c.ServerID) {
		return EpisodeClaim{}, fmt.Errorf("%w: server_id is required", ErrInvalidClaim)
	}
	c.EpisodeID = strings.TrimSpace(c.EpisodeID)
	if !idTokenRE.MatchString(c.EpisodeID) {
		return EpisodeClaim{}, fmt.Errorf("%w: episode_id is required", ErrInvalidClaim)
	}
	c.EventID = strings.TrimSpace(c.EventID)
	if !idTokenRE.MatchString(c.EventID) {
		return EpisodeClaim{}, fmt.Errorf("%w: event_id is required", ErrInvalidClaim)
	}
	if !c.Outcome.Valid() {
		return EpisodeClaim{}, fmt.Errorf("%w: unknown outcome %q", ErrInvalidClaim, c.Outcome)
	}
	if c.ID == "" {
		return EpisodeClaim{}, fmt.Errorf("%w: id is required", ErrInvalidClaim)
	}
	c.ClaimedAt = now.UTC()
	c.UpdatedAt = c.ClaimedAt
	return c, nil
}

// Decision is the redacted audit record of one evaluation. It holds only
// whitelisted identifiers plus a redacted summary: never the raw alert payload,
// credentials or endpoint URLs.
type Decision struct {
	ID                string     `bson:"id" json:"id"`
	ServerID          string     `bson:"server_id" json:"server_id"`
	EpisodeID         string     `bson:"episode_id,omitempty" json:"episode_id,omitempty"`
	EventID           string     `bson:"event_id,omitempty" json:"event_id,omitempty"`
	Mode              Mode       `bson:"mode" json:"mode"`
	DryRun            bool       `bson:"dry_run" json:"dry_run"`
	Outcome           Outcome    `bson:"outcome" json:"outcome"`
	ReasonCode        ReasonCode `bson:"reason_code" json:"reason_code"`
	PolicyRevision    uint64     `bson:"policy_revision" json:"policy_revision"`
	ConfigRevision    uint64     `bson:"config_revision,omitempty" json:"config_revision,omitempty"`
	ExpectedCurrentIP string     `bson:"expected_current_ip,omitempty" json:"expected_current_ip,omitempty"`
	ApprovalID        string     `bson:"approval_id,omitempty" json:"approval_id,omitempty"`
	OperationID       string     `bson:"operation_id,omitempty" json:"operation_id,omitempty"`
	Summary           string     `bson:"summary,omitempty" json:"summary,omitempty"`
	DecidedAt         time.Time  `bson:"decided_at" json:"decided_at"`
}

// NormalizeDecisionRecord validates a decision audit record. The summary is
// always redacted and capped here, so no caller can persist raw alert text by
// forgetting the call.
func NormalizeDecisionRecord(d Decision, now time.Time) (Decision, error) {
	if d.ID == "" || !idTokenRE.MatchString(d.ID) {
		return Decision{}, fmt.Errorf("%w: id is required", ErrInvalidDecision)
	}
	d.ServerID = strings.TrimSpace(d.ServerID)
	if !idTokenRE.MatchString(d.ServerID) {
		return Decision{}, fmt.Errorf("%w: server_id is required", ErrInvalidDecision)
	}
	if d.Mode == "" {
		d.Mode = ModeDisabled
	}
	if !d.Mode.Valid() {
		return Decision{}, fmt.Errorf("%w: unknown mode %q", ErrInvalidDecision, d.Mode)
	}
	if !d.Outcome.Valid() {
		return Decision{}, fmt.Errorf("%w: unknown outcome %q", ErrInvalidDecision, d.Outcome)
	}
	if !d.ReasonCode.Valid() {
		return Decision{}, fmt.Errorf("%w: unknown reason_code %q", ErrInvalidDecision, d.ReasonCode)
	}
	if d.ExpectedCurrentIP != "" {
		ip, err := iprotation.CanonicalIPv4(d.ExpectedCurrentIP)
		if err != nil {
			return Decision{}, fmt.Errorf("%w: expected_current_ip: %v", ErrInvalidDecision, err)
		}
		d.ExpectedCurrentIP = ip
	}
	d.Summary = iprotation.RedactSummary(d.Summary)
	if d.DecidedAt.IsZero() {
		d.DecidedAt = now.UTC()
	}
	return d, nil
}

// EngineState is the complete "may automation act at all" snapshot: the
// Server's policy, the live auto-authorization (if any) and the global pause.
// The evaluation engine computes it once per pass so every guard reads the same
// view.
type EngineState struct {
	Policy         Policy
	HasPolicy      bool
	GlobalPause    GlobalPause
	AutoAuth       AutoAuthorization
	ConfigRevision uint64
	Now            time.Time
}

// GlobalPaused reports whether the emergency stop is on.
func (s EngineState) GlobalPaused() bool { return s.GlobalPause.Paused }

// AutoAuthState reports the derived state of the grant against this snapshot.
func (s EngineState) AutoAuthState() AutoAuthorizationState {
	return s.AutoAuth.State(s.ConfigRevision, s.Now)
}

// BlockedReason returns the reason code that forbids action right now, and
// whether any does. It checks only the state-level guards, in the order an
// operator would reason about them: global pause, missing policy, disabled
// mode, per-Server pause, empty rules, then the auto-authorization for the
// automatic mode. Per-alert guards (age, matching, episode state, slot, current
// IP, config readiness) are checked by the caller because they need the alert.
func (s EngineState) BlockedReason() (ReasonCode, bool) {
	if s.GlobalPaused() {
		return ReasonGlobalPaused, true
	}
	if !s.HasPolicy {
		return ReasonPolicyMissing, true
	}
	if s.Policy.Mode == ModeDisabled {
		return ReasonPolicyDisabled, true
	}
	if s.Policy.Paused {
		return ReasonPolicyPaused, true
	}
	if s.Policy.Match.Empty() {
		return ReasonNoMatchRules, true
	}
	if s.Policy.Mode == ModeAutomatic {
		if state := s.AutoAuthState(); state != AutoAuthActive {
			return state.ReasonCode(), true
		}
	}
	return "", false
}

// AllowAction reports whether the state-level guards permit the policy's mode
// to act.
func (s EngineState) AllowAction() bool {
	_, blocked := s.BlockedReason()
	return !blocked
}

// String prints the audit-safe view only, so a stray %v / %+v / log line never
// reflects a rule value or a reason an operator typed.
func (p Policy) String() string {
	return fmt.Sprintf("Policy{server_id=%s mode=%s revision=%d paused=%t notify_groups=%d}",
		p.ServerID, p.Mode, p.Revision, p.Paused, len(p.NotifyGroupIDs))
}

// Format makes every fmt verb (including %+v and %#v) print String().
func (p Policy) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, p.String()) }

// LogValue implements slog.LogValuer with the audit-safe fields.
func (p Policy) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("server_id", p.ServerID),
		slog.String("mode", string(p.Mode)),
		slog.Uint64("revision", p.Revision),
		slog.Bool("paused", p.Paused),
	)
}

// ParseIPv4 is a small convenience so callers that only hold an expected IP
// string can validate it without importing iprotation.
func ParseIPv4(s string) (netip.Addr, error) {
	canonical, err := iprotation.CanonicalIPv4(s)
	if err != nil {
		return netip.Addr{}, err
	}
	return netip.ParseAddr(canonical)
}
