package controller

import (
	"context"
	"net/http"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// ────────────────────────────────────────────────────────────
// envtest · 观测阶段（对标 observe.go）
// ────────────────────────────────────────────────────────────
//
// 这一组守的是「结论不会错」：观测期数据不足时绝不能判 Passed。
//
// 单元测试 TestZeroSamplesMustNotPass 直接调 finalVerdict，
// 验证的是判定函数本身。但真正的风险在【状态机这一侧】——
// List 到 0 个 Pod 之后，sampleRound 会返回零值快照，
// 而上层是否真的把它判成 Inconclusive，必须走完整链路才算数。

// observingRT 造一个「已进入观测阶段」的 CR 并提交到 API Server。
//
// 抽成 helper 是因为这组用例的前置状态完全一样，
// 唯一的变量是「集群里后来发生了什么」。
func observingRT(t *testing.T, ctx context.Context, ns string,
	name string, port int32) (types.NamespacedName, *resiliencev1alpha1.ResilienceTest) {

	t.Helper()

	rt := newEnvRT(ns, name, port,
		[]resiliencev1alpha1.HypothesisRule{
			// 阈值型假设：在零样本快照下会「通过」——这正是危险之处
			{Name: "P99 低于 600ms", Expression: "latencyP99 < 600"},
			{Name: "错误率低于 1%", Expression: "errorRate < 0.01"},
		})
	rt.Finalizers = []string{finalizerName}
	createEnvRT(t, ctx, rt)

	started := secondsAgo(10) // 已经观测了 10 秒（duration=1m，还没到期）
	pushStatus(t, ctx, rt, resiliencev1alpha1.ResilienceTestStatus{
		Phase:        resiliencev1alpha1.PhaseObserving,
		Verdict:      resiliencev1alpha1.VerdictPending,
		StartedAt:    &started,
		InjectedPods: []string{"probe-0"},
	})

	return types.NamespacedName{Namespace: ns, Name: rt.Name}, rt
}

// TestEnvtestPodDeletedMidObserving 验证「观测中目标 Pod 被删」不能判 Passed。
//
// ★ 这是本项目最危险的结论错误，比崩溃严重得多。
//
//	场景：podkill 实验期间目标 Deployment 被整个删掉，
//	      或者缩容到 0，观测期一个 Pod 都匹配不到。
//	      ↓
//	sampleRound 返回零值快照：SampleCount=0, LatencyP99=0, ErrorRate=0
//	      ↓
//	跑假设：
//	  "latencyP99 < 600"  → 0 < 600  → 【通过】
//	  "errorRate < 0.01"  → 0 < 0.01 → 【通过】
//	      ↓
//	Phase=Succeeded + Verdict=Passed，即「服务在故障下表现完美」
//	而实际上服务根本不可达
//
// 「用缺失的数据得出肯定的结论」是所有错误里最坏的一种：
// 误报失败会让人去查，误报通过会让人放心地不去查。
//
// finalVerdict 用 SampleCount==0 兜住它。这条用例证明
// 【完整状态机链路】上这个兜底真的生效 —— 不是只有判定函数生效。
func TestEnvtestPodDeletedMidObserving(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)
	_, port := newTestTarget(t, http.StatusOK)

	// 先有 Pod（否则连 Observing 都进不去，测的就不是「中途被删」）
	pod := newFakeProbePod(t, ctx, ns.Name)

	key, _ := observingRT(t, ctx, ns.Name, "pod-deleted", port)

	// 确认前置：此刻 Pod 还在，采样应该能成功
	r := newEnvReconciler(t, &envRecoverStub{})
	reconcileN(t, r, key, 1)
	mid := getEnvRT(t, ctx, key)
	if mid.Status.DuringFault == nil || mid.Status.DuringFault.SampleCount == 0 {
		t.Fatalf("前置条件不成立：有 Pod 时都没采到样本（%+v）", mid.Status.DuringFault)
	}
	t.Logf("前置确认：Pod 在时采到 %d 个样本，P99=%.1fms",
		mid.Status.DuringFault.SampleCount, mid.Status.DuringFault.LatencyP99)

	// ── 关键动作：删掉目标 Pod（模拟 Deployment 被删 / 缩容到 0）
	if err := envK8sClient.Delete(ctx, pod); err != nil {
		t.Fatalf("删除 Pod: %v", err)
	}

	// ── 快进到期，让状态机收尾并给出判定
	//    （不这么做会一直 requeue 采样，跑满 1 分钟）
	cur := getEnvRT(t, ctx, key)
	past := secondsAgo(2 * 60)
	cur.Status.StartedAt = &past
	if err := envK8sClient.Status().Update(ctx, cur); err != nil {
		t.Fatalf("快进 StartedAt: %v", err)
	}

	got := runToTerminal(t, r, key)

	// ★ 核心断言：绝不能是 Passed
	if got.Status.Verdict == resiliencev1alpha1.VerdictPassed {
		t.Fatalf("目标 Pod 全程不可达却判 Passed！\n"+
			"这是「用缺失的数据得出肯定的结论」，比误报失败危险得多。\n"+
			"Phase=%q Verdict=%q Message=%q DuringFault=%+v",
			got.Status.Phase, got.Status.Verdict, got.Status.Message,
			got.Status.DuringFault)
	}

	// 零样本应当落到 Inconclusive —— 「我不知道」比「猜一个」诚实
	if got.Status.DuringFault == nil || got.Status.DuringFault.SampleCount == 0 {
		if got.Status.Verdict != resiliencev1alpha1.VerdictInconclusive {
			t.Errorf("零样本时 Verdict 应为 Inconclusive，实际 %q", got.Status.Verdict)
		}
	}

	// 实验本身必须正常结束（不是卡住）
	if got.Status.Phase != resiliencev1alpha1.PhaseSucceeded {
		t.Errorf("Phase = %q, want Succeeded（收尾成功，只是结论不明）",
			got.Status.Phase)
	}
	if got.Status.CompletedAt == nil {
		t.Error("终态必须记 CompletedAt")
	}
}

