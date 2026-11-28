package sshjob

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	nlssh "github.com/orvice/neo-line/internal/ssh"
)

// Config holds the operational guard rails. Zero fields fall back to
// [DefaultConfig].
type Config struct {
	// DefaultTimeout / MaxTimeout bound a job's total runtime.
	DefaultTimeout time.Duration
	MaxTimeout     time.Duration
	// MaxWait is the longest accepted wait_seconds.
	MaxWait time.Duration
	// HeartbeatInterval is how often the owner refreshes heartbeat_at;
	// LostAfter is the silence after which a running job is reported lost.
	HeartbeatInterval time.Duration
	LostAfter         time.Duration
	// MaxActivePerServer caps concurrently running jobs per server.
	MaxActivePerServer int
	// MaxOutputBytes caps the stdout+stderr stored per job; further output is
	// dropped and the job is flagged truncated. ChunkBytes caps one stored
	// record.
	MaxOutputBytes int64
	ChunkBytes     int
	// DefaultReadBytes / MaxReadBytes bound the output returned per read.
	DefaultReadBytes int
	MaxReadBytes     int
	// RetentionTTL is how long finished jobs are kept.
	RetentionTTL time.Duration
	// CancelWait is how long Cancel waits for the job to converge.
	CancelWait time.Duration
	// StoreTimeout bounds a single non-blocking store call so a Redis
	// outage surfaces quickly.
	StoreTimeout time.Duration
	// CommandDisplayBytes truncates the stored command text.
	CommandDisplayBytes int
	// InstanceID identifies this replica as a job owner.
	InstanceID string
	// Now overrides the clock (tests).
	Now func() time.Time
}

// DefaultConfig returns the documented defaults.
func DefaultConfig() Config {
	return Config{
		DefaultTimeout:      10 * time.Minute,
		MaxTimeout:          time.Hour,
		MaxWait:             25 * time.Second,
		HeartbeatInterval:   5 * time.Second,
		LostAfter:           20 * time.Second,
		MaxActivePerServer:  4,
		MaxOutputBytes:      4 << 20,
		ChunkBytes:          16 << 10,
		DefaultReadBytes:    64 << 10,
		MaxReadBytes:        256 << 10,
		RetentionTTL:        24 * time.Hour,
		CancelWait:          3 * time.Second,
		StoreTimeout:        5 * time.Second,
		CommandDisplayBytes: 2000,
	}
}

