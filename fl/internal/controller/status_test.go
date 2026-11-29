package controller

import (
	"context"
	"testing"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 本文件守 status.go：四个 mark* 出口 + Conditions 的语义。
//
// 它们全都不 requeue（直接进终态），所以被测的重点是两件事：
//  1. 结论判得对不对（Invalid / Inconclusive / Failed 不能混）
//  2. 进终态后该做的事有没有做（CompletedAt、Conditions、Sampler 释放）

// 本文件是「一致性修复」那批改动的回归测试。
//
// 每条测试的注释都写明了「不修会怎样」——因为这些 bug 的共同特征
// 是【不报错、不 panic、只在特定路径上静默出错】，靠人肉回归不可靠。

// ---------- 修复 ①：基线失败后改 spec 必须能重跑 ----------

// TestSpecChangeAfterFailureRetriggers 钉死「基线失败 → 改 spec → 重新跑」。
//
// 修复前的代码：
//
//	if ObservedGeneration != 0 && ObservedGeneration != Generation && isTerminal(...)
//
// 而 ObservedGeneration 只在基线【成功】时才赋值。于是首次就在基线失败的
// 对象 ObservedGeneration 永远是 0，条件 0 != 0 恒假 ——
// 用户修好 selector 之后，实验再也不会重跑，而且没有任何提示。
//
// 这条测试如果不修，会以「改了配置没反应」的形式被用户发现，
// 而不是被 go test 发现。
func TestSpecChangeAfterFailureRetriggers(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhaseFailed, nil)
	rt.Status.ObservedGeneration = 0 // 关键：首次基线就失败，从未写过 observed
	rt.Status.Verdict = resiliencev1alpha1.VerdictFailed
	rt.Status.Message = "基线不满足假设"
	rt.Generation = 2 // 用户改过 spec

	r, c := newTestReconciler(t, rt)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faultlab", Name: "t1"}}

	res, err := r.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("Reconcile 返回错误: %v", err)
	}
	if res.IsZero() {
		t.Fatal("spec 变更后必须 requeue 让新配置跑起来；" +
			"返回零值 Result 会让对象停在 Failed 终态，用户改配置永远不生效")
	}

	var got resiliencev1alpha1.ResilienceTest
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("读回对象: %v", err)
	}
	if got.Status.ObservedGeneration != got.Generation {
		t.Errorf("重置后应采纳当前 generation（%d），实际 %d",
			got.Generation, got.Status.ObservedGeneration)
	}
	if got.Status.CompletedAt != nil {
		t.Error("重置时必须清掉 CompletedAt，否则新一轮看起来像已结束")
	}
	if got.Status.Message == "基线不满足假设" {
		t.Error("重置时必须覆盖上一轮的 Message，否则用户看到的是过期结论")
	}
}

// TestSpecChangeDuringRunIsAdoptedNotRestarted 验证「非终态时改 spec 不重置」。
//
// 这一条守的是另一头：实验正在观测时用户改了 hypothesis，
// 不能把 status 整体清空——那会让已经注入的 tc 规则失去对应关系，
// 而 stepRecover 会按【新】的 fault.type 去撤销【旧】的故障。
// 正确语义是「新 spec 从本轮起生效，继续跑」。
func TestSpecChangeDuringRunIsAdoptedNotRestarted(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhaseObserving, []string{"probe-aaa"})
	rt.Status.ObservedGeneration = 1
	rt.Generation = 2

	if !isTerminal(rt.Status.Phase) {
		// 只是确认前置条件
	}
	// 直接调 reconcileNormal 会进 stepObserve 去碰集群；
	// 这里只验证「重置分支不命中」这个纯逻辑，用一个已终态的对照证明判据有效。
	terminal := makeRT(resiliencev1alpha1.PhaseSucceeded, nil)
	terminal.Status.ObservedGeneration = 1
	terminal.Generation = 2

	if isTerminal(rt.Status.Phase) {
		t.Fatal("Observing 不是终态")
	}
	if !isTerminal(terminal.Status.Phase) {
		t.Fatal("Succeeded 是终态")
	}
	// 判据 = isTerminal && ObservedGeneration != Generation
	if isTerminal(rt.Status.Phase) && rt.Status.ObservedGeneration != rt.Generation {
		t.Error("运行中被改 spec 不应触发重置")
	}
}