// TestEnvtestObserveAbortBeatsExpiry 验证「持续违反 + 同时到期」时判中止而不是到期。
//
// 优先级是「中止 > 到期」：
//
//	最后几秒服务开始挂掉 —— 此时 duration 也到了。
//	若实现先判到期，一个正在挂掉的服务会被静默判成「正常结束」，
//	而结论取决于最后那一轮采样（可能是 Passed）。
//
//	正确做法：报「假设被打破」，让用户看到真实的失败。
//
// 这条走完整状态机，因为优先级逻辑虽然被 TestDecideObservePriority
// 钉死过，但「它真的在 stepObserve 里被这样用」还没有被证明过。
func TestEnvtestObserveAbortBeatsExpiry(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)

	// 目标服务一直 500：errorRate=1.0，假设必然被打破
	_, port := newTestTarget(t, http.StatusInternalServerError)
	newFakeProbePod(t, ctx, ns.Name)

	rt := newEnvRT(ns.Name, "abort-beats-expiry", port,
		[]resiliencev1alpha1.HypothesisRule{
			{Name: "错误率低于 0.1%", Expression: "errorRate < 0.001"},
		})
	rt.Finalizers = []string{finalizerName}
	createEnvRT(t, ctx, rt)

	// ★ 构造「已经违反很久 + 已经到期」的最坏组合：
	//   BreachSince 和 StartedAt 都设成 2 分钟前。
	//
	//   于是这一轮 Reconcile 会同时满足：
	//     breachExpired(2m > 6s)  = true  → observeAbort
	//     durationElapsed(2m > 1m) = true → observeExpired
	//
	//   优先级决定结果：必须是 abort 那条路径（Message 会提「假设持续违反」）。
	started := secondsAgo(2 * 60)
	breach := secondsAgo(2 * 60)
	pushStatus(t, ctx, rt, resiliencev1alpha1.ResilienceTestStatus{
		Phase:        resiliencev1alpha1.PhaseObserving,
		Verdict:      resiliencev1alpha1.VerdictPending,
		StartedAt:    &started,
		BreachSince:  &breach,
		InjectedPods: []string{"probe-0"},
	})

	key := types.NamespacedName{Namespace: ns.Name, Name: rt.Name}
	r := newEnvReconciler(t, &envRecoverStub{})

	// 第一轮：采到 500 → 判违反 → 超窗 → abort → Recovering
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	mid := getEnvRT(t, ctx, key)
	if mid.Status.Phase != resiliencev1alpha1.PhaseRecovering {
		t.Fatalf("应进入 Recovering，实际 %q（Message=%q）",
			mid.Status.Phase, mid.Status.Message)
	}

	// ★ 核心断言：Message 必须说的是「违反」，不是「到期」
	if !containsStr(mid.Status.Message, "违反") {
		t.Errorf("应报告「假设持续违反」，实际 Message=%q\n"+
			"若这里说的是「到期」，说明优先级反了 —— 一个正在挂掉的服务\n"+
			"会被静默判成「正常结束」，结论可能与事实相反",
			mid.Status.Message)
	}

	// 收尾：结论必须是 Failed（服务确实没扛住）
	got := runToTerminal(t, r, key)
	if got.Status.Verdict != resiliencev1alpha1.VerdictFailed {
		t.Errorf("Verdict = %q, want Failed（基线已证明服务正常，故障期全是 500）",
			got.Status.Verdict)
	}
	if got.Status.Phase != resiliencev1alpha1.PhaseSucceeded {
		t.Errorf("Phase = %q, want Succeeded（实验跑完了，结论是假设不成立）",
			got.Status.Phase)
	}
}