func (c Config) withDefaults() Config {
	d := DefaultConfig()
	if c.DefaultTimeout <= 0 {
		c.DefaultTimeout = d.DefaultTimeout
	}
	if c.MaxTimeout <= 0 {
		c.MaxTimeout = d.MaxTimeout
	}
	if c.MaxWait <= 0 {
		c.MaxWait = d.MaxWait
	}
	if c.HeartbeatInterval <= 0 {
		c.HeartbeatInterval = d.HeartbeatInterval
	}
	if c.LostAfter <= 0 {
		c.LostAfter = d.LostAfter
	}
	if c.MaxActivePerServer <= 0 {
		c.MaxActivePerServer = d.MaxActivePerServer
	}
	if c.MaxOutputBytes <= 0 {
		c.MaxOutputBytes = d.MaxOutputBytes
	}
	if c.ChunkBytes <= 0 {
		c.ChunkBytes = d.ChunkBytes
	}
	if c.DefaultReadBytes <= 0 {
		c.DefaultReadBytes = d.DefaultReadBytes
	}
	if c.MaxReadBytes <= 0 {
		c.MaxReadBytes = d.MaxReadBytes
	}
	if c.RetentionTTL <= 0 {
		c.RetentionTTL = d.RetentionTTL
	}
	if c.CancelWait <= 0 {
		c.CancelWait = d.CancelWait
	}
	if c.StoreTimeout <= 0 {
		c.StoreTimeout = d.StoreTimeout
	}
	if c.CommandDisplayBytes <= 0 {
		c.CommandDisplayBytes = d.CommandDisplayBytes
	}
	if c.InstanceID == "" {
		c.InstanceID = uuid.NewString()
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

// Executor runs a remote command and streams its output. *ssh.Runner
// implements it.
type Executor interface {
	ExecStream(ctx context.Context, target nlssh.Target, command string, onChunk nlssh.ChunkFunc) (int, error)
}

var (
	errCanceled = errors.New("job canceled")
	errShutdown = errors.New("instance shutting down")
	errLost     = errors.New("job no longer owned")
)

// Manager coordinates asynchronous SSH jobs. It is safe for concurrent use.
type Manager struct {
	store Store
	exec  Executor
	cfg   Config
	log   *slog.Logger

	mu      sync.Mutex
	closing bool
	local   map[string]*localJob
	wg      sync.WaitGroup
}

// NewManager builds a Manager. exec runs commands for jobs started on this
// instance; store is shared with other replicas.
func NewManager(store Store, exec Executor, cfg Config) *Manager {
	cfg = cfg.withDefaults()
	return &Manager{
		store: store,
		exec:  exec,
		cfg:   cfg,
		log:   slog.Default().With("component", "sshjob", "instance", cfg.InstanceID),
		local: map[string]*localJob{},
	}
}

// Config returns the effective configuration.
func (m *Manager) Config() Config { return m.cfg }

func (m *Manager) now() time.Time { return m.cfg.Now() }

// localJob is the in-process state of a job owned by this instance.
type localJob struct {
	id     string
	cancel context.CancelCauseFunc

	appendMu sync.Mutex // serialises stream appends to keep stdout/stderr ordered
	cmu      sync.Mutex // guards the counters below
	stdout   int64
	stderr   int64
	truncate bool
}

func (j *localJob) counters() Counters {
	j.cmu.Lock()
	defer j.cmu.Unlock()
	return Counters{StdoutBytes: j.stdout, StderrBytes: j.stderr, Truncated: j.truncate}
}

// StartRequest describes a job to launch. Target must already be resolved
// (and authorised) by the caller.
type StartRequest struct {
	ServerID string
	Target   nlssh.Target
	Command  string
	// Timeout of 0 selects the default.
	Timeout time.Duration
	// Wait is how long to block until the job finishes (0 = return at once).
	Wait time.Duration
	// MaxBytes bounds the output returned by this call (0 = default).
	MaxBytes int
}

// Snapshot is a job's state together with a slice of its output.
type Snapshot struct {
	Meta       Meta
	Stdout     string
	Stderr     string
	NextCursor string
	HasMore    bool
}

func (m *Manager) storeErr(err error) error {
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrTooManyJobs) ||
		errors.Is(err, ErrInvalidArgument) || errors.Is(err, context.Canceled) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrStoreUnavailable, err)
}

func (m *Manager) storeCtx(ctx context.Context, extra time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, m.cfg.StoreTimeout+extra)
}

func (m *Manager) validateRead(maxBytes int) (int, error) {
	if maxBytes < 0 || maxBytes > m.cfg.MaxReadBytes {
		return 0, fmt.Errorf("%w: max_bytes must be between 1 and %d", ErrInvalidArgument, m.cfg.MaxReadBytes)
	}
	if maxBytes == 0 {
		return m.cfg.DefaultReadBytes, nil
	}
	return maxBytes, nil
}

func (m *Manager) validateWait(wait time.Duration) error {
	if wait < 0 || wait > m.cfg.MaxWait {
		return fmt.Errorf("%w: wait_seconds must be between 0 and %d", ErrInvalidArgument, int(m.cfg.MaxWait/time.Second))
	}
	return nil
}

