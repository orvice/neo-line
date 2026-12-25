package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/iprotation/policy"
	"github.com/orvice/neo-line/internal/store"
)

// This file registers the read-only automation policy tools.
//
// The rule this file exists to enforce: an MCP token may look at automation and
// preview it, and may never change it. There is deliberately no tool here that
// writes a policy, grants or revokes an explicit auto-authorization, sets the
// global pause, or decides an approval. Those acts remove or exercise the human
// in the loop, so they stay on the Admin Connect API behind a human admin
// session (see internal/connectapi/ip_rotation_policy_service.go).
//
// The read-only projection is a type, not a convention: the tools are handed
// store.IPRotationPolicyReadStore, which has no write method to call.
//
// Every response is built from the redacted domain values, which carry only
// whitelisted identifiers and an already-redacted summary — never an endpoint
// URL, a credential, a raw alert payload or an approval reason an operator typed
// (those are redacted and capped at the storage layer).

// IPRotationPolicySimulator is the single-method view of the automation engine the
// MCP surface is allowed to hold.
//
// The MCP tools may only preview a policy decision, never make one, so the field is
// typed to exactly DryRun. Taking *automation.Engine would hand this surface the
// write methods (Evaluate) as well, and the type-level guarantee in ADR-0009 §4
// would then cover only the policy store, not the engine.
type IPRotationPolicySimulator interface {
	DryRun(ctx context.Context, eventID string) (policy.Decision, error)
}

// registerIPRotationPolicyTools adds the five read-only policy tools when a
// policy store is wired. Without one they are not registered at all: advertising
// a tool that can only fail would mislead a client into believing automation is
// queryable in this deployment.
func registerIPRotationPolicyTools(srv *mcp.Server, st store.Store, t *tools) {
	if t.ipRotationPolicy == nil {
		return
	}

	addAuditedTool(srv, &mcp.Tool{
		Name: "get_ip_rotation_policy",
		Description: "Get a server's automation policy: mode (disabled / notify_only / require_approval / automatic), " +
			"whitelist match rules, the two guard windows, notify groups, the per-server pause and the derived `actionable` flag. " +
			"A server with no policy document is DISABLED. Read-only: this tool cannot change a policy. " +
			"Returns the explicit auto-authorization separately (see get_ip_rotation_auto_authorization).",
	}, st, t.getIPRotationPolicy)

	addAuditedTool(srv, &mcp.Tool{
		Name: "get_ip_rotation_auto_authorization",
		Description: "Get a server's explicit auto-authorization together with its derived state against the live rotation config revision " +
			"(active / missing / revoked / expired / revision_mismatch). mode=automatic never acts unless this is active. " +
			"Read-only: an MCP token can never grant or revoke it.",
	}, st, t.getIPRotationAutoAuthorization)

	addAuditedTool(srv, &mcp.Tool{
		Name: "list_ip_rotation_approvals",
		Description: "List approval requests waiting for (or already decided by) a human, newest first, optionally filtered by server and status. " +
			"`decidable` reports whether the request can still be approved. Read-only: an MCP token can never approve or reject one; " +
			"a human admin must decide via the Admin Connect API.",
	}, st, t.listIPRotationApprovals)

	addAuditedTool(srv, &mcp.Tool{
		Name: "list_ip_rotation_policy_decisions",
		Description: "List the redacted decision audit of policy evaluations, newest first, optionally filtered by server and alert episode. " +
			"Each entry carries a stable reason_code explaining why an action was or was not taken. " +
			"Summaries are redacted at write time: no raw alert payload, endpoint URL or credential is ever stored or returned.",
	}, st, t.listIPRotationPolicyDecisions)

	addAuditedTool(srv, &mcp.Tool{
		Name: "simulate_ip_rotation_policy",
		Description: "Preview what the policy would do for one recorded alert event, without doing it. Runs the identical guard pipeline " +
			"the background consumer runs and returns the decision it would record (outcome, reason_code, summary) with dry_run=true. " +
			"Zero side effects: writes no decision, claim, approval or operation, sends no notification and never contacts a provider.",
	}, st, t.simulateIPRotationPolicy)
}

// --- get_ip_rotation_policy ---

type ipRotationPolicyInput struct {
	ServerID string `json:"server_id" jsonschema:"the server id"`
}

type ipRotationPolicyMatchView struct {
	AlertNames  []string          `json:"alert_names,omitempty"`
	RuleUIDs    []string          `json:"rule_uids,omitempty"`
	MatchLabels map[string]string `json:"match_labels,omitempty"`
}

