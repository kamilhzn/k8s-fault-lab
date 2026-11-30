package aiops

import (
	"context"
	"io"
	"log"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	crdfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

func testIncident(kind, ns, name string) *Incident {
	return &Incident{
		Target: Target{Kind: kind, Namespace: ns, Name: name},
		Evidence: &Evidence{
			Workload: &WorkloadEvidence{Kind: "Deployment", Namespace: ns, Name: name, Revisions: 2},
			Pods:     []PodEvidence{{Name: name + "-pod", Namespace: ns}},
		},
	}
}

func TestActionValidateRejectsForeignNamespace(t *testing.T) {
	e := NewActionExecutor(fake.NewSimpleClientset(), nil, []string{"faultlab"}, log.New(io.Discard, "", 0))
	inc := testIncident("Deployment", "faultlab", "crash")
	action := &ProposedAction{Tool: "restart_deployment", Args: map[string]any{"namespace": "default", "name": "crash"}}
	if err := e.Validate(inc, action); err == nil {
		t.Fatal("expected namespace rejection")
	}
}

func TestActionValidateRejectsForeignTarget(t *testing.T) {
	e := NewActionExecutor(fake.NewSimpleClientset(), nil, []string{"faultlab"}, log.New(io.Discard, "", 0))
	inc := testIncident("Deployment", "faultlab", "crash")
	action := &ProposedAction{Tool: "restart_deployment", Args: map[string]any{"namespace": "faultlab", "name": "probe"}}
	if err := e.Validate(inc, action); err == nil {
		t.Fatal("expected target rejection")
	}
}

func TestActionRestartDeployment(t *testing.T) {
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "crash", Namespace: "faultlab"},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}},
		},
	}
	kube := fake.NewSimpleClientset(dep)
	e := NewActionExecutor(kube, nil, []string{"faultlab"}, log.New(io.Discard, "", 0))
	inc := testIncident("Deployment", "faultlab", "crash")
	action := &ProposedAction{Tool: "restart_deployment", Args: map[string]any{"namespace": "faultlab", "name": "crash"}}
	result, err := e.Execute(context.Background(), inc, action)
	if err != nil {
		t.Fatal(err)
	}
	if result == "" {
		t.Fatal("empty result")
	}
	got, err := kube.AppsV1().Deployments("faultlab").Get(context.Background(), "crash", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] == "" {
		t.Error("restartedAt annotation missing")
	}
}

func TestActionDeletePod(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "crash-pod", Namespace: "faultlab"}}
	kube := fake.NewSimpleClientset(pod)
	e := NewActionExecutor(kube, nil, []string{"faultlab"}, log.New(io.Discard, "", 0))
	inc := testIncident("Deployment", "faultlab", "crash")
	action := &ProposedAction{Tool: "delete_pod", Args: map[string]any{"namespace": "faultlab", "name": "crash-pod"}}
	if _, err := e.Execute(context.Background(), inc, action); err != nil {
		t.Fatal(err)
	}
	if _, err := kube.CoreV1().Pods("faultlab").Get(context.Background(), "crash-pod", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("pod still exists, err=%v", err)
	}
}

func TestActionRollbackDeployment(t *testing.T) {
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "crash", Namespace: "faultlab", UID: "dep-uid",
			Annotations: map[string]string{"deployment.kubernetes.io/revision": "2"},
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "crash"}},
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "probe", Image: "probe:v2",
					Env: []corev1.EnvVar{{Name: "FAIL_ON_START", Value: "1"}},
				}}},
			},
		},
	}
	owner := []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "crash", UID: "dep-uid", Controller: ptr.To(true)}}
	oldRS := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "crash-old", Namespace: "faultlab", UID: "rs-old", OwnerReferences: owner,
			Annotations: map[string]string{"deployment.kubernetes.io/revision": "1"},
		},
		Spec: appsv1.ReplicaSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "probe", Image: "probe:v1",
			Env: []corev1.EnvVar{{Name: "FAIL_ON_START", Value: "0"}},
		}}}}},
	}
	newRS := oldRS.DeepCopy()
	newRS.Name = "crash-new"
	newRS.UID = "rs-new"
	newRS.Annotations["deployment.kubernetes.io/revision"] = "2"
	newRS.Spec.Template.Spec.Containers[0].Image = "probe:v2"
	newRS.Spec.Template.Spec.Containers[0].Env[0].Value = "1"

	kube := fake.NewSimpleClientset(dep, oldRS, newRS)
	e := NewActionExecutor(kube, nil, []string{"faultlab"}, log.New(io.Discard, "", 0))
	inc := testIncident("Deployment", "faultlab", "crash")
	action := &ProposedAction{Tool: "rollback_deployment", Args: map[string]any{"namespace": "faultlab", "name": "crash"}}
	result, err := e.Execute(context.Background(), inc, action)
	if err != nil {
		t.Fatal(err)
	}
	if result == "" {
		t.Fatal("empty result")
	}
	got, err := kube.AppsV1().Deployments("faultlab").Get(context.Background(), "crash", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	env := got.Spec.Template.Spec.Containers[0].Env[0]
	if env.Name != "FAIL_ON_START" || env.Value != "0" {
		t.Fatalf("template not rolled back: %+v", env)
	}
	if got.Spec.Template.Annotations["faultlab.io/rolled-back-to"] != "1" {
		t.Errorf("rollback annotation = %q", got.Spec.Template.Annotations["faultlab.io/rolled-back-to"])
	}
}

func TestActionStopExperiment(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := resiliencev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	rt := &resiliencev1alpha1.ResilienceTest{ObjectMeta: metav1.ObjectMeta{Name: "probe-loss", Namespace: "faultlab"}}
	crd := crdfake.NewClientBuilder().WithScheme(scheme).WithObjects(rt).Build()
	e := NewActionExecutor(fake.NewSimpleClientset(), crd, []string{"faultlab"}, log.New(io.Discard, "", 0))
	inc := &Incident{
		Target:   Target{Kind: "ResilienceTest", Namespace: "faultlab", Name: "probe-loss"},
		Evidence: &Evidence{Experiments: []ExperimentEvidence{{Name: "probe-loss", Namespace: "faultlab"}}},
	}
	action := &ProposedAction{Tool: "stop_resilience_test", Args: map[string]any{"namespace": "faultlab", "name": "probe-loss"}}
	if _, err := e.Execute(context.Background(), inc, action); err != nil {
		t.Fatal(err)
	}
	if err := crd.Get(context.Background(), ctrlclient.ObjectKey{Namespace: "faultlab", Name: "probe-loss"}, rt); !apierrors.IsNotFound(err) {
		t.Fatalf("experiment still exists, err=%v", err)
	}
}

func TestAutoEligiblePolicy(t *testing.T) {
	e := NewActionExecutor(fake.NewSimpleClientset(), nil, []string{"faultlab"}, log.New(io.Discard, "", 0))
	inc := testIncident("Deployment", "faultlab", "crash")
	low := &ProposedAction{Tool: "restart_deployment", Risk: "low", Args: map[string]any{"namespace": "faultlab", "name": "crash"}}
	if !e.AutoEligible(inc, low) {
		t.Error("low risk restart should be auto eligible")
	}
	medium := &ProposedAction{Tool: "rollback_deployment", Risk: "medium", Args: map[string]any{"namespace": "faultlab", "name": "crash"}}
	if e.AutoEligible(inc, medium) {
		t.Error("medium risk rollback must not be auto eligible")
	}
}

var _ = io.Discard
