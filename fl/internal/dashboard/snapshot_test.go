package dashboard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// fixturePath 指向公开仓库里的演示快照。
//
// 这个测试的价值不是「JSON 能解析」—— 而是把 web/demo/snapshot.json
// 变成 Go 侧契约的守卫：字段名写错、时间格式变了、hypothesis 结构
// 被重命名，都会在这里立刻变红，而不是等到打开页面才发现是空白。
func fixturePath(t *testing.T) string {
	t.Helper()
	p := filepath.Join("..", "..", "..", "web", "demo", "snapshot.json")
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("演示快照不存在: %v", err)
	}
	return p
}

func loadFixture(t *testing.T) *Snapshot {
	t.Helper()
	raw, err := os.ReadFile(fixturePath(t))
	if err != nil {
		t.Fatalf("读取演示快照: %v", err)
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("解析演示快照: %v", err)
	}
	return &snap
}

func TestDemoSnapshotShape(t *testing.T) {
	snap := loadFixture(t)
	if snap.Source != "demo" {
		t.Errorf("source = %q, want demo", snap.Source)
	}
	if snap.Context == "" || snap.ClusterVersion == "" {
		t.Errorf("演示快照缺少 context / clusterVersion")
	}
	if len(snap.Experiments) != 6 {
		t.Fatalf("experiments = %d, want 6", len(snap.Experiments))
	}
	if len(snap.Pods) != 6 || len(snap.Nodes) != 1 || len(snap.Namespaces) != 5 || len(snap.Deployments) != 4 {
		t.Errorf("集群对象数量不符合演示数据: pods=%d nodes=%d ns=%d deployments=%d",
			len(snap.Pods), len(snap.Nodes), len(snap.Namespaces), len(snap.Deployments))
	}
	if snap.Summary.Pods != 6 || snap.Summary.PodsRunning != 6 || snap.Summary.PodsReady != 6 || snap.Summary.NodesReady != 1 {
		t.Errorf("summary 不一致: %+v", snap.Summary)
	}

	var passed, failed, inconclusive, invalid *Experiment
	for i := range snap.Experiments {
		switch snap.Experiments[i].Name {
		case "probe-tolerates-200ms":
			passed = &snap.Experiments[i]
		case "probe-tolerates-loss30":
			failed = &snap.Experiments[i]
		case "probe-inconclusive-selector":
			inconclusive = &snap.Experiments[i]
		case "probe-invalid-expression":
			invalid = &snap.Experiments[i]
		}
	}
	if passed == nil || failed == nil || inconclusive == nil || invalid == nil {
		t.Fatalf("演示快照缺少用于展示四种结论的实验")
	}

	if passed.Status.Verdict != "Passed" || passed.Status.Phase != "Succeeded" {
		t.Errorf("200ms 实验应为 Succeeded/Passed，实际 %s/%s", passed.Status.Phase, passed.Status.Verdict)
	}
	if passed.Status.Baseline == nil || passed.Status.DuringFault == nil {
		t.Fatalf("200ms 实验缺少基线或故障快照")
	}
	if got := passed.Status.Baseline.LatencyP99; got != 1.71 {
		t.Errorf("baseline P99 = %v, want 1.71", got)
	}
	if got := passed.Status.DuringFault.LatencyP50; got != 401.49 {
		t.Errorf("during P50 = %v, want 401.49", got)
	}
	if len(passed.Status.HypothesisResults) != 5 {
		t.Errorf("hypothesisResults = %d, want 5", len(passed.Status.HypothesisResults))
	}
	for _, r := range passed.Status.HypothesisResults {
		if !r.Passed {
			t.Errorf("200ms 实验的假设 %q 应为成立", r.Name)
		}
		if len(r.Actual) != 8 {
			t.Errorf("假设 %q 的 actual 变量数 = %d, want 8", r.Name, len(r.Actual))
		}
	}

	if failed.Status.Verdict != "Failed" {
		t.Errorf("loss30 实验 verdict = %q, want Failed", failed.Status.Verdict)
	}
	if failed.Status.DuringFault == nil || failed.Status.DuringFault.FailureCount != 1 {
		t.Errorf("loss30 应记录 1 个失败样本")
	}

	if inconclusive.Status.Verdict != "Inconclusive" || inconclusive.Status.Phase != "Failed" {
		t.Errorf("inconclusive 实验应为 Failed/Inconclusive，实际 %s/%s",
			inconclusive.Status.Phase, inconclusive.Status.Verdict)
	}
	if inconclusive.Status.Baseline != nil || inconclusive.Status.DuringFault != nil {
		t.Errorf("没有匹配 Pod 的实验不应有指标快照")
	}
	if inconclusive.Status.Message != "没有匹配 selector 的 Pod" {
		t.Errorf("inconclusive message = %q", inconclusive.Status.Message)
	}

	if invalid.Status.Verdict != "Invalid" || invalid.Status.Baseline != nil {
		t.Errorf("invalid 实验应为 Invalid 且没有基线")
	}
	if len(invalid.Status.HypothesisResults) != 0 {
		t.Errorf("invalid 实验不应有假设结果（一行都没执行）")
	}

	// 序列化回去必须仍可解析：防止前端收到 NaN / 非法 JSON。
	out, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("重新序列化: %v", err)
	}
	var round Snapshot
	if err := json.Unmarshal(out, &round); err != nil {
		t.Fatalf("回读序列化结果: %v", err)
	}
}