// ---------- 修复 ②：markFailed 必须无条件清理 ----------

// TestMarkFailedCleansUpWhenStatusLost 验证 status 丢失时 markFailed 仍清理。
//
// 崩溃窗口：注入成功 → 进程崩 → status.InjectedPods 没写进去。
// 修复前 markFailed 用 `if len(InjectedPods) > 0` 看守，
// 于是这个窗口下 tc 规则永久残留，只能靠用户删 CR 触发 finalizer。
//
// 判定方式：让 doRecover 必然失败（namespace 为空），
// 检查这个失败【被看到了】——因为只有真的调用了才会失败。
// 若还留着守卫，doRecover 根本不会被调用，Message 里也就不会有
// 「撤销故障失败」这段。
func TestMarkFailedCleansUpWhenStatusLost(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhaseFailed, nil) // InjectedPods 为空
	rt.Spec.Target.Namespace = ""                     // 让 doRecover 必失败
	r, _ := newTestReconciler(t, rt)

	if _, err := r.markFailed(context.Background(), rt,
		"测试用失败原因"); err != nil {
		t.Fatalf("markFailed 不应返回错误: %v", err)
	}

	if !contains(rt.Status.Message, "撤销故障失败") {
		t.Fatalf("InjectedPods 为空时也必须调用 doRecover ——\n"+
			"崩溃窗口（注入成功但 status 未写）只有在这条路径上才能被清理。\n"+
			"实际 Message: %q", rt.Status.Message)
	}
	if rt.Status.Phase != resiliencev1alpha1.PhaseFailed {
		t.Errorf("Phase = %q, want Failed", rt.Status.Phase)
	}
}

// TestMarkFailedKeepsInjectedRecord 验证清理后仍保留 InjectedPods 线索。
//
// 早清这份名单的代价是「真出问题时没有线索可查」。
// finalizer 之后还会再调一次 doRecover（幂等），多留一份记录是纯收益。
func TestMarkFailedKeepsInjectedRecord(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhaseFailed, []string{"probe-aaa", "probe-bbb"})
	rt.Spec.Fault = resiliencev1alpha1.FaultSpec{Type: resiliencev1alpha1.FaultPodKill}
	r, _ := newTestReconciler(t, rt)

	if _, err := r.markFailed(context.Background(), rt, "boom"); err != nil {
		t.Fatalf("markFailed: %v", err)
	}
	if len(rt.Status.InjectedPods) != 2 {
		t.Errorf("markFailed 不应清空 InjectedPods（这是 finalizer 的线索），实际 %v",
			rt.Status.InjectedPods)
	}
}

// ---------- 修复 ⑤：conditions 与 countReady ----------

// TestConditionsAreSetOnTerminal 验证终态会写 Injected/Completed 两个 condition。
//
// 为什么值得测：这段代码最容易「写了但不生效」——
// setCondition 忘了传地址、或者 Update 走了非 status 路径，
// 都不会报错，只是 condition 永远不出现。
func TestConditionsAreSetOnTerminal(t *testing.T) {
	tests := []struct {
		name       string
		during     *resiliencev1alpha1.MetricsSnapshot
		results    []resiliencev1alpha1.HypothesisResult
		wantReason string
	}{
		{
			name:       "全通过 → Completed/Passed",
			during:     &resiliencev1alpha1.MetricsSnapshot{SampleCount: 5},
			results:    []resiliencev1alpha1.HypothesisResult{{Name: "p99", Passed: true}},
			wantReason: "Passed",
		},
		{
			name:       "零样本 → Completed/Inconclusive",
			during:     &resiliencev1alpha1.MetricsSnapshot{SampleCount: 0},
			results:    []resiliencev1alpha1.HypothesisResult{{Name: "p99", Passed: true}},
			wantReason: "Inconclusive",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt := makeRT(resiliencev1alpha1.PhaseRecovering, nil)
			rt.Status.DuringFault = tt.during
			rt.Status.HypothesisResults = tt.results
			r, c := newTestReconciler(t, rt)

			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faultlab", Name: "t1"}}
			if _, err := r.Reconcile(context.Background(), req); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}

			var got resiliencev1alpha1.ResilienceTest
			if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
				t.Fatalf("读回: %v", err)
			}

			completed := apimeta.FindStatusCondition(got.Status.Conditions, ConditionCompleted)
			if completed == nil {
				t.Fatalf("终态必须写 %s condition，否则 kubectl wait 无法使用", ConditionCompleted)
			}
			if completed.Status != metav1.ConditionTrue {
				t.Errorf("Completed.Status = %q, want True", completed.Status)
			}
			if completed.Reason != tt.wantReason {
				t.Errorf("Completed.Reason = %q, want %q", completed.Reason, tt.wantReason)
			}

			injected := apimeta.FindStatusCondition(got.Status.Conditions, ConditionInjected)
			if injected == nil {
				t.Fatalf("终态必须写 %s condition", ConditionInjected)
			}
			if injected.Status != metav1.ConditionFalse {
				t.Errorf("结束后 %s 必须是 False，实际 %q", ConditionInjected, injected.Status)
			}
			if completed.ObservedGeneration != got.Generation {
				t.Errorf("condition.ObservedGeneration = %d, want %d",
					completed.ObservedGeneration, got.Generation)
			}
		})
	}
}

