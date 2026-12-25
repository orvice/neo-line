package k8s

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// The workload write core.
//
// Every write follows the same shape:
//
//  1. read the object,
//  2. compare the caller's resource_version with the stored one,
//  3. mutate a copy of the stored object in place,
//  4. send the update with the version as a precondition,
//  5. read the object back and report both the acceptance and the current state.
//
// Step 2 is what makes the conflict explicit and cheap; step 4 is what makes it
// correct even when another writer raced between step 1 and step 4. Neither step
// is optional: without step 2 the caller gets an opaque API error, and without
// step 4 a race silently overwrites the other writer.

// WorkloadWriteResult is the outcome of a workload mutation.
type WorkloadWriteResult struct {
	// Accepted reports that the API server accepted the write.
	Accepted bool
	// ResourceVersion is the object's version after the write.
	ResourceVersion string
	// Generation and ObservedGeneration expose whether the controller has acted.
	Generation         int64
	ObservedGeneration int64
	// Object is the resource read back immediately after the write.
	Object Resource
	// Rollout is the workload progress at read-back time.
	Rollout RolloutStatus
	// Changes lists the fields the write altered, before and after.
	Changes []FieldChange
}

// RolloutStatus is the replica and generation progress of a workload.
type RolloutStatus struct {
	DesiredReplicas    int32
	UpdatedReplicas    int32
	ReadyReplicas      int32
	AvailableReplicas  int32
	Status             string
	Generation         int64
	ObservedGeneration int64
}

// FieldChange is one field's before and after value.
//
// Both sides are strings because they come from different types. They are built
// from the sanitized values the response already exposes, so an audit row cannot
// carry more than a response does.
type FieldChange struct {
	Field  string
	Before string
	After  string
}

// UpdateWorkloadImageInput is one image update.
type UpdateWorkloadImageInput struct {
	ClusterID       string
	Namespace       string
	Name            string
	Kind            string
	ResourceVersion string
	ContainerName   string
	Image           string
}

// UpdateWorkloadImage sets one container's image in a workload's pod template.
//
// Only the named container is touched: the pod template is otherwise byte-for-byte
// the object that was read, so an update cannot drop a field this feature does not
// know about.
func UpdateWorkloadImage(ctx context.Context, client kubernetes.Interface, in UpdateWorkloadImageInput) (WorkloadWriteResult, error) {
	kind, err := parseWorkloadWriteKind(in.Kind)
	if err != nil {
		return WorkloadWriteResult{}, err
	}
	containerName := strings.TrimSpace(in.ContainerName)
	if containerName == "" {
		return WorkloadWriteResult{}, fmt.Errorf("%w: container_name is required", ErrContainerNotInWorkload)
	}
	image := strings.TrimSpace(in.Image)
	if image == "" {
		return WorkloadWriteResult{}, fmt.Errorf("%w: image is required", ErrWriteFieldUnchanged)
	}

	return mutateWorkload(ctx, client, workloadTarget{
		Kind: kind, Namespace: in.Namespace, Name: in.Name, ResourceVersion: in.ResourceVersion,
	}, func(current workloadObject) ([]FieldChange, error) {
		containers := current.podContainers()
		index := -1
		names := make([]string, 0, len(containers))
		for i, container := range containers {
			names = append(names, container.Name)
			if container.Name == containerName {
				index = i
			}
		}
		if index < 0 {
			return nil, fmt.Errorf("%w: %q is not a container of %s %q; available: %s",
				ErrContainerNotInWorkload, containerName, kind, in.Name, strings.Join(names, ", "))
		}
		before := containers[index].Image
		if before == image {
			return nil, fmt.Errorf("%w: container %q already runs image %q", ErrWriteFieldUnchanged, containerName, image)
		}
		current.setContainerImage(index, image)
		return []FieldChange{{
			Field:  fmt.Sprintf("containers[%s].image", containerName),
			Before: before,
			After:  image,
		}}, nil
	})
}

// ScaleWorkloadInput is one scale request.
type ScaleWorkloadInput struct {
	ClusterID       string
	Namespace       string
	Name            string
	Kind            string
	ResourceVersion string
	Replicas        int32
}