func TestConvertExperiment(t *testing.T) {
	now := time.Date(2026, 11, 30, 16, 47, 2, 0, time.FixedZone("CST", 8*3600))
	at := metav1.NewTime(now)
	started := metav1.NewTime(now.Add(time.Second))
	completed := metav1.NewTime(now.Add(time.Minute))
	rt := &resiliencev1alpha1.ResilienceTest{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "probe-demo",
			Namespace:         "faultlab",
			CreationTimestamp: metav1.NewTime(now.Add(-time.Minute)),
			Generation:        2,
		},
		Spec: resiliencev1alpha1.ResilienceTestSpec{
			Target: resiliencev1alpha1.TargetSpec{Namespace: "faultlab", Selector: "app=probe"},
			Hypothesis: []resiliencev1alpha1.HypothesisRule{
				{Name: "错误率低于 1%", Expression: "errorRate < 0.01"},
			},
			Fault: resiliencev1alpha1.FaultSpec{
				Type: resiliencev1alpha1.FaultNetem, Delay: "200ms", Jitter: "50ms",
			},
			Duration: "1m", SampleInterval: "2s", Endpoint: "/healthz", Port: 8080,
		},
		Status: resiliencev1alpha1.ResilienceTestStatus{
			Phase:              resiliencev1alpha1.PhaseSucceeded,
			Verdict:            resiliencev1alpha1.VerdictPassed,
			ObservedGeneration: 2,
			Baseline: &resiliencev1alpha1.MetricsSnapshot{
				ErrorRate: 0, LatencyP99: 1.71, SampleCount: 501, SuccessCount: 501,
				ReadyReplicas: 3, At: &at,
			},
			DuringFault: &resiliencev1alpha1.MetricsSnapshot{
				ErrorRate: 0.01, LatencyP99: 402.85, SampleCount: 111, SuccessCount: 110,
				FailureCount: 1, ReadyReplicas: 3, At: &at,
			},
			HypothesisResults: []resiliencev1alpha1.HypothesisResult{
				{
					Name: "错误率低于 1%", Expression: "errorRate < 0.01", Passed: true,
					Actual: map[string]string{"errorRate": "0.0100"},
				},
			},
			InjectedPods: []string{"probe-1", "probe-2"},
			StartedAt:    &started,
			CompletedAt:  &completed,
			Message:      "实验完成",
			Conditions: []metav1.Condition{
				{Type: "Completed", Status: metav1.ConditionTrue, Reason: "Passed", Message: "ok"},
			},
		},
	}

	exp := convertExperiment(rt)
	if exp.Name != "probe-demo" || exp.Namespace != "faultlab" {
		t.Errorf("名称/命名空间映射错误: %+v", exp)
	}
	if exp.Generation != 2 || exp.ObservedGeneration != 2 {
		t.Errorf("generation 映射错误: %d/%d", exp.Generation, exp.ObservedGeneration)
	}
	if exp.Spec.Target.Selector != "app=probe" || exp.Spec.Fault.Delay != "200ms" {
		t.Errorf("spec 映射错误: %+v", exp.Spec)
	}
	if exp.Status.Baseline == nil || exp.Status.Baseline.LatencyP99 != 1.71 {
		t.Errorf("baseline 映射错误: %+v", exp.Status.Baseline)
	}
	if exp.Status.DuringFault == nil || exp.Status.DuringFault.FailureCount != 1 {
		t.Errorf("duringFault 映射错误: %+v", exp.Status.DuringFault)
	}
	if len(exp.Status.HypothesisResults) != 1 || exp.Status.HypothesisResults[0].Actual["errorRate"] != "0.0100" {
		t.Errorf("hypothesisResults 映射错误: %+v", exp.Status.HypothesisResults)
	}
	if exp.Status.InjectedPods == nil {
		t.Errorf("InjectedPods 应为空切片而不是 nil（JSON 需要 [] 而非 null）")
	}
	if len(exp.Status.Conditions) != 1 || exp.Status.Conditions[0].LastTransitionTime != nil {
		t.Errorf("条件时间不应被伪造: %+v", exp.Status.Conditions)
	}
	if exp.Status.StartedAt == nil || !exp.Status.StartedAt.Equal(started.Time) {
		t.Errorf("startedAt 映射错误")
	}
}

