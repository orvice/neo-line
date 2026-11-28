package ssh

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/orvice/neo-line/internal/ssh/sshtest"
)

func newStreamRunner(t *testing.T) (*Runner, *sshtest.Server, Target) {
	t.Helper()
	srv := sshtest.Start(t)
	runner, err := New(Config{KeyPath: srv.KeyPath, InsecureSkipHostKey: true, User: "tester"})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return runner, srv, Target{Host: "127.0.0.1", Port: srv.Port}
}

type collector struct {
	mu     sync.Mutex
	stdout strings.Builder
	stderr strings.Builder
}

func (c *collector) onChunk(stream string, p []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if stream == StreamStderr {
		c.stderr.Write(p)
	} else {
		c.stdout.Write(p)
	}
}

func (c *collector) out() (string, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stdout.String(), c.stderr.String()
}

func TestExecStreamSeparatesStreamsAndReturnsExit(t *testing.T) {
	runner, _, target := newStreamRunner(t)
	var c collector
	code, err := runner.ExecStream(t.Context(), target, "out hello; err oops; exit 3", c.onChunk)
	if err != nil {
		t.Fatalf("ExecStream() error = %v", err)
	}
	if code != 3 {
		t.Fatalf("exit code = %d, want 3", code)
	}
	stdout, stderr := c.out()
	if stdout != "hello\n" || stderr != "oops\n" {
		t.Fatalf("stdout=%q stderr=%q", stdout, stderr)
	}
}

func TestExecStreamDeliversOutputWhileRunning(t *testing.T) {
	runner, _, target := newStreamRunner(t)
	first := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = runner.ExecStream(t.Context(), target, "out first; sleep 400ms; out second", func(_ string, p []byte) {
			if strings.Contains(string(p), "first") {
				select {
				case first <- struct{}{}:
				default:
				}
			}
		})
	}()
	select {
	case <-first:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("first chunk was not delivered before the command finished")
	}
	<-done
}

func TestExecStreamCancelAbortsRemoteCommand(t *testing.T) {
	runner, srv, target := newStreamRunner(t)
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := runner.ExecStream(ctx, target, "out started; sleep 30s", nil)
	if err == nil || ctx.Err() == nil {
		t.Fatalf("ExecStream() error = %v, want cancellation", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("cancel took %s", time.Since(start))
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(srv.Aborted()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(srv.Aborted()) != 1 {
		t.Fatalf("server aborted = %v, want the command to be cut short", srv.Aborted())
	}
}

func TestExecStreamDisabledAndMissingHost(t *testing.T) {
	var nilRunner *Runner
	if _, err := nilRunner.ExecStream(t.Context(), Target{Host: "x"}, "true", nil); err != ErrDisabled {
		t.Fatalf("error = %v, want ErrDisabled", err)
	}
	if _, err := (&Runner{}).ExecStream(t.Context(), Target{}, "true", nil); err == nil {
		t.Fatal("expected error for empty host")
	}
}

func TestExecStreamDialFailure(t *testing.T) {
	runner, _, _ := newStreamRunner(t)
	_, err := runner.ExecStream(t.Context(), Target{Host: "127.0.0.1", Port: 1}, "true", nil)
	if err == nil {
		t.Fatal("expected dial error")
	}
}
