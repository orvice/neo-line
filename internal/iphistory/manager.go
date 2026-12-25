package iphistory

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/orvice/neo-line/internal/store"
)

const (
	// DefaultLeaseDuration is how long one replica owns a tracker while it
	// resolves DNS. It comfortably covers a slow lookup across several
	// nameservers, and an expired lease is reclaimed by another replica.
	DefaultLeaseDuration = 90 * time.Second
	// DefaultPollInterval is how often the worker looks for due trackers.
	DefaultPollInterval = 5 * time.Second
	// DefaultBatchSize bounds how many due trackers one poll considers.
	DefaultBatchSize int64 = 20
	// DefaultMaxConcurrent bounds simultaneous in-flight observations per
	// replica.
	DefaultMaxConcurrent = 8
	// maxErrorSummaryLength bounds the stored failure summary so a verbose
	// resolver error never bloats the tracker document.
	maxErrorSummaryLength = 240
)

var (
	// ErrTrackerNotFound is returned when a Server has no DDNS tracker at all.
	ErrTrackerNotFound = errors.New("server ip tracker not found")
	// ErrTrackerNotConfigured is returned when a tracker exists but carries no
	// DDNS host. The engine never falls back to the Server's own Host field.
	ErrTrackerNotConfigured = errors.New("server ip tracker has no ddns_host")
	// ErrRefreshInProgress is returned when another replica or a concurrent
	// request holds the tracker lease. It is never a silent success: the
	// caller learns that no observation ran.
	ErrRefreshInProgress = errors.New("server ip observation already in progress")
)

// Store is the narrow persistence contract the observation engine needs. The
// wider store.ServerIPHistoryStore satisfies it, and tests substitute a fake
// so no test needs MongoDB.
type Store interface {
	GetServerIPTracker(ctx context.Context, serverID string) (store.ServerIPTracker, error)
	FindDueServerIPTrackers(ctx context.Context, now time.Time, limit int64) ([]store.ServerIPTracker, error)
	TryClaimServerIPTrackerLease(ctx context.Context, p store.ServerIPTrackerClaimParams) (store.ServerIPTracker, error)
	CommitServerIPObservation(ctx context.Context, c store.ServerIPObservationCommit) (store.ServerIPObservationResult, error)
	DeleteExpiredServerIPHistory(ctx context.Context, cutoff time.Time) (int64, error)
}

// Clock supplies the current time; tests inject a controllable clock.
type Clock interface {
	Now() time.Time
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now().UTC() }

// Config tunes the observation engine. Zero values keep the defaults.
type Config struct {
	// Schedule clamps the sampling cadence. Zero keeps 60s..300s.
	Schedule Schedule
	// LeaseDuration is how long one replica owns a tracker per attempt.
	LeaseDuration time.Duration
	// PollInterval is how often the background worker looks for due trackers.
	PollInterval time.Duration
	// BatchSize bounds how many due trackers one poll considers.
	BatchSize int64
	// MaxConcurrent bounds simultaneous in-flight observations per replica.
	MaxConcurrent int
	// RetentionDays is the history retention window. Zero keeps
	// store.DefaultIPHistoryRetentionDays (365 days). MongoDB enforces it with
	// the TTL index; the engine carries the same window so the explicit
	// cleanup pass agrees with the index.
	RetentionDays int
}

// Manager runs the DDNS observation state machine. It is the only component
// that decides whether an observation is a change, how the next sample is
// scheduled, and how a failure is recorded. It never touches a Server, a
// Monitor or any IP rotation path.
type Manager struct {
	store    Store
	resolver DNSResolver
	schedule Schedule
	clock    Clock
	logger   *slog.Logger

	leaseDuration time.Duration
	pollInterval  time.Duration
	batchSize     int64
	retention     Retention
	sem           chan struct{}

	replicaID string
	// claiming gates lease acquisition; shutdown flips it so this replica
	// stops taking new trackers while in-flight work finishes.
	claiming atomic.Bool
	inflight sync.Map

	taskMu      sync.Mutex
	tasksClosed bool
	taskWG      sync.WaitGroup
}

