package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	cfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 本文件是 fake-client 测试的公共脚手架。
//
// 只放【被两个以上测试文件用到】的东西，否则它会变成一个什么都塞的杂物间 ——
// 那正是重构前的状态。判断标准很简单：只有一个文件用它，就放在那个文件里。

// newTestScheme 构造测试用的 scheme。
func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("AddToScheme(clientgo): %v", err)
	}
	if err := resiliencev1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("AddToScheme(resilience): %v", err)
	}
	return s
}

// newTestReconciler 构造一个可以直接调 Reconcile 的 Reconciler。
//
// 关键点：fake client 必须 WithStatusSubresource，否则 Update 和
// Status().Update 走同一条路径，测不出「status 写没写」这件事。
func newTestReconciler(t *testing.T, objs ...client.Object) (*ResilienceTestReconciler, client.Client) {
	t.Helper()
	s := newTestScheme(t)

	c := cfake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objs...).
		WithStatusSubresource(&resiliencev1alpha1.ResilienceTest{}).
		Build()

	r := &ResilienceTestReconciler{
		Client:    c,
		Scheme:    s,
		Clientset: fake.NewSimpleClientset(),
	}
	return r, c
}

// makeRT 造一个已经进入 PhaseRecovering 的 CR。
//
// 前置条件模拟「观测结束、故障已注入」的状态：
// finalizer 已存在（避免走 AddFinalizer 分支）、InjectedPods 非空。
func makeRT(phase resiliencev1alpha1.Phase, injected []string) *resiliencev1alpha1.ResilienceTest {
	started := metav1.Now()
	return &resiliencev1alpha1.ResilienceTest{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "t1",
			Namespace:  "faultlab",
			Generation: 1,
			Finalizers: []string{finalizerName},
		},
		Spec: resiliencev1alpha1.ResilienceTestSpec{
			Target: resiliencev1alpha1.TargetSpec{
				Namespace: "faultlab",
				Selector:  "app=probe",
			},
			Hypothesis: []resiliencev1alpha1.HypothesisRule{
				{Name: "p99", Expression: "latencyP99 < 600"},
			},
			Fault:    resiliencev1alpha1.FaultSpec{Type: resiliencev1alpha1.FaultNetem, Delay: "200ms"},
			Duration: "1m",
			Port:     8080,
			Endpoint: "/healthz",
		},
		Status: resiliencev1alpha1.ResilienceTestStatus{
			Phase:              phase,
			Verdict:            resiliencev1alpha1.VerdictPending,
			ObservedGeneration: 1,
			InjectedPods:       injected,
			StartedAt:          &started,
		},
	}
}

func ptrTime(t time.Time) *metav1.Time {
	mt := metav1.NewTime(t)
	return &mt
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// newCtx 是测试用的 context 简写。
func newCtx() context.Context { return context.Background() }

// podWithNetchaos 造一个带 Running netchaos 临时容器的 Pod。
//
// 用来模拟「注入成功后崩溃」的场景：Pod 上有临时容器，
// 但 status.InjectedPods 可能是空的。
func podWithNetchaos(ns, name, selector string) *corev1.Pod {
	kv := ""
	if i := indexByte(selector, '='); i >= 0 {
		kv = selector[i+1:]
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
			Labels:    map[string]string{"app": kv},
		},
		Spec: corev1.PodSpec{
			EphemeralContainers: []corev1.EphemeralContainer{
				{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
					Name:  "netchaos",
					Image: "localhost:5000/netshoot:latest",
				}},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			EphemeralContainerStatuses: []corev1.ContainerStatus{
				{
					Name:  "netchaos",
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				},
			},
		},
	}
}

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}

// rtWithGeneration 构造一个带指定 generation 的 CR。
func rtWithGeneration(gen int64, deleting bool) *resiliencev1alpha1.ResilienceTest {
	rt := &resiliencev1alpha1.ResilienceTest{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test",
			Namespace:  "faultlab",
			Generation: gen,
		},
	}
	if deleting {
		now := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		rt.SetDeletionTimestamp(&now)
	}
	return rt
}
