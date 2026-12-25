package executor

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/orvice/neo-line/internal/iprotation"
	"github.com/orvice/neo-line/internal/iprotation/httppost"
	"github.com/orvice/neo-line/internal/store"
)

// Store is the persistence port the executor needs. MongoStore satisfies it.
type Store interface {
	GetServer(ctx context.Context, id string) (store.Server, error)
	GetIPRotationConfig(ctx context.Context, serverID string) (store.IPRotationConfig, error)
	GetIPRotationCurrentIP(ctx context.Context, serverID string) (store.IPRotationCurrentIP, error)
	GetIPRotationOperation(ctx context.Context, serverID, id string) (store.IPRotationOperation, error)
	FindInFlightIPRotationOperation(ctx context.Context, serverID string) (store.IPRotationOperation, error)
	FindIPRotationInFlightForSlot(ctx context.Context, slotKey string) (store.IPRotationOperation, error)
	FindIPRotationOperationByIdempotencyKey(ctx context.Context, serverID, key string) (store.IPRotationOperation, error)
	CreateIPRotationOperation(ctx context.Context, op store.IPRotationOperation) (store.IPRotationOperation, bool, error)
	CompleteIPRotationOperation(ctx context.Context, c store.IPRotationCompletion) (store.IPRotationOperation, error)
	ClaimIPRotationDispatch(ctx context.Context, opID string, now time.Time, lease time.Duration) (store.IPRotationOperation, error)
	MarkIPRotationVerifying(ctx context.Context, opID string, httpStatus uint32, observedIP string, deadline, next time.Time, verifications []store.IPRotationVerification, now time.Time) (store.IPRotationOperation, error)
	RecordIPRotationVerifications(ctx context.Context, opID string, verifications []store.IPRotationVerification, observedIP string, next *time.Time, now time.Time) (store.IPRotationOperation, error)
	ListIPRotationDispatchCandidates(ctx context.Context, now time.Time, limit int64) ([]store.IPRotationDispatchCandidate, error)
	ListIPRotationVerificationCandidates(ctx context.Context, now time.Time, limit int64) ([]store.IPRotationDispatchCandidate, error)
	ListIPRotationUnresolvedOperations(ctx context.Context, now time.Time, lease time.Duration, limit int64) ([]store.IPRotationOperation, error)
	CreateIPRotationConfirmation(ctx context.Context, c store.IPRotationConfirmation) (store.IPRotationConfirmation, error)
	GetIPRotationConfirmation(ctx context.Context, id string) (store.IPRotationConfirmation, error)
	ConsumeIPRotationConfirmation(ctx context.Context, id, serverID, expectedIP string, revision uint64, confirmedBy string, now time.Time) (store.IPRotationConfirmation, error)
	ReleaseIPRotationConfirmation(ctx context.Context, id string) error
}

// ProviderFactory builds a Provider for one Server from its stored config, and
// resolves the credential reference it depends on.
type ProviderFactory interface {
	ProviderFor(ctx context.Context, serverID string, wantRevision uint64) (iprotation.Provider, error)
}

// CredentialResolver proves a credential reference is resolvable before an
// operator confirms, so a rotation is not confirmed with a reference that would
// fail at execution time. It returns only an error: the executor never needs the
// secret value itself, which keeps it from ever holding one.
type CredentialResolver func(ctx context.Context, ref string) error

// Config describes executor behaviour. All fields are optional.
type Config struct {
	// ConfirmationTTL bounds how long a preflight confirmation stays usable.
	// Default 2 minutes.
	ConfirmationTTL time.Duration
	// DispatchLease bounds how long a DISPATCHING marker is trusted before a
	// takeover concludes the sender died. Default 2 minutes.
	DispatchLease time.Duration
	// PollInterval is how often the background loop runs. Default 5s.
	PollInterval time.Duration
	// BatchSize caps operations handled per pass. Default 20.
	BatchSize int64
	// Clock is overridable in tests; nil uses time.Now.
	Clock func() time.Time
	// AllowInsecureHTTP permits http:// provider endpoints. Local simulators
	// only; production must keep it false.
	AllowInsecureHTTP bool
	// AllowPrivateDestinations permits loopback/private provider and
	// verification destinations. Local simulators only.
	AllowPrivateDestinations bool
}

// Service executes and verifies rotations and owns the preflight/submit
// orchestration.
type Service struct {
	store     Store
	providers ProviderFactory
	observer  Observer
	creds     CredentialResolver
	log       *slog.Logger
	cfg       Config

	// dispatchMu serialises the local worker so one replica never runs two
	// passes concurrently. Cross-replica safety comes from the store's
	// compare-and-set, not from this mutex.
	dispatchMu sync.Mutex

	// automationGuard re-checks the policy preconditions of an automated
	// operation immediately before its POST. Nil for a purely manual deployment,
	// in which case automated operations are refused at dispatch rather than
	// sent unguarded.
	automationGuard AutomationGuard
}

// New builds a Service.
func New(st Store, providers ProviderFactory, observer Observer, creds CredentialResolver, logger *slog.Logger, cfg Config, opts ...ServiceOption) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.ConfirmationTTL <= 0 {
		cfg.ConfirmationTTL = 2 * time.Minute
	}
	if cfg.DispatchLease <= 0 {
		cfg.DispatchLease = store.DefaultIPRotationDispatchLease
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 5 * time.Second
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 20
	}
	if cfg.Clock == nil {
		cfg.Clock = func() time.Time { return time.Now().UTC() }
	}
	s := &Service{store: st, providers: providers, observer: observer, creds: creds, log: logger, cfg: cfg}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (s *Service) now() time.Time { return s.cfg.Clock().UTC() }

// ValidateEndpoint checks whether raw satisfies the active endpoint transport
// policy (https-only and public destinations unless simulator switches are set).
func (s *Service) ValidateEndpoint(raw string) error {
	_, err := iprotation.ValidateEndpointPolicy(raw, s.cfg.AllowInsecureHTTP, s.cfg.AllowPrivateDestinations)
	return err
}

// ValidateVerificationURL checks whether raw satisfies the active verification
// URL policy (https-only and public destinations unless AllowPrivateDestinations
// is set).
func (s *Service) ValidateVerificationURL(raw string) error {
	_, err := iprotation.ValidateVerificationURLPolicy(raw, s.cfg.AllowPrivateDestinations)
	return err
}