// NewManager builds a Manager over the narrow store and the injected resolver.
func NewManager(st Store, resolver DNSResolver, cfg Config) *Manager {
	leaseDuration := cfg.LeaseDuration
	if leaseDuration <= 0 {
		leaseDuration = DefaultLeaseDuration
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultPollInterval
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	}
	maxConcurrent := cfg.MaxConcurrent
	if maxConcurrent <= 0 {
		maxConcurrent = DefaultMaxConcurrent
	}
	return &Manager{
		store:         st,
		resolver:      resolver,
		schedule:      cfg.Schedule,
		clock:         realClock{},
		logger:        slog.New(slog.DiscardHandler),
		leaseDuration: leaseDuration,
		pollInterval:  pollInterval,
		batchSize:     batchSize,
		retention:     Retention{Days: cfg.RetentionDays},
		sem:           make(chan struct{}, maxConcurrent),
		replicaID:     newReplicaID(),
	}
}

// SetLogger wires the component logger.
func (m *Manager) SetLogger(logger *slog.Logger) {
	if m == nil || logger == nil {
		return
	}
	m.logger = logger
}

// SetClock injects the clock used for every schedule decision (tests).
func (m *Manager) SetClock(c Clock) {
	if m == nil || c == nil {
		return
	}
	m.clock = c
}

// SetReplicaID overrides the lease owner identity (tests).
func (m *Manager) SetReplicaID(id string) {
	if m == nil || id == "" {
		return
	}
	m.replicaID = id
}

// Schedule exposes the effective schedule (tests and diagnostics).
func (m *Manager) Schedule() Schedule { return m.schedule.normalized() }

// Retention exposes the effective history retention window.
func (m *Manager) Retention() Retention { return m.retention }

// PurgeExpiredHistory removes history rows outside the retention window. MongoDB's
// TTL index does this on its own schedule (up to ~60s of lag, and only while the
// mongod TTL monitor runs), so an explicit pass lets operators and tests confirm
// the boundary. It never touches the tracker, so the last valid observation
// survives even when every history row has expired.
//
// It returns how many rows were removed.
func (m *Manager) PurgeExpiredHistory(ctx context.Context) (int64, error) {
	cutoff := m.retention.Cutoff(m.clock.Now())
	removed, err := m.store.DeleteExpiredServerIPHistory(ctx, cutoff)
	if err != nil {
		m.logger.ErrorContext(ctx, "purge expired ddns ip history failed",
			"cutoff", cutoff, "error", err)
		return 0, err
	}
	if removed > 0 {
		m.logger.InfoContext(ctx, "expired ddns ip history purged",
			"cutoff", cutoff,
			"retention_days", m.retention.DaysOrDefault(),
			"removed", removed,
		)
	}
	return removed, nil
}

// RefreshServerIP samples one Server's DDNS host immediately, outside the
// schedule. It is the admin manual refresh.
//
// It never resolves the Server's own Host field and never changes the tracking
// configuration: a Server without a configured tracker is reported as
// ErrTrackerNotFound, and a tracker without a DDNS host as
// ErrTrackerNotConfigured. It takes the same per-Server lease as background
// sampling, so a manual refresh and a background sample can never write the
// same change twice; a busy lease is reported as ErrRefreshInProgress.
//
// A failed refresh keeps the last valid address set and never reports a change,
// and no path here triggers a server IP rotation.
func (m *Manager) RefreshServerIP(ctx context.Context, serverID string) (store.ServerIPObservationResult, error) {
	if strings.TrimSpace(serverID) == "" {
		return store.ServerIPObservationResult{}, store.ErrInvalidServerIDs
	}
	tracker, err := m.store.GetServerIPTracker(ctx, serverID)
	if err != nil {
		if store.IsNotFound(err) {
			return store.ServerIPObservationResult{}, ErrTrackerNotFound
		}
		return store.ServerIPObservationResult{}, err
	}
	if strings.TrimSpace(tracker.DDNSHost) == "" {
		return store.ServerIPObservationResult{}, ErrTrackerNotConfigured
	}
	claimed, err := m.claim(ctx, tracker.ServerID, true)
	if err != nil {
		return store.ServerIPObservationResult{}, err
	}
	return m.observe(ctx, claimed)
}

// claim takes the per-Server lease for one attempt. A tracker another replica
// or request already owns surfaces as ErrRefreshInProgress.
func (m *Manager) claim(ctx context.Context, serverID string, manual bool) (store.ServerIPTracker, error) {
	now := m.clock.Now()
	claimed, err := m.store.TryClaimServerIPTrackerLease(ctx, store.ServerIPTrackerClaimParams{
		ServerID:     serverID,
		Owner:        m.replicaID,
		Now:          now,
		LeaseExpires: now.Add(m.leaseDuration),
		ForceManual:  manual,
	})
	if err != nil {
		if errors.Is(err, store.ErrServerIPTrackerLeaseConflict) {
			return store.ServerIPTracker{}, ErrRefreshInProgress
		}
		return store.ServerIPTracker{}, err
	}
	return claimed, nil
}