type ipRotationPolicyView struct {
	ServerID string `json:"server_id"`
	// Configured is false when the server has no policy document, which is
	// equivalent to mode=disabled.
	Configured              bool                       `json:"configured"`
	Mode                    string                     `json:"mode"`
	Match                   *ipRotationPolicyMatchView `json:"match,omitempty"`
	MaxEventAgeSeconds      uint32                     `json:"max_event_age_seconds"`
	ApprovalTTLSeconds      uint32                     `json:"approval_ttl_seconds"`
	NotifyGroupIDs          []string                   `json:"notify_group_ids,omitempty"`
	RequireIPTrackerHealthy bool                       `json:"require_ip_tracker_healthy"`
	Paused                  bool                       `json:"paused"`
	PausedBy                string                     `json:"paused_by,omitempty"`
	PausedAt                string                     `json:"paused_at,omitempty"`
	PauseReason             string                     `json:"pause_reason,omitempty"`
	Revision                uint64                     `json:"revision"`
	CreatedAt               string                     `json:"created_at,omitempty"`
	UpdatedAt               string                     `json:"updated_at,omitempty"`
	// Actionable reports whether this policy could act on a matching alert right
	// now. The global pause is reported separately and is not part of it.
	Actionable bool `json:"actionable"`
	// GlobalPaused is the emergency stop, which overrides every policy.
	GlobalPaused      bool   `json:"global_paused"`
	GlobalPauseBy     string `json:"global_paused_by,omitempty"`
	GlobalPauseAt     string `json:"global_paused_at,omitempty"`
	GlobalPauseWhy    string `json:"global_pause_reason,omitempty"`
	GlobalPauseRev    uint64 `json:"global_pause_revision"`
	AutoAuthState     string `json:"auto_authorization_state"`
	AutoAuthGrantedBy string `json:"auto_authorization_granted_by,omitempty"`
	AutoAuthExpiresAt string `json:"auto_authorization_expires_at,omitempty"`
}

type getIPRotationPolicyOutput struct {
	Policy ipRotationPolicyView `json:"policy"`
}

func (t *tools) getIPRotationPolicy(ctx context.Context, _ *mcp.CallToolRequest, in ipRotationPolicyInput) (*mcp.CallToolResult, getIPRotationPolicyOutput, error) {
	if t.ipRotationPolicy == nil {
		return nil, getIPRotationPolicyOutput{}, errors.New("ip rotation automation policy is not available")
	}
	serverID := strings.TrimSpace(in.ServerID)
	if serverID == "" {
		return nil, getIPRotationPolicyOutput{}, errors.New("server_id is required")
	}
	state, err := t.policyEngineState(ctx, serverID)
	if err != nil {
		return nil, getIPRotationPolicyOutput{}, err
	}
	out := ipRotationPolicyView{
		ServerID:                serverID,
		Configured:              state.HasPolicy,
		Mode:                    string(state.Policy.Mode),
		MaxEventAgeSeconds:      state.Policy.MaxEventAgeSeconds,
		ApprovalTTLSeconds:      state.Policy.ApprovalTTLSeconds,
		NotifyGroupIDs:          state.Policy.NotifyGroupIDs,
		RequireIPTrackerHealthy: state.Policy.RequireIPTrackerHealthy,
		Paused:                  state.Policy.Paused,
		PausedBy:                state.Policy.PausedBy,
		PausedAt:                formatTimePtr(state.Policy.PausedAt),
		PauseReason:             state.Policy.PauseReason,
		Revision:                state.Policy.Revision,
		CreatedAt:               formatTime(state.Policy.CreatedAt),
		UpdatedAt:               formatTime(state.Policy.UpdatedAt),
		Actionable:              state.Policy.Actionable(),
		GlobalPaused:            state.GlobalPause.Paused,
		GlobalPauseBy:           state.GlobalPause.PausedBy,
		GlobalPauseAt:           formatTimePtr(state.GlobalPause.PausedAt),
		GlobalPauseWhy:          state.GlobalPause.Reason,
		GlobalPauseRev:          state.GlobalPause.Revision,
		AutoAuthState:           string(state.AutoAuthState()),
		AutoAuthGrantedBy:       state.AutoAuth.GrantedBy,
		AutoAuthExpiresAt:       formatTimePtr(state.AutoAuth.ExpiresAt),
	}
	if !state.Policy.Match.Empty() {
		out.Match = &ipRotationPolicyMatchView{
			AlertNames:  state.Policy.Match.AlertNames,
			RuleUIDs:    state.Policy.Match.RuleUIDs,
			MatchLabels: state.Policy.Match.MatchLabels,
		}
	}
	return nil, getIPRotationPolicyOutput{Policy: out}, nil
}

