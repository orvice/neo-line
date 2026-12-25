package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/store"
)

// Preflight is the redacted, confirmable summary of what a rotation will do.
type Preflight struct {
	Eligible                   bool
	Issues                     []iprotation.PreflightIssue
	CurrentIP                  store.IPRotationCurrentIP
	Config                     store.IPRotationConfig
	InFlightOperationID        string
	CheckedAt                  time.Time
	ConfirmationID             string
	ConfirmationExpiresAt      time.Time
	ExpectedPreviousIP         string
	TargetEndpointHost         string
	DDNSHostname               string
	VerifyHTTPSHost            string
	VerificationTimeoutSeconds uint32
	ImpactSummary              string
}

// Preflight checks eligibility from stored state only. It never contacts the
// provider and never creates an operation.
//
// When source is "api" (an authenticated human admin session) and the Server is
// eligible, Preflight creates a short-lived single-use confirmation token that
// a submit must present. When source is "mcp", Preflight is strictly read-only
// and never issues an executable confirmation token: an MCP token cannot
// self-authorize a rotation and must present a confirmation created by an
// authenticated human admin session.
func (s *Service) Preflight(ctx context.Context, serverID, confirmedBy, source string) (Preflight, error) {
	serverID = strings.TrimSpace(serverID)
	confirmedBy = strings.TrimSpace(confirmedBy)
	if serverID == "" {
		return Preflight{}, errors.New("server_id is required")
	}
	if source != "api" && source != "mcp" {
		return Preflight{}, errors.New("source must be api or mcp")
	}
	if source == "api" && confirmedBy == "" {
		return Preflight{}, errors.New("confirmed_by is required")
	}
	now := s.now()
	out := Preflight{CheckedAt: now, CurrentIP: store.IPRotationCurrentIP{ServerID: serverID, State: string(iprotation.IPStateUnset)}}

	server, err := s.store.GetServer(ctx, serverID)
	if err != nil {
		return Preflight{}, err
	}
	if !server.Enabled {
		out.Issues = append(out.Issues, iprotation.PreflightServerDisabled)
	}

	cfg, err := s.store.GetIPRotationConfig(ctx, serverID)
	switch {
	case errors.Is(err, errNotFoundSentinel):
		out.Issues = append(out.Issues, iprotation.PreflightConfigMissing)
	case err != nil:
		return Preflight{}, err
	default:
		out.Config = cfg
		if !cfg.Enabled {
			out.Issues = append(out.Issues, iprotation.PreflightConfigDisabled)
		}
		if !cfg.EndpointConfigured() {
			out.Issues = append(out.Issues, iprotation.PreflightConfigIncomplete)
		} else if err := s.ValidateEndpoint(cfg.EndpointURL); err != nil {
			out.Issues = append(out.Issues, iprotation.PreflightConfigIncomplete)
		} else if cfg.VerifyHTTPSURL != "" {
			if err := s.ValidateVerificationURL(cfg.VerifyHTTPSURL); err != nil {
				out.Issues = append(out.Issues, iprotation.PreflightConfigIncomplete)
			}
		}
		if cfg.CredentialRef != "" && s.creds != nil {
			if cerr := s.creds(ctx, cfg.CredentialRef); cerr != nil {
				out.Issues = append(out.Issues, iprotation.PreflightCredentialUnavailable)
			}
		}
	}

	cur, err := s.store.GetIPRotationCurrentIP(ctx, serverID)
	if err != nil {
		return Preflight{}, err
	}
	out.CurrentIP = cur
	switch iprotation.IPState(cur.State) {
	case iprotation.IPStateConfirmed:
		out.ExpectedPreviousIP = cur.Address
	case iprotation.IPStateUnset:
		out.Issues = append(out.Issues, iprotation.PreflightCurrentIPUnset)
	default:
		out.Issues = append(out.Issues, iprotation.PreflightCurrentIPUnverified)
	}

	// In-flight detection is per rotation slot. The config's group is the
	// authority, so an operation started before a rotation_group was added (and
	// therefore recorded server:<id>) is still found: the peer's slot and the
	// legacy server slot are both checked.
	slot := cfg.SlotKey()
	if slot == "" {
		slot = "server:" + serverID
	}
	for _, key := range []string{slot, "server:" + serverID} {
		op, ferr := s.store.FindIPRotationInFlightForSlot(ctx, key)
		switch {
		case ferr == nil:
			out.InFlightOperationID = op.ID
			out.Issues = append(out.Issues, iprotation.PreflightOperationInFlight)
		case isNotFound(ferr):
			continue
		default:
			return Preflight{}, ferr
		}
		if out.InFlightOperationID != "" {
			break
		}
	}

	out.TargetEndpointHost = cfg.EndpointHost
	out.DDNSHostname = cfg.DDNSHostname
	out.VerifyHTTPSHost = cfg.VerifyHTTPSHost
	out.VerificationTimeoutSeconds = cfg.VerificationTimeoutSeconds
	if out.VerificationTimeoutSeconds == 0 {
		out.VerificationTimeoutSeconds = iprotation.DefaultVerificationTimeoutSeconds
	}
	out.ImpactSummary = impactSummary(out)
	out.Eligible = len(out.Issues) == 0
	if !out.Eligible || source != "api" {
		return out, nil
	}

	confirmation, err := s.store.CreateIPRotationConfirmation(ctx, store.IPRotationConfirmation{
		ServerID:                   serverID,
		ExpectedIP:                 cur.Address,
		ConfigRevision:             cfg.Revision,
		SlotKey:                    slot,
		ConfirmedBy:                confirmedBy,
		Source:                     source,
		DDNSHostname:               cfg.DDNSHostname,
		VerifyHTTPSHost:            cfg.VerifyHTTPSHost,
		VerificationTimeoutSeconds: out.VerificationTimeoutSeconds,
		CreatedAt:                  now,
		ExpiresAt:                  now.Add(s.cfg.ConfirmationTTL),
	})
	if err != nil {
		return Preflight{}, err
	}
	out.ConfirmationID = confirmation.ID
	out.ConfirmationExpiresAt = confirmation.ExpiresAt
	return out, nil
}

