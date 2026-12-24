package mcpserver

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/iprotation/executor"
	"github.com/orvice/neo-line/internal/store"
)

// registerIPRotationTools adds the IP rotation tools. They share the executor
// with the admin API, so authorization, verification and the single-POST rule
// are identical. The important difference is who authorizes: an MCP token can
// inspect state and run a preflight, but a submit needs a live confirmation that
// names a human. A token cannot confirm on its own behalf.
func registerIPRotationTools(srv *mcp.Server, st store.Store, t *tools) {
	addAuditedTool(srv, &mcp.Tool{
		Name: "get_ip_rotation",
		Description: "Get a server's redacted IP rotation config and recorded public IPv4. " +
			"Never returns the provider endpoint URL, credentials or the verification URL.",
	}, st, t.getIPRotation)

	addAuditedTool(srv, &mcp.Tool{
		Name: "list_ip_rotation_operations",
		Description: "List a server's rotation history, newest first. Records are redacted: no endpoints, " +
			"credentials, request bodies or raw provider responses.",
	}, st, t.listIPRotationOperations)

	addAuditedTool(srv, &mcp.Tool{
		Name: "preflight_ip_rotation",
		Description: "Read-only preflight check for whether a rotation can be submitted now, returning impact_summary, " +
			"expected_previous_ip, target host and verification targets. Never contacts the provider and never issues " +
			"an executable confirmation_id: a human admin must confirm via an authenticated admin session (PreflightIPRotation) " +
			"to obtain a confirmation_id before submit_ip_rotation can execute.",
	}, st, t.preflightIPRotation)

	addAuditedTool(srv, &mcp.Tool{
		Name: "submit_ip_rotation",
		Description: "Submit a confirmed rotation. Requires a live confirmation_id created by an authenticated human admin " +
			"session (source=api), confirmed_by matching that human admin, the expected current IPv4 and a client " +
			"idempotency_key. MCP tokens cannot self-authorize. The request is executed asynchronously by the server; " +
			"HTTP acceptance is not success — poll get_ip_rotation_operation. Never retries the provider request.",
	}, st, t.submitIPRotation)

	addAuditedTool(srv, &mcp.Tool{
		Name:        "get_ip_rotation_operation",
		Description: "Get one rotation operation with its status, per-verification results and redacted summary.",
	}, st, t.getIPRotationOperation)

	addAuditedTool(srv, &mcp.Tool{
		Name: "resolve_ip_rotation_operation",
		Description: "Read-only check-in for an operation whose outcome is unknown. Observes the configured DDNS name " +
			"(or uses observed_ip) and settles the operation, or sets mark_recovery_failed=true to transition an " +
			"unverifiable outcome_unknown operation to recovery_failed (releasing the slot while keeping current IP " +
			"unverified for admin re-confirmation). Never sends another rotation request.",
	}, st, t.resolveIPRotationOperation)
}

type ipRotationServerInput struct {
	ServerID string `json:"server_id" jsonschema:"the server id"`
}

type ipRotationView struct {
	Config    *ipRotationConfigView    `json:"config,omitempty"`
	CurrentIP *ipRotationCurrentIPView `json:"current_ip"`
}

type ipRotationConfigView struct {
	ServerID                    string   `json:"server_id"`
	Enabled                     bool     `json:"enabled"`
	ProviderKind                string   `json:"provider_kind"`
	EndpointConfigured          bool     `json:"endpoint_configured"`
	EndpointHost                string   `json:"endpoint_host,omitempty"`
	CredentialRef               string   `json:"credential_ref,omitempty"`
	TimeoutSeconds              uint32   `json:"timeout_seconds"`
	SuccessStatusCodes          []uint32 `json:"success_status_codes"`
	ResponseIPField             string   `json:"response_ip_field,omitempty"`
	DDNSHostname                string   `json:"ddns_hostname,omitempty"`
	RotationGroup               string   `json:"rotation_group,omitempty"`
	VerifyHTTPSConfigured       bool     `json:"verify_https_configured"`
	VerifyHTTPSHost             string   `json:"verify_https_host,omitempty"`
	VerificationTimeoutSeconds  uint32   `json:"verification_timeout_seconds"`
	VerificationIntervalSeconds uint32   `json:"verification_interval_seconds"`
	Revision                    uint64   `json:"revision"`
}