func TestBuildPods(t *testing.T) {
	pods := []corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "b-pod", Namespace: "ns", CreationTimestamp: metav1.NewTime(time.Now())},
			Spec:       corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: "app", Image: "img:v1"}}},
			Status: corev1.PodStatus{
				Phase:      corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: "app", Ready: true, RestartCount: 2, Image: "img:v1",
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "a-pod", Namespace: "ns", CreationTimestamp: metav1.NewTime(time.Now())},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "img:v1"}}},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: "app", Ready: false, RestartCount: 0,
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
				}},
			},
		},
	}
	out := buildPods(pods)
	if len(out) != 2 {
		t.Fatalf("pods = %d, want 2", len(out))
	}
	// 排序：同命名空间按名字，a-pod 在前。
	if out[0].Name != "a-pod" || out[1].Name != "b-pod" {
		t.Fatalf("排序错误: %s, %s", out[0].Name, out[1].Name)
	}
	if out[1].Restarts != 2 || !out[1].Ready || out[1].ReadyContainers != 1 {
		t.Errorf("b-pod 状态映射错误: %+v", out[1])
	}
	if out[0].Containers[0].State != "waiting" || out[0].Containers[0].Reason != "ContainerCreating" {
		t.Errorf("a-pod 容器状态映射错误: %+v", out[0].Containers)
	}
}

func TestBuildSummary(t *testing.T) {
	snap := &Snapshot{
		Nodes: []Node{{Ready: true}, {Ready: false}},
		Pods: []Pod{
			{Phase: "Running", Ready: true}, {Phase: "Running", Ready: false},
			{Phase: "Pending"}, {Phase: "Failed"},
		},
		Namespaces:  []Namespace{{}, {}},
		Deployments: []Deployment{{}},
	}
	sum := buildSummary(snap)
	if sum.Nodes != 2 || sum.NodesReady != 1 || sum.Pods != 4 || sum.PodsRunning != 2 ||
		sum.PodsReady != 1 || sum.PodsPending != 1 || sum.PodsFailed != 1 ||
		sum.Namespaces != 2 || sum.Deployments != 1 {
		t.Errorf("summary = %+v", sum)
	}
}