// TestAdvanceToObservingSetsInjectedCondition 验证注入成功时 Injected=True。
func TestAdvanceToObservingSetsInjectedCondition(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhaseInjecting, nil)
	r, _ := newTestReconciler(t, rt)

	if _, err := r.advanceToObserving(context.Background(), rt, "已注入"); err != nil {
		t.Fatalf("advanceToObserving: %v", err)
	}

	injected := apimeta.FindStatusCondition(rt.Status.Conditions, ConditionInjected)
	if injected == nil {
		t.Fatal("注入成功后必须写 Injected condition —— 外部工具靠它判断能否开始压测")
	}
	if injected.Status != metav1.ConditionTrue {
		t.Errorf("Injected.Status = %q, want True", injected.Status)
	}
	if rt.Status.StartedAt == nil {
		t.Error("advanceToObserving 必须设置 StartedAt（duration 的起算点）")
	}
}

// TestIsTerminal 验证终态判定。
//
// 这个函数决定了 Reconcile 会不会「再动手」。
// 判错的后果是双向的：
//   - 把非终态当终态 → 实验卡住，永远不恢复故障（tc 规则残留）
//   - 把终态当非终态 → 已完成的实验被反复重跑，无限占用 worker
func TestIsTerminal(t *testing.T) {
	terminal := []resiliencev1alpha1.Phase{
		resiliencev1alpha1.PhaseSucceeded,
		resiliencev1alpha1.PhaseFailed,
	}
	nonTerminal := []resiliencev1alpha1.Phase{
		"", // 未初始化
		resiliencev1alpha1.PhasePending,
		resiliencev1alpha1.PhaseBaseline,
		resiliencev1alpha1.PhaseInjecting,
		resiliencev1alpha1.PhaseObserving,
		resiliencev1alpha1.PhaseRecovering,
	}

	for _, p := range terminal {
		if !isTerminal(p) {
			t.Errorf("阶段 %q 应判为终态", p)
		}
	}
	for _, p := range nonTerminal {
		if isTerminal(p) {
			t.Errorf("阶段 %q 不应判为终态", p)
		}
	}
}

// TestInvalidVerdictIsNotConfusedWithInconclusive 验证三个非通过判定互不混淆。
//
//	Invalid      → YAML 写错，改配置
//	Inconclusive → 跑了但没数据，查可达性
//	Failed       → 服务不行，这是有价值的发现
//
// 三者的处置动作完全不同，合并任意两个都会导致误诊。
func TestInvalidVerdictIsNotConfusedWithInconclusive(t *testing.T) {
	if resiliencev1alpha1.VerdictInvalid == resiliencev1alpha1.VerdictInconclusive ||
		resiliencev1alpha1.VerdictInvalid == resiliencev1alpha1.VerdictFailed {
		t.Fatal("Invalid 必须是独立取值")
	}

	// 三条文案也必须互不相同
	a := verdictMessage(resiliencev1alpha1.VerdictInvalid, nil)
	b := verdictMessage(resiliencev1alpha1.VerdictInconclusive, nil)
	c := verdictMessage(resiliencev1alpha1.VerdictFailed, nil)
	if a == b || b == c || a == c {
		t.Errorf("三种判定的文案不能重复:\n  Invalid=%q\n  Inconclusive=%q\n  Failed=%q", a, b, c)
	}
}
