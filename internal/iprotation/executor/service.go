package executor

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/orvice/neo-line/internal/iprotation"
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
}

// New builds a Service.
func New(st Store, providers ProviderFactory, observer Observer, creds CredentialResolver, logger *slog.Logger, cfg Config) *Service {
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
	return &Service{store: st, providers: providers, observer: observer, creds: creds, log: logger, cfg: cfg}
}

func (s *Service) now() time.Time { return s.cfg.Clock().UTC() }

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
	if reason, code := s.preconditionFailure(ctx, op, cfg); reason != "" {
		_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID: op.ID, ServerID: op.ServerID, To: iprotation.StatusFailed,
			ErrorCode: code, Summary: reason, Now: now,
			Verifications: s.allSkipped(op, "not dispatched"),
		})
		return err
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
		_, cerr := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID: op.ID, ServerID: op.ServerID, To: iprotation.StatusFailed,
			ErrorCode:     iprotation.ErrCodeCredentialUnavailable,
			Summary:       "provider could not be prepared from the stored config; request not sent",
			Verifications: s.allSkipped(op, "not dispatched"),
			Now:           s.now(),
		})
		if cerr != nil {
			return cerr
		}
		s.log.Warn("ip rotation provider unavailable",
			"server_id", op.ServerID, "operation_id", op.ID, "error", err.Error())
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
		// built. Never resend; record the uncertainty.
		return s.completeUnknown(ctx, op, 0, "provider call failed unexpectedly; result unknown")
	}
	s.log.Info("ip rotation provider answered",
		"server_id", op.ServerID, "operation_id", op.ID,
		"outcome", string(result.Outcome), "http_status", result.HTTPStatus)

	switch result.Outcome {
	case iprotation.OutcomeUnchanged:
		if result.ErrorCode == iprotation.ErrCodeIPNotChanged {
			_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
				OperationID: op.ID, ServerID: op.ServerID, To: iprotation.StatusUnchanged,
				ProviderHTTPStatus: result.HTTPStatus, ErrorCode: result.ErrorCode,
				Summary:       result.Summary,
				Verifications: s.verificationsFor(op, false, result),
				Now:           s.now(),
			})
			return err
		}
		// The request was definitely not applied (rejected, unreachable, or a
		// TLS failure before the request was sent).
		_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID: op.ID, ServerID: op.ServerID, To: iprotation.StatusFailed,
			ProviderHTTPStatus: result.HTTPStatus, ErrorCode: result.ErrorCode,
			Summary:       result.Summary,
			Verifications: s.verificationsFor(op, false, result),
			Now:           s.now(),
		})
		return err

	case iprotation.OutcomeUnknown:
		return s.completeUnknownWithStatus(ctx, op, result)

	case iprotation.OutcomeChanged:
		return s.startVerification(ctx, op, result)
	}
	return s.completeUnknown(ctx, op, result.HTTPStatus, "provider returned an unrecognised outcome; result unknown")
}

// preconditionFailure re-checks the frozen authorization against live state. It
// returns a summary and error code when the POST must not be sent. A non-empty
// summary always means "do not send".
func (s *Service) preconditionFailure(ctx context.Context, op store.IPRotationOperation, cfg store.IPRotationConfig) (string, iprotation.ErrorCode) {
	if cfg.ServerID == "" {
		return "rotation config was removed after authorization; request not sent", iprotation.ErrCodeConfigChanged
	}
	if !cfg.Enabled {
		return "rotation was disabled after authorization; request not sent", iprotation.ErrCodeConfigChanged
	}
	if cfg.Revision != op.Authorization.ConfigRevision {
		return "rotation config changed after authorization; request not sent", iprotation.ErrCodeConfigChanged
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

func (s *Service) completeUnknown(ctx context.Context, op store.IPRotationOperation, httpStatus uint32, summary string) error {
	_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
		OperationID: op.ID, ServerID: op.ServerID, To: iprotation.StatusOutcomeUnknown,
		ProviderHTTPStatus: httpStatus, ErrorCode: iprotation.ErrCodeResultUnverifiable,
		Summary: summary,
		// The provider accepted but did not prove a change: the address check
		// stays inconclusive, and no read-only verification can settle it here.
		Verifications: []store.IPRotationVerification{
			{Kind: string(iprotation.VerificationProviderAccepted), State: string(iprotation.VerificationPassed), Attempts: 1},
			{Kind: string(iprotation.VerificationPublicIPChanged), State: string(iprotation.VerificationInconclusive), Attempts: 1},
			{Kind: string(iprotation.VerificationDDNSConverged), State: string(iprotation.VerificationSkipped)},
			{Kind: string(iprotation.VerificationServiceRecovered), State: string(iprotation.VerificationSkipped)},
		},
		Now: s.now(),
	})
	return err
}