// Run drives the background loop until ctx is cancelled. Each pass dispatches
// due operations, advances verification and resolves abandoned dispatch
// markers. Passes are independent, so a failure in one is logged and the next
// pass retries.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()
	s.log.Info("ip rotation executor started", "poll_interval", s.cfg.PollInterval.String())
	for {
		select {
		case <-ctx.Done():
			s.log.Info("ip rotation executor stopped")
			return
		case <-ticker.C:
			s.RunOnce(ctx)
		}
	}
}

// RunOnce performs one pass. It is exported so tests can drive the executor
// deterministically.
func (s *Service) RunOnce(ctx context.Context) {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()

	if err := s.dispatchPass(ctx); err != nil {
		s.log.Error("ip rotation dispatch pass failed", "error", err)
	}
	if err := s.verificationPass(ctx); err != nil {
		s.log.Error("ip rotation verification pass failed", "error", err)
	}
	if err := s.unresolvedPass(ctx); err != nil {
		s.log.Error("ip rotation unresolved pass failed", "error", err)
	}
}

// ErrNotExecutable is returned when an operation cannot be dispatched now.
var ErrNotExecutable = errors.New("ip rotation operation is not executable")

// ErrDispatchInFlight is returned when a manual action would race the one
// allowed POST. The operation's dispatch marker is still within its lease, so
// another process may be inside provider.Submit right now; settling the
// operation would release its slot while that POST is still in flight.
var ErrDispatchInFlight = errors.New("a provider request may still be in flight for this operation; wait for its lease to expire")

// ErrNotDispatched is returned when an operation never sent its POST, so it
// cannot have changed the address. Reporting a change would be a false success.
var ErrNotDispatched = errors.New("this operation never sent its provider request, so the address cannot have changed")

// dispatchMayBeInFlight reports whether a POST for op could still be running.
func (s *Service) dispatchMayBeInFlight(op store.IPRotationOperation, now time.Time) bool {
	if iprotation.ExecutionState(op.ExecutionState) != iprotation.ExecutionDispatching {
		return false
	}
	if op.DispatchedAt == nil {
		// A dispatching marker without a timestamp is treated as live: the safe
		// direction is to refuse, not to race.
		return true
	}
	return now.Sub(*op.DispatchedAt) < s.cfg.DispatchLease
}

func (s *Service) dispatchPass(ctx context.Context) error {
	candidates, err := s.store.ListIPRotationDispatchCandidates(ctx, s.now(), s.cfg.BatchSize)
	if err != nil {
		return err
	}
	for _, c := range candidates {
		if err := s.execute(ctx, c); err != nil && !errors.Is(err, ErrNotExecutable) {
			s.log.Error("ip rotation dispatch failed",
				"server_id", c.Operation.ServerID, "operation_id", c.Operation.ID, "error", err)
		}
	}
	return nil
}

// execute sends the one POST for an operation, after re-checking every
// precondition. It returns ErrNotExecutable when the operation must not be sent
// now (another replica won the claim, or the config/IP changed).
func (s *Service) execute(ctx context.Context, c store.IPRotationDispatchCandidate) error {
	op := c.Operation
	cfg := c.Config
	now := s.now()

	// Preconditions are re-checked here, immediately before the POST: expiry,
	// config change, address change and an unreadable state all refuse.
	// ExpectedExecutionState guards against terminating an operation that
	// another replica already claimed into DISPATCHING.
	if reason, code := s.preconditionFailure(ctx, op, cfg, now); reason != "" {
		_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID:            op.ID,
			ServerID:               op.ServerID,
			To:                     iprotation.StatusFailed,
			ExpectedExecutionState: iprotation.ExecutionPendingDispatch,
			ErrorCode:              code,
			Summary:                reason,
			Now:                    now,
			Verifications:          s.allSkipped(op, "not dispatched"),
		})
		if errors.Is(err, store.ErrIPRotationTransition) {
			return ErrNotExecutable
		}
		return err
	}

	// An automated operation carries authorization that can be withdrawn between
	// the decision and this moment: the policy may be paused, the explicit
	// auto-authorization revoked, the alert resolved. Re-check it here, still
	// before the dispatch marker is claimed, so a refusal never consumes the
	// at-most-once slot and never reaches the provider.
	if iprotation.Trigger(op.Authorization.Trigger).IsAutomated() {
		if reason, code, err := s.automationPreconditionFailure(ctx, op, now); err != nil {
			return err
		} else if reason != "" {
			_, cerr := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
				OperationID:            op.ID,
				ServerID:               op.ServerID,
				To:                     iprotation.StatusFailed,
				ExpectedExecutionState: iprotation.ExecutionPendingDispatch,
				ErrorCode:              code,
				Summary:                reason,
				Now:                    now,
				Verifications:          s.allSkipped(op, "not dispatched"),
			})
			if errors.Is(cerr, store.ErrIPRotationTransition) {
				return ErrNotExecutable
			}
			if cerr != nil {
				return cerr
			}
			s.log.Warn("automated ip rotation blocked before dispatch",
				"server_id", op.ServerID, "operation_id", op.ID,
				"trigger", op.Authorization.Trigger)
			return nil
		}
	}

	// Claim the dispatch marker. This is the at-most-once gate: exactly one
	// caller moves PENDING_DISPATCH to DISPATCHING.
	if _, err := s.store.ClaimIPRotationDispatch(ctx, op.ID, now, s.cfg.DispatchLease); err != nil {
		if errors.Is(err, store.ErrIPRotationDispatchConflict) {
			return ErrNotExecutable
		}
		return err
	}

	provider, err := s.providers.ProviderFor(ctx, op.ServerID, op.Authorization.ConfigRevision)
	if err != nil {
		// Nothing was sent: the provider could not be constructed. This is a
		// definite failure, and the address is unchanged.
		code, summary := classifyProviderBuildError(err)
		_, cerr := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID:            op.ID,
			ServerID:               op.ServerID,
			To:                     iprotation.StatusFailed,
			ExpectedExecutionState: iprotation.ExecutionDispatching,
			ErrorCode:              code,
			Summary:                summary,
			Verifications:          s.allSkipped(op, "not dispatched"),
			Now:                    s.now(),
		})
		if cerr != nil {
			return cerr
		}
		s.log.Warn("ip rotation provider unavailable",
			"server_id", op.ServerID, "operation_id", op.ID, "error_code", string(code), "error", err.Error())
		return nil
	}

	previous, perr := iprotation.ParsePublicIPv4(op.PreviousIP)
	if perr != nil {
		return perr
	}
	result, err := provider.Submit(ctx, iprotation.SubmitRequest{
		OperationID:    op.ID,
		ServerID:       op.ServerID,
		IdempotencyKey: op.IdempotencyKey,
		PreviousIP:     previous,
	})
	if err != nil {
		// A programming/configuration fault: the POST may or may not have been
		// built. Never resend; record the uncertainty and do NOT claim provider
		// acceptance passed.
		return s.completeProviderCallError(ctx, op, "provider call failed unexpectedly; result unknown")
	}
	s.log.Info("ip rotation provider answered",
		"server_id", op.ServerID, "operation_id", op.ID,
		"outcome", string(result.Outcome), "http_status", result.HTTPStatus)

	switch result.Outcome {
	case iprotation.OutcomeUnchanged:
		if result.ErrorCode == iprotation.ErrCodeIPNotChanged {
			_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
				OperationID:            op.ID,
				ServerID:               op.ServerID,
				To:                     iprotation.StatusUnchanged,
				ExpectedExecutionState: iprotation.ExecutionDispatching,
				ProviderHTTPStatus:     result.HTTPStatus,
				ErrorCode:              result.ErrorCode,
				Summary:                result.Summary,
				Verifications:          s.verificationsFor(op, cfg, result),
				Now:                    s.now(),
			})
			return err
		}
		// The request was definitely not applied (rejected, unreachable, or a
		// TLS failure before the request was sent).
		_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID:            op.ID,
			ServerID:               op.ServerID,
			To:                     iprotation.StatusFailed,
			ExpectedExecutionState: iprotation.ExecutionDispatching,
			ProviderHTTPStatus:     result.HTTPStatus,
			ErrorCode:              result.ErrorCode,
			Summary:                result.Summary,
			Verifications:          s.verificationsFor(op, cfg, result),
			Now:                    s.now(),
		})
		return err

	case iprotation.OutcomeUnknown:
		// A configured 2xx without response_ip_field means the provider
		// accepted the request without reporting the new address. When an
		// observable target (DDNS) is configured, enter post-change
		// verification so read-only observation retries across the verification
		// window instead of stalling immediately in outcome_unknown.
		if isConfiguredSuccessCode(cfg, result.HTTPStatus) &&
			cfg.ResponseIPField == "" &&
			result.ErrorCode == iprotation.ErrCodeResultUnverifiable &&
			op.Authorization.DDNSHostname != "" &&
			s.observer != nil {
			return s.startVerificationWithoutIP(ctx, op, result)
		}
		return s.completeUnknownWithStatus(ctx, op, cfg, result)

	case iprotation.OutcomeChanged:
		return s.startVerification(ctx, op, cfg, result)
	}
	return s.completeUnknownWithStatus(ctx, op, cfg, iprotation.Result{
		Outcome:    iprotation.OutcomeUnknown,
		HTTPStatus: result.HTTPStatus,
		ErrorCode:  iprotation.ErrCodeResultUnverifiable,
		Summary:    "provider returned an unrecognised outcome; result unknown",
	})
}