type ipRotationCurrentIPView struct {
	Address         string `json:"address,omitempty"`
	State           string `json:"state"`
	LastOperationID string `json:"last_operation_id,omitempty"`
	ObservedAt      string `json:"observed_at,omitempty"`
}

type ipRotationOperationView struct {
	ID                 string                       `json:"id"`
	ServerID           string                       `json:"server_id"`
	Status             string                       `json:"status"`
	ExecutionState     string                       `json:"execution_state"`
	PreviousIP         string                       `json:"previous_ip"`
	ResultIP           string                       `json:"result_ip,omitempty"`
	ObservedIP         string                       `json:"observed_ip,omitempty"`
	ProviderHTTPStatus uint32                       `json:"provider_http_status,omitempty"`
	ErrorCode          string                       `json:"error_code,omitempty"`
	Summary            string                       `json:"summary,omitempty"`
	Authorization      ipRotationAuthorizationView  `json:"authorization"`
	Verifications      []ipRotationVerificationView `json:"verifications,omitempty"`
	CreatedAt          string                       `json:"created_at"`
	UpdatedAt          string                       `json:"updated_at"`
	FinishedAt         string                       `json:"finished_at,omitempty"`
}

type ipRotationAuthorizationView struct {
	Actor                      string `json:"actor"`
	AuthorizedBy               string `json:"authorized_by,omitempty"`
	Source                     string `json:"source,omitempty"`
	Reason                     string `json:"reason,omitempty"`
	EndpointHost               string `json:"endpoint_host,omitempty"`
	ServerHost                 string `json:"server_host,omitempty"`
	ExpectedCurrentIP          string `json:"expected_current_ip"`
	ConfigRevision             uint64 `json:"config_revision"`
	DDNSHostname               string `json:"ddns_hostname,omitempty"`
	VerifyHTTPSHost            string `json:"verify_https_host,omitempty"`
	VerificationTimeoutSeconds uint32 `json:"verification_timeout_seconds,omitempty"`
	AuthorizedAt               string `json:"authorized_at"`
}

type ipRotationVerificationView struct {
	Kind          string `json:"kind"`
	State         string `json:"state"`
	Attempts      uint32 `json:"attempts,omitempty"`
	LastCheckedAt string `json:"last_checked_at,omitempty"`
	Detail        string `json:"detail,omitempty"`
}

func (t *tools) getIPRotation(ctx context.Context, _ *mcp.CallToolRequest, in ipRotationServerInput) (*mcp.CallToolResult, ipRotationView, error) {
	out := ipRotationView{}
	cfg, err := t.store.GetIPRotationConfig(ctx, in.ServerID)
	switch {
	case err == nil:
		out.Config = ipRotationConfigViewOf(cfg)
	case store.IsNotFound(err):
		// Not configured is a valid state.
	default:
		return nil, ipRotationView{}, err
	}
	cur, err := t.store.GetIPRotationCurrentIP(ctx, in.ServerID)
	if err != nil {
		return nil, ipRotationView{}, err
	}
	out.CurrentIP = &ipRotationCurrentIPView{
		Address:         cur.Address,
		State:           cur.State,
		LastOperationID: cur.LastOperationID,
		ObservedAt:      formatTime(cur.ObservedAt),
	}
	return nil, out, nil
}

type listIPRotationOperationsInput struct {
	ServerID string `json:"server_id" jsonschema:"the server id"`
	pageInput
}

type listIPRotationOperationsOutput struct {
	Operations    []ipRotationOperationView `json:"operations"`
	NextPageToken string                    `json:"next_page_token,omitempty"`
}

func (t *tools) listIPRotationOperations(ctx context.Context, _ *mcp.CallToolRequest, in listIPRotationOperationsInput) (*mcp.CallToolResult, listIPRotationOperationsOutput, error) {
	ops, next, err := t.store.ListIPRotationOperations(ctx, in.ServerID, in.PageSize, in.PageToken)
	if err != nil {
		return nil, listIPRotationOperationsOutput{}, err
	}
	out := listIPRotationOperationsOutput{NextPageToken: next}
	for _, op := range ops {
		out.Operations = append(out.Operations, ipRotationOperationViewOf(op))
	}
	return nil, out, nil
}