// Start launches a background job and returns its initial snapshot. When
// req.Wait > 0 it blocks until the job ends or the wait elapses and includes
// the output produced so far.
func (m *Manager) Start(ctx context.Context, req StartRequest) (Snapshot, error) {
	if req.ServerID == "" {
		return Snapshot{}, fmt.Errorf("%w: server_id is required", ErrInvalidArgument)
	}
	if strings.TrimSpace(req.Command) == "" {
		return Snapshot{}, fmt.Errorf("%w: command is required", ErrInvalidArgument)
	}
	if req.Timeout < 0 || req.Timeout > m.cfg.MaxTimeout {
		return Snapshot{}, fmt.Errorf("%w: timeout_seconds must be between 1 and %d", ErrInvalidArgument, int(m.cfg.MaxTimeout/time.Second))
	}
	if err := m.validateWait(req.Wait); err != nil {
		return Snapshot{}, err
	}
	maxBytes, err := m.validateRead(req.MaxBytes)
	if err != nil {
		return Snapshot{}, err
	}
	timeout := req.Timeout
	if timeout == 0 {
		timeout = m.cfg.DefaultTimeout
	}

	m.mu.Lock()
	closing := m.closing
	m.mu.Unlock()
	if closing {
		return Snapshot{}, ErrShuttingDown
	}

	if err := m.reapStale(ctx, req.ServerID); err != nil {
		return Snapshot{}, m.storeErr(err)
	}

	now := m.now()
	meta := Meta{
		JobID:          uuid.NewString(),
		ServerID:       req.ServerID,
		Host:           req.Target.Host,
		Command:        truncate(req.Command, m.cfg.CommandDisplayBytes),
		Status:         StatusRunning,
		OwnerInstance:  m.cfg.InstanceID,
		CreatedAt:      now,
		StartedAt:      now,
		HeartbeatAt:    now,
		TimeoutSeconds: int(timeout / time.Second),
	}
	sctx, cancel := m.storeCtx(ctx, 0)
	err = m.store.Create(sctx, meta, m.cfg.MaxActivePerServer)
	cancel()
	if errors.Is(err, ErrTooManyJobs) {
		return Snapshot{}, fmt.Errorf("%w %q (limit %d)", ErrTooManyJobs, req.ServerID, m.cfg.MaxActivePerServer)
	}
	if err != nil {
		return Snapshot{}, m.storeErr(err)
	}

	sctx, cancel = m.storeCtx(ctx, 0)
	cancelCh, release, err := m.store.SubscribeCancel(sctx, meta.JobID)
	cancel()
	if err != nil {
		m.finishNow(meta.JobID, Final{Status: StatusFailed, ExitCode: -1, Error: "subscribe to cancel channel: " + err.Error(), FinishedAt: m.now()})
		return Snapshot{}, m.storeErr(err)
	}

	base, cancelBase := context.WithCancelCause(context.Background())
	job := &localJob{id: meta.JobID, cancel: cancelBase}
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		release()
		cancelBase(errShutdown)
		m.finishNow(meta.JobID, Final{Status: StatusLost, ExitCode: -1, Error: "instance shutting down", FinishedAt: m.now()})
		return Snapshot{}, ErrShuttingDown
	}
	m.local[meta.JobID] = job
	m.wg.Add(1)
	m.mu.Unlock()
	go m.run(base, job, req, timeout, cancelCh, release)

	if req.Wait > 0 {
		if _, err := m.await(ctx, meta.JobID, "", req.Wait, true); err != nil {
			return Snapshot{}, err
		}
	}
	return m.snapshot(ctx, meta.JobID, "", maxBytes)
}

// Get returns the job state and the output after cursor. When wait > 0 and no
// new output is available while the job is running, it blocks until output
// arrives, the job ends, or wait elapses.
func (m *Manager) Get(ctx context.Context, jobID, cursor string, wait time.Duration, maxBytes int) (Snapshot, error) {
	if jobID == "" {
		return Snapshot{}, fmt.Errorf("%w: job_id is required", ErrInvalidArgument)
	}
	if err := ValidateCursor(cursor); err != nil {
		return Snapshot{}, err
	}
	if err := m.validateWait(wait); err != nil {
		return Snapshot{}, err
	}
	maxBytes, err := m.validateRead(maxBytes)
	if err != nil {
		return Snapshot{}, err
	}
	if _, err := m.await(ctx, jobID, cursor, wait, false); err != nil {
		return Snapshot{}, err
	}
	return m.snapshot(ctx, jobID, cursor, maxBytes)
}

// CancelResult is the outcome of [Manager.Cancel].
type CancelResult struct {
	JobID    string
	Status   Status
	Canceled bool
}

// Cancel aborts a running job. It is idempotent: cancelling a job that already
// reached a terminal state returns that state with Canceled false.
func (m *Manager) Cancel(ctx context.Context, jobID string) (CancelResult, error) {
	if jobID == "" {
		return CancelResult{}, fmt.Errorf("%w: job_id is required", ErrInvalidArgument)
	}
	meta, err := m.getMeta(ctx, jobID)
	if err != nil {
		return CancelResult{}, err
	}
	if meta.Status.Terminal() {
		return CancelResult{JobID: jobID, Status: meta.Status}, nil
	}
	m.mu.Lock()
	job := m.local[jobID]
	m.mu.Unlock()
	if job != nil {
		job.cancel(errCanceled)
	}
	sctx, cancel := m.storeCtx(ctx, 0)
	found, err := m.store.RequestCancel(sctx, jobID)
	cancel()
	if err != nil && job == nil {
		return CancelResult{}, m.storeErr(err)
	}
	if !found && job == nil {
		return CancelResult{}, fmt.Errorf("%w: %s", ErrNotFound, jobID)
	}
	meta, err = m.await(ctx, jobID, "", m.cfg.CancelWait, true)
	if err != nil {
		return CancelResult{}, err
	}
	return CancelResult{JobID: jobID, Status: meta.Status, Canceled: meta.Status == StatusCanceled}, nil
}