// TestEnvtestObserveKeepsInjectedUntilRecovered 验证观测期 Injected 条件为 True。
//
// 外部工具（脚本、kubectl wait）靠这个 condition 判断「现在能不能开始压测」。
// 只看 Phase 不够 —— 必须能确认故障真的生效了。
//
// 顺带钉住一个容易写错的地方：进入 Recovering 之后，
// Injected 仍然是 True（tc 规则还在网卡上，直到 doRecover 执行）。
// 把它提前置 False 会让压测脚本误以为故障已撤销。
func TestEnvtestObserveKeepsInjectedUntilRecovered(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)
	_, port := newTestTarget(t, http.StatusOK)
	newFakeProbePod(t, ctx, ns.Name)

	key, _ := observingRT(t, ctx, ns.Name, "injected-cond", port)

	// 用桩让注入成功，然后从 Injecting 走到 Observing
	rt := getEnvRT(t, ctx, key)
	rt.Status.Phase = resiliencev1alpha1.PhaseInjecting
	rt.Status.StartedAt = nil
	if err := envK8sClient.Status().Update(ctx, rt); err != nil {
		t.Fatalf("重置到 Injecting: %v", err)
	}

	stub := &envRecoverStub{}
	r := newEnvReconciler(t, stub)
	reconcileN(t, r, key, 2)

	got := getEnvRT(t, ctx, key)
	if got.Status.Phase != resiliencev1alpha1.PhaseObserving {
		t.Fatalf("应进入 Observing，实际 %q（Message=%q）",
			got.Status.Phase, got.Status.Message)
	}

	injected := findCondition(got.Status.Conditions, ConditionInjected)
	if injected == nil {
		t.Fatal("观测期必须写 Injected condition —— 外部工具靠它判断能否压测")
	}
	if injected.Status != metav1.ConditionTrue {
		t.Errorf("观测期 Injected 必须为 True，实际 %q", injected.Status)
	}
	if injected.ObservedGeneration != got.Generation {
		t.Errorf("condition.ObservedGeneration = %d, want %d",
			injected.ObservedGeneration, got.Generation)
	}

	completed := findCondition(got.Status.Conditions, ConditionCompleted)
	if completed == nil {
		t.Fatal("必须写 Completed condition")
	}
	if completed.Status != metav1.ConditionFalse {
		t.Errorf("实验进行中 Completed 必须为 False，实际 %q", completed.Status)
	}
}
