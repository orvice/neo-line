package k8s

import (
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// The dual-cluster fixture.
//
// Both clusters hold the SAME namespace and the SAME ten resource names, with
// different content in each. A request that reached the wrong cluster therefore
// returns a different image, a different node, a different event and different
// log text — a mix-up cannot pass as a success.

// fixtureNamespace is the namespace both clusters share.
const fixtureNamespace = "prod"

// fixtureApp is the workload name both clusters share.
const fixtureApp = "api"

// dualClusterFixture is the pair of fake clusters plus the registry that reaches
// them.
type dualClusterFixture struct {
	air   *fakeCluster
	tiger *fakeCluster
	reg   *Registry
}

// newDualClusterFixture builds two clusters that contain identical names with
// cluster-specific content.
func newDualClusterFixture(t *testing.T) *dualClusterFixture {
	t.Helper()
	air := newFakeCluster(t, "air")
	tiger := newFakeCluster(t, "tiger")
	populateCluster(air)
	populateCluster(tiger)

	dir := t.TempDir()
	airPath := writeFixtureKubeconfig(t, dir, "air", air.URL, "MARKER-air-token", air.caPEM())
	tigerPath := writeFixtureKubeconfig(t, dir, "tiger", tiger.URL, "MARKER-tiger-token", tiger.caPEM())

	reg, err := Load(KubernetesConfig{Clusters: []ClusterConfig{
		{ID: "air", Name: "Air", KubeconfigPath: airPath},
		{ID: "tiger", Name: "Tiger", KubeconfigPath: tigerPath},
	}})
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	return &dualClusterFixture{air: air, tiger: tiger, reg: reg}
}

// populateCluster installs all ten kinds into one fake cluster. The cluster's
// name is baked into every value that a test asserts on, so the assertions double
// as a cluster-identity check.
func populateCluster(c *fakeCluster) {
	name := c.name
	image := name + "-image:v1"

	// ---- Namespace ----
	namespace := corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{Kind: "Namespace", APIVersion: "v1"},
		ObjectMeta: testMeta(name, "", fixtureNamespace),
		Status:     corev1.NamespaceStatus{Phase: corev1.NamespaceActive},
	}
	c.addObject("/api/v1/namespaces", listEnvelope("Namespace", "v1", []any{namespace}))
	c.addObject("/api/v1/namespaces/"+fixtureNamespace, namespace)

	// ---- Node ----
	node := corev1.Node{
		TypeMeta:   metav1.TypeMeta{Kind: "Node", APIVersion: "v1"},
		ObjectMeta: testMeta(name, "", "node-1"),
		Status: corev1.NodeStatus{
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    resourceQuantity("4"),
				corev1.ResourceMemory: resourceQuantity("8Gi"),
				corev1.ResourcePods:   resourceQuantity("110"),
			},
			Conditions: []corev1.NodeCondition{{
				Type: corev1.NodeReady, Status: corev1.ConditionTrue, Reason: "KubeletReady",
			}},
			NodeInfo: corev1.NodeSystemInfo{
				KubeletVersion:          name + "-kubelet-v1.31",
				OSImage:                 name + "-os",
				ContainerRuntimeVersion: name + "-containerd",
			},
			Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: name + "-10.0.0.1"}},
		},
	}
	c.addObject("/api/v1/nodes", listEnvelope("Node", "v1", []any{node}))
	c.addObject("/api/v1/nodes/node-1", node)

	// ---- Deployment ----
	deployment := appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{Kind: "Deployment", APIVersion: "apps/v1"},
		ObjectMeta: testMeta(name, fixtureNamespace, fixtureApp),
		Spec: appsv1.DeploymentSpec{
			Replicas: ptrInt32(3),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": fixtureApp}},
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "app", Image: image,
			}}}},
		},
		Status: appsv1.DeploymentStatus{Replicas: 3, ReadyReplicas: 2, AvailableReplicas: 2, UpdatedReplicas: 3},
	}
	c.addObject(listPath(KindDeployment, fixtureNamespace), listEnvelope("Deployment", "apps/v1", []any{deployment}))
	c.addObject(objectPath(KindDeployment, fixtureNamespace, fixtureApp), deployment)

	// ---- StatefulSet ----
	statefulSet := appsv1.StatefulSet{
		TypeMeta:   metav1.TypeMeta{Kind: "StatefulSet", APIVersion: "apps/v1"},
		ObjectMeta: testMeta(name, fixtureNamespace, fixtureApp),
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptrInt32(2),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": fixtureApp}},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "app", Image: image,
			}}}},
		},
		Status: appsv1.StatefulSetStatus{Replicas: 2, ReadyReplicas: 2, AvailableReplicas: 2, UpdatedReplicas: 2},
	}
	c.addObject(listPath(KindStatefulSet, fixtureNamespace), listEnvelope("StatefulSet", "apps/v1", []any{statefulSet}))
	c.addObject(objectPath(KindStatefulSet, fixtureNamespace, fixtureApp), statefulSet)

	// ---- DaemonSet ----
	daemonSet := appsv1.DaemonSet{
		TypeMeta:   metav1.TypeMeta{Kind: "DaemonSet", APIVersion: "apps/v1"},
		ObjectMeta: testMeta(name, fixtureNamespace, fixtureApp),
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": fixtureApp}},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "app", Image: image,
			}}}},
		},
		Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 2, NumberReady: 2, NumberAvailable: 2, UpdatedNumberScheduled: 2},
	}
	c.addObject(listPath(KindDaemonSet, fixtureNamespace), listEnvelope("DaemonSet", "apps/v1", []any{daemonSet}))
	c.addObject(objectPath(KindDaemonSet, fixtureNamespace, fixtureApp), daemonSet)

	// ---- Job ----
	job := batchv1.Job{
		TypeMeta:   metav1.TypeMeta{Kind: "Job", APIVersion: "batch/v1"},
		ObjectMeta: testMeta(name, fixtureNamespace, fixtureApp),
		Spec: batchv1.JobSpec{
			Completions: ptrInt32(1),
			Parallelism: ptrInt32(1),
			Selector:    &metav1.LabelSelector{MatchLabels: map[string]string{"app": fixtureApp}},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "app", Image: image,
			}}}},
		},
		Status: batchv1.JobStatus{Active: 1},
	}
	c.addObject(listPath(KindJob, fixtureNamespace), listEnvelope("Job", "batch/v1", []any{job}))
	c.addObject(objectPath(KindJob, fixtureNamespace, fixtureApp), job)

	// ---- CronJob ----
	cronJob := batchv1.CronJob{
		TypeMeta:   metav1.TypeMeta{Kind: "CronJob", APIVersion: "batch/v1"},
		ObjectMeta: testMeta(name, fixtureNamespace, fixtureApp),
		Spec: batchv1.CronJobSpec{
			Schedule:          "*/5 * * * *",
			ConcurrencyPolicy: batchv1.ForbidConcurrent,
			JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
				Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "app", Image: image,
				}}}},
			}},
		},
		Status: batchv1.CronJobStatus{Active: []corev1.ObjectReference{{Name: name + "-job-1"}}},
	}
	c.addObject(listPath(KindCronJob, fixtureNamespace), listEnvelope("CronJob", "batch/v1", []any{cronJob}))
	c.addObject(objectPath(KindCronJob, fixtureNamespace, fixtureApp), cronJob)

	// ---- Pod ----
	// The pod carries the labels the Deployment's selector matches, so the
	// workload->pod drill-down has something to find. Its owner reference points at
	// a ReplicaSet, which is what a real Deployment-owned pod looks like.
	pod := corev1.Pod{
		TypeMeta:   metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
		ObjectMeta: podMeta(name, fixtureNamespace, "api-0"),
		Spec: corev1.PodSpec{
			NodeName:   name + "-node",
			Containers: []corev1.Container{{Name: "app", Image: image}},
		},
		Status: corev1.PodStatus{
			Phase:  corev1.PodRunning,
			PodIP:  name + "-10.1.0.5",
			HostIP: name + "-10.0.0.1",
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:         "app",
				Image:        image,
				Ready:        true,
				RestartCount: 2,
				State:        corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				// A previous terminated run exists, so previous=true is legal.
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					Reason: "OOMKilled", ExitCode: 137,
				}},
			}},
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			QOSClass:   corev1.PodQOSBurstable,
		},
	}
	c.addObject(listPath(KindPod, fixtureNamespace), listEnvelope("Pod", "v1", []any{pod}))
	c.addObject(objectPath(KindPod, fixtureNamespace, "api-0"), pod)

	// ---- Service ----
	service := corev1.Service{
		TypeMeta:   metav1.TypeMeta{Kind: "Service", APIVersion: "v1"},
		ObjectMeta: testMeta(name, fixtureNamespace, fixtureApp),
		Spec: corev1.ServiceSpec{
			Type:      corev1.ServiceTypeClusterIP,
			ClusterIP: name + "-10.96.0.10",
			Selector:  map[string]string{"app": fixtureApp},
			Ports: []corev1.ServicePort{{
				Name: "http", Protocol: corev1.ProtocolTCP, Port: 80,
				TargetPort: intstr.FromInt32(8080),
			}},
		},
	}
	c.addObject(listPath(KindService, fixtureNamespace), listEnvelope("Service", "v1", []any{service}))
	c.addObject(objectPath(KindService, fixtureNamespace, fixtureApp), service)

	// ---- Ingress ----
	pathType := networkingv1.PathTypePrefix
	ingressClass := name + "-nginx"
	ingress := networkingv1.Ingress{
		TypeMeta:   metav1.TypeMeta{Kind: "Ingress", APIVersion: "networking.k8s.io/v1"},
		ObjectMeta: testMeta(name, fixtureNamespace, fixtureApp),
		Spec: networkingv1.IngressSpec{
			IngressClassName: &ingressClass,
			Rules: []networkingv1.IngressRule{{
				Host: name + ".example.test",
				IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
					Paths: []networkingv1.HTTPIngressPath{{
						Path:     "/api",
						PathType: &pathType,
						Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
							Name: fixtureApp,
							Port: networkingv1.ServiceBackendPort{Number: 80},
						}},
					}},
				}},
			}},
			TLS: []networkingv1.IngressTLS{{
				Hosts: []string{name + ".example.test"}, SecretName: name + "-tls-secret",
			}},
		},
	}
	c.addObject(listPath(KindIngress, fixtureNamespace), listEnvelope("Ingress", "networking.k8s.io/v1", []any{ingress}))
	c.addObject(objectPath(KindIngress, fixtureNamespace, fixtureApp), ingress)

	// ---- Events ----
	// One event per cluster, matched to the Deployment by involved object. The
	// message names the cluster so a mix-up is visible.
	event := corev1.Event{
		TypeMeta:   metav1.TypeMeta{Kind: "Event", APIVersion: "v1"},
		ObjectMeta: testMeta(name, fixtureNamespace, name+"-event-1"),
		InvolvedObject: corev1.ObjectReference{
			Kind:      "Deployment",
			Namespace: fixtureNamespace,
			Name:      fixtureApp,
			UID:       types.UID(name + "-" + fixtureNamespace + "-" + fixtureApp),
		},
		Reason:         "ScalingReplicaSet",
		Message:        name + "-event-message",
		Type:           corev1.EventTypeNormal,
		Count:          3,
		Source:         corev1.EventSource{Component: name + "-deployment-controller"},
		FirstTimestamp: metav1.Now(),
		LastTimestamp:  metav1.Now(),
	}
	c.addObject("/api/v1/namespaces/"+fixtureNamespace+"/events", listEnvelope("Event", "v1", []any{event}))

	// ---- Pod logs ----
	logPath := podLogPath(fixtureNamespace, "api-0", "app")
	c.addLog(logPath, "", name+"-current-log-line-1\n"+name+"-current-log-line-2\n")
	c.addLog(logPath, "true", name+"-previous-log-line-1\n")
}

