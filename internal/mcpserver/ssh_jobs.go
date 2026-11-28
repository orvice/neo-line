package mcpserver

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orvice/neo-line/internal/sshjob"
)

type sshExecStartInput struct {
	ServerID       string `json:"server_id" jsonschema:"the server id to run the command on"`
	Command        string `json:"command" jsonschema:"the shell command to execute on the remote host in the background"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" jsonschema:"job runtime limit in seconds, 1-3600, defaults to 600"`
	WaitSeconds    int    `json:"wait_seconds,omitempty" jsonschema:"optionally wait up to this many seconds (0-25) for the job to finish and return its output in the same call; defaults to 0"`
}

type sshJobGetInput struct {
	JobID       string `json:"job_id" jsonschema:"the job id returned by ssh_exec_start"`
	Cursor      string `json:"cursor,omitempty" jsonschema:"the next_cursor from the previous response; empty reads from the start of the output"`
	WaitSeconds int    `json:"wait_seconds,omitempty" jsonschema:"long-poll up to this many seconds (0-25) for new output or job completion; defaults to 0"`
	MaxBytes    int    `json:"max_bytes,omitempty" jsonschema:"maximum output bytes to return, up to 262144, defaults to 65536"`
}

type sshJobCancelInput struct {
	JobID string `json:"job_id" jsonschema:"the job id to cancel"`
}

type sshJobListInput struct {
	ServerID string `json:"server_id,omitempty" jsonschema:"only list jobs of this server"`
	Status   string `json:"status,omitempty" jsonschema:"only list jobs in this status: running, succeeded, failed, timed_out, canceled or lost"`
	Limit    int    `json:"limit,omitempty" jsonschema:"max jobs to return, 1-100, defaults to 20"`
}

// sshJobOutput is shared by ssh_exec_start and ssh_job_get. Timestamps are
// RFC3339; exit_code is only present once the job has finished.
type sshJobOutput struct {
	JobID       string `json:"job_id"`
	ServerID    string `json:"server_id"`
	Host        string `json:"host"`
	Command     string `json:"command,omitempty"`
	Status      string `json:"status"`
	ExitCode    *int   `json:"exit_code,omitempty"`
	Error       string `json:"error,omitempty"`
	Stdout      string `json:"stdout"`
	Stderr      string `json:"stderr"`
	NextCursor  string `json:"next_cursor"`
	HasMore     bool   `json:"has_more"`
	Truncated   bool   `json:"truncated"`
	StartedAt   string `json:"started_at,omitempty"`
	FinishedAt  string `json:"finished_at,omitempty"`
	HeartbeatAt string `json:"heartbeat_at,omitempty"`
}

type sshJobCancelOutput struct {
	JobID    string `json:"job_id"`
	Status   string `json:"status"`
	Canceled bool   `json:"canceled"`
}

type sshJobSummary struct {
	JobID       string `json:"job_id"`
	ServerID    string `json:"server_id"`
	Host        string `json:"host"`
	Command     string `json:"command"`
	Status      string `json:"status"`
	ExitCode    *int   `json:"exit_code,omitempty"`
	Error       string `json:"error,omitempty"`
	StdoutBytes int64  `json:"stdout_bytes"`
	StderrBytes int64  `json:"stderr_bytes"`
	Truncated   bool   `json:"truncated"`
	CreatedAt   string `json:"created_at"`
	StartedAt   string `json:"started_at,omitempty"`
	FinishedAt  string `json:"finished_at,omitempty"`
}

type sshJobListOutput struct {
	Jobs []sshJobSummary `json:"jobs"`
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func exitCodeOf(m sshjob.Meta) *int {
	// Jobs that never produced an exit status (running, timed out, canceled,
	// lost, connection failures) carry a negative internal marker.
	if !m.Status.Terminal() || m.ExitCode < 0 {
		return nil
	}
	code := m.ExitCode
	return &code
}

func jobOutput(s sshjob.Snapshot, withDetail bool) sshJobOutput {
	m := s.Meta
	out := sshJobOutput{
		JobID:      m.JobID,
		ServerID:   m.ServerID,
		Host:       m.Host,
		Status:     string(m.Status),
		ExitCode:   exitCodeOf(m),
		Error:      m.Error,
		Stdout:     s.Stdout,
		Stderr:     s.Stderr,
		NextCursor: s.NextCursor,
		HasMore:    s.HasMore,
		Truncated:  m.Truncated,
		StartedAt:  formatTime(m.StartedAt),
		FinishedAt: formatTime(m.FinishedAt),
	}
	if withDetail {
		out.Command = m.Command
		out.HeartbeatAt = formatTime(m.HeartbeatAt)
	}
	return out
}

func (t *tools) sshExecStart(ctx context.Context, _ *mcp.CallToolRequest, in sshExecStartInput) (*mcp.CallToolResult, sshJobOutput, error) {
	target, err := t.sshTarget(ctx, in.ServerID)
	if err != nil {
		return nil, sshJobOutput{}, err
	}
	snap, err := t.jobs.Start(ctx, sshjob.StartRequest{
		ServerID: in.ServerID,
		Target:   target,
		Command:  in.Command,
		Timeout:  time.Duration(in.TimeoutSeconds) * time.Second,
		Wait:     time.Duration(in.WaitSeconds) * time.Second,
	})
	if err != nil {
		return nil, sshJobOutput{}, err
	}
	return nil, jobOutput(snap, false), nil
}

func (t *tools) sshJobGet(ctx context.Context, _ *mcp.CallToolRequest, in sshJobGetInput) (*mcp.CallToolResult, sshJobOutput, error) {
	snap, err := t.jobs.Get(ctx, in.JobID, in.Cursor, time.Duration(in.WaitSeconds)*time.Second, in.MaxBytes)
	if err != nil {
		return nil, sshJobOutput{}, err
	}
	return nil, jobOutput(snap, true), nil
}

func (t *tools) sshJobCancel(ctx context.Context, _ *mcp.CallToolRequest, in sshJobCancelInput) (*mcp.CallToolResult, sshJobCancelOutput, error) {
	res, err := t.jobs.Cancel(ctx, in.JobID)
	if err != nil {
		return nil, sshJobCancelOutput{}, err
	}
	return nil, sshJobCancelOutput{JobID: res.JobID, Status: string(res.Status), Canceled: res.Canceled}, nil
}

func (t *tools) sshJobList(ctx context.Context, _ *mcp.CallToolRequest, in sshJobListInput) (*mcp.CallToolResult, sshJobListOutput, error) {
	metas, err := t.jobs.List(ctx, sshjob.ListRequest{ServerID: in.ServerID, Status: sshjob.Status(in.Status), Limit: in.Limit})
	if err != nil {
		return nil, sshJobListOutput{}, err
	}
	out := sshJobListOutput{Jobs: make([]sshJobSummary, 0, len(metas))}
	for _, m := range metas {
		out.Jobs = append(out.Jobs, sshJobSummary{
			JobID: m.JobID, ServerID: m.ServerID, Host: m.Host, Command: m.Command,
			Status: string(m.Status), ExitCode: exitCodeOf(m), Error: m.Error,
			StdoutBytes: m.StdoutBytes, StderrBytes: m.StderrBytes, Truncated: m.Truncated,
			CreatedAt: formatTime(m.CreatedAt), StartedAt: formatTime(m.StartedAt), FinishedAt: formatTime(m.FinishedAt),
		})
	}
	return nil, out, nil
}