func classifyProviderBuildError(err error) (iprotation.ErrorCode, string) {
	switch {
	case errors.Is(err, httppost.ErrCredentialUnavailable), errors.Is(err, httppost.ErrInvalidCredential):
		return iprotation.ErrCodeCredentialUnavailable, "credential reference could not be resolved; request not sent"
	case errors.Is(err, httppost.ErrConfigRevisionChanged),
		errors.Is(err, httppost.ErrConfigDisabled),
		errors.Is(err, httppost.ErrNotConfigured),
		errors.Is(err, httppost.ErrConfigIncomplete),
		errors.Is(err, httppost.ErrUnsupportedProviderKind):
		return iprotation.ErrCodeConfigChanged, "rotation config changed or is no longer usable; request not sent"
	case errors.Is(err, httppost.ErrInsecureEndpoint),
		errors.Is(err, httppost.ErrEndpointNotPermitted),
		errors.Is(err, httppost.ErrEndpointCarriesSecret),
		errors.Is(err, iprotation.ErrInvalidEndpointURL),
		errors.Is(err, iprotation.ErrEndpointCarriesSecret):
		return iprotation.ErrCodeProviderUnreachable, "provider endpoint is not permitted by transport policy; request not sent"
	default:
		return iprotation.ErrCodeResultUnverifiable, "provider could not be prepared from the stored config; request not sent"
	}
}

// preconditionFailure re-checks the frozen authorization against live state. It
// returns a summary and error code when the POST must not be sent. A non-empty
// summary always means "do not send".
func (s *Service) preconditionFailure(ctx context.Context, op store.IPRotationOperation, cfg store.IPRotationConfig, now time.Time) (string, iprotation.ErrorCode) {
	if cfg.ServerID == "" {
		return "rotation config was removed after authorization; request not sent", iprotation.ErrCodeConfigChanged
	}
	if !cfg.Enabled {
		return "rotation was disabled after authorization; request not sent", iprotation.ErrCodeConfigChanged
	}
	if cfg.Revision != op.Authorization.ConfigRevision {
		return "rotation config changed after authorization; request not sent", iprotation.ErrCodeConfigChanged
	}
	if op.Authorization.ConfirmationExpiresAt != nil && !now.Before(*op.Authorization.ConfirmationExpiresAt) {
		return "rotation confirmation expired before dispatch; request not sent", iprotation.ErrCodeConfirmationExpired
	}
	cur, err := s.store.GetIPRotationCurrentIP(ctx, op.ServerID)
	if err != nil {
		return "current address could not be read reliably; request not sent", iprotation.ErrCodeResultUnverifiable
	}
	if cur.State != string(iprotation.IPStateConfirmed) {
		return "recorded current address is no longer confirmed; request not sent", iprotation.ErrCodeCurrentIPChanged
	}
	if cur.Address != op.PreviousIP {
		return "recorded current address changed after authorization; request not sent", iprotation.ErrCodeCurrentIPChanged
	}
	return "", ""
}

// automationPreconditionFailure re-checks the automation authorization of an
// operation immediately before dispatch. It returns a redacted reason and the
// error code to record when the POST must not be sent.
//
// A nil guard is fail-closed: an automated operation whose policy layer is not
// installed must not be dispatched, because nothing can prove the authorization
// is still live.
func (s *Service) automationPreconditionFailure(ctx context.Context, op store.IPRotationOperation, now time.Time) (string, iprotation.ErrorCode, error) {
	if s.automationGuard == nil {
		return "automation guard is not configured; request not sent", iprotation.ErrCodeAutomationBlocked, nil
	}
	reason, allowed, err := s.automationGuard.CheckAutomation(ctx, op, now)
	if err != nil {
		// An unreadable guard is not permission to send.
		return "automation preconditions could not be read reliably; request not sent", iprotation.ErrCodeAutomationBlocked, nil
	}
	if allowed {
		return "", "", nil
	}
	if reason == "" {
		reason = "automation preconditions no longer hold; request not sent"
	}
	return iprotation.RedactSummary(reason), iprotation.ErrCodeAutomationBlocked, nil
}