type preflightIPRotationInput struct {
	ServerID string `json:"server_id" jsonschema:"the server id"`
	// ConfirmedBy is optional for read-only MCP preflight inspection; MCP
	// preflight never mints an executable confirmation_id.
	ConfirmedBy string `json:"confirmed_by,omitempty" jsonschema:"optional human admin label for read-only inspection; MCP preflight never issues an execution confirmation_id"`
}

type preflightIPRotationOutput struct {
	Eligible              bool     `json:"eligible"`
	Issues                []string `json:"issues,omitempty"`
	CurrentIP             string   `json:"current_ip,omitempty"`
	ExpectedPreviousIP    string   `json:"expected_previous_ip,omitempty"`
	TargetEndpointHost    string   `json:"target_endpoint_host,omitempty"`
	DDNSHostname          string   `json:"ddns_hostname,omitempty"`
	VerifyHTTPSHost       string   `json:"verify_https_host,omitempty"`
	VerificationTimeout   uint32   `json:"verification_timeout_seconds,omitempty"`
	ImpactSummary         string   `json:"impact_summary,omitempty"`
	ConfirmationID        string   `json:"confirmation_id,omitempty"`
	ConfirmationExpiresAt string   `json:"confirmation_expires_at,omitempty"`
	InFlightOperationID   string   `json:"in_flight_operation_id,omitempty"`
}

func (t *tools) preflightIPRotation(ctx context.Context, _ *mcp.CallToolRequest, in preflightIPRotationInput) (*mcp.CallToolResult, preflightIPRotationOutput, error) {
	if t.ipRotation == nil {
		return nil, preflightIPRotationOutput{}, errors.New("ip rotation is not available")
	}
	pf, err := t.ipRotation.Preflight(ctx, in.ServerID, in.ConfirmedBy, "mcp")
	if err != nil {
		return nil, preflightIPRotationOutput{}, mapErr(err)
	}
	out := preflightIPRotationOutput{
		Eligible:              pf.Eligible,
		CurrentIP:             pf.CurrentIP.Address,
		ExpectedPreviousIP:    pf.ExpectedPreviousIP,
		TargetEndpointHost:    pf.TargetEndpointHost,
		DDNSHostname:          pf.DDNSHostname,
		VerifyHTTPSHost:       pf.VerifyHTTPSHost,
		VerificationTimeout:   pf.VerificationTimeoutSeconds,
		ImpactSummary:         pf.ImpactSummary,
		ConfirmationID:        pf.ConfirmationID,
		ConfirmationExpiresAt: formatTime(pf.ConfirmationExpiresAt),
		InFlightOperationID:   pf.InFlightOperationID,
	}
	for _, issue := range pf.Issues {
		out.Issues = append(out.Issues, string(issue))
	}
	return nil, out, nil
}

type submitIPRotationInput struct {
	ServerID       string `json:"server_id" jsonschema:"the server id"`
	IdempotencyKey string `json:"idempotency_key" jsonschema:"client-chosen key, 8-128 chars of [A-Za-z0-9_-]; a retry with the same key returns the original operation"`
	ExpectedIP     string `json:"expected_current_ip" jsonschema:"the current public IPv4 the preflight reported"`
	Reason         string `json:"reason,omitempty" jsonschema:"optional reason, at most 200 characters"`
	ConfirmationID string `json:"confirmation_id" jsonschema:"the confirmation_id from a preflight confirmed by the same human"`
	// ConfirmedBy names the human who authorized the preflight. It must match
	// the confirmation, so a token cannot invent an authorizer.
	ConfirmedBy string `json:"confirmed_by" jsonschema:"email of the human admin who confirmed the preflight; required"`
}

type submitIPRotationOutput struct {
	Operation ipRotationOperationView `json:"operation"`
	Replayed  bool                    `json:"replayed"`
}