// ListRequest filters [Manager.List].
type ListRequest struct {
	ServerID string
	Status   Status
	Limit    int
}

const (
	defaultListLimit = 20
	maxListLimit     = 100
	maxListScan      = 1000
)

// List returns job summaries, newest first.
func (m *Manager) List(ctx context.Context, req ListRequest) ([]Meta, error) {
	if req.Status != "" && !req.Status.Valid() {
		return nil, fmt.Errorf("%w: unknown status %q", ErrInvalidArgument, req.Status)
	}
	limit := req.Limit
	switch {
	case limit < 0 || limit > maxListLimit:
		return nil, fmt.Errorf("%w: limit must be between 1 and %d", ErrInvalidArgument, maxListLimit)
	case limit == 0:
		limit = defaultListLimit
	}
	out := []Meta{}
	offset := 0
	for len(out) < limit && offset < maxListScan {
		sctx, cancel := m.storeCtx(ctx, 0)
		ids, err := m.store.ListIDs(sctx, req.ServerID, offset, maxListLimit)
		cancel()
		if err != nil {
			return nil, m.storeErr(err)
		}
		if len(ids) == 0 {
			break
		}
		for _, id := range ids {
			meta, err := m.getMeta(ctx, id)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if req.Status != "" && meta.Status != req.Status {
				continue
			}
			out = append(out, meta)
			if len(out) == limit {
				break
			}
		}
		offset += maxListLimit
	}
	return out, nil
}

// Shutdown stops accepting jobs, aborts the jobs this instance owns and marks
// those that cannot finish within ctx as lost.
func (m *Manager) Shutdown(ctx context.Context) {
	m.mu.Lock()
	m.closing = true
	jobs := make([]*localJob, 0, len(m.local))
	for _, j := range m.local {
		jobs = append(jobs, j)
	}
	m.mu.Unlock()
	for _, j := range jobs {
		j.cancel(errShutdown)
	}
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		for _, j := range jobs {
			m.finishNow(j.id, Final{Status: StatusLost, ExitCode: -1, Error: "instance shut down before the command finished", FinishedAt: m.now()})
		}
	}
}

// getMeta loads a job and converts a running job whose owner stopped
// heartbeating into lost.
func (m *Manager) getMeta(ctx context.Context, jobID string) (Meta, error) {
	sctx, cancel := m.storeCtx(ctx, 0)
	meta, err := m.store.GetMeta(sctx, jobID)
	cancel()
	if errors.Is(err, ErrNotFound) {
		return Meta{}, fmt.Errorf("%w: %s", ErrNotFound, jobID)
	}
	if err != nil {
		return Meta{}, m.storeErr(err)
	}
	m.mu.Lock()
	job := m.local[jobID]
	m.mu.Unlock()
	if meta.Status == StatusRunning {
		if job != nil {
			c := job.counters()
			meta.StdoutBytes, meta.StderrBytes, meta.Truncated = c.StdoutBytes, c.StderrBytes, c.Truncated
		} else if m.now().Sub(meta.HeartbeatAt) > m.cfg.LostAfter {
			final := Final{
				Status: StatusLost, ExitCode: -1, FinishedAt: m.now(),
				StdoutBytes: meta.StdoutBytes, StderrBytes: meta.StderrBytes, Truncated: meta.Truncated,
				Error: fmt.Sprintf("no heartbeat from owner instance for over %s", m.cfg.LostAfter),
			}
			sctx, cancel := m.storeCtx(ctx, 0)
			_, ferr := m.store.Finish(sctx, jobID, final)
			cancel()
			if ferr != nil {
				return Meta{}, m.storeErr(ferr)
			}
			sctx, cancel = m.storeCtx(ctx, 0)
			meta, err = m.store.GetMeta(sctx, jobID)
			cancel()
			if err != nil {
				return Meta{}, m.storeErr(err)
			}
		}
	}
	return meta, nil
}

