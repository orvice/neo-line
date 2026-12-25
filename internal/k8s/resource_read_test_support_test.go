package k8s

import (
	"fmt"

	"github.com/orvice/neo-line/internal/store"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Helpers shared by the resource read tests.

// podWithoutPreviousRun builds a pod whose container has never restarted, so a
// previous-log read has nothing to return.
func podWithoutPreviousRun(cluster string) corev1.Pod {
	image := cluster + "-image:v1"
	pod := corev1.Pod{
		TypeMeta:   metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
		ObjectMeta: podMeta(cluster, fixtureNamespace, "api-0"),
		Spec: corev1.PodSpec{
			NodeName:   cluster + "-node",
			Containers: []corev1.Container{{Name: "app", Image: image}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:         "app",
				Image:        image,
				Ready:        true,
				RestartCount: 0,
				State:        corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}
	return pod
}

// eventFor builds an event attached to one object.
func eventFor(cluster, namespace, kind, name, reason, message string) corev1.Event {
	return corev1.Event{
		TypeMeta:   metav1.TypeMeta{Kind: "Event", APIVersion: "v1"},
		ObjectMeta: testMeta(cluster, namespace, cluster+"-"+reason+"-event"),
		InvolvedObject: corev1.ObjectReference{
			Kind:      kind,
			Namespace: namespace,
			Name:      name,
			UID:       types.UID(cluster + "-" + namespace + "-" + name),
		},
		Reason:         reason,
		Message:        message,
		Type:           corev1.EventTypeNormal,
		Count:          1,
		Source:         corev1.EventSource{Component: cluster + "-controller"},
		FirstTimestamp: metav1.Now(),
		LastTimestamp:  metav1.Now(),
	}
}

// dumpReadPage renders a list page for a leak scan.
func dumpReadPage(page Page[ResourceSummary]) string {
	out := ""
	for _, item := range page.Items {
		out += fmt.Sprintf("%+v|%v|", item, item)
	}
	return out + page.Next
}

// dumpReadResource renders a detail view for a leak scan.
func dumpReadResource(resource Resource) string {
	out := fmt.Sprintf("%+v|%v|", resource.Summary, resource.Summary)
	out += fmt.Sprintf("%v|", resource.Annotations)
	if resource.Workload != nil {
		out += fmt.Sprintf("%+v|", *resource.Workload)
	}
	if resource.Pod != nil {
		out += fmt.Sprintf("%+v|", *resource.Pod)
	}
	if resource.Service != nil {
		out += fmt.Sprintf("%+v|", *resource.Service)
	}
	if resource.Ingress != nil {
		out += fmt.Sprintf("%+v|", *resource.Ingress)
	}
	if resource.Node != nil {
		out += fmt.Sprintf("%+v|", *resource.Node)
	}
	if resource.Namespace != nil {
		out += fmt.Sprintf("%+v|", *resource.Namespace)
	}
	if resource.Job != nil {
		out += fmt.Sprintf("%+v|", *resource.Job)
	}
	if resource.CronJob != nil {
		out += fmt.Sprintf("%+v|", *resource.CronJob)
	}
	for _, pod := range resource.RelatedPods {
		out += fmt.Sprintf("%+v|", pod)
	}
	return out
}

// dumpAuditEntry renders an audit row for a leak scan.
func dumpAuditEntry(entry store.AuditLog) string {
	return fmt.Sprintf("%s|%s|%s|%s|%v|%s", entry.Source, entry.ActorEmail, entry.Action, entry.Error, entry.Metadata, entry.TokenPrefix)
}
