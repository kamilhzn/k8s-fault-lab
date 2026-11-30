package aiops

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	crdfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

func crashPod(name, ns string, restarts int32) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns, Labels: map[string]string{"app": "crash"},
			CreationTimestamp: metav1.NewTime(time.Now().Add(-10 * time.Minute)),
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "probe"}}},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionFalse},
			},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "probe", Ready: false, RestartCount: restarts,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "back-off"}},
			}},
		},
	}
}

func crashDeployment(ns string, ready int32) *appsv1.Deployment {
	replicas := int32(1)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "crash", Namespace: ns},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "crash"}},
		},
		Status: appsv1.DeploymentStatus{ReadyReplicas: ready, AvailableReplicas: ready},
	}
}

func TestDetectCrashLoopGroupsByDeployment(t *testing.T) {
	pod := crashPod("crash-1", "faultlab", 4)
	dep := crashDeployment("faultlab", 0)
	kube := fake.NewSimpleClientset(pod, dep)
	d := NewDetector(kube, nil, []string{"faultlab"}, 5)

	alerts, state, err := d.Detect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Pods) != 1 || len(state.Deployments) != 1 {
		t.Fatalf("state = %+v", state)
	}
	if len(alerts) != 1 {
		t.Fatalf("alerts = %+v", alerts)
	}
	a := alerts[0]
	if a.TargetKind != "Deployment" || a.TargetName != "crash" || a.Namespace != "faultlab" {
		t.Errorf("target = %s/%s/%s", a.TargetKind, a.Namespace, a.TargetName)
	}
	if a.Reason != "CrashLoopBackOff" || a.Severity != SeverityCritical {
		t.Errorf("alert = %+v", a)
	}
	if a.Pod != "crash-1" {
		t.Errorf("pod = %q", a.Pod)
	}
}

func TestDetectFiltersNamespaces(t *testing.T) {
	allowed := crashPod("crash-faultlab", "faultlab", 2)
	other := crashPod("crash-kube", "kube-system", 20)
	kube := fake.NewSimpleClientset(allowed, other)
	d := NewDetector(kube, nil, []string{"faultlab"}, 5)
	alerts, state, err := d.Detect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Pods) != 1 || state.Pods[0].Namespace != "faultlab" {
		t.Errorf("state pods = %+v", state.Pods)
	}
	if len(alerts) != 1 || alerts[0].Namespace != "faultlab" {
		t.Errorf("alerts = %+v", alerts)
	}
}

func TestDetectNodeNotReady(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "k8s-lab"},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
			Type: corev1.NodeReady, Status: corev1.ConditionFalse, Reason: "KubeletNotReady",
		}}},
	}
	kube := fake.NewSimpleClientset(node)
	d := NewDetector(kube, nil, []string{"faultlab"}, 5)
	alerts, _, err := d.Detect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 1 || alerts[0].TargetKind != "Node" || alerts[0].Reason != "NodeNotReady" {
		t.Fatalf("alerts = %+v", alerts)
	}
}

func TestDetectExperimentBreach(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := resiliencev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	now := metav1.Now()
	rt := &resiliencev1alpha1.ResilienceTest{
		ObjectMeta: metav1.ObjectMeta{Name: "probe-loss", Namespace: "faultlab"},
		Spec: resiliencev1alpha1.ResilienceTestSpec{
			Target: resiliencev1alpha1.TargetSpec{Namespace: "faultlab", Selector: "app=probe"},
			Fault:  resiliencev1alpha1.FaultSpec{Type: resiliencev1alpha1.FaultNetem, Loss: 30},
		},
		Status: resiliencev1alpha1.ResilienceTestStatus{
			Phase:       resiliencev1alpha1.PhaseObserving,
			BreachSince: &now,
		},
	}
	crd := crdfake.NewClientBuilder().WithScheme(scheme).WithObjects(rt).Build()
	d := NewDetector(fake.NewSimpleClientset(), crd, []string{"faultlab"}, 5)
	alerts, _, err := d.Detect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range alerts {
		if a.Reason == "HypothesisBreach" && a.TargetKind == "ResilienceTest" && a.TargetName == "probe-loss" {
			found = true
		}
	}
	if !found {
		t.Fatalf("alerts = %+v", alerts)
	}
}
func TestDetectContainerError(t *testing.T) {
	pod := crashPod("crash-1", "faultlab", 4)
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		ExitCode: 1, Reason: "Error",
	}}
	dep := crashDeployment("faultlab", 0)
	kube := fake.NewSimpleClientset(pod, dep)
	d := NewDetector(kube, nil, []string{"faultlab"}, 5)
	alerts, _, err := d.Detect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 1 || alerts[0].Reason != "ContainerError" || alerts[0].TargetName != "crash" {
		t.Fatalf("alerts = %+v", alerts)
	}
}

func TestDetectDeploymentUnavailableWithoutPodIssue(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "crash-1", Namespace: "faultlab", Labels: map[string]string{"app": "crash"}},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	dep := crashDeployment("faultlab", 0)
	kube := fake.NewSimpleClientset(pod, dep)
	d := NewDetector(kube, nil, []string{"faultlab"}, 5)
	alerts, _, err := d.Detect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 1 || alerts[0].Reason != "DeploymentUnavailable" {
		t.Fatalf("alerts = %+v", alerts)
	}
}
