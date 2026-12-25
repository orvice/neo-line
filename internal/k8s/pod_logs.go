package k8s

import (
	"context"
	"fmt"
	"io"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Pod log safety limits.
//
// A log read is the one operation in this feature whose response size is chosen
// by the cluster rather than the caller: a crashing container can produce
// megabytes in seconds. Both a line cap and a byte cap are enforced, and the
// byte cap is applied while reading so a huge log is never fully buffered.
const (
	// DefaultPodLogTailLines is the line count used when a caller names none.
	DefaultPodLogTailLines uint32 = 200
	// MaxPodLogTailLines bounds a caller-requested line count.
	MaxPodLogTailLines uint32 = 2000
	// MaxPodLogBytes bounds the returned content. It is the hard ceiling: content
	// is truncated at this size and Truncated is set, so a caller can tell an
	// incomplete log from a short one.
	MaxPodLogBytes int64 = 1 << 20 // 1 MiB
	// maxPodLogSinceSeconds bounds a caller-requested time window.
	maxPodLogSinceSeconds int64 = 7 * 24 * 60 * 60 // 7 days
)

// PodLogRequest is one container log read request.
type PodLogRequest struct {
	Namespace string
	PodName   string
	Container string
	// Previous selects the container's previous terminated run.
	Previous bool
	// TailLines is clamped to MaxPodLogTailLines; zero means the default.
	TailLines uint32
	// SinceSeconds bounds how far back to read. Zero means unbounded (subject to
	// TailLines).
	SinceSeconds int64
}

// GetPodLogs reads one container's log.
//
// The container is validated against the pod's declared containers before any
// read, so a typo produces a precise "container not found" rather than the API
// server's generic error. A previous-run read is validated too: when the
// container has no previous terminated instance, the caller gets a clear
// explanation instead of an empty log that looks like a quiet container.
func GetPodLogs(ctx context.Context, client kubernetes.Interface, req PodLogRequest) (PodLogs, error) {
	if client == nil {
		return PodLogs{}, ErrRegistryNotConfigured
	}
	if strings.TrimSpace(req.Namespace) == "" {
		return PodLogs{}, ErrNamespaceRequired
	}
	if strings.TrimSpace(req.PodName) == "" {
		return PodLogs{}, ErrResourceNotFound
	}

	pod, err := client.CoreV1().Pods(req.Namespace).Get(ctx, req.PodName, metav1.GetOptions{})
	if err != nil {
		return PodLogs{}, err
	}

	container, err := resolveContainer(pod, req.Container)
	if err != nil {
		return PodLogs{}, err
	}
	if req.Previous {
		if err := checkPreviousRunAvailable(pod, container); err != nil {
			return PodLogs{}, err
		}
	}

	tailLines := req.TailLines
	if tailLines == 0 {
		tailLines = DefaultPodLogTailLines
	}
	if tailLines > MaxPodLogTailLines {
		tailLines = MaxPodLogTailLines
	}
	tail := int64(tailLines)
	options := &corev1.PodLogOptions{
		Container: container,
		Previous:  req.Previous,
		TailLines: &tail,
	}
	if req.SinceSeconds > 0 {
		since := req.SinceSeconds
		if since > maxPodLogSinceSeconds {
			since = maxPodLogSinceSeconds
		}
		options.SinceSeconds = &since
	}

	stream, err := client.CoreV1().Pods(req.Namespace).GetLogs(req.PodName, options).Stream(ctx)
	if err != nil {
		// The API server's message can embed the request URL, a token-file path or
		// the response body, so it is classified and dropped rather than surfaced.
		// A log read that fails at the transport or credential layer is an
		// availability problem, not a log-specific one.
		return PodLogs{}, logStreamError(err)
	}
	defer func() { _ = stream.Close() }()

	// Read at most MaxPodLogBytes+1 so the extra byte proves truncation without
	// buffering the rest of a runaway log.
	limited, truncated, err := readCappedLog(stream)
	if err != nil {
		// A read failure mid-stream is the same class as a failure to open it: the
		// upstream connection broke. The raw error names hosts and is dropped.
		return PodLogs{}, ErrClusterAPIUnavailable
	}
	content := string(limited)

	return PodLogs{
		PodName:   req.PodName,
		Container: container,
		Previous:  req.Previous,
		Content:   content,
		Truncated: truncated,
		ByteSize:  int64(len(limited)),
		LineCount: int32(countLines(content)),
	}, nil
}

// readCappedLog reads at most MaxPodLogBytes from r and reports whether there was
// more.
//
// The limit is enforced on the reader, not on the buffered result: a container
// crash-looping at startup can emit gigabytes in seconds, and reading it all and
// then slicing would still exhaust memory. Reading one byte past the cap is what
// makes truncation detectable without consuming the remainder.
func readCappedLog(r io.Reader) ([]byte, bool, error) {
	limited, err := io.ReadAll(io.LimitReader(r, MaxPodLogBytes+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(limited)) > MaxPodLogBytes {
		return limited[:MaxPodLogBytes], true, nil
	}
	return limited, false, nil
}

// logStreamError classifies a failure to open a log stream.
//
// A 400 from the API server means the log options were rejected (a previous run
// that does not exist, a container that is not running), which is a precondition
// failure the caller can understand. Everything else is an availability or
// credential problem and is reported as such.
func logStreamError(err error) error {
	if apierrors.IsBadRequest(err) {
		return ErrPodLogsUnavailable
	}
	return classifyUpstreamError(err)
}

// resolveContainer validates the requested container against the pod.
//
// An empty request resolves to the pod's only container when there is exactly one,
// which is the common case and removes a needless argument. With more than one
// container the caller must name it: guessing would read the wrong log.
//
// Init containers are included. A pod's init container can crash-loop before any
// regular container starts, and its logs are exactly what that failure needs;
// checkPreviousRunAvailable already inspects init container statuses, so excluding
// them here would make the two halves of a log read disagree about which containers
// exist.
func resolveContainer(pod *corev1.Pod, requested string) (string, error) {
	requested = strings.TrimSpace(requested)
	names := make([]string, 0, len(pod.Spec.Containers)+len(pod.Spec.InitContainers))
	for _, container := range pod.Spec.Containers {
		names = append(names, container.Name)
	}
	for _, container := range pod.Spec.InitContainers {
		names = append(names, container.Name)
	}

	if requested == "" {
		if len(names) == 1 {
			return names[0], nil
		}
		return "", fmt.Errorf("%w: container is required; the pod has %d containers (%s)", ErrContainerNotFound, len(names), strings.Join(names, ", "))
	}
	for _, name := range names {
		if name == requested {
			return name, nil
		}
	}
	return "", fmt.Errorf("%w: %q is not a container of pod %q; available: %s", ErrContainerNotFound, requested, pod.Name, strings.Join(names, ", "))
}

// checkPreviousRunAvailable reports whether the container has a previous
// terminated run.
//
// Kubernetes itself answers a previous-log request with an error when no previous
// instance exists, but that message is generic and often read as a permissions
// problem. Checking the status first lets this feature say precisely what is
// missing.
func checkPreviousRunAvailable(pod *corev1.Pod, container string) error {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name != container {
			continue
		}
		if status.LastTerminationState.Terminated != nil {
			return nil
		}
		if status.RestartCount == 0 {
			return fmt.Errorf("%w: container %q has not restarted, so it has no previous run to read", ErrPodLogsUnavailable, container)
		}
		// A restart count without a recorded termination state happens when the
		// status was reaped; let the API server answer rather than guessing.
		return nil
	}
	for _, status := range pod.Status.InitContainerStatuses {
		if status.Name != container {
			continue
		}
		if status.LastTerminationState.Terminated != nil {
			return nil
		}
		return fmt.Errorf("%w: init container %q has no previous run to read", ErrPodLogsUnavailable, container)
	}
	// No status for the container at all: the pod has not started it, so there is
	// no previous run.
	return fmt.Errorf("%w: container %q has no recorded status yet, so it has no previous run to read", ErrPodLogsUnavailable, container)
}

// countLines counts log lines. A trailing newline does not create an extra empty
// line, which is what an operator expects from a line count.
func countLines(content string) int {
	if content == "" {
		return 0
	}
	lines := strings.Count(content, "\n")
	if !strings.HasSuffix(content, "\n") {
		lines++
	}
	return lines
}

// sanitizeAPIMessage bounds and cleans an API server error message before it is
// included in a response.
//
// The message is kept because it is what tells an operator "container is waiting
// to start", but it is truncated so a pathological message cannot become the
// response, and newlines are collapsed so it stays one line.
func sanitizeAPIMessage(message string) string {
	const maxLen = 300
	cleaned := strings.Join(strings.Fields(message), " ")
	if len(cleaned) > maxLen {
		cleaned = cleaned[:maxLen] + "…"
	}
	return cleaned
}
