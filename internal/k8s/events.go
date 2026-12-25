package k8s

import (
	"context"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// ListResourceEvents returns the Kubernetes Events associated with one resource,
// most recent first.
//
// Events are matched by involved object, not by a label selector: an event's
// InvolvedObject is the only reliable link, and a UID match (when the caller
// supplies one) prevents events from a deleted and recreated object with the same
// name from being mixed in.
//
// For a cluster-scoped kind the namespace argument is empty and the search spans
// every namespace, because a cluster-scoped object's events are recorded in the
// namespace of whatever controller emitted them — usually "default" but not
// guaranteed.
func ListResourceEvents(ctx context.Context, client kubernetes.Interface, kind Kind, namespace, name, uid string, pageSize uint32, pageToken string) (Page[Event], error) {
	if client == nil {
		return Page[Event]{}, ErrRegistryNotConfigured
	}
	if !kind.Supported() {
		return Page[Event]{}, ErrKindUnsupported
	}
	if strings.TrimSpace(name) == "" {
		return Page[Event]{}, ErrResourceNotFound
	}
	offset, err := parsePageToken(pageToken)
	if err != nil {
		return Page[Event]{}, err
	}
	size := normalizePageSize(pageSize)

	// A namespaced resource's events live in its namespace. A cluster-scoped
	// resource's events can live anywhere, so the search is cluster-wide.
	searchNamespace := namespace
	if !kind.Namespaced() {
		searchNamespace = metav1.NamespaceAll
	}
	list, err := client.CoreV1().Events(searchNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return Page[Event]{}, err
	}

	matches := make([]Event, 0)
	for i := range list.Items {
		event := &list.Items[i]
		if !eventMatches(event, kind, name, uid) {
			continue
		}
		matches = append(matches, eventView(event))
	}
	// Most recent first. LastTimestamp is the primary key; FirstTimestamp breaks
	// ties for events that were created together and never repeated.
	sort.SliceStable(matches, func(i, j int) bool {
		left, right := eventTime(matches[i]), eventTime(matches[j])
		if !left.Equal(right) {
			return left.After(right)
		}
		return matches[i].Reason < matches[j].Reason
	})
	return slicePage(matches, offset, size), nil
}

// eventMatches reports whether an event's involved object is the requested one.
func eventMatches(event *corev1.Event, kind Kind, name, uid string) bool {
	involved := event.InvolvedObject
	if !strings.EqualFold(involved.Kind, string(kind)) {
		return false
	}
	if involved.Name != name {
		return false
	}
	if uid != "" && string(involved.UID) != uid {
		return false
	}
	return true
}

// eventTime returns the timestamp an event should be sorted by. LastTimestamp is
// deprecated but still populated by many controllers, so it is preferred when set
// and FirstTimestamp is the fallback.
func eventTime(event Event) time.Time {
	if event.LastTimestamp != nil {
		return *event.LastTimestamp
	}
	if event.FirstTimestamp != nil {
		return *event.FirstTimestamp
	}
	return time.Time{}
}

// eventSourceName renders the component that reported an event.
//
// Core/v1 Event carries both the legacy Source.Component and the newer
// ReportingController. The legacy field is still what most controllers set, so it
// wins when present and the newer field is the fallback.
func eventSourceName(event *corev1.Event) string {
	if event.Source.Component != "" {
		return event.Source.Component
	}
	return event.ReportingController
}

// eventView reduces an event to the fields an operator reads.
func eventView(event *corev1.Event) Event {
	out := Event{
		Namespace:          event.Namespace,
		Type:               event.Type,
		Reason:             event.Reason,
		Message:            event.Message,
		Count:              event.Count,
		InvolvedKind:       event.InvolvedObject.Kind,
		InvolvedNamespace:  event.InvolvedObject.Namespace,
		InvolvedName:       event.InvolvedObject.Name,
		InvolvedUID:        string(event.InvolvedObject.UID),
		ReportingComponent: eventSourceName(event),
	}
	// EventTime is the modern field; LastTimestamp/FirstTimestamp are the legacy
	// pair. Prefer whichever is populated so a mixed-version cluster still sorts.
	if !event.EventTime.IsZero() {
		utc := event.EventTime.UTC()
		out.LastTimestamp = &utc
		out.FirstTimestamp = &utc
	}
	if !event.LastTimestamp.IsZero() {
		utc := event.LastTimestamp.UTC()
		out.LastTimestamp = &utc
	}
	if !event.FirstTimestamp.IsZero() {
		utc := event.FirstTimestamp.UTC()
		out.FirstTimestamp = &utc
	}
	if out.Count == 0 && event.Series != nil {
		out.Count = event.Series.Count
	}
	// The check reads out.Count, not event.Count: the Series fallback above may
	// already have supplied a value, and re-testing event.Count would overwrite a
	// real Series.Count with 1. Only a genuinely absent count is normalised.
	if out.Count == 0 {
		// A single occurrence reports count 0 in some API server versions.
		out.Count = 1
	}
	return out
}