// await blocks until there is something to report: with untilTerminal it
// waits for the job to end, otherwise also returns as soon as new output
// exists after cursor. It never waits longer than wait.
func (m *Manager) await(ctx context.Context, jobID, cursor string, wait time.Duration, untilTerminal bool) (Meta, error) {
	deadline := time.Now().Add(wait)
	scan := cursor
	for {
		meta, err := m.getMeta(ctx, jobID)
		if err != nil {
			return Meta{}, err
		}
		remaining := time.Until(deadline)
		if meta.Status.Terminal() || remaining <= 0 {
			return meta, nil
		}
		block := remaining
		if block > m.cfg.HeartbeatInterval {
			// Wake periodically so a dead owner is noticed.
			block = m.cfg.HeartbeatInterval
		}
		sctx, cancel := m.storeCtx(ctx, block)
		entries, _, err := m.store.ReadOutput(sctx, jobID, scan, 1, block)
		cancel()
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return Meta{}, fmt.Errorf("%w: %s", ErrNotFound, jobID)
			}
			if ctx.Err() != nil {
				return Meta{}, ctx.Err()
			}
			return Meta{}, m.storeErr(err)
		}
		if len(entries) > 0 {
			if !untilTerminal {
				return m.getMeta(ctx, jobID)
			}
			scan = entries[len(entries)-1].ID
		}
	}
}

// maxEntriesPerRead bounds how many stream records one read inspects.
const maxEntriesPerRead = 1024

// snapshot loads the job state, then the output after cursor. State is read
// first so a terminal state guarantees the output read is complete.
func (m *Manager) snapshot(ctx context.Context, jobID, cursor string, maxBytes int) (Snapshot, error) {
	meta, err := m.getMeta(ctx, jobID)
	if err != nil {
		return Snapshot{}, err
	}
	sctx, cancel := m.storeCtx(ctx, 0)
	entries, more, err := m.store.ReadOutput(sctx, jobID, cursor, maxEntriesPerRead, 0)
	cancel()
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Snapshot{}, fmt.Errorf("%w: %s", ErrNotFound, jobID)
		}
		return Snapshot{}, m.storeErr(err)
	}
	snap := Snapshot{Meta: meta, NextCursor: cursor}
	var stdout, stderr []byte
	used := 0
	for _, e := range entries {
		if e.Stream == StreamControl {
			snap.NextCursor = e.ID
			continue
		}
		if used > 0 && used+len(e.Data) > maxBytes {
			more = true
			break
		}
		used += len(e.Data)
		if e.Stream == StreamStderr {
			stderr = append(stderr, e.Data...)
		} else {
			stdout = append(stdout, e.Data...)
		}
		snap.NextCursor = e.ID
	}
	if snap.NextCursor == "" {
		snap.NextCursor = "0-0"
	}
	snap.Stdout, snap.Stderr, snap.HasMore = string(stdout), string(stderr), more
	return snap, nil
}

// reapStale reclaims concurrency slots held by jobs that are gone or whose
// owner died, so a crash cannot occupy a server's quota forever.
func (m *Manager) reapStale(ctx context.Context, serverID string) error {
	sctx, cancel := m.storeCtx(ctx, 0)
	ids, err := m.store.ActiveJobs(sctx, serverID)
	cancel()
	if err != nil {
		return err
	}
	for _, id := range ids {
		sctx, cancel := m.storeCtx(ctx, 0)
		meta, err := m.store.GetMeta(sctx, id)
		cancel()
		switch {
		case errors.Is(err, ErrNotFound):
			sctx, cancel := m.storeCtx(ctx, 0)
			err = m.store.ReleaseActive(sctx, serverID, id)
			cancel()
			if err != nil {
				return err
			}
		case err != nil:
			return err
		case meta.Status.Terminal():
			sctx, cancel := m.storeCtx(ctx, 0)
			err = m.store.ReleaseActive(sctx, serverID, id)
			cancel()
			if err != nil {
				return err
			}
		default:
			// getMeta converts a stale running job to lost, which
			// releases its slot.
			if _, err := m.getMeta(ctx, id); err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
		}
	}
	return nil
}