func (s *Service) completeProviderCallError(ctx context.Context, op store.IPRotationOperation, summary string) error {
	now := s.now()
	_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
		OperationID:            op.ID,
		ServerID:               op.ServerID,
		To:                     iprotation.StatusOutcomeUnknown,
		ExpectedExecutionState: iprotation.ExecutionDispatching,
		ExecutionState:         iprotation.ExecutionFinished,
		ProviderHTTPStatus:     0,
		ErrorCode:              iprotation.ErrCodeResultUnverifiable,
		Summary:                summary,
		Verifications: []store.IPRotationVerification{
			{Kind: string(iprotation.VerificationProviderAccepted), State: string(iprotation.VerificationFailed), Attempts: 1, LastCheckedAt: now, Detail: summary},
			{Kind: string(iprotation.VerificationPublicIPChanged), State: string(iprotation.VerificationInconclusive), Attempts: 1, LastCheckedAt: now},
			{Kind: string(iprotation.VerificationDDNSConverged), State: string(iprotation.VerificationSkipped)},
			{Kind: string(iprotation.VerificationServiceRecovered), State: string(iprotation.VerificationSkipped)},
		},
		Now: now,
	})
	return err
}

func (s *Service) completeUnknownWithStatus(ctx context.Context, op store.IPRotationOperation, cfg store.IPRotationConfig, result iprotation.Result) error {
	_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
		OperationID:            op.ID,
		ServerID:               op.ServerID,
		To:                     iprotation.StatusOutcomeUnknown,
		ExpectedExecutionState: iprotation.ExecutionDispatching,
		ExecutionState:         iprotation.ExecutionFinished,
		ProviderHTTPStatus:     result.HTTPStatus,
		ErrorCode:              result.ErrorCode,
		Summary:                result.Summary,
		Verifications:          s.verificationsFor(op, cfg, result),
		Now:                    s.now(),
	})
	return err
}

// startVerification moves an operation whose provider reported a new address
// into post-change verification.
func (s *Service) startVerification(ctx context.Context, op store.IPRotationOperation, cfg store.IPRotationConfig, result iprotation.Result) error {
	now := s.now()
	timeout := time.Duration(op.Authorization.VerificationTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(iprotation.DefaultVerificationTimeoutSeconds) * time.Second
	}
	deadline := now.Add(timeout)
	checks := s.verificationsFor(op, cfg, result)
	if allVerificationChecksSucceeded(checks) {
		_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID:            op.ID,
			ServerID:               op.ServerID,
			To:                     iprotation.StatusChanged,
			ExpectedExecutionState: iprotation.ExecutionDispatching,
			ResultIP:               result.NewIP.String(),
			ProviderHTTPStatus:     result.HTTPStatus,
			Summary:                result.Summary,
			ObservedIP:             result.NewIP.String(),
			Verifications:          checks,
			Now:                    now,
		})
		return err
	}
	_, err := s.store.MarkIPRotationVerifying(ctx, op.ID, result.HTTPStatus, result.NewIP.String(),
		deadline, now, checks, now)
	return err
}

// startVerificationWithoutIP moves an accepted 2xx operation (where the
// provider does not return the new IP in its body) into post-change
// verification so DDNS and HTTPS checks can observe the change across the
// verification window.
func (s *Service) startVerificationWithoutIP(ctx context.Context, op store.IPRotationOperation, result iprotation.Result) error {
	now := s.now()
	timeout := time.Duration(op.Authorization.VerificationTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(iprotation.DefaultVerificationTimeoutSeconds) * time.Second
	}
	deadline := now.Add(timeout)
	checks := []store.IPRotationVerification{
		{Kind: string(iprotation.VerificationProviderAccepted), State: string(iprotation.VerificationPassed), Attempts: 1, LastCheckedAt: now},
		{Kind: string(iprotation.VerificationPublicIPChanged), State: string(iprotation.VerificationPending)},
		{Kind: string(iprotation.VerificationDDNSConverged), State: string(iprotation.VerificationPending)},
		{Kind: string(iprotation.VerificationServiceRecovered), State: string(iprotation.VerificationSkipped)},
	}
	if op.Authorization.VerifyHTTPSHost != "" {
		checks[3].State = string(iprotation.VerificationPending)
	}
	_, err := s.store.MarkIPRotationVerifying(ctx, op.ID, result.HTTPStatus, "", deadline, now, checks, now)
	return err
}

func isConfiguredSuccessCode(cfg store.IPRotationConfig, status uint32) bool {
	if status == 0 {
		return false
	}
	codes := cfg.SuccessStatusCodes
	if len(codes) == 0 {
		codes = []uint32{200}
	}
	for _, c := range codes {
		if c == status {
			return true
		}
	}
	return false
}