func (s *Service) completeUnknownWithStatus(ctx context.Context, op store.IPRotationOperation, result iprotation.Result) error {
	_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
		OperationID: op.ID, ServerID: op.ServerID, To: iprotation.StatusOutcomeUnknown,
		ProviderHTTPStatus: result.HTTPStatus, ErrorCode: result.ErrorCode,
		Summary:       result.Summary,
		Verifications: s.verificationsFor(op, false, result),
		Now:           s.now(),
	})
	return err
}

// startVerification moves the operation into post-change verification.
func (s *Service) startVerification(ctx context.Context, op store.IPRotationOperation, result iprotation.Result) error {
	now := s.now()
	timeout := time.Duration(op.Authorization.VerificationTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(iprotation.DefaultVerificationTimeoutSeconds) * time.Second
	}
	deadline := now.Add(timeout)
	checks := s.verificationsFor(op, true, result)
	if allSettledSuccessfully(checks) {
		_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID: op.ID, ServerID: op.ServerID, To: iprotation.StatusChanged,
			ResultIP: result.NewIP.String(), ProviderHTTPStatus: result.HTTPStatus,
			Summary:       result.Summary,
			ObservedIP:    result.NewIP.String(),
			Verifications: checks,
			Now:           now,
		})
		return err
	}
	_, err := s.store.MarkIPRotationVerifying(ctx, op.ID, result.HTTPStatus, result.NewIP.String(),
		deadline, now, checks, now)
	return err
}

// verificationsFor builds the recorded check list for a provider answer. DDNS
// and service checks are only pending when the address actually changed; for any
// other outcome they are skipped, because there is nothing new to verify.
func (s *Service) verificationsFor(op store.IPRotationOperation, changed bool, result iprotation.Result) []store.IPRotationVerification {
	a := op.Authorization
	providerAccepted := store.IPRotationVerification{
		Kind: string(iprotation.VerificationProviderAccepted), Attempts: 1,
		State: string(iprotation.VerificationPassed),
	}
	if result.HTTPStatus == 0 {
		providerAccepted.State = string(iprotation.VerificationFailed)
		providerAccepted.Detail = result.Summary
	}
	ipCheck := store.IPRotationVerification{
		Kind: string(iprotation.VerificationPublicIPChanged), Attempts: 1,
		State: string(iprotation.VerificationInconclusive),
	}
	if changed {
		ipCheck.State = string(iprotation.VerificationPassed)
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

// allSettledSuccessfully reports whether every check either passed or was
// skipped. A failed or still-pending check keeps the operation in flight.
func allSettledSuccessfully(checks []store.IPRotationVerification) bool {
	for _, c := range checks {
		switch iprotation.VerificationState(c.State) {
		case iprotation.VerificationPassed, iprotation.VerificationSkipped:
		default:
			return false
		}
	}
	return true
}

// anyUnsettled reports whether a check is still waiting for another attempt.
func anyUnsettled(checks []store.IPRotationVerification) bool {
	for _, c := range checks {
		if !iprotation.VerificationState(c.State).Settled() {
			return true
		}
	}
	return false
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
	for i := range checks {
		check := &checks[i]
		if iprotation.VerificationState(check.State).Settled() {
			continue
		}
		check.Attempts++
		check.LastCheckedAt = now
		switch iprotation.VerificationKind(check.Kind) {
		case iprotation.VerificationDDNSConverged:
			s.checkDDNS(ctx, op, cfg, check)
		case iprotation.VerificationServiceRecovered:
			s.checkService(ctx, op, cfg, check)
		case iprotation.VerificationPublicIPChanged:
			// The provider already reported the new address, which is why this
			// operation is in the verifying state at all; the address check is
			// settled by that report and is never re-derived here.
			check.State = string(iprotation.VerificationPassed)
		case iprotation.VerificationProviderAccepted:
			// Acceptance was decided when the provider answered. If it is not
			// passed, this operation could not be verifying, so it stays as
			// recorded; it is never promoted to passed.
		default:
			// An unknown kind cannot be verified; leave it as recorded rather
			// than assuming success.
			if !iprotation.VerificationState(check.State).Valid() {
				check.State = string(iprotation.VerificationInconclusive)
			}
		}
	}

	if allSettledSuccessfully(checks) {
		_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID: op.ID, ServerID: op.ServerID, To: iprotation.StatusChanged,
			ResultIP:           op.ResultIP,
			ProviderHTTPStatus: op.ProviderHTTPStatus,
			Summary:            "public address changed and every verification passed",
			ObservedIP:         op.ObservedIP,
			Verifications:      checks,
			Now:                now,
		})
		return err
	}

	if expired {
		// A check is still failing or never settled. The address did change, so
		// the honest outcome is "service unrecovered", not "unknown".
		code := iprotation.ErrCodeResultUnverifiable
		if kind, failed := failedKind(checks); failed {
			if kind == iprotation.VerificationDDNSConverged {
				code = iprotation.ErrCodeDDNSNotConverged
			} else {
				code = iprotation.ErrCodeServiceUnhealthy
			}
		}
		_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID: op.ID, ServerID: op.ServerID, To: iprotation.StatusServiceUnrecovered,
			ResultIP:           op.ResultIP,
			ProviderHTTPStatus: op.ProviderHTTPStatus, ErrorCode: code,
			Summary:       "public address changed but verification did not pass before the deadline",
			ObservedIP:    op.ObservedIP,
			Verifications: checks,
			Now:           now,
		})
		return err
	}

	interval := time.Duration(iprotation.DefaultVerificationIntervalSeconds) * time.Second
	if cfg.VerificationIntervalSeconds > 0 {
		interval = time.Duration(cfg.VerificationIntervalSeconds) * time.Second
	}
	next := now.Add(interval)
	_, err := s.store.RecordIPRotationVerifications(ctx, op.ID, checks, op.ObservedIP, &next, now)
	return err
}