// observe resolves the claimed tracker's DDNS host once and commits the result.
// The commit is the only write path: it releases the lease, and a failure
// commit deliberately omits every last-valid-value field.
func (m *Manager) observe(ctx context.Context, tracker store.ServerIPTracker) (store.ServerIPObservationResult, error) {
	observation, lookupErr := m.resolver.Lookup(ctx, tracker.DDNSHost)
	now := m.clock.Now()

	commit := store.ServerIPObservationCommit{
		ServerID:        tracker.ServerID,
		LeaseOwner:      m.replicaID,
		ExpectedVersion: tracker.Version,
		Now:             now,
	}
	if lookupErr != nil {
		failures := tracker.ConsecutiveFailures + 1
		commit.Success = false
		commit.ErrorSummary = summarizeObservationError(lookupErr)
		commit.NextSampleAt = m.schedule.NextFailure(now, failures)
	} else {
		commit.Success = true
		commit.IPv4 = observation.IPv4
		commit.IPv6 = observation.IPv6
		commit.TTLSeconds = observation.MinTTLSeconds
		commit.NextSampleAt = m.schedule.NextSuccess(now, observation.MinTTLSeconds, m.baseInterval(tracker))
	}

	result, err := m.store.CommitServerIPObservation(ctx, commit)
	if err != nil {
		m.logger.ErrorContext(ctx, "commit ddns ip observation failed",
			"server_id", tracker.ServerID,
			"ddns_host", tracker.DDNSHost,
			"success", commit.Success,
			"error", err,
		)
		return store.ServerIPObservationResult{}, err
	}
	m.logObservation(ctx, tracker, result, commit, lookupErr)
	return result, nil
}

// baseInterval converts the tracker's configured base period for the schedule.
func (m *Manager) baseInterval(tracker store.ServerIPTracker) time.Duration {
	if tracker.IntervalSeconds == 0 {
		return 0
	}
	return time.Duration(tracker.IntervalSeconds) * time.Second
}

// logObservation records one attempt without leaking credentials. Failures log
// at warn level; they are expected operational noise, not process errors.
func (m *Manager) logObservation(ctx context.Context, tracker store.ServerIPTracker, result store.ServerIPObservationResult, commit store.ServerIPObservationCommit, lookupErr error) {
	attrs := []any{
		"server_id", tracker.ServerID,
		"ddns_host", tracker.DDNSHost,
		"health", result.Tracker.Health,
		"consecutive_failures", result.Tracker.ConsecutiveFailures,
		"changed", result.Changed,
		"next_sample_at", commit.NextSampleAt,
	}
	if lookupErr != nil {
		attrs = append(attrs, "error_summary", commit.ErrorSummary)
		m.logger.WarnContext(ctx, "ddns ip observation failed", attrs...)
		return
	}
	attrs = append(attrs,
		"ttl_seconds", commit.TTLSeconds,
		"ipv4_count", len(commit.IPv4),
		"ipv6_count", len(commit.IPv6),
	)
	m.logger.InfoContext(ctx, "ddns ip observation recorded", attrs...)
}

// StartBackground runs the poll loop until ctx is canceled. It claims no new
// trackers after StopClaiming and waits for in-flight observations on shutdown.
func (m *Manager) StartBackground(ctx context.Context) {
	if m == nil {
		return
	}
	m.claiming.Store(true)
	m.logger.InfoContext(ctx, "ddns ip history worker started",
		"replica_id", m.replicaID,
		"poll_interval", m.pollInterval.String(),
		"lease_duration", m.leaseDuration.String(),
	)
	if !m.launch(func() { m.pollLoop(ctx) }) {
		m.claiming.Store(false)
		m.logger.ErrorContext(ctx, "ddns ip history worker failed to start", "replica_id", m.replicaID)
	}
}

// StopClaiming stops this replica from taking new tracker leases. In-flight
// observations still finish and commit.
func (m *Manager) StopClaiming() {
	if m == nil {
		return
	}
	m.claiming.Store(false)
}