func (t *tools) submitIPRotation(ctx context.Context, _ *mcp.CallToolRequest, in submitIPRotationInput) (*mcp.CallToolResult, submitIPRotationOutput, error) {
	if t.ipRotation == nil {
		return nil, submitIPRotationOutput{}, errors.New("ip rotation is not available")
	}
	if strings.TrimSpace(in.ConfirmedBy) == "" {
		return nil, submitIPRotationOutput{}, errors.New("confirmed_by is required: an MCP token cannot authorize a rotation on its own")
	}
	actor := "mcp:" + contextString(ctx, mcpContextTokenPrefixKey)
	if strings.TrimSpace(contextString(ctx, mcpContextTokenPrefixKey)) == "" {
		actor = "mcp"
	}
	op, replayed, err := t.ipRotation.Submit(ctx, executor.SubmitRequest{
		ServerID:       in.ServerID,
		IdempotencyKey: in.IdempotencyKey,
		ExpectedIP:     in.ExpectedIP,
		Reason:         in.Reason,
		ConfirmationID: in.ConfirmationID,
		Actor:          actor,
		AuthorizedBy:   in.ConfirmedBy,
		Source:         "mcp",
	})
	if err != nil {
		return nil, submitIPRotationOutput{}, mapErr(err)
	}
	return nil, submitIPRotationOutput{Operation: ipRotationOperationViewOf(op), Replayed: replayed}, nil
}

type ipRotationOperationInput struct {
	ServerID    string `json:"server_id" jsonschema:"the server id"`
	OperationID string `json:"operation_id" jsonschema:"the operation id"`
}

type ipRotationOperationOutput struct {
	Operation ipRotationOperationView `json:"operation"`
}

func (t *tools) getIPRotationOperation(ctx context.Context, _ *mcp.CallToolRequest, in ipRotationOperationInput) (*mcp.CallToolResult, ipRotationOperationOutput, error) {
	op, err := t.store.GetIPRotationOperation(ctx, in.ServerID, in.OperationID)
	if err != nil {
		return nil, ipRotationOperationOutput{}, mapErr(err)
	}
	return nil, ipRotationOperationOutput{Operation: ipRotationOperationViewOf(op)}, nil
}

type resolveIPRotationInput struct {
	ServerID           string `json:"server_id" jsonschema:"the server id"`
	OperationID        string `json:"operation_id" jsonschema:"the operation id"`
	ObservedIP         string `json:"observed_ip,omitempty" jsonschema:"the public IPv4 the caller observed, if known; empty observes the configured DDNS name"`
	Confirm            bool   `json:"confirm_observed_ip,omitempty" jsonschema:"set when observed_ip is authoritative"`
	MarkRecoveryFailed bool   `json:"mark_recovery_failed,omitempty" jsonschema:"mark an outcome_unknown operation as recovery_failed to release the slot while keeping current IP unverified; mutually exclusive with observed_ip"`
}

type resolveIPRotationOutput struct {
	Operation ipRotationOperationView `json:"operation"`
	Resolved  bool                    `json:"resolved"`
}

func (t *tools) resolveIPRotationOperation(ctx context.Context, _ *mcp.CallToolRequest, in resolveIPRotationInput) (*mcp.CallToolResult, resolveIPRotationOutput, error) {
	if t.ipRotation == nil {
		return nil, resolveIPRotationOutput{}, errors.New("ip rotation is not available")
	}
	if in.MarkRecoveryFailed {
		if strings.TrimSpace(in.ObservedIP) != "" {
			return nil, resolveIPRotationOutput{}, errors.New("observed_ip and mark_recovery_failed are mutually exclusive")
		}
		op, err := t.ipRotation.GiveUpUnknown(ctx, in.ServerID, in.OperationID)
		if err != nil {
			switch {
			case errors.Is(err, executor.ErrDispatchInFlight):
				return nil, resolveIPRotationOutput{}, errors.New("a provider request may still be in flight for this operation; wait for its lease to expire")
			case errors.Is(err, executor.ErrNotExecutable):
				return nil, resolveIPRotationOutput{}, errors.New("operation is not eligible to be marked as recovery_failed")
			}
			return nil, resolveIPRotationOutput{}, mapErr(err)
		}
		return nil, resolveIPRotationOutput{Operation: ipRotationOperationViewOf(op), Resolved: true}, nil
	}
	op, resolved, err := t.ipRotation.ResolveOutcome(ctx, in.ServerID, in.OperationID, in.ObservedIP, in.Confirm)
	if err != nil {
		switch {
		case errors.Is(err, executor.ErrDispatchInFlight):
			return nil, resolveIPRotationOutput{}, errors.New("a provider request may still be in flight for this operation; wait for its lease to expire")
		case errors.Is(err, executor.ErrNotDispatched):
			return nil, resolveIPRotationOutput{}, errors.New("this operation never sent its provider request, so the address cannot have changed; report observed_ip equal to previous_ip")
		}
		return nil, resolveIPRotationOutput{}, mapErr(err)
	}
	return nil, resolveIPRotationOutput{Operation: ipRotationOperationViewOf(op), Resolved: resolved}, nil
}

