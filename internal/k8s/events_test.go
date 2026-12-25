package k8s

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// The B4 regression: eventView must not overwrite a Series count with 1.
//
// Kubernetes 1.25+ reports a repeated event's occurrence count in Event.Series
// rather than the legacy Event.Count. The conversion read the legacy field in both
// places, so a Series count was always replaced by the single-occurrence default
// and every repeated Warning/Normal event showed count 1 in the triage view.

// TestEventViewUsesSeriesCount proves the modern Series count survives.
func TestEventViewUsesSeriesCount(t *testing.T) {
	event := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "e1", Namespace: "prod"},
		InvolvedObject: corev1.ObjectReference{Kind: "Deployment", Namespace: "prod", Name: "api", UID: types.UID("u1")},
		Reason:         "BackOff",
		Type:           corev1.EventTypeWarning,
		// The legacy count is absent, which is what a modern client reports.
		Count: 0,
		Series: &corev1.EventSeries{
			Count:            7,
			LastObservedTime: metav1.NewMicroTime(time.Now()),
		},
	}
	view := eventView(event)
	if view.Count != 7 {
		t.Fatalf("count = %d, want the Series count 7; the legacy count must not override it", view.Count)
	}
}

// TestEventViewNormalisesAbsentCount proves a genuinely count-less event still reads
// as one occurrence, so the fallback is not lost by the fix.
func TestEventViewNormalisesAbsentCount(t *testing.T) {
	event := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "e2", Namespace: "prod"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Namespace: "prod", Name: "api-0"},
		Reason:         "Started",
		Type:           corev1.EventTypeNormal,
		Count:          0,
		Series:         nil,
	}
	view := eventView(event)
	if view.Count != 1 {
		t.Fatalf("count = %d, want 1 for an event with no count and no series", view.Count)
	}
}

// TestEventViewPrefersLegacyCountWhenPresent proves the legacy field still wins when
// it is populated, so older clusters keep reporting accurate counts.
func TestEventViewPrefersLegacyCountWhenPresent(t *testing.T) {
	event := &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "e3", Namespace: "prod"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Namespace: "prod", Name: "api-0"},
		Count:          5,
		Series:         &corev1.EventSeries{Count: 99},
	}
	view := eventView(event)
	if view.Count != 5 {
		t.Fatalf("count = %d, want the legacy count 5", view.Count)
	}
}