func (s *Service) checkDDNS(ctx context.Context, op store.IPRotationOperation, cfg store.IPRotationConfig, check *store.IPRotationVerification) {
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
	want := op.ResultIP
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

// resolveByObservation settles an abandoned dispatch from read-only evidence.
func (s *Service) resolveByObservation(ctx context.Context, op store.IPRotationOperation, now time.Time) error {
	if op.Authorization.DDNSHostname == "" || s.observer == nil {
		// Nothing observable: keep the operation in flight so it still blocks a
		// new rotation, and let an admin resolve it explicitly.
		return ErrNotExecutable
	}
	addrs, err := s.observer.ResolveIPv4(ctx, op.Authorization.DDNSHostname)
	if err != nil {
		return nil // transient; retried next pass
	}
	observed := ""
	for _, a := range addrs {
		observed = a.String()
		break
	}
	if observed == "" {
		return nil
	}
	if observed == op.PreviousIP {
		_, err := s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
			OperationID: op.ID, ServerID: op.ServerID, To: iprotation.StatusUnchanged,
			ErrorCode:  iprotation.ErrCodeExecutionNotDispatched,
			Summary:    "recovered after interruption: the public address is unchanged",
			ObservedIP: observed,
			Verifications: []store.IPRotationVerification{
				{Kind: string(iprotation.VerificationProviderAccepted), State: string(iprotation.VerificationInconclusive), Detail: "delivery was never confirmed"},
				{Kind: string(iprotation.VerificationPublicIPChanged), State: string(iprotation.VerificationFailed), Detail: "ddns still resolves to the previous address"},
				{Kind: string(iprotation.VerificationDDNSConverged), State: string(iprotation.VerificationSkipped)},
				{Kind: string(iprotation.VerificationServiceRecovered), State: string(iprotation.VerificationSkipped)},
			},
			Now: now,
		})
		return err
	}
	return s.settleChangedByObservation(ctx, op, observed, now)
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
			OperationID: op.ID, ServerID: op.ServerID, To: iprotation.StatusUnchanged,
			ErrorCode:  iprotation.ErrCodeExecutionNotDispatched,
			Summary:    "the request was never sent; the public address is unchanged",
			ObservedIP: observed,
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

// GiveUpUnknown marks an unknown-outcome operation as unresolved and distrusted,
// so the Server's address must be re-confirmed before another rotation. It never
// sends a POST.
func (s *Service) GiveUpUnknown(ctx context.Context, serverID, operationID string) (store.IPRotationOperation, error) {
	op, err := s.store.GetIPRotationOperation(ctx, serverID, operationID)
	if err != nil {
		return store.IPRotationOperation{}, err
	}
	if op.Status != string(iprotation.StatusOutcomeUnknown) {
		return store.IPRotationOperation{}, ErrNotExecutable
	}
	return s.store.CompleteIPRotationOperation(ctx, store.IPRotationCompletion{
		OperationID: op.ID, ServerID: op.ServerID, To: iprotation.StatusRecoveryFailed,
		ErrorCode: iprotation.ErrCodeRecoveryExhausted,
		Summary:   "the outcome could not be established; the current address needs manual confirmation",
		Now:       s.now(),
	})
}