// SubmitRequest carries one confirmed rotation submission.
type SubmitRequest struct {
	ServerID       string
	IdempotencyKey string
	ExpectedIP     string
	Reason         string
	// ConfirmationID must come from a live preflight by the same human.
	ConfirmationID string
	// Actor is the credential identity submitting ("admin@example.com" or an MCP
	// token label). AuthorizedBy is the human who confirmed; for an API submit
	// they are the same.
	Actor        string
	AuthorizedBy string
	Source       string
}

// Submit records a confirmed rotation. It refuses to create an operation when
// the confirmation is missing, expired, already used, or does not match the
// Server, address and config revision. It does not send the POST; the executor
// loop does, after re-checking the same preconditions.
func (s *Service) Submit(ctx context.Context, req SubmitRequest) (store.IPRotationOperation, bool, error) {
	if strings.TrimSpace(req.ServerID) == "" {
		return store.IPRotationOperation{}, false, errors.New("server_id is required")
	}
	if strings.TrimSpace(req.ConfirmationID) == "" {
		return store.IPRotationOperation{}, false, errConfirmationRequired
	}
	if req.Source == "" {
		req.Source = "api"
	}
	if req.Source != "api" && req.Source != "mcp" {
		return store.IPRotationOperation{}, false, errors.New("source must be api or mcp")
	}
	if req.AuthorizedBy == "" {
		if req.Source == "mcp" {
			return store.IPRotationOperation{}, false, errConfirmationRequired
		}
		req.AuthorizedBy = req.Actor
	}
	req.AuthorizedBy = strings.TrimSpace(req.AuthorizedBy)
	if req.AuthorizedBy == "" {
		return store.IPRotationOperation{}, false, errConfirmationRequired
	}
	expected, err := iprotation.CanonicalIPv4(req.ExpectedIP)
	if err != nil {
		return store.IPRotationOperation{}, false, err
	}
	now := s.now()

	// Idempotency is checked before the confirmation is consumed, so a replay
	// with the same key returns the original operation instead of failing on a
	// spent confirmation.
	if existing, replayed, err := s.findReplay(ctx, req, expected); err != nil {
		return store.IPRotationOperation{}, false, err
	} else if replayed {
		return existing, true, nil
	}

	cfg, err := s.store.GetIPRotationConfig(ctx, req.ServerID)
	if err != nil {
		return store.IPRotationOperation{}, false, err
	}
	server, err := s.store.GetServer(ctx, req.ServerID)
	if err != nil {
		return store.IPRotationOperation{}, false, err
	}
	confirmation, err := s.store.ConsumeIPRotationConfirmation(ctx, req.ConfirmationID, req.ServerID, expected, cfg.Revision, req.AuthorizedBy, now)
	if err != nil {
		return store.IPRotationOperation{}, false, err
	}

	expiresAt := confirmation.ExpiresAt
	op := store.IPRotationOperation{
		ServerID:       req.ServerID,
		IdempotencyKey: strings.TrimSpace(req.IdempotencyKey),
		SlotKey:        cfg.SlotKey(),
		Authorization: store.IPRotationAuthorization{
			Actor:                      strings.TrimSpace(req.Actor),
			AuthorizedBy:               strings.TrimSpace(req.AuthorizedBy),
			Source:                     req.Source,
			ConfirmationID:             confirmation.ID,
			ConfirmationExpiresAt:      &expiresAt,
			Trigger:                    string(iprotation.TriggerManual),
			Reason:                     req.Reason,
			ProviderKind:               cfg.ProviderKind,
			ConfigRevision:             cfg.Revision,
			EndpointHost:               cfg.EndpointHost,
			ServerHost:                 server.Host,
			ExpectedCurrentIP:          expected,
			DDNSHostname:               confirmation.DDNSHostname,
			VerifyHTTPSHost:            confirmation.VerifyHTTPSHost,
			VerificationTimeoutSeconds: confirmation.VerificationTimeoutSeconds,
		},
	}
	created, replayed, err := s.store.CreateIPRotationOperation(ctx, op)
	if err != nil {
		// The confirmation was consumed for an operation that never existed, so
		// release it to let the operator retry with the same approval.
		_ = s.store.ReleaseIPRotationConfirmation(ctx, confirmation.ID)
		return store.IPRotationOperation{}, false, err
	}
	if replayed {
		// A concurrent submit with the same key won; the confirmation we consumed
		// belongs to a duplicate, so put it back only if it was ours.
		if created.ID != "" && created.Authorization.ConfirmationID != confirmation.ID {
			_ = s.store.ReleaseIPRotationConfirmation(ctx, confirmation.ID)
		}
		return created, true, nil
	}
	s.log.Info("ip rotation operation recorded",
		"server_id", created.ServerID, "operation_id", created.ID,
		"actor", created.Authorization.Actor, "authorized_by", created.Authorization.AuthorizedBy)
	return created, false, nil
}