// verificationsFor builds the recorded check list for a provider answer.
//
// provider_accepted is passed ONLY when the provider returned a configured
// success status code:
//   - 3xx / 4xx / pre-connect failure -> failed
//   - 5xx / unconfigured 2xx / post-connect timeout or disconnect -> inconclusive
//
// public_ip_changed is passed on OutcomeChanged, failed on OutcomeUnchanged,
// and inconclusive on OutcomeUnknown. DDNS and service checks are only pending
// when the address actually changed; otherwise they are skipped.
func (s *Service) verificationsFor(op store.IPRotationOperation, cfg store.IPRotationConfig, result iprotation.Result) []store.IPRotationVerification {
	a := op.Authorization
	now := s.now()
	changed := result.Outcome == iprotation.OutcomeChanged

	providerAccepted := store.IPRotationVerification{
		Kind: string(iprotation.VerificationProviderAccepted), Attempts: 1, LastCheckedAt: now,
	}
	switch {
	case isConfiguredSuccessCode(cfg, result.HTTPStatus):
		providerAccepted.State = string(iprotation.VerificationPassed)
	case result.HTTPStatus == 0 && result.Outcome == iprotation.OutcomeUnchanged:
		providerAccepted.State = string(iprotation.VerificationFailed)
		providerAccepted.Detail = result.Summary
	case result.HTTPStatus == 0:
		providerAccepted.State = string(iprotation.VerificationInconclusive)
		providerAccepted.Detail = result.Summary
	case result.HTTPStatus >= 300 && result.HTTPStatus < 500:
		providerAccepted.State = string(iprotation.VerificationFailed)
		providerAccepted.Detail = result.Summary
	default:
		// 5xx, unconfigured 2xx, or other unexpected HTTP status codes.
		providerAccepted.State = string(iprotation.VerificationInconclusive)
		providerAccepted.Detail = result.Summary
	}

	ipCheck := store.IPRotationVerification{
		Kind: string(iprotation.VerificationPublicIPChanged), Attempts: 1, LastCheckedAt: now,
	}
	switch result.Outcome {
	case iprotation.OutcomeChanged:
		ipCheck.State = string(iprotation.VerificationPassed)
	case iprotation.OutcomeUnchanged:
		ipCheck.State = string(iprotation.VerificationFailed)
		ipCheck.Detail = result.Summary
	default:
		ipCheck.State = string(iprotation.VerificationInconclusive)
	}

	ddns := store.IPRotationVerification{
		Kind:  string(iprotation.VerificationDDNSConverged),
		State: string(iprotation.VerificationSkipped),
	}
	if changed && a.DDNSHostname != "" {
		ddns.State = string(iprotation.VerificationPending)
	}
	service := store.IPRotationVerification{
		Kind:  string(iprotation.VerificationServiceRecovered),
		State: string(iprotation.VerificationSkipped),
	}
	if changed && a.VerifyHTTPSHost != "" {
		service.State = string(iprotation.VerificationPending)
	}
	return []store.IPRotationVerification{providerAccepted, ipCheck, ddns, service}
}

func (s *Service) allSkipped(op store.IPRotationOperation, detail string) []store.IPRotationVerification {
	out := make([]store.IPRotationVerification, 0, len(iprotation.VerificationKinds))
	for _, k := range iprotation.VerificationKinds {
		out = append(out, store.IPRotationVerification{
			Kind: string(k), State: string(iprotation.VerificationSkipped), Detail: detail,
		})
	}
	return out
}

// allVerificationChecksSucceeded reports whether every check succeeded for a
// terminal StatusChanged verdict. A failed provider_accepted check never counts
// as success; an inconclusive provider_accepted check is allowed only when
// post-interruption read-only observation proved the public IP changed and all
// required DDNS/HTTPS checks passed.
func allVerificationChecksSucceeded(checks []store.IPRotationVerification) bool {
	ipChangedPassed := false
	for _, c := range checks {
		kind := iprotation.VerificationKind(c.Kind)
		state := iprotation.VerificationState(c.State)
		switch kind {
		case iprotation.VerificationProviderAccepted:
			if state != iprotation.VerificationPassed && state != iprotation.VerificationInconclusive {
				return false
			}
		case iprotation.VerificationPublicIPChanged:
			if state != iprotation.VerificationPassed {
				return false
			}
			ipChangedPassed = true
		default:
			if state != iprotation.VerificationPassed && state != iprotation.VerificationSkipped {
				return false
			}
		}
	}
	return ipChangedPassed
}

func verificationStateOf(checks []store.IPRotationVerification, kind iprotation.VerificationKind) iprotation.VerificationState {
	for _, c := range checks {
		if iprotation.VerificationKind(c.Kind) == kind {
			return iprotation.VerificationState(c.State)
		}
	}
	return ""
}

func failedKind(checks []store.IPRotationVerification) (iprotation.VerificationKind, bool) {
	for _, c := range checks {
		if iprotation.VerificationState(c.State) == iprotation.VerificationFailed {
			return iprotation.VerificationKind(c.Kind), true
		}
	}
	return "", false
}

// verificationPass advances operations waiting on post-change verification.
func (s *Service) verificationPass(ctx context.Context) error {
	now := s.now()
	candidates, err := s.store.ListIPRotationVerificationCandidates(ctx, now, s.cfg.BatchSize)
	if err != nil {
		return err
	}
	for _, c := range candidates {
		if err := s.verify(ctx, c, now); err != nil && !errors.Is(err, ErrNotExecutable) {
			s.log.Error("ip rotation verification failed",
				"server_id", c.Operation.ServerID, "operation_id", c.Operation.ID, "error", err)
		}
	}
	return nil
}

