package controller

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 本文件守 validate.go：CR 写错时不能给出服务层面的结论。
//
// 这是本项目唯一一类「不报错、不崩溃，但结论完全错误」的 bug：
// 表达式编译失败会被 probe.EvaluateAll 判成 Passed=false（不是 error），
// 于是实验照常跑完，最终 Verdict=Failed，Message 是「服务未扛住本次故障」。
//
// 用户看到这个结论会去查服务、查网络、查 Pod —— 而真相是他少打了一个字母。
// 错误结论看起来完全合理（延迟确实变高了），所以极难被怀疑。

// 本文件守「CR 写错时不能给出服务层面的结论」这条线。
//
// 这是整个项目里唯一一类「不报错、不崩溃，但结论完全错误」的 bug：
// 表达式编译失败会被 probe.EvaluateAll 判成 Passed=false（不是 error），
// 于是实验照常跑完，最终 Verdict=Failed，Message 是「服务未扛住本次故障」。
//
// 用户看到这个结论会去查服务、查网络、查 Pod —— 而真相是他少打了一个字母。
// 错误结论看起来完全合理（延迟确实变高了），所以极难被怀疑。

// TestInvalidExpressionIsRejectedBeforeSampling 验证表达式写错时实验不开始。
//
// 判据：Phase 进终态，Verdict=Invalid（不是 Failed），
// 且【从未】进入 Baseline 之后的阶段 —— 也就是说一个请求都没发过。
func TestInvalidExpressionIsRejectedBeforeSampling(t *testing.T) {
	// 不能用 makeRT：它为了模拟「故障已注入」的 Recovering 状态，
	// 预置了 StartedAt 和 InjectedPods。本用例要的恰恰是"全新对象"。
	rt := makeRT(resiliencev1alpha1.PhasePending, nil)
	rt.Status = resiliencev1alpha1.ResilienceTestStatus{
		Phase:              resiliencev1alpha1.PhasePending,
		Verdict:            resiliencev1alpha1.VerdictPending,
		ObservedGeneration: 1,
	}
	rt.Spec.Hypothesis = []resiliencev1alpha1.HypothesisRule{
		{Name: "P99", Expression: "latencyP99 < 600"},
		{Name: "拼错的变量", Expression: "p99 < 600"}, // 变量名不存在
	}

	r, c := newTestReconciler(t, rt)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faultlab", Name: "t1"}}

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile 不应返回 error（配置错误进终态，不是重试）: %v", err)
	}

	var got resiliencev1alpha1.ResilienceTest
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("读回: %v", err)
	}

	if got.Status.Verdict != resiliencev1alpha1.VerdictInvalid {
		t.Fatalf("Verdict = %q, want Invalid\n"+
			"表达式编译失败绝不能判 Failed —— 那等于告诉用户「你的服务不行」，\n"+
			"而实际问题是他的 YAML 写错了。Message=%q",
			got.Status.Verdict, got.Status.Message)
	}
	if got.Status.Phase != resiliencev1alpha1.PhaseFailed {
		t.Errorf("Phase = %q, want Failed（过程必须结束）", got.Status.Phase)
	}
	if got.Status.CompletedAt == nil {
		t.Error("应记录 CompletedAt")
	}
	// 关键：不能进入过 Baseline 之后的阶段
	if got.Status.Baseline != nil {
		t.Error("配置非法时不应采集基线（Baseline 应为空）")
	}
	if got.Status.StartedAt != nil {
		t.Error("配置非法时不应注入故障（StartedAt 应为空）")
	}
	// 错误信息必须点名是哪一条
	if !strings.Contains(got.Status.Message, "拼错的变量") {
		t.Errorf("Message 应指出具体哪条假设有问题，实际: %q", got.Status.Message)
	}
}

// TestValidateResilienceTestReportsAllProblems 验证一次报出所有问题。
//
// 只报第一个错会让用户「改一条、apply、再被告知下一条」，
// 3 条表达式错就要来回 3 次。这是没必要的心智负担。
func TestValidateResilienceTestReportsAllProblems(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhasePending, nil)
	rt.Spec.Hypothesis = []resiliencev1alpha1.HypothesisRule{
		{Name: "A", Expression: "p99 < 600"},        // 变量名错
		{Name: "B", Expression: ""},                 // 空表达式
		{Name: "", Expression: "latencyP99 < 600"},  // 空名字
		{Name: "D", Expression: "errorRate < 0.01"}, // 这条是对的
	}
	rt.Spec.Fault.Type = "netem"

	err := validateResilienceTest(rt)
	if err == nil {
		t.Fatal("应报错")
	}
	msg := err.Error()

	// 四个独立问题都要被提到
	for _, want := range []string{"hypothesis[0]", "hypothesis[1]", "hypothesis[2]", "name 不能为空"} {
		if !strings.Contains(msg, want) {
			t.Errorf("错误信息应包含 %q，实际:\n%s", want, msg)
		}
	}
	// 正确的那条不该被误报
	if strings.Contains(msg, "hypothesis[3]") {
		t.Errorf("第 4 条表达式合法，不应被报错:\n%s", msg)
	}
}

// TestValidateResilienceTestAcceptsValid 验证合法配置能通过。
func TestValidateResilienceTestAcceptsValid(t *testing.T) {
	for _, f := range []resiliencev1alpha1.FaultSpec{
		{Type: resiliencev1alpha1.FaultNetem, Delay: "200ms"},
		{Type: resiliencev1alpha1.FaultPodKill},
	} {
		rt := makeRT(resiliencev1alpha1.PhasePending, nil)
		rt.Spec.Fault = f
		if err := validateResilienceTest(rt); err != nil {
			t.Errorf("合法配置不应报错（fault=%v）: %v", f.Type, err)
		}
	}
}

// TestValidateResilienceTestRejectsBadFaultType 验证未知故障类型被前置拦住。
func TestValidateResilienceTestRejectsBadFaultType(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhasePending, nil)
	rt.Spec.Fault = resiliencev1alpha1.FaultSpec{Type: "cpuburn"}

	err := validateResilienceTest(rt)
	if err == nil {
		t.Fatal("未知故障类型应被拦住")
	}
	if !strings.Contains(err.Error(), "netem") || !strings.Contains(err.Error(), "podkill") {
		t.Errorf("错误应列出支持的类型，实际: %v", err)
	}
}

// TestInvalidCanBeRetriedAfterFix 验证改好 YAML 后能重新跑。
//
// 这是 Invalid 与 Failed 的另一个实际差别：
// 用户修好表达式后 apply，generation 递增，必须能自动重跑 ——
// 否则「报错了但不告诉你改完就好」，等于死路一条。
func TestInvalidCanBeRetriedAfterFix(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhaseFailed, nil)
	rt.Status.Verdict = resiliencev1alpha1.VerdictInvalid
	rt.Status.ObservedGeneration = 1
	rt.Generation = 2 // 用户改过 spec

	r, c := newTestReconciler(t, rt)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faultlab", Name: "t1"}}

	res, err := r.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.IsZero() {
		t.Fatal("spec 变更后必须 requeue —— 否则用户改好配置也不会有任何反应")
	}

	var got resiliencev1alpha1.ResilienceTest
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("读回: %v", err)
	}
	if got.Status.Verdict == resiliencev1alpha1.VerdictInvalid {
		t.Error("重置后不应保留上一轮的 Invalid 判定")
	}
	if got.Status.CompletedAt != nil {
		t.Error("重置后应清掉 CompletedAt")
	}
}