// ScaleWorkload sets a Deployment's or StatefulSet's replica count.
func ScaleWorkload(ctx context.Context, client kubernetes.Interface, in ScaleWorkloadInput) (WorkloadWriteResult, error) {
	kind, err := parseWorkloadWriteKind(in.Kind)
	if err != nil {
		return WorkloadWriteResult{}, err
	}
	// A DaemonSet's replica count is the number of eligible nodes. Accepting a
	// scale would either be ignored by the controller or fight it, so it is
	// refused with an explanation rather than silently doing nothing.
	if kind == KindDaemonSet {
		return WorkloadWriteResult{}, ErrScaleDaemonSet
	}
	if in.Replicas < MinReplicas || in.Replicas > MaxReplicas {
		return WorkloadWriteResult{}, fmt.Errorf("%w: replicas must be between %d and %d, got %d",
			ErrReplicasInvalid, MinReplicas, MaxReplicas, in.Replicas)
	}

	return mutateWorkload(ctx, client, workloadTarget{
		Kind: kind, Namespace: in.Namespace, Name: in.Name, ResourceVersion: in.ResourceVersion,
	}, func(current workloadObject) ([]FieldChange, error) {
		before := current.replicas()
		if before == in.Replicas {
			return nil, fmt.Errorf("%w: %s %q already has %d replica(s)", ErrWriteFieldUnchanged, kind, in.Name, in.Replicas)
		}
		current.setReplicas(in.Replicas)
		return []FieldChange{{
			Field:  "replicas",
			Before: fmt.Sprintf("%d", before),
			After:  fmt.Sprintf("%d", in.Replicas),
		}}, nil
	})
}

// RestartWorkloadInput is one rolling restart request.
type RestartWorkloadInput struct {
	ClusterID       string
	Namespace       string
	Name            string
	Kind            string
	ResourceVersion string
}

// RestartWorkload triggers a rolling restart by writing the standard
// kubectl.kubernetes.io/restartedAt annotation on the pod template.
//
// The annotation is the same mechanism kubectl rollout restart uses, so a GitOps
// controller sees a normal spec change and the workload's own strategy decides how
// to roll it.
func RestartWorkload(ctx context.Context, client kubernetes.Interface, in RestartWorkloadInput) (WorkloadWriteResult, error) {
	kind, err := parseWorkloadWriteKind(in.Kind)
	if err != nil {
		return WorkloadWriteResult{}, err
	}
	// The timestamp is the value of the change, so it is computed once and
	// recorded in the audit row rather than generated twice.
	restartedAt := time.Now().UTC().Format(time.RFC3339)

	return mutateWorkload(ctx, client, workloadTarget{
		Kind: kind, Namespace: in.Namespace, Name: in.Name, ResourceVersion: in.ResourceVersion,
	}, func(current workloadObject) ([]FieldChange, error) {
		before := current.restartedAt()
		current.setRestartedAt(restartedAt)
		return []FieldChange{{
			Field:  "template.annotations[" + restartedAtAnnotation + "]",
			Before: before,
			After:  restartedAt,
		}}, nil
	})
}

// restartedAtAnnotation is the annotation kubectl writes for a rolling restart.
const restartedAtAnnotation = "kubectl.kubernetes.io/restartedAt"

// workloadTarget identifies one workload.
type workloadTarget struct {
	Kind            Kind
	Namespace       string
	Name            string
	ResourceVersion string
}

// parseWorkloadWriteKind restricts writes to the three kinds this feature mutates.
func parseWorkloadWriteKind(raw string) (Kind, error) {
	kind, err := ParseKind(raw)
	if err != nil {
		return "", err
	}
	switch kind {
	case KindDeployment, KindStatefulSet, KindDaemonSet:
		return kind, nil
	default:
		return "", fmt.Errorf("%w: %s cannot be modified by this API (supported: Deployment, StatefulSet, DaemonSet)", ErrWriteKindUnsupported, kind)
	}
}

// workloadObject is the narrow view the mutation callback needs, so the three
// concrete kinds share one code path instead of three near-copies.
type workloadObject interface {
	podContainers() []containerRef
	setContainerImage(index int, image string)
	replicas() int32
	setReplicas(replicas int32)
	restartedAt() string
	setRestartedAt(value string)
	// objectMeta exposes the metadata for the version precondition.
	objectMeta() *metav1.ObjectMeta
	// templateMeta exposes the pod template metadata the restart writes to.
	templateMeta() *metav1.ObjectMeta
	// asResource converts the mutated object to the read-back view.
	asResource() Resource
	// rolloutStatus reports the replica progress.
	rolloutStatus() RolloutStatus
}

// containerRef points at one container in a pod template spec.
type containerRef struct {
	Name  string
	Image string
}

// mutateWorkload runs the shared read-verify-mutate-update-readback sequence.
func mutateWorkload(ctx context.Context, client kubernetes.Interface, target workloadTarget, mutate func(workloadObject) ([]FieldChange, error)) (WorkloadWriteResult, error) {
	if client == nil {
		return WorkloadWriteResult{}, ErrRegistryNotConfigured
	}
	if err := validateWriteTarget(target.Namespace, target.Name, target.ResourceVersion); err != nil {
		return WorkloadWriteResult{}, err
	}

	current, err := getWorkload(ctx, client, target)
	if err != nil {
		return WorkloadWriteResult{}, err
	}
	if err := checkResourceVersion(current.objectMeta(), target.ResourceVersion); err != nil {
		return WorkloadWriteResult{}, err
	}

	changes, err := mutate(current)
	if err != nil {
		return WorkloadWriteResult{}, err
	}

	updated, err := updateWorkload(ctx, client, target, current)
	if err != nil {
		return WorkloadWriteResult{}, err
	}

	return buildWorkloadResult(ctx, client, target, updated, changes)
}

// validateWriteTarget enforces the three target fields every write needs.
func validateWriteTarget(namespace, name, resourceVersion string) error {
	if strings.TrimSpace(namespace) == "" {
		return ErrNamespaceRequired
	}
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("%w: name is required", ErrResourceNotFound)
	}
	if strings.TrimSpace(resourceVersion) == "" {
		return ErrResourceVersionRequired
	}
	return nil
}

// checkResourceVersion compares the caller's version with the stored one.
//
// This is a fast, precise check that produces a useful message. It is not the
// concurrency guarantee on its own — the update below also sends the version as a
// precondition, which is what holds when another writer races between this read
// and the update.
func checkResourceVersion(meta *metav1.ObjectMeta, want string) error {
	if meta.ResourceVersion == want {
		return nil
	}
	return &ConflictError{
		CurrentVersion: meta.ResourceVersion,
		Reason:         "the resource changed since it was read",
	}
}

// getWorkload reads one workload into the shared view.
func getWorkload(ctx context.Context, client kubernetes.Interface, target workloadTarget) (workloadObject, error) {
	switch target.Kind {
	case KindDeployment:
		obj, err := client.AppsV1().Deployments(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, translateClientError(err)
		}
		return &deploymentWorkload{obj: obj}, nil
	case KindStatefulSet:
		obj, err := client.AppsV1().StatefulSets(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, translateClientError(err)
		}
		return &statefulSetWorkload{obj: obj}, nil
	case KindDaemonSet:
		obj, err := client.AppsV1().DaemonSets(target.Namespace).Get(ctx, target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, translateClientError(err)
		}
		return &daemonSetWorkload{obj: obj}, nil
	default:
		return nil, fmt.Errorf("%w: %s", ErrWriteKindUnsupported, target.Kind)
	}
}

// updateWorkload sends the update with the read version as a precondition.
func updateWorkload(ctx context.Context, client kubernetes.Interface, target workloadTarget, current workloadObject) (workloadObject, error) {
	switch obj := current.(type) {
	case *deploymentWorkload:
		updated, err := client.AppsV1().Deployments(target.Namespace).Update(ctx, obj.obj, metav1.UpdateOptions{})
		if err != nil {
			return nil, translateWriteError(ctx, client, target, err)
		}
		return &deploymentWorkload{obj: updated}, nil
	case *statefulSetWorkload:
		updated, err := client.AppsV1().StatefulSets(target.Namespace).Update(ctx, obj.obj, metav1.UpdateOptions{})
		if err != nil {
			return nil, translateWriteError(ctx, client, target, err)
		}
		return &statefulSetWorkload{obj: updated}, nil
	case *daemonSetWorkload:
		updated, err := client.AppsV1().DaemonSets(target.Namespace).Update(ctx, obj.obj, metav1.UpdateOptions{})
		if err != nil {
			return nil, translateWriteError(ctx, client, target, err)
		}
		return &daemonSetWorkload{obj: updated}, nil
	default:
		return nil, fmt.Errorf("%w: %T", ErrWriteKindUnsupported, current)
	}
}

// translateWriteError maps an update failure, turning a 409 into a conflict that
// carries the object's current version.
//
// The API server's 409 is authoritative: it means the precondition failed, which
// is exactly the race the version check is meant to catch. Re-reading the object
// here is what lets the response tell the caller which version to use.
func translateWriteError(ctx context.Context, client kubernetes.Interface, target workloadTarget, err error) error {
	if apierrors.IsConflict(err) {
		version := ""
		if latest, readErr := getWorkload(ctx, client, target); readErr == nil {
			version = latest.objectMeta().ResourceVersion
		}
		return &ConflictError{CurrentVersion: version, Reason: "the API server rejected the update as stale"}
	}
	if isNotFound(err) {
		return fmt.Errorf("%w: %s %q no longer exists", ErrResourceNotFound, target.Kind, target.Name)
	}
	return translateClientError(err)
}

// buildWorkloadResult reads the object back and assembles the outcome.
//
// The read-back is a separate call rather than a reuse of the update response:
// the update response is what the API server echoed, while the read-back is the
// object as it stands, which is what the caller is told to inspect. They can
// differ when a controller reacted in between.
func buildWorkloadResult(ctx context.Context, client kubernetes.Interface, target workloadTarget, updated workloadObject, changes []FieldChange) (WorkloadWriteResult, error) {
	result := WorkloadWriteResult{
		Accepted:        true,
		ResourceVersion: updated.objectMeta().ResourceVersion,
		Generation:      updated.objectMeta().Generation,
		Changes:         changes,
	}

	// Read back. A failure here does not fail the write: the write was accepted,
	// and reporting it as failed would invite a retry that duplicates the change.
	latest, err := getWorkload(ctx, client, target)
	if err != nil {
		result.Object = updated.asResource()
		result.Rollout = updated.rolloutStatus()
		// Report what the update response actually said about observation, not the
		// new generation. Setting it to result.Generation would claim the controller
		// had already observed a change nobody re-read, which is the opposite of the
		// accepted-versus-observed distinction this response exists to make.
		result.ObservedGeneration = updated.rolloutStatus().ObservedGeneration
		return result, nil
	}
	result.Object = latest.asResource()
	result.Rollout = latest.rolloutStatus()
	result.ResourceVersion = latest.objectMeta().ResourceVersion
	result.Generation = latest.objectMeta().Generation
	result.ObservedGeneration = latest.rolloutStatus().ObservedGeneration
	return result, nil
}

// ---- concrete workload views ----
//
// Each wrapper adapts one client-go type to workloadObject. They mutate the
// underlying object in place, which is safe because the object was freshly read
// for this write and is not shared.

type deploymentWorkload struct{ obj *appsv1.Deployment }

func (w *deploymentWorkload) podContainers() []containerRef {
	return containerRefs(w.obj.Spec.Template.Spec.Containers)
}
func (w *deploymentWorkload) setContainerImage(index int, image string) {
	w.obj.Spec.Template.Spec.Containers[index].Image = image
}
func (w *deploymentWorkload) replicas() int32 { return int32OrZero(w.obj.Spec.Replicas) }
func (w *deploymentWorkload) setReplicas(replicas int32) {
	w.obj.Spec.Replicas = &replicas
}
func (w *deploymentWorkload) restartedAt() string {
	return w.obj.Spec.Template.Annotations[restartedAtAnnotation]
}
func (w *deploymentWorkload) setRestartedAt(value string) {
	setTemplateAnnotation(&w.obj.Spec.Template.ObjectMeta, restartedAtAnnotation, value)
}
func (w *deploymentWorkload) objectMeta() *metav1.ObjectMeta { return &w.obj.ObjectMeta }
func (w *deploymentWorkload) templateMeta() *metav1.ObjectMeta {
	return &w.obj.Spec.Template.ObjectMeta
}
func (w *deploymentWorkload) asResource() Resource { return deploymentResource(w.obj) }
func (w *deploymentWorkload) rolloutStatus() RolloutStatus {
	desired := int32OrZero(w.obj.Spec.Replicas)
	return RolloutStatus{
		DesiredReplicas:    desired,
		UpdatedReplicas:    w.obj.Status.UpdatedReplicas,
		ReadyReplicas:      w.obj.Status.ReadyReplicas,
		AvailableReplicas:  w.obj.Status.AvailableReplicas,
		Status:             rolloutStatus(desired, w.obj.Status.UpdatedReplicas, w.obj.Status.ReadyReplicas, w.obj.Status.AvailableReplicas),
		Generation:         w.obj.Generation,
		ObservedGeneration: w.obj.Status.ObservedGeneration,
	}
}

type statefulSetWorkload struct{ obj *appsv1.StatefulSet }

func (w *statefulSetWorkload) podContainers() []containerRef {
	return containerRefs(w.obj.Spec.Template.Spec.Containers)
}
func (w *statefulSetWorkload) setContainerImage(index int, image string) {
	w.obj.Spec.Template.Spec.Containers[index].Image = image
}
func (w *statefulSetWorkload) replicas() int32 { return int32OrZero(w.obj.Spec.Replicas) }
func (w *statefulSetWorkload) setReplicas(replicas int32) {
	w.obj.Spec.Replicas = &replicas
}
func (w *statefulSetWorkload) restartedAt() string {
	return w.obj.Spec.Template.Annotations[restartedAtAnnotation]
}
func (w *statefulSetWorkload) setRestartedAt(value string) {
	setTemplateAnnotation(&w.obj.Spec.Template.ObjectMeta, restartedAtAnnotation, value)
}
func (w *statefulSetWorkload) objectMeta() *metav1.ObjectMeta { return &w.obj.ObjectMeta }
func (w *statefulSetWorkload) templateMeta() *metav1.ObjectMeta {
	return &w.obj.Spec.Template.ObjectMeta
}
func (w *statefulSetWorkload) asResource() Resource { return statefulSetResource(w.obj) }
func (w *statefulSetWorkload) rolloutStatus() RolloutStatus {
	desired := int32OrZero(w.obj.Spec.Replicas)
	return RolloutStatus{
		DesiredReplicas:    desired,
		UpdatedReplicas:    w.obj.Status.UpdatedReplicas,
		ReadyReplicas:      w.obj.Status.ReadyReplicas,
		AvailableReplicas:  w.obj.Status.AvailableReplicas,
		Status:             rolloutStatus(desired, w.obj.Status.UpdatedReplicas, w.obj.Status.ReadyReplicas, w.obj.Status.AvailableReplicas),
		Generation:         w.obj.Generation,
		ObservedGeneration: w.obj.Status.ObservedGeneration,
	}
}

type daemonSetWorkload struct{ obj *appsv1.DaemonSet }

func (w *daemonSetWorkload) podContainers() []containerRef {
	return containerRefs(w.obj.Spec.Template.Spec.Containers)
}
func (w *daemonSetWorkload) setContainerImage(index int, image string) {
	w.obj.Spec.Template.Spec.Containers[index].Image = image
}

// replicas reports the node-derived count for display; setReplicas is unreachable
// because ScaleWorkload rejects DaemonSet before reaching the mutation.
func (w *daemonSetWorkload) replicas() int32   { return w.obj.Status.DesiredNumberScheduled }
func (w *daemonSetWorkload) setReplicas(int32) {}
func (w *daemonSetWorkload) restartedAt() string {
	return w.obj.Spec.Template.Annotations[restartedAtAnnotation]
}
func (w *daemonSetWorkload) setRestartedAt(value string) {
	setTemplateAnnotation(&w.obj.Spec.Template.ObjectMeta, restartedAtAnnotation, value)
}
func (w *daemonSetWorkload) objectMeta() *metav1.ObjectMeta { return &w.obj.ObjectMeta }
func (w *daemonSetWorkload) templateMeta() *metav1.ObjectMeta {
	return &w.obj.Spec.Template.ObjectMeta
}
func (w *daemonSetWorkload) asResource() Resource { return daemonSetResource(w.obj) }
func (w *daemonSetWorkload) rolloutStatus() RolloutStatus {
	desired := w.obj.Status.DesiredNumberScheduled
	return RolloutStatus{
		DesiredReplicas:    desired,
		UpdatedReplicas:    w.obj.Status.UpdatedNumberScheduled,
		ReadyReplicas:      w.obj.Status.NumberReady,
		AvailableReplicas:  w.obj.Status.NumberAvailable,
		Status:             rolloutStatus(desired, w.obj.Status.UpdatedNumberScheduled, w.obj.Status.NumberReady, w.obj.Status.NumberAvailable),
		Generation:         w.obj.Generation,
		ObservedGeneration: w.obj.Status.ObservedGeneration,
	}
}

// containerRefs converts a container slice to the shared view.
func containerRefs(containers []corev1.Container) []containerRef {
	out := make([]containerRef, 0, len(containers))
	for _, container := range containers {
		out = append(out, containerRef{Name: container.Name, Image: container.Image})
	}
	return out
}

// setTemplateAnnotation writes one annotation on a pod template, creating the map
// when the template has none.
func setTemplateAnnotation(meta *metav1.ObjectMeta, key, value string) {
	if meta.Annotations == nil {
		meta.Annotations = map[string]string{}
	}
	meta.Annotations[key] = value
}

// IsConflict reports whether err is a resource_version conflict.
func IsConflict(err error) bool {
	return errors.Is(err, ErrResourceVersionConflict)
}