func (s *Service) verify(ctx context.Context, c store.IPRotationDispatchCandidate, now time.Time) error {
	op := c.Operation
	cfg := c.Config
	// A missing deadline on a verifying operation must not become a sliding one:
	// that would let verification retry forever. Treat it as already expired so
	// the operation settles on the next pass instead.
	expired := true
	if op.VerificationDeadlineAt != nil {
		expired = !now.Before(*op.VerificationDeadlineAt)
	}

	checks := append([]store.IPRotationVerification(nil), op.Verifications...)
	observedIP := op.ObservedIP
	resultIP := op.ResultIP
	if resultIP == "" &&
		verificationStateOf(checks, iprotation.VerificationPublicIPChanged) == iprotation.VerificationPassed &&
		observedIP != "" && observedIP != op.PreviousIP {
		resultIP = observedIP
	}

	for i := range checks {
		check := &checks[i]
		if iprotation.VerificationState(check.State).Settled() {
			continue
		}
		switch iprotation.VerificationKind(check.Kind) {
		case iprotation.VerificationProviderAccepted:
			// Acceptance was decided when the provider answered (or marked
			// inconclusive on crash recovery). Never retry or promote it.
		case iprotation.VerificationPublicIPChanged:
			check.Attempts++
			check.LastCheckedAt = now
			if resultIP != "" && resultIP != op.PreviousIP {
				check.State = string(iprotation.VerificationPassed)
				continue
			}
			obs, changed := s.checkPublicIPChanged(ctx, op, check)
			if obs != "" {
				observedIP = obs
			}
			if changed {
				resultIP = obs
			}
		case iprotation.VerificationDDNSConverged:
			if resultIP == "" {
				// Wait until the new public IP is known before verifying DDNS
				// convergence toward it.
				continue
			}
			check.Attempts++
			check.LastCheckedAt = now
			s.checkDDNS(ctx, op, resultIP, check)
		case iprotation.VerificationServiceRecovered:
			// Only check business HTTPS after the new public IP is established
			// and DDNS has converged (or is skipped), so we do not falsely pass
			// by hitting the previous IP.
			ddnsState := verificationStateOf(checks, iprotation.VerificationDDNSConverged)
			if resultIP == "" || (ddnsState != "" && !ddnsState.Settled()) {
				continue
			}
			check.Attempts++
			check.LastCheckedAt = now
			s.checkService(ctx, op, cfg, check)
		default:
			if !iprotation.VerificationState(check.State).Valid() {
				check.State = string(iprotation.VerificationInconclusive)
			}
		}
	}

	isRecovery := verificationStateOf(checks, iprotation.VerificationProviderAccepted) == iprotation.VerificationInconclusive

	if allVerificationChecksSucceeded(checks) && resultIP != "" {
		summary := "public address changed and every verification passed"
		if isRecovery {
			summary = "recovered after interruption: the public address changed and every verification passed"
		}
		_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID:            op.ID,
			ServerID:               op.ServerID,
			To:                     iprotation.StatusChanged,
			ExpectedExecutionState: iprotation.ExecutionVerifying,
			ResultIP:               resultIP,
			ProviderHTTPStatus:     op.ProviderHTTPStatus,
			Summary:                summary,
			ObservedIP:             observedIP,
			Verifications:          checks,
			Now:                    now,
		})
		if errors.Is(err, store.ErrIPRotationTransition) {
			return ErrNotExecutable
		}
		return err
	}

	if expired {
		if resultIP == "" {
			// The public address change was never observed before the deadline.
			// Never claim unchanged / release the slot automatically: move to
			// outcome_unknown so the slot stays blocked and the IP is
			// unverified until an admin resolves it.
			summary := "provider accepted the request but public address change was not confirmed before the deadline; outcome unknown"
			if isRecovery {
				summary = "recovered after interruption: public address change was not confirmed before the deadline; outcome unknown"
			}
			_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
				OperationID:            op.ID,
				ServerID:               op.ServerID,
				To:                     iprotation.StatusOutcomeUnknown,
				ExpectedExecutionState: iprotation.ExecutionVerifying,
				ExecutionState:         iprotation.ExecutionFinished,
				ProviderHTTPStatus:     op.ProviderHTTPStatus,
				ErrorCode:              iprotation.ErrCodeResultUnverifiable,
				Summary:                summary,
				ObservedIP:             observedIP,
				Verifications:          checks,
				Now:                    now,
			})
			if errors.Is(err, store.ErrIPRotationTransition) {
				return ErrNotExecutable
			}
			return err
		}

		// The address did change, so the honest outcome is "service unrecovered".
		code := iprotation.ErrCodeResultUnverifiable
		if kind, failed := failedKind(checks); failed {
			if kind == iprotation.VerificationDDNSConverged {
				code = iprotation.ErrCodeDDNSNotConverged
			} else {
				code = iprotation.ErrCodeServiceUnhealthy
			}
		}
		summary := "public address changed but verification did not pass before the deadline"
		if isRecovery {
			summary = "recovered after interruption: the public address changed but verification did not pass before the deadline"
		}
		_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID:            op.ID,
			ServerID:               op.ServerID,
			To:                     iprotation.StatusServiceUnrecovered,
			ExpectedExecutionState: iprotation.ExecutionVerifying,
			ResultIP:               resultIP,
			ProviderHTTPStatus:     op.ProviderHTTPStatus,
			ErrorCode:              code,
			Summary:                summary,
			ObservedIP:             observedIP,
			Verifications:          checks,
			Now:                    now,
		})
		if errors.Is(err, store.ErrIPRotationTransition) {
			return ErrNotExecutable
		}
		return err
	}

	interval := time.Duration(iprotation.DefaultVerificationIntervalSeconds) * time.Second
	if cfg.VerificationIntervalSeconds > 0 {
		interval = time.Duration(cfg.VerificationIntervalSeconds) * time.Second
	}
	next := now.Add(interval)
	_, err := s.store.RecordIPRotationVerifications(ctx, op.ID, checks, observedIP, &next, now)
	if errors.Is(err, store.ErrIPRotationTransition) {
		return ErrNotExecutable
	}
	return err
}

func (s *Service) checkPublicIPChanged(ctx context.Context, op store.IPRotationOperation, check *store.IPRotationVerification) (string, bool) {
	hostname := op.Authorization.DDNSHostname
	if hostname == "" {
		check.State = string(iprotation.VerificationInconclusive)
		check.Detail = "no observable hostname configured"
		return "", false
	}
	if s.observer == nil {
		check.State = string(iprotation.VerificationInconclusive)
		check.Detail = "no observer configured"
		return "", false
	}
	addrs, err := s.observer.ResolveIPv4(ctx, hostname)
	if err != nil {
		check.State = string(iprotation.VerificationInconclusive)
		check.Detail = iprotation.RedactSummary(err.Error())
		return "", false
	}
	var sawPrevious bool
	for _, a := range addrs {
		canonical, perr := iprotation.CanonicalIPv4(a.String())
		if perr != nil {
			continue
		}
		if canonical == op.PreviousIP {
			sawPrevious = true
			continue
		}
		check.State = string(iprotation.VerificationPassed)
		check.Detail = hostname + " resolves to a new public address"
		return canonical, true
	}
	if sawPrevious {
		check.State = string(iprotation.VerificationInconclusive)
		check.Detail = hostname + " still resolves to the previous address"
		return op.PreviousIP, false
	}
	check.State = string(iprotation.VerificationInconclusive)
	check.Detail = hostname + " did not resolve to a valid public IPv4 address"
	return "", false
}

func (s *Service) checkDDNS(ctx context.Context, op store.IPRotationOperation, want string, check *store.IPRotationVerification) {
	hostname := op.Authorization.DDNSHostname
	if hostname == "" {
		check.State = string(iprotation.VerificationSkipped)
		return
	}
	if s.observer == nil {
		check.State = string(iprotation.VerificationInconclusive)
		check.Detail = "no observer configured"
		return
	}
	addrs, err := s.observer.ResolveIPv4(ctx, hostname)
	if err != nil {
		check.State = string(iprotation.VerificationInconclusive)
		check.Detail = iprotation.RedactSummary(err.Error())
		return
	}
	if want == "" {
		want = op.ResultIP
	}
	if want == "" {
		want = op.ObservedIP
	}
	for _, a := range addrs {
		if a.String() == want {
			check.State = string(iprotation.VerificationPassed)
			check.Detail = hostname + " resolves to the new address"
			return
		}
	}
	check.State = string(iprotation.VerificationFailed)
	check.Detail = hostname + " does not resolve to the new address yet"
}