// run owns the SSH session of one job until it reaches a terminal state.
func (m *Manager) run(base context.Context, job *localJob, req StartRequest, timeout time.Duration, cancelCh <-chan struct{}, release func()) {
	defer m.wg.Done()
	defer func() {
		m.mu.Lock()
		delete(m.local, job.id)
		m.mu.Unlock()
	}()
	defer release()

	runCtx, stop := context.WithTimeout(base, timeout)
	defer stop()

	watchDone := make(chan struct{})
	var watchWG sync.WaitGroup
	watchWG.Add(2)
	go func() {
		defer watchWG.Done()
		select {
		case <-cancelCh:
			job.cancel(errCanceled)
		case <-watchDone:
		}
	}()
	go func() {
		defer watchWG.Done()
		ticker := time.NewTicker(m.cfg.HeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-watchDone:
				return
			case <-ticker.C:
				sctx, cancel := context.WithTimeout(context.Background(), m.cfg.StoreTimeout)
				state, err := m.store.Heartbeat(sctx, job.id, m.now(), job.counters())
				cancel()
				switch {
				case err != nil:
					m.log.Warn("ssh job heartbeat failed", "job_id", job.id, "error", err.Error())
				case state == HeartbeatCancel:
					job.cancel(errCanceled)
				case state == HeartbeatGone:
					job.cancel(errLost)
				}
			}
		}
	}()

	exit, err := m.exec.ExecStream(runCtx, req.Target, req.Command, func(stream string, p []byte) {
		m.onChunk(job, stream, p)
	})
	close(watchDone)
	watchWG.Wait()

	c := job.counters()
	final := Final{FinishedAt: m.now(), StdoutBytes: c.StdoutBytes, StderrBytes: c.StderrBytes, Truncated: c.Truncated}
	cause := context.Cause(base)
	switch {
	case err == nil && exit == 0:
		final.Status = StatusSucceeded
	case err == nil:
		final.Status, final.ExitCode, final.Error = StatusFailed, exit, fmt.Sprintf("command exited with status %d", exit)
	case errors.Is(cause, errShutdown):
		final.Status, final.ExitCode, final.Error = StatusLost, -1, "instance shut down before the command finished"
	case errors.Is(cause, errLost):
		final.Status, final.ExitCode, final.Error = StatusLost, -1, "job record was lost while the command was running"
	case errors.Is(cause, errCanceled):
		final.Status, final.ExitCode, final.Error = StatusCanceled, -1, "canceled by request"
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		final.Status, final.ExitCode, final.Error = StatusTimedOut, -1, fmt.Sprintf("command timed out after %s", timeout)
	default:
		final.Status, final.ExitCode, final.Error = StatusFailed, -1, err.Error()
	}
	m.finishNow(job.id, final)
	m.log.Info("ssh job finished", "job_id", job.id, "server_id", req.ServerID, "status", final.Status, "exit_code", final.ExitCode)
}

// onChunk stores a block of output, honouring the per-job byte cap. Appends
// are serialised so interleaving of stdout and stderr is preserved.
func (m *Manager) onChunk(job *localJob, stream string, p []byte) {
	job.appendMu.Lock()
	defer job.appendMu.Unlock()
	for len(p) > 0 {
		job.cmu.Lock()
		room := m.cfg.MaxOutputBytes - job.stdout - job.stderr
		if room <= 0 {
			job.truncate = true
			job.cmu.Unlock()
			return
		}
		n := len(p)
		if n > m.cfg.ChunkBytes {
			n = m.cfg.ChunkBytes
		}
		if int64(n) > room {
			n = int(room)
			job.truncate = true
		}
		if stream == StreamStderr {
			job.stderr += int64(n)
		} else {
			job.stdout += int64(n)
		}
		job.cmu.Unlock()

		sctx, cancel := context.WithTimeout(context.Background(), m.cfg.StoreTimeout)
		err := m.store.AppendOutput(sctx, job.id, stream, p[:n])
		cancel()
		if err != nil {
			m.log.Warn("ssh job output append failed", "job_id", job.id, "error", err.Error())
		}
		p = p[n:]
	}
}

// finishNow writes a terminal state, retrying briefly: a failure here would
// leave the job "running" until the lost-heartbeat sweep catches it.
func (m *Manager) finishNow(jobID string, final Final) {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		sctx, cancel := context.WithTimeout(context.Background(), m.cfg.StoreTimeout)
		_, err = m.store.Finish(sctx, jobID, final)
		cancel()
		if err == nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	m.log.Error("ssh job finish failed", "job_id", jobID, "status", final.Status, "error", err.Error())
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	// Avoid cutting a multi-byte rune in half.
	cut := max
	for cut > 0 && !isRuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }
