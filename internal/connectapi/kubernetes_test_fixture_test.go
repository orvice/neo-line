package connectapi

import (
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// populateConsoleCluster installs the ten kinds into a console test cluster.
//
// It mirrors the domain package's fixture: the same names, with every value that a
// test asserts on tagged by the cluster name, so a request that reached the wrong
// cluster produces visibly different data.
func populateConsoleCluster(s *consoleFakeServer) {
	name := s.name
	const namespace = "prod"
	const app = "api"
	image := name + "-image:v1"

	meta := func(ns, objectName string) metav1.ObjectMeta {
		return metav1.ObjectMeta{
			Name:              objectName,
			Namespace:         ns,
			UID:               types.UID(name + "-" + ns + "-" + objectName),
			ResourceVersion:   "100",
			Generation:        1,
			CreationTimestamp: metav1.Now(),
			Labels:            map[string]string{"app": objectName},
		}
	}
	podMeta := func(objectName string) metav1.ObjectMeta {
		m := meta(namespace, objectName)
		m.Labels = map[string]string{"app": app}
		controller := true
		m.OwnerReferences = []metav1.OwnerReference{{
			Kind: "ReplicaSet", Name: app + "-rs", Controller: &controller,
		}}
		return m
	}
	envelope := func(kind, apiVersion string, items []any) map[string]any {
		return map[string]any{
			"kind": kind + "List", "apiVersion": apiVersion,
			"metadata": map[string]any{"resourceVersion": "1"},
			"items":    items,
		}
	}

	// Namespace
	namespaceObj := corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{Kind: "Namespace", APIVersion: "v1"},
		ObjectMeta: meta("", namespace),
		Status:     corev1.NamespaceStatus{Phase: corev1.NamespaceActive},
	}
	s.addObject("/api/v1/namespaces", envelope("Namespace", "v1", []any{namespaceObj}))
	s.addObject("/api/v1/namespaces/"+namespace, namespaceObj)

	// Node
	node := corev1.Node{
		TypeMeta:   metav1.TypeMeta{Kind: "Node", APIVersion: "v1"},
		ObjectMeta: meta("", "node-1"),
		Status: corev1.NodeStatus{
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("4"),
				corev1.ResourceMemory: resource.MustParse("8Gi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			NodeInfo:   corev1.NodeSystemInfo{KubeletVersion: name + "-kubelet-v1.31", OSImage: name + "-os"},
		},
	}
	s.addObject("/api/v1/nodes", envelope("Node", "v1", []any{node}))
	s.addObject("/api/v1/nodes/node-1", node)

	// Deployment
	replicas := int32(3)
	deployment := appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{Kind: "Deployment", APIVersion: "apps/v1"},
		ObjectMeta: meta(namespace, app),
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": app}},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Image: image}},
			}},
		},
		Status: appsv1.DeploymentStatus{Replicas: 3, ReadyReplicas: 2, AvailableReplicas: 2, UpdatedReplicas: 3},
	}
	s.addObject("/apis/apps/v1/namespaces/"+namespace+"/deployments", envelope("Deployment", "apps/v1", []any{deployment}))
	s.addObject("/apis/apps/v1/namespaces/"+namespace+"/deployments/"+app, deployment)

	// StatefulSet
	statefulSet := appsv1.StatefulSet{
		TypeMeta:   metav1.TypeMeta{Kind: "StatefulSet", APIVersion: "apps/v1"},
		ObjectMeta: meta(namespace, app),
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": app}},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Image: image}},
			}},
		},
		Status: appsv1.StatefulSetStatus{Replicas: 3, ReadyReplicas: 3, AvailableReplicas: 3, UpdatedReplicas: 3},
	}
	s.addObject("/apis/apps/v1/namespaces/"+namespace+"/statefulsets", envelope("StatefulSet", "apps/v1", []any{statefulSet}))
	s.addObject("/apis/apps/v1/namespaces/"+namespace+"/statefulsets/"+app, statefulSet)

	// DaemonSet
	daemonSet := appsv1.DaemonSet{
		TypeMeta:   metav1.TypeMeta{Kind: "DaemonSet", APIVersion: "apps/v1"},
		ObjectMeta: meta(namespace, app),
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": app}},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Image: image}},
			}},
		},
		Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 1, NumberReady: 1, NumberAvailable: 1, UpdatedNumberScheduled: 1},
	}
	s.addObject("/apis/apps/v1/namespaces/"+namespace+"/daemonsets", envelope("DaemonSet", "apps/v1", []any{daemonSet}))
	s.addObject("/apis/apps/v1/namespaces/"+namespace+"/daemonsets/"+app, daemonSet)

	// Job
	one := int32(1)
	job := batchv1.Job{
		TypeMeta:   metav1.TypeMeta{Kind: "Job", APIVersion: "batch/v1"},
		ObjectMeta: meta(namespace, app),
		Spec: batchv1.JobSpec{
			Completions: &one, Parallelism: &one,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": app}},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Image: image}},
			}},
		},
		Status: batchv1.JobStatus{Active: 1},
	}
	s.addObject("/apis/batch/v1/namespaces/"+namespace+"/jobs", envelope("Job", "batch/v1", []any{job}))
	s.addObject("/apis/batch/v1/namespaces/"+namespace+"/jobs/"+app, job)

	// CronJob
	cronJob := batchv1.CronJob{
		TypeMeta:   metav1.TypeMeta{Kind: "CronJob", APIVersion: "batch/v1"},
		ObjectMeta: meta(namespace, app),
		Spec: batchv1.CronJobSpec{
			Schedule: "*/5 * * * *",
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "app", Image: image}},
				}},
			}},
		},
	}
	s.addObject("/apis/batch/v1/namespaces/"+namespace+"/cronjobs", envelope("CronJob", "batch/v1", []any{cronJob}))
	s.addObject("/apis/batch/v1/namespaces/"+namespace+"/cronjobs/"+app, cronJob)

	// Pod, with a previous terminated run so previous=true is legal.
	pod := corev1.Pod{
		TypeMeta:   metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
		ObjectMeta: podMeta("api-0"),
		Spec: corev1.PodSpec{
			NodeName:   name + "-node",
			Containers: []corev1.Container{{Name: "app", Image: image}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: name + "-10.1.0.5",
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "app", Image: image, Ready: true, RestartCount: 2,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					Reason: "OOMKilled", ExitCode: 137,
				}},
			}},
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			QOSClass:   corev1.PodQOSBurstable,
		},
	}
	s.addObject("/api/v1/namespaces/"+namespace+"/pods", envelope("Pod", "v1", []any{pod}))
	s.addObject("/api/v1/namespaces/"+namespace+"/pods/api-0", pod)

	// Service
	service := corev1.Service{
		TypeMeta:   metav1.TypeMeta{Kind: "Service", APIVersion: "v1"},
		ObjectMeta: meta(namespace, app),
		Spec: corev1.ServiceSpec{
			Type:      corev1.ServiceTypeClusterIP,
			ClusterIP: name + "-10.96.0.10",
			Selector:  map[string]string{"app": app},
			Ports: []corev1.ServicePort{{
				Name: "http", Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt32(8080),
			}},
		},
	}
	s.addObject("/api/v1/namespaces/"+namespace+"/services", envelope("Service", "v1", []any{service}))
	s.addObject("/api/v1/namespaces/"+namespace+"/services/"+app, service)

	// Ingress
	pathType := networkingv1.PathTypePrefix
	ingressClass := name + "-nginx"
	ingress := networkingv1.Ingress{
		TypeMeta:   metav1.TypeMeta{Kind: "Ingress", APIVersion: "networking.k8s.io/v1"},
		ObjectMeta: meta(namespace, app),
		Spec: networkingv1.IngressSpec{
			IngressClassName: &ingressClass,
			Rules: []networkingv1.IngressRule{{
				Host: name + ".example.test",
				IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
					Paths: []networkingv1.HTTPIngressPath{{
						Path: "/api", PathType: &pathType,
						Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
							Name: app, Port: networkingv1.ServiceBackendPort{Number: 80},
						}},
					}},
				}},
			}},
			TLS: []networkingv1.IngressTLS{{Hosts: []string{name + ".example.test"}, SecretName: name + "-tls-secret"}},
		},
	}
	s.addObject("/apis/networking.k8s.io/v1/namespaces/"+namespace+"/ingresses", envelope("Ingress", "networking.k8s.io/v1", []any{ingress}))
	s.addObject("/apis/networking.k8s.io/v1/namespaces/"+namespace+"/ingresses/"+app, ingress)

	// Events, matched to the Deployment by involved object.
	event := corev1.Event{
		TypeMeta:   metav1.TypeMeta{Kind: "Event", APIVersion: "v1"},
		ObjectMeta: meta(namespace, name+"-event-1"),
		InvolvedObject: corev1.ObjectReference{
			Kind: "Deployment", Namespace: namespace, Name: app,
			UID: types.UID(name + "-" + namespace + "-" + app),
		},
		Reason:         "ScalingReplicaSet",
		Message:        name + "-event-message",
		Type:           corev1.EventTypeNormal,
		Count:          3,
		Source:         corev1.EventSource{Component: name + "-deployment-controller"},
		FirstTimestamp: metav1.Now(),
		LastTimestamp:  metav1.Now(),
	}
	s.addObject("/api/v1/namespaces/"+namespace+"/events", envelope("Event", "v1", []any{event}))

	// Pod logs.
	logPath := "/api/v1/namespaces/" + namespace + "/pods/api-0/log"
	s.addLog(logPath, "", name+"-current-log-line-1\n"+name+"-current-log-line-2\n")
	s.addLog(logPath, "true", name+"-previous-log-line-1\n")
}