// findReplay returns the existing operation for an idempotency key, so a retried
// submit is answered without touching the confirmation.
func (s *Service) findReplay(ctx context.Context, req SubmitRequest, expected string) (store.IPRotationOperation, bool, error) {
	key := strings.TrimSpace(req.IdempotencyKey)
	if key == "" {
		return store.IPRotationOperation{}, false, nil
	}
	if err := iprotation.ValidateIdempotencyKey(key); err != nil {
		return store.IPRotationOperation{}, false, err
	}
	hash := iprotation.RequestHash(req.ServerID, expected, iprotation.SanitizeReason(req.Reason))
	op, err := s.store.FindIPRotationOperationByIdempotencyKey(ctx, req.ServerID, key)
	if err != nil {
		if isNotFound(err) {
			return store.IPRotationOperation{}, false, nil
		}
		return store.IPRotationOperation{}, false, err
	}
	if op.RequestHash != hash {
		return store.IPRotationOperation{}, false, store.ErrIPRotationIdempotencyConflict
	}
	return op, true, nil
}

func impactSummary(p Preflight) string {
	var b strings.Builder
	fmt.Fprintf(&b, "将向 %s 发送一次换 IP 请求，当前地址 %s。", p.TargetEndpointHost, p.ExpectedPreviousIP)
	b.WriteString("该服务器的公网 IPv4 会改变，现有连接会中断。")
	if p.DDNSHostname != "" {
		fmt.Fprintf(&b, "DDNS %s 需要在验证窗口内收敛到新地址。", p.DDNSHostname)
	}
	if p.VerifyHTTPSHost != "" {
		fmt.Fprintf(&b, "业务 HTTPS %s 需要通过 TLS 校验。", p.VerifyHTTPSHost)
	}
	fmt.Fprintf(&b, "验证窗口 %d 秒；只有地址变化且全部验证通过才会报告成功。", p.VerificationTimeoutSeconds)
	return b.String()
}

var (
	errNotFoundSentinel     = store.ErrIPRotationConfigNotFound
	errConfirmationRequired = errors.New("a live preflight confirmation is required to submit a rotation")
)

func isNotFound(err error) bool {
	return err != nil && (errors.Is(err, store.ErrIPRotationConfigNotFound) || store.IsNotFound(err))
}