func (s *Service) checkService(ctx context.Context, op store.IPRotationOperation, cfg store.IPRotationConfig, check *store.IPRotationVerification) {
	if op.Authorization.VerifyHTTPSHost == "" {
		check.State = string(iprotation.VerificationSkipped)
		return
	}
	if s.observer == nil {
		check.State = string(iprotation.VerificationInconclusive)
		check.Detail = "no observer configured"
		return
	}
	// The URL itself is only available from the live config; it is never in the
	// operation record. A removed config means the check cannot run.
	url := cfg.VerifyHTTPSURL
	if url == "" {
		check.State = string(iprotation.VerificationFailed)
		check.Detail = "verification url is no longer configured"
		return
	}
	if err := s.observer.CheckHTTPS(ctx, url); err != nil {
		check.State = string(iprotation.VerificationFailed)
		check.Detail = iprotation.RedactSummary(err.Error(), url)
		return
	}
	check.State = string(iprotation.VerificationPassed)
	check.Detail = "business https check passed"
}

// unresolvedPass handles operations whose DISPATCHING marker outlived its lease:
// the POST may have been sent, so it is resolved by read-only observation and
// never resent.
func (s *Service) unresolvedPass(ctx context.Context) error {
	now := s.now()
	ops, err := s.store.ListIPRotationUnresolvedOperations(ctx, now, s.cfg.DispatchLease, s.cfg.BatchSize)
	if err != nil {
		return err
	}
	for _, op := range ops {
		if err := s.resolveByObservation(ctx, op, now); err != nil && !errors.Is(err, ErrNotExecutable) {
			s.log.Error("ip rotation recovery failed",
				"server_id", op.ServerID, "operation_id", op.ID, "error", err)
		}
	}
	return nil
}

// resolveByObservation transitions an abandoned DISPATCHING operation into
// post-change verification so read-only observation retries across the full
// verification window. Observing previous_ip once never releases the slot or
// declares execution_not_dispatched: if the window expires without confirming a
// new IP, verify() moves the operation to outcome_unknown (keeping the slot
// blocked and current IP unverified for manual resolution).
func (s *Service) resolveByObservation(ctx context.Context, op store.IPRotationOperation, now time.Time) error {
	if op.Authorization.DDNSHostname == "" || s.observer == nil {
		// Nothing observable: keep the operation in flight so it still blocks a
		// new rotation, and let an admin resolve it explicitly.
		return ErrNotExecutable
	}
	timeout := time.Duration(op.Authorization.VerificationTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(iprotation.DefaultVerificationTimeoutSeconds) * time.Second
	}
	deadline := now.Add(timeout)
	checks := []store.IPRotationVerification{
		{Kind: string(iprotation.VerificationProviderAccepted), State: string(iprotation.VerificationInconclusive), Detail: "delivery was never confirmed"},
		{Kind: string(iprotation.VerificationPublicIPChanged), State: string(iprotation.VerificationPending)},
		{Kind: string(iprotation.VerificationDDNSConverged), State: string(iprotation.VerificationPending)},
		{Kind: string(iprotation.VerificationServiceRecovered), State: string(iprotation.VerificationSkipped)},
	}
	if op.Authorization.VerifyHTTPSHost != "" {
		checks[3].State = string(iprotation.VerificationPending)
	}
	verifyingOp, err := s.store.MarkIPRotationVerifying(ctx, op.ID, op.ProviderHTTPStatus, "", deadline, now, checks, now)
	if err != nil {
		if errors.Is(err, store.ErrIPRotationTransition) {
			return ErrNotExecutable
		}
		return err
	}
	cfg, cerr := s.store.GetIPRotationConfig(ctx, op.ServerID)
	if cerr != nil && !isNotFound(cerr) {
		return cerr
	}
	return s.verify(ctx, store.IPRotationDispatchCandidate{Operation: verifyingOp, Config: cfg}, now)
}

// settleChangedByObservation records an observed new address and verifies the
// service, without ever sending a POST.
func (s *Service) settleChangedByObservation(ctx context.Context, op store.IPRotationOperation, observed string, now time.Time) error {
	cfg, _ := s.store.GetIPRotationConfig(ctx, op.ServerID)
	checks := []store.IPRotationVerification{
		{Kind: string(iprotation.VerificationProviderAccepted), State: string(iprotation.VerificationInconclusive), Detail: "delivery was never confirmed"},
		{Kind: string(iprotation.VerificationPublicIPChanged), State: string(iprotation.VerificationPassed), Detail: "the public address is observed to have changed"},
		{Kind: string(iprotation.VerificationDDNSConverged), State: string(iprotation.VerificationPassed), Detail: "ddns resolves to the new address"},
		{Kind: string(iprotation.VerificationServiceRecovered), State: string(iprotation.VerificationSkipped)},
	}
	serviceOK := true
	if op.Authorization.VerifyHTTPSHost != "" {
		if cfg.VerifyHTTPSURL == "" || s.observer == nil {
			checks[3].State = string(iprotation.VerificationInconclusive)
			serviceOK = false
		} else if err := s.observer.CheckHTTPS(ctx, cfg.VerifyHTTPSURL); err != nil {
			checks[3].State = string(iprotation.VerificationFailed)
			checks[3].Detail = iprotation.RedactSummary(err.Error(), cfg.VerifyHTTPSURL)
			serviceOK = false
		} else {
			checks[3].State = string(iprotation.VerificationPassed)
		}
	}
	if serviceOK {
		_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID: op.ID, ServerID: op.ServerID, To: iprotation.StatusChanged,
			ResultIP: observed, Summary: "recovered after interruption: the public address changed and verification passed",
			ObservedIP: observed, Verifications: checks, Now: now,
		})
		return err
	}
	_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
		OperationID: op.ID, ServerID: op.ServerID, To: iprotation.StatusServiceUnrecovered,
		ResultIP: observed, ErrorCode: iprotation.ErrCodeServiceUnhealthy,
		Summary:    "recovered after interruption: the address changed but the service check failed",
		ObservedIP: observed, Verifications: checks, Now: now,
	})
	return err
}