// WaitForInflight rejects new background tasks and waits for the poll loop and
// every in-flight observation before MongoDB is closed.
func (m *Manager) WaitForInflight(ctx context.Context) {
	if m == nil {
		return
	}
	m.taskMu.Lock()
	m.tasksClosed = true
	m.taskMu.Unlock()

	done := make(chan struct{})
	go func() {
		m.taskWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// pollLoop drives the periodic scheduling pass.
func (m *Manager) pollLoop(ctx context.Context) {
	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// The loop is the only admission path for new samples, so
			// clearing the flag here is what makes a canceled worker stop
			// claiming even before Teardown runs.
			m.claiming.Store(false)
			m.logger.InfoContext(ctx, "ddns ip history worker stopped", "replica_id", m.replicaID)
			return
		case <-ticker.C:
			if !m.claiming.Load() {
				continue
			}
			m.pollOnce(ctx)
		}
	}
}

// pollOnce finds due trackers and samples each one that this replica does not
// already have in flight. Concurrent replicas race on the lease, so exactly one
// of them performs the observation.
func (m *Manager) pollOnce(ctx context.Context) {
	if !m.claiming.Load() {
		return
	}
	due, err := m.store.FindDueServerIPTrackers(ctx, m.clock.Now(), m.batchSize)
	if err != nil {
		m.logger.ErrorContext(ctx, "find due ddns ip trackers failed", "error", err)
		return
	}
	for _, tracker := range due {
		if !m.claiming.Load() {
			return
		}
		m.sampleTracker(ctx, tracker.ServerID)
	}
}

// sampleTracker starts one background observation unless the same Server is
// already being sampled by this replica.
func (m *Manager) sampleTracker(ctx context.Context, serverID string) {
	if _, loaded := m.inflight.LoadOrStore(serverID, struct{}{}); loaded {
		return
	}
	if !m.launch(func() {
		defer m.inflight.Delete(serverID)
		m.runSample(ctx, serverID)
	}) {
		m.inflight.Delete(serverID)
	}
}

// sampleDetachedContext returns a context that survives the worker's own
// cancellation, bounded by the lease duration.
//
// Shutdown cancels the worker context first and then waits in Teardown for
// in-flight observations. If the observation used the canceled context, its
// lookup would fail with context.Canceled and its commit would fail too, leaving
// the tracker lease held for the full LeaseDuration on a replica that is going
// away. Detaching keeps the single attempt finishable inside the lease window, so
// Teardown actually observes it complete and the lease is released.
//
// The value is deliberately bounded: an observation can never outlive the lease it
// holds, so it cannot conflict with a takeover by another replica.
func (m *Manager) sampleDetachedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), m.leaseDuration)
}

// runSample claims and observes one due tracker. Losing the lease is a normal
// outcome: another replica is sampling it.
func (m *Manager) runSample(ctx context.Context, serverID string) {
	// The concurrency bound is released with the goroutine; a full semaphore
	// means this replica is already busy, so the tracker is left for the next
	// poll instead of queueing unbounded work.
	select {
	case m.sem <- struct{}{}:
		defer func() { <-m.sem }()
	default:
		m.logger.DebugContext(ctx, "ddns ip sampling skipped: replica at concurrency limit", "server_id", serverID)
		return
	}
	claimed, err := m.claim(ctx, serverID, false)
	if err != nil {
		if !errors.Is(err, ErrRefreshInProgress) {
			m.logger.ErrorContext(ctx, "claim ddns ip tracker lease failed", "server_id", serverID, "error", err)
		}
		return
	}
	// The claim already happened, so the attempt must be allowed to commit even
	// if the worker was canceled mid-flight; otherwise the lease is orphaned.
	attemptCtx, cancel := m.sampleDetachedContext(ctx)
	defer cancel()
	if _, err := m.observe(attemptCtx, claimed); err != nil {
		return
	}
}

// launch starts one tracked background task, or reports that the manager is
// already shutting down.
func (m *Manager) launch(run func()) bool {
	m.taskMu.Lock()
	defer m.taskMu.Unlock()
	if m.tasksClosed {
		return false
	}
	m.taskWG.Add(1)
	go func() {
		defer m.taskWG.Done()
		run()
	}()
	return true
}

// summarizeObservationError turns a resolver error into a bounded, single-line
// summary. DNS errors carry no credentials, but the stored document must stay
// small and log-safe.
func summarizeObservationError(err error) string {
	if err == nil {
		return ""
	}
	summary := strings.Join(strings.Fields(err.Error()), " ")
	if len(summary) > maxErrorSummaryLength {
		summary = summary[:maxErrorSummaryLength] + "…"
	}
	return summary
}
