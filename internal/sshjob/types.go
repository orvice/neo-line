// Package sshjob runs long SSH commands in the background and tracks them in a
// shared store so that any neo-line replica can report progress or cancel a job
// that another replica owns.
//
// The instance that starts a job holds the real SSH session in a goroutine and
// streams stdout/stderr into the [Store]. Other instances only read the store
// and publish cancel requests; the owner reacts by aborting the remote command.
package sshjob

import (
	"context"
	"errors"
	"time"
)

// Status is the lifecycle state of a job. Terminal states are irreversible.
type Status string

const (
	StatusRunning   Status = "running"
	StatusSucceeded Status = "succeeded"
	StatusFailed    Status = "failed"
	StatusTimedOut  Status = "timed_out"
	StatusCanceled  Status = "canceled"
	StatusLost      Status = "lost"
)

// Terminal reports whether s is a final state.
func (s Status) Terminal() bool {
	switch s {
	case StatusSucceeded, StatusFailed, StatusTimedOut, StatusCanceled, StatusLost:
		return true
	}
	return false
}

// Valid reports whether s is a known status.
func (s Status) Valid() bool { return s == StatusRunning || s.Terminal() }

// Stream names stored in output entries.
const (
	StreamStdout = "stdout"
	StreamStderr = "stderr"
	// StreamControl marks non-output entries (for example the terminal
	// marker written to wake blocked readers). Never surfaced to callers.
	StreamControl = "ctl"
)

// Errors returned by the package.
var (
	ErrNotFound        = errors.New("ssh job not found")
	ErrTooManyJobs     = errors.New("too many running ssh jobs on server")
	ErrShuttingDown    = errors.New("ssh job manager is shutting down")
	ErrInvalidArgument = errors.New("invalid argument")
	// ErrStoreUnavailable wraps failures talking to the backing store.
	ErrStoreUnavailable = errors.New("ssh job store unavailable")
)

// Meta is the persisted description of a job.
type Meta struct {
	JobID           string
	ServerID        string
	Host            string
	Command         string // truncated for display
	Status          Status
	ExitCode        int
	Error           string
	OwnerInstance   string
	CreatedAt       time.Time
	StartedAt       time.Time
	FinishedAt      time.Time
	HeartbeatAt     time.Time
	TimeoutSeconds  int
	StdoutBytes     int64
	StderrBytes     int64
	Truncated       bool
	CancelRequested bool
}

// Final is the terminal outcome written by [Store.Finish].
type Final struct {
	Status      Status
	ExitCode    int
	Error       string
	FinishedAt  time.Time
	StdoutBytes int64
	StderrBytes int64
	Truncated   bool
}

// Counters are the live output counters refreshed on every heartbeat.
type Counters struct {
	StdoutBytes int64
	StderrBytes int64
	Truncated   bool
}

// Entry is one record of the output stream. ID is the monotonically
// increasing cursor; pass it back to [Store.ReadOutput] to continue after it.
type Entry struct {
	ID     string
	Stream string
	Data   []byte
}

// HeartbeatState is the outcome of a heartbeat.
type HeartbeatState int

const (
	// HeartbeatOK means the job is still running and no cancel is pending.
	HeartbeatOK HeartbeatState = iota
	// HeartbeatCancel means a cancel was requested for the job.
	HeartbeatCancel
	// HeartbeatGone means the job is no longer running (finished by someone
	// else, for example marked lost) or no longer exists.
	HeartbeatGone
)

// Store abstracts the shared job state. The default implementation is backed by
// Redis; an in-memory implementation is used by tests. All methods must be safe
// for concurrent use.
type Store interface {
	// Create registers a new running job and reserves one of the server's
	// maxActive concurrency slots atomically. It returns ErrTooManyJobs when
	// the server is at its limit.
	Create(ctx context.Context, meta Meta, maxActive int) error
	// GetMeta returns the job metadata or ErrNotFound.
	GetMeta(ctx context.Context, jobID string) (Meta, error)
	// AppendOutput appends one output chunk.
	AppendOutput(ctx context.Context, jobID, stream string, data []byte) error
	// ReadOutput returns up to limit entries (output and control) strictly
	// after cursor ("" means from the beginning) and whether more entries
	// exist beyond them. When no entry is available it blocks for up to wait
	// (0 means do not block) and returns early as soon as one arrives.
	ReadOutput(ctx context.Context, jobID, cursor string, limit int, wait time.Duration) (entries []Entry, more bool, err error)
	// Finish atomically moves a running job to a terminal state, releases its
	// concurrency slot, wakes blocked readers and applies the retention TTL.
	// It returns false, without changing anything, when the job is not
	// running (already terminal, or missing).
	Finish(ctx context.Context, jobID string, final Final) (bool, error)
	// Heartbeat refreshes heartbeat_at and the live counters of a running job.
	Heartbeat(ctx context.Context, jobID string, at time.Time, c Counters) (HeartbeatState, error)
	// RequestCancel flags a running job for cancellation and notifies its
	// owner. It reports whether a job record existed.
	RequestCancel(ctx context.Context, jobID string) (bool, error)
	// SubscribeCancel returns a channel that receives a value when a cancel is
	// published for jobID. The subscription is active when this call
	// returns. The returned func releases it.
	SubscribeCancel(ctx context.Context, jobID string) (<-chan struct{}, func(), error)
	// ActiveJobs lists the job ids currently holding a slot on a server.
	ActiveJobs(ctx context.Context, serverID string) ([]string, error)
	// ReleaseActive frees a slot without touching the job record. Used to
	// reclaim slots whose job record is gone.
	ReleaseActive(ctx context.Context, serverID, jobID string) error
	// ListIDs returns job ids newest first, optionally scoped to a server,
	// skipping offset entries. Ids whose records expired are pruned.
	ListIDs(ctx context.Context, serverID string, offset, count int) ([]string, error)
}