func ipRotationConfigViewOf(cfg store.IPRotationConfig) *ipRotationConfigView {
	return &ipRotationConfigView{
		ServerID:                    cfg.ServerID,
		Enabled:                     cfg.Enabled,
		ProviderKind:                cfg.ProviderKind,
		EndpointConfigured:          cfg.EndpointConfigured(),
		EndpointHost:                cfg.EndpointHost,
		CredentialRef:               cfg.CredentialRef,
		TimeoutSeconds:              cfg.TimeoutSeconds,
		SuccessStatusCodes:          cfg.SuccessStatusCodes,
		ResponseIPField:             cfg.ResponseIPField,
		DDNSHostname:                cfg.DDNSHostname,
		RotationGroup:               cfg.RotationGroup,
		VerifyHTTPSConfigured:       cfg.VerifyHTTPSConfigured(),
		VerifyHTTPSHost:             cfg.VerifyHTTPSHost,
		VerificationTimeoutSeconds:  cfg.VerificationTimeoutSeconds,
		VerificationIntervalSeconds: cfg.VerificationIntervalSeconds,
		Revision:                    cfg.Revision,
	}
}

func ipRotationOperationViewOf(op store.IPRotationOperation) ipRotationOperationView {
	out := ipRotationOperationView{
		ID:                 op.ID,
		ServerID:           op.ServerID,
		Status:             op.Status,
		ExecutionState:     op.ExecutionState,
		PreviousIP:         op.PreviousIP,
		ResultIP:           op.ResultIP,
		ObservedIP:         op.ObservedIP,
		ProviderHTTPStatus: op.ProviderHTTPStatus,
		ErrorCode:          op.ErrorCode,
		Summary:            op.Summary,
		Authorization: ipRotationAuthorizationView{
			Actor:                      op.Authorization.Actor,
			AuthorizedBy:               op.Authorization.AuthorizedBy,
			Source:                     op.Authorization.Source,
			Reason:                     op.Authorization.Reason,
			EndpointHost:               op.Authorization.EndpointHost,
			ServerHost:                 op.Authorization.ServerHost,
			ExpectedCurrentIP:          op.Authorization.ExpectedCurrentIP,
			ConfigRevision:             op.Authorization.ConfigRevision,
			DDNSHostname:               op.Authorization.DDNSHostname,
			VerifyHTTPSHost:            op.Authorization.VerifyHTTPSHost,
			VerificationTimeoutSeconds: op.Authorization.VerificationTimeoutSeconds,
			AuthorizedAt:               formatTime(op.Authorization.AuthorizedAt),
		},
		CreatedAt:  formatTime(op.CreatedAt),
		UpdatedAt:  formatTime(op.UpdatedAt),
		FinishedAt: formatTimePtr(op.FinishedAt),
	}
	for _, v := range op.Verifications {
		out.Verifications = append(out.Verifications, ipRotationVerificationView{
			Kind:          v.Kind,
			State:         v.State,
			Attempts:      v.Attempts,
			LastCheckedAt: formatTime(v.LastCheckedAt),
			Detail:        v.Detail,
		})
	}
	return out
}

func formatTimePtr(t *time.Time) string {
	if t == nil {
		return ""
	}
	return formatTime(*t)
}