// policyEngineState assembles the same snapshot the engine reads, so a client
// sees one consistent view of policy, global pause, grant and config revision
// rather than four reads that can disagree.
func (t *tools) policyEngineState(ctx context.Context, serverID string) (policy.EngineState, error) {
	p, err := t.ipRotationPolicy.GetIPRotationPolicy(ctx, serverID)
	state := policy.EngineState{Now: time.Now().UTC()}
	switch {
	case err == nil:
		state.Policy, state.HasPolicy = p, true
	case errors.Is(err, store.ErrIPRotationPolicyNotFound):
		// No policy document is a valid state and means DISABLED.
		state.Policy = policy.Policy{ServerID: serverID, Mode: policy.ModeDisabled}
	default:
		return policy.EngineState{}, mapErr(err)
	}
	pause, err := t.ipRotationPolicy.GetIPRotationGlobalPause(ctx)
	if err != nil {
		return policy.EngineState{}, mapErr(err)
	}
	state.GlobalPause = pause
	cfg, err := t.ipRotationPolicy.GetIPRotationConfig(ctx, serverID)
	switch {
	case err == nil:
		state.ConfigRevision = cfg.Revision
	case store.IsNotFound(err):
		// No rotation config: every acting mode is blocked by config_not_ready.
	default:
		return policy.EngineState{}, mapErr(err)
	}
	grant, err := t.ipRotationPolicy.GetIPRotationAutoAuthorization(ctx, serverID)
	switch {
	case err == nil:
		state.AutoAuth = grant
	case errors.Is(err, store.ErrIPRotationAutoAuthNotFound):
		// Never granted: the derived state is missing.
	default:
		return policy.EngineState{}, mapErr(err)
	}
	return state, nil
}

// --- get_ip_rotation_auto_authorization ---

type ipRotationAutoAuthorizationView struct {
	ServerID            string `json:"server_id"`
	GrantedBy           string `json:"granted_by,omitempty"`
	GrantedAt           string `json:"granted_at,omitempty"`
	ExpiresAt           string `json:"expires_at,omitempty"`
	RevokedAt           string `json:"revoked_at,omitempty"`
	RevokedBy           string `json:"revoked_by,omitempty"`
	RevokeReason        string `json:"revoke_reason,omitempty"`
	BoundConfigRevision uint64 `json:"bound_config_revision"`
	Reason              string `json:"reason,omitempty"`
	// State is derived against the live config revision and the clock, so a
	// revoked, expired or revision-mismatched grant is visibly inactive.
	State    string `json:"state"`
	Revision uint64 `json:"revision"`
}

type getIPRotationAutoAuthorizationOutput struct {
	Authorization ipRotationAutoAuthorizationView `json:"authorization"`
}

func (t *tools) getIPRotationAutoAuthorization(ctx context.Context, _ *mcp.CallToolRequest, in ipRotationPolicyInput) (*mcp.CallToolResult, getIPRotationAutoAuthorizationOutput, error) {
	if t.ipRotationPolicy == nil {
		return nil, getIPRotationAutoAuthorizationOutput{}, errors.New("ip rotation automation policy is not available")
	}
	serverID := strings.TrimSpace(in.ServerID)
	if serverID == "" {
		return nil, getIPRotationAutoAuthorizationOutput{}, errors.New("server_id is required")
	}
	state, err := t.policyEngineState(ctx, serverID)
	if err != nil {
		return nil, getIPRotationAutoAuthorizationOutput{}, err
	}
	grant := state.AutoAuth
	return nil, getIPRotationAutoAuthorizationOutput{Authorization: ipRotationAutoAuthorizationView{
		ServerID:            serverID,
		GrantedBy:           grant.GrantedBy,
		GrantedAt:           formatTime(grant.GrantedAt),
		ExpiresAt:           formatTimePtr(grant.ExpiresAt),
		RevokedAt:           formatTimePtr(grant.RevokedAt),
		RevokedBy:           grant.RevokedBy,
		RevokeReason:        grant.RevokeReason,
		BoundConfigRevision: grant.BoundConfigRevision,
		Reason:              grant.Reason,
		State:               string(state.AutoAuthState()),
		Revision:            grant.Revision,
	}}, nil
}