// ResolveOutcome performs the manual, read-only check-in for an operation whose
// outcome is unknown. It never sends a POST.
//
// When observedIP is supplied it is used as the observation; otherwise the
// configured DDNS name is consulted. A conclusive observation resolves the
// operation; an inconclusive one leaves it in flight.
//
// It refuses to resolve an operation whose POST may still be running: while
// execution_state is DISPATCHING and the dispatch marker is still within its
// lease, another process may be inside the one allowed POST. Settling it then
// would release the slot while that POST is in flight, which is exactly the
// double-rotation the at-most-once rule exists to prevent. The caller must wait
// for the lease to expire (or for the executor to record the result).
func (s *Service) ResolveOutcome(ctx context.Context, serverID, operationID, observedIP string, confirm bool) (store.IPRotationOperation, bool, error) {
	op, err := s.store.GetIPRotationOperation(ctx, serverID, operationID)
	if err != nil {
		return store.IPRotationOperation{}, false, err
	}
	if !iprotation.Status(op.Status).IsInFlight() {
		return op, false, ErrNotExecutable
	}
	now := s.now()
	if s.dispatchMayBeInFlight(op, now) {
		return op, false, ErrDispatchInFlight
	}
	observed := strings.TrimSpace(observedIP)
	if observed != "" {
		canonical, err := iprotation.CanonicalIPv4(observed)
		if err != nil {
			return store.IPRotationOperation{}, false, err
		}
		observed = canonical
	} else if op.Authorization.DDNSHostname != "" && s.observer != nil {
		if addrs, err := s.observer.ResolveIPv4(ctx, op.Authorization.DDNSHostname); err == nil && len(addrs) > 0 {
			observed = addrs[0].String()
		}
	}
	if observed == "" {
		if confirm {
			return op, false, errors.New("no observed address to confirm; supply observed_ip")
		}
		return op, false, nil
	}

	var err2 error
	switch {
	case iprotation.ExecutionState(op.ExecutionState) == iprotation.ExecutionPendingDispatch:
		// The dispatch marker proves no POST was ever sent, so this operation
		// can never have changed the address. Reporting `changed` here would
		// claim a rotation that did not happen.
		if observed != op.PreviousIP {
			return op, false, ErrNotDispatched
		}
		_, err2 = s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID:            op.ID,
			ServerID:               op.ServerID,
			To:                     iprotation.StatusUnchanged,
			ExpectedExecutionState: iprotation.ExecutionPendingDispatch,
			ErrorCode:              iprotation.ErrCodeExecutionNotDispatched,
			Summary:                "the request was never sent; the public address is unchanged",
			ObservedIP:             observed,
			Verifications: []store.IPRotationVerification{
				{Kind: string(iprotation.VerificationProviderAccepted), State: string(iprotation.VerificationSkipped), Detail: "no request was sent"},
				{Kind: string(iprotation.VerificationPublicIPChanged), State: string(iprotation.VerificationFailed), Detail: "the address is unchanged"},
				{Kind: string(iprotation.VerificationDDNSConverged), State: string(iprotation.VerificationSkipped)},
				{Kind: string(iprotation.VerificationServiceRecovered), State: string(iprotation.VerificationSkipped)},
			},
			Now: now,
		})
	case observed == op.PreviousIP:
		_, err2 = s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID: op.ID, ServerID: op.ServerID, To: iprotation.StatusUnchanged,
			ErrorCode:  iprotation.ErrCodeIPNotChanged,
			Summary:    "manual check found the public address unchanged",
			ObservedIP: observed,
			Verifications: []store.IPRotationVerification{
				{Kind: string(iprotation.VerificationProviderAccepted), State: string(iprotation.VerificationInconclusive)},
				{Kind: string(iprotation.VerificationPublicIPChanged), State: string(iprotation.VerificationFailed), Detail: "the address is unchanged"},
				{Kind: string(iprotation.VerificationDDNSConverged), State: string(iprotation.VerificationSkipped)},
				{Kind: string(iprotation.VerificationServiceRecovered), State: string(iprotation.VerificationSkipped)},
			},
			Now: now,
		})
	default:
		err2 = s.settleChangedByObservation(ctx, op, observed, now)
	}
	if err2 != nil {
		return store.IPRotationOperation{}, false, err2
	}
	updated, gerr := s.store.GetIPRotationOperation(ctx, serverID, operationID)
	if gerr != nil {
		return store.IPRotationOperation{}, true, gerr
	}
	return updated, true, nil
}

// GiveUpUnknown marks an unknown-outcome (or lease-expired unobservable
// dispatching) operation as recovery_failed so the in-flight slot is released
// while the Server's current IP stays unverified until an admin re-confirms it
// with SetIPRotationCurrentIP. It never sends a POST.
func (s *Service) GiveUpUnknown(ctx context.Context, serverID, operationID string) (store.IPRotationOperation, error) {
	op, err := s.store.GetIPRotationOperation(ctx, serverID, operationID)
	if err != nil {
		return store.IPRotationOperation{}, err
	}
	now := s.now()
	if s.dispatchMayBeInFlight(op, now) {
		return store.IPRotationOperation{}, ErrDispatchInFlight
	}
	if op.Status == string(iprotation.StatusAccepted) &&
		iprotation.ExecutionState(op.ExecutionState) == iprotation.ExecutionDispatching {
		op, err = s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID:            op.ID,
			ServerID:               op.ServerID,
			To:                     iprotation.StatusOutcomeUnknown,
			ExpectedExecutionState: iprotation.ExecutionDispatching,
			ExecutionState:         iprotation.ExecutionFinished,
			ErrorCode:              iprotation.ErrCodeResultUnverifiable,
			Summary:                "dispatch outcome could not be verified after interruption",
			Verifications: []store.IPRotationVerification{
				{Kind: string(iprotation.VerificationProviderAccepted), State: string(iprotation.VerificationInconclusive), Detail: "delivery was never confirmed"},
				{Kind: string(iprotation.VerificationPublicIPChanged), State: string(iprotation.VerificationInconclusive), Detail: "address could not be observed"},
				{Kind: string(iprotation.VerificationDDNSConverged), State: string(iprotation.VerificationSkipped)},
				{Kind: string(iprotation.VerificationServiceRecovered), State: string(iprotation.VerificationSkipped)},
			},
			Now: now,
		})
		if err != nil {
			return store.IPRotationOperation{}, err
		}
	}
	if op.Status != string(iprotation.StatusOutcomeUnknown) {
		return store.IPRotationOperation{}, ErrNotExecutable
	}
	return s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
		OperationID: op.ID, ServerID: op.ServerID, To: iprotation.StatusRecoveryFailed,
		ErrorCode: iprotation.ErrCodeRecoveryExhausted,
		Summary:   "the outcome could not be established; the current address needs manual confirmation",
		Now:       now,
	})
}
