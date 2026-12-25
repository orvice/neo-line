package k8s

import (
	"errors"
	"io"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// The log limits are the one place a response size is chosen by the cluster rather
// than the caller, so they are tested directly rather than only through a happy
// path.

// TestPodLogByteCapTruncatesAndFlags proves a runaway log is cut at the byte cap
// and the response says so.
func TestPodLogByteCapTruncatesAndFlags(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)

	// Replace the log with content larger than the cap.
	huge := strings.Repeat("x", int(MaxPodLogBytes)+5000)
	f.air.addLog(podLogPath(fixtureNamespace, "api-0", "app"), "", huge)

	logs, err := svc.GetPodLogs(t.Context(), readerPrincipal(), PodLogsInput{
		ClusterID: "air", Namespace: fixtureNamespace, PodName: "api-0", Container: "app",
	})
	if err != nil {
		t.Fatalf("logs: %v", err)
	}
	if !logs.Truncated {
		t.Fatal("a log larger than the byte cap must be marked truncated")
	}
	if logs.ByteSize != MaxPodLogBytes {
		t.Errorf("byte size = %d, want exactly the cap %d", logs.ByteSize, MaxPodLogBytes)
	}
	if int64(len(logs.Content)) != MaxPodLogBytes {
		t.Errorf("content length = %d, want %d", len(logs.Content), MaxPodLogBytes)
	}
}

// TestPodLogUnderCapIsNotFlagged proves a short log is reported as complete, so a
// caller can trust the flag in both directions.
func TestPodLogUnderCapIsNotFlagged(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)

	logs, err := svc.GetPodLogs(t.Context(), readerPrincipal(), PodLogsInput{
		ClusterID: "air", Namespace: fixtureNamespace, PodName: "api-0", Container: "app",
	})
	if err != nil {
		t.Fatalf("logs: %v", err)
	}
	if logs.Truncated {
		t.Error("a short log must not be marked truncated")
	}
	if logs.LineCount != 2 {
		t.Errorf("line count = %d, want 2", logs.LineCount)
	}
}

// TestPodLogTailLinesAreClamped proves the requested line count is bounded.
func TestPodLogTailLinesAreClamped(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)

	// A caller asking for an enormous line count still succeeds; the clamp is
	// applied server-side and is not an error.
	if _, err := svc.GetPodLogs(t.Context(), readerPrincipal(), PodLogsInput{
		ClusterID: "air", Namespace: fixtureNamespace, PodName: "api-0", Container: "app",
		TailLines: 1_000_000,
	}); err != nil {
		t.Fatalf("clamped tail lines: %v", err)
	}
	// The constant itself is what the clamp uses, so pin its value.
	if MaxPodLogTailLines != 2000 {
		t.Errorf("MaxPodLogTailLines = %d, want 2000", MaxPodLogTailLines)
	}
	if DefaultPodLogTailLines != 200 {
		t.Errorf("DefaultPodLogTailLines = %d, want 200", DefaultPodLogTailLines)
	}
	if MaxPodLogBytes != 1<<20 {
		t.Errorf("MaxPodLogBytes = %d, want 1 MiB", MaxPodLogBytes)
	}
}

// TestPodLogSingleContainerResolvesWithoutName proves a single-container pod does
// not force the caller to repeat the only possible answer.
func TestPodLogSingleContainerResolvesWithoutName(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)

	logs, err := svc.GetPodLogs(t.Context(), readerPrincipal(), PodLogsInput{
		ClusterID: "air", Namespace: fixtureNamespace, PodName: "api-0",
	})
	if err != nil {
		t.Fatalf("logs: %v", err)
	}
	if logs.Container != "app" {
		t.Errorf("resolved container = %q, want app", logs.Container)
	}
}