// --- list_ip_rotation_approvals ---

type listIPRotationApprovalsInput struct {
	ServerID string `json:"server_id,omitempty" jsonschema:"filter by server id"`
	Status   string `json:"status,omitempty" jsonschema:"filter by status: pending, approved, rejected, expired, cancelled; empty means every status"`
	pageInput
}

type ipRotationApprovalView struct {
	ID                string `json:"id"`
	ServerID          string `json:"server_id"`
	EpisodeID         string `json:"episode_id"`
	EventID           string `json:"event_id"`
	PolicyRevision    uint64 `json:"policy_revision"`
	ConfigRevision    uint64 `json:"config_revision"`
	ExpectedCurrentIP string `json:"expected_current_ip"`
	AlertSummary      string `json:"alert_summary,omitempty"`
	Status            string `json:"status"`
	Decidable         bool   `json:"decidable"`
	ExpiresAt         string `json:"expires_at,omitempty"`
	CreatedAt         string `json:"created_at,omitempty"`
	UpdatedAt         string `json:"updated_at,omitempty"`
	DecidedBy         string `json:"decided_by,omitempty"`
	DecidedAt         string `json:"decided_at,omitempty"`
	DecisionReason    string `json:"decision_reason,omitempty"`
	OperationID       string `json:"operation_id,omitempty"`
}

type listIPRotationApprovalsOutput struct {
	Approvals     []ipRotationApprovalView `json:"approvals"`
	NextPageToken string                   `json:"next_page_token,omitempty"`
}

func (t *tools) listIPRotationApprovals(ctx context.Context, _ *mcp.CallToolRequest, in listIPRotationApprovalsInput) (*mcp.CallToolResult, listIPRotationApprovalsOutput, error) {
	if t.ipRotationPolicy == nil {
		return nil, listIPRotationApprovalsOutput{}, errors.New("ip rotation automation policy is not available")
	}
	filter := store.IPRotationApprovalFilter{ServerID: strings.TrimSpace(in.ServerID)}
	if status := strings.TrimSpace(in.Status); status != "" {
		filter.Status = policy.ApprovalStatus(status)
		// Reject an unknown status instead of letting it match nothing, which
		// would be indistinguishable from "no approvals".
		if !filter.Status.Valid() {
			return nil, listIPRotationApprovalsOutput{}, fmt.Errorf("invalid status %q: want pending, approved, rejected, expired or cancelled", status)
		}
	}
	items, next, err := t.ipRotationPolicy.ListIPRotationApprovals(ctx, filter, in.PageSize, in.PageToken)
	if err != nil {
		return nil, listIPRotationApprovalsOutput{}, mapErr(err)
	}
	now := time.Now().UTC()
	out := listIPRotationApprovalsOutput{NextPageToken: next}
	for _, a := range items {
		out.Approvals = append(out.Approvals, ipRotationApprovalView{
			ID:                a.ID,
			ServerID:          a.ServerID,
			EpisodeID:         a.EpisodeID,
			EventID:           a.EventID,
			PolicyRevision:    a.PolicyRevision,
			ConfigRevision:    a.ConfigRevision,
			ExpectedCurrentIP: a.ExpectedCurrentIP,
			AlertSummary:      a.AlertSummary,
			Status:            string(a.Status),
			Decidable:         a.Decidable(now),
			ExpiresAt:         formatTime(a.ExpiresAt),
			CreatedAt:         formatTime(a.CreatedAt),
			UpdatedAt:         formatTime(a.UpdatedAt),
			DecidedBy:         a.DecidedBy,
			DecidedAt:         formatTimePtr(a.DecidedAt),
			DecisionReason:    a.DecisionReason,
			OperationID:       a.OperationID,
		})
	}
	return nil, out, nil
}

// --- list_ip_rotation_policy_decisions ---

type listIPRotationPolicyDecisionsInput struct {
	ServerID  string `json:"server_id,omitempty" jsonschema:"filter by server id"`
	EpisodeID string `json:"episode_id,omitempty" jsonschema:"filter by alert episode id"`
	pageInput
}

type ipRotationPolicyDecisionView struct {
	ID                string `json:"id"`
	ServerID          string `json:"server_id"`
	EpisodeID         string `json:"episode_id,omitempty"`
	EventID           string `json:"event_id,omitempty"`
	Mode              string `json:"mode"`
	DryRun            bool   `json:"dry_run"`
	Outcome           string `json:"outcome"`
	ReasonCode        string `json:"reason_code,omitempty"`
	PolicyRevision    uint64 `json:"policy_revision"`
	ConfigRevision    uint64 `json:"config_revision,omitempty"`
	ExpectedCurrentIP string `json:"expected_current_ip,omitempty"`
	ApprovalID        string `json:"approval_id,omitempty"`
	OperationID       string `json:"operation_id,omitempty"`
	Summary           string `json:"summary,omitempty"`
	DecidedAt         string `json:"decided_at,omitempty"`
}

type listIPRotationPolicyDecisionsOutput struct {
	Decisions     []ipRotationPolicyDecisionView `json:"decisions"`
	NextPageToken string                         `json:"next_page_token,omitempty"`
}

func (t *tools) listIPRotationPolicyDecisions(ctx context.Context, _ *mcp.CallToolRequest, in listIPRotationPolicyDecisionsInput) (*mcp.CallToolResult, listIPRotationPolicyDecisionsOutput, error) {
	if t.ipRotationPolicy == nil {
		return nil, listIPRotationPolicyDecisionsOutput{}, errors.New("ip rotation automation policy is not available")
	}
	items, next, err := t.ipRotationPolicy.ListIPRotationPolicyDecisions(ctx,
		strings.TrimSpace(in.ServerID), strings.TrimSpace(in.EpisodeID), in.PageSize, in.PageToken)
	if err != nil {
		return nil, listIPRotationPolicyDecisionsOutput{}, mapErr(err)
	}
	out := listIPRotationPolicyDecisionsOutput{NextPageToken: next}
	for _, d := range items {
		out.Decisions = append(out.Decisions, ipRotationPolicyDecisionView{
			ID:                d.ID,
			ServerID:          d.ServerID,
			EpisodeID:         d.EpisodeID,
			EventID:           d.EventID,
			Mode:              string(d.Mode),
			DryRun:            d.DryRun,
			Outcome:           string(d.Outcome),
			ReasonCode:        string(d.ReasonCode),
			PolicyRevision:    d.PolicyRevision,
			ConfigRevision:    d.ConfigRevision,
			ExpectedCurrentIP: d.ExpectedCurrentIP,
			ApprovalID:        d.ApprovalID,
			OperationID:       d.OperationID,
			Summary:           d.Summary,
			DecidedAt:         formatTime(d.DecidedAt),
		})
	}
	return nil, out, nil
}

// --- simulate_ip_rotation_policy ---

type simulateIPRotationPolicyInput struct {
	EventID string `json:"event_id" jsonschema:"the recorded alert event id to preview, for example gaev_<hash>"`
}

type simulateIPRotationPolicyOutput struct {
	Decision ipRotationPolicyDecisionView `json:"decision"`
	// SideEffects is always false and is stated explicitly so a client does not
	// have to infer it from dry_run.
	SideEffects bool `json:"side_effects"`
}

func (t *tools) simulateIPRotationPolicy(ctx context.Context, _ *mcp.CallToolRequest, in simulateIPRotationPolicyInput) (*mcp.CallToolResult, simulateIPRotationPolicyOutput, error) {
	if t.ipRotationPolicyEngine == nil {
		return nil, simulateIPRotationPolicyOutput{}, errors.New("ip rotation automation policy is not available")
	}
	eventID := strings.TrimSpace(in.EventID)
	if eventID == "" {
		return nil, simulateIPRotationPolicyOutput{}, errors.New("event_id is required")
	}
	d, err := t.ipRotationPolicyEngine.DryRun(ctx, eventID)
	if err != nil {
		return nil, simulateIPRotationPolicyOutput{}, mapErr(err)
	}
	return nil, simulateIPRotationPolicyOutput{
		Decision: ipRotationPolicyDecisionView{
			ID:                d.ID,
			ServerID:          d.ServerID,
			EpisodeID:         d.EpisodeID,
			EventID:           d.EventID,
			Mode:              string(d.Mode),
			DryRun:            true,
			Outcome:           string(d.Outcome),
			ReasonCode:        string(d.ReasonCode),
			PolicyRevision:    d.PolicyRevision,
			ConfigRevision:    d.ConfigRevision,
			ExpectedCurrentIP: d.ExpectedCurrentIP,
			ApprovalID:        d.ApprovalID,
			OperationID:       d.OperationID,
			Summary:           d.Summary,
			DecidedAt:         formatTime(d.DecidedAt),
		},
		SideEffects: false,
	}, nil
}