// podMeta is testMeta plus the labels and owner reference a workload-owned pod
// needs.
func podMeta(cluster, namespace, name string) metav1.ObjectMeta {
	meta := testMeta(cluster, namespace, name)
	meta.Labels = map[string]string{"app": fixtureApp}
	controller := true
	meta.OwnerReferences = []metav1.OwnerReference{{
		Kind:       "ReplicaSet",
		Name:       fixtureApp + "-rs",
		Controller: &controller,
	}}
	return meta
}

// ptrInt32 returns a pointer to value.
func ptrInt32(value int32) *int32 { return &value }

// resourceQuantity builds a resource quantity.
func resourceQuantity(value string) resource.Quantity {
	return resource.MustParse(value)
}

// writeFixtureKubeconfig writes one cluster's kubeconfig.
func writeFixtureKubeconfig(t *testing.T, dir, name, serverURL, token, caData string) string {
	t.Helper()
	doc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: %[1]s
  cluster: {server: %[2]s, certificate-authority-data: %[5]s}
contexts:
- name: %[1]s
  context: {cluster: %[1]s, user: %[1]s-user}
current-context: %[1]s
users:
- name: %[1]s-user
  user: {token: %[4]s}
`, name, serverURL, name, token, caData)
	path := filepath.Join(dir, name+".kubeconfig")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	return path
}

// caPEM returns the server's own CA, base64-encoded, so a fixture kubeconfig
// trusts exactly one cluster.
func (c *fakeCluster) caPEM() string {
	cert := c.Certificate()
	if cert == nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
}