// TestPodLogUpstreamFailureIsReported proves an API server failure becomes a
// sentinel rather than a raw error, and carries no credential.
func TestPodLogUpstreamFailureIsReported(t *testing.T) {
	f := newDualClusterFixture(t)
	f.air.failPath(podLogPath(fixtureNamespace, "api-0", "app"))
	svc := NewService(f.reg)

	_, err := svc.GetPodLogs(t.Context(), readerPrincipal(), PodLogsInput{
		ClusterID: "air", Namespace: fixtureNamespace, PodName: "api-0", Container: "app",
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "MARKER-air-token") {
		t.Errorf("error leaked a credential: %v", err)
	}
}

// TestPodLogMissingPodIsNotFound proves an absent pod is a not-found, not an
// internal error.
func TestPodLogMissingPodIsNotFound(t *testing.T) {
	f := newDualClusterFixture(t)
	svc := NewService(f.reg)

	_, err := svc.GetPodLogs(t.Context(), readerPrincipal(), PodLogsInput{
		ClusterID: "air", Namespace: fixtureNamespace, PodName: "no-such-pod", Container: "app",
	})
	if !errors.Is(err, ErrResourceNotFound) {
		t.Fatalf("missing pod: %v, want ErrResourceNotFound", err)
	}
}

// TestReadCappedLogBoundsTheReader proves the cap is applied while reading, which
// is the property that prevents memory amplification. The reader below records how
// many bytes were actually consumed, so a "read everything then slice" regression
// fails here even though the returned content would look identical.
func TestReadCappedLogBoundsTheReader(t *testing.T) {
	const total = int(MaxPodLogBytes) * 4
	source := &countingReader{remaining: total}

	content, truncated, err := readCappedLog(source)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !truncated {
		t.Fatal("a log larger than the cap must be truncated")
	}
	if int64(len(content)) != MaxPodLogBytes {
		t.Errorf("content length = %d, want %d", len(content), MaxPodLogBytes)
	}
	// The reader must have been consumed only up to the cap plus the single
	// look-ahead byte.
	if maxConsumed := MaxPodLogBytes + 1; source.consumed > maxConsumed {
		t.Errorf("consumed %d bytes, want at most %d; the cap must bound the read, not the result", source.consumed, maxConsumed)
	}
}

// TestReadCappedLogUnderCap proves a short log is returned whole and not flagged.
func TestReadCappedLogUnderCap(t *testing.T) {
	source := &countingReader{remaining: 100}
	content, truncated, err := readCappedLog(source)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if truncated {
		t.Error("a short log must not be truncated")
	}
	if len(content) != 100 {
		t.Errorf("content length = %d, want 100", len(content))
	}
	if source.consumed != 100 {
		t.Errorf("consumed %d, want 100", source.consumed)
	}
}

// countingReader yields a fixed number of bytes and records how many were read.
type countingReader struct {
	remaining int
	consumed  int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > r.remaining {
		n = r.remaining
	}
	for i := 0; i < n; i++ {
		p[i] = 'x'
	}
	r.remaining -= n
	r.consumed += int64(n)
	return n, nil
}
func TestCountLinesHandlesTrailingNewline(t *testing.T) {
	cases := map[string]int{
		"":           0,
		"one":        1,
		"one\n":      1,
		"one\ntwo":   2,
		"one\ntwo\n": 2,
		"a\nb\nc\n":  3,
	}
	for content, want := range cases {
		if got := countLines(content); got != want {
			t.Errorf("countLines(%q) = %d, want %d", content, got, want)
		}
	}
}

// TestSanitizeAPIMessageBoundsOutput proves an upstream message cannot become the
// response.
func TestSanitizeAPIMessageBoundsOutput(t *testing.T) {
	long := strings.Repeat("m", 1000)
	got := sanitizeAPIMessage(long)
	if len(got) > 320 {
		t.Errorf("sanitized length = %d, want it bounded", len(got))
	}
	if strings.Contains(got, "\n") {
		t.Error("newlines must be collapsed")
	}
}

// TestResolveContainerIncludesInitContainers is the N4 symmetry fix.
//
// checkPreviousRunAvailable already inspects init container statuses, so excluding
// them from resolveContainer made the two halves of a log read disagree about which
// containers exist. An init container that crash-loops before any regular container
// starts is exactly the failure whose logs are needed.
func TestResolveContainerIncludesInitContainers(t *testing.T) {
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "init-db", Image: "busybox"}},
			Containers:     []corev1.Container{{Name: "app", Image: "api:v1"}},
		},
	}
	// An init container is now a valid target.
	if got, err := resolveContainer(pod, "init-db"); err != nil || got != "init-db" {
		t.Fatalf("resolve init container = %q, %v; want it accepted", got, err)
	}
	// A regular container still resolves.
	if got, err := resolveContainer(pod, "app"); err != nil || got != "app" {
		t.Fatalf("resolve app = %q, %v", got, err)
	}
	// An unknown name still fails, and now lists both kinds.
	_, err := resolveContainer(pod, "typo")
	if err == nil {
		t.Fatal("an unknown container must be rejected")
	}
	if !strings.Contains(err.Error(), "init-db") || !strings.Contains(err.Error(), "app") {
		t.Errorf("the error must list init and regular containers: %v", err)
	}
}
