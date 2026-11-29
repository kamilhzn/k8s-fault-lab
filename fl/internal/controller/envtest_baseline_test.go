package controller

import (
	"context"
	"net/http"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// ────────────────────────────────────────────────────────────
// envtest · 基线阶段（对标 baseline.go）
// ────────────────────────────────────────────────────────────

// TestEnvtestWrongInBaseline 验证「基线不达标 → 直接终态，不注入」。
//
// 这是「假设驱动」这个设计最关键的一步：先证明服务在【无故障】时
// 就满足承诺，再去注入故障。否则「注入后不达标」无法归因 ——
// 分不清是故障导致的，还是服务本来就不行。
//
// 与 envtest_delete_test.go 的区别（很重要）：
//
//	那条用例是【手工设置】status 到 Observing，只测之后的删除路径。
//	这条用例是【完整跑状态机】—— 从 Pending 一路走到终态，
//	注入动作一次都不该发生。
//
// 所以这条能证明「状态机真的会在基线阶段停住」，删除那条证明不了。
//
// 构造方式：让目标服务的每个请求都返回 500，
// 于是 errorRate = 1.0，而假设要求 errorRate < 0.001 —— 必然不成立。
func TestEnvtestWrongInBaseline(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)

	// 起一个「永远 500」的测试服务，充当被测目标
	_, port := newTestTarget(t, http.StatusInternalServerError)

	// 造一个「看起来真实」的 Pod，PodIP 指向测试服务
	newFakeProbePod(t, ctx, ns.Name)

	rt := newEnvRT(ns.Name, "wrong-in-baseline", port,
		[]resiliencev1alpha1.HypothesisRule{
			// 服务全返回 500 → errorRate = 1.0，这条必然失败
			{Name: "错误率低于 0.1%", Expression: "errorRate < 0.001"},
		})
	createEnvRT(t, ctx, rt)

	key := types.NamespacedName{Namespace: ns.Name, Name: rt.Name}

	// 跑状态机直到终态
	got := runToTerminal(t, newEnvReconciler(t, &envRecoverStub{}), key)

	// 断言必须读【真实存储里】的对象，不是内存里的 rt

	// 1) 必须进终态
	if got.Status.Phase != resiliencev1alpha1.PhaseFailed {
		t.Fatalf("Phase = %q, want Failed", got.Status.Phase)
	}
	// 2) 结论必须是「服务不达标」，而不是「判不出来」或「YAML 写错了」
	if got.Status.Verdict != resiliencev1alpha1.VerdictFailed {
		t.Errorf("Verdict = %q, want Failed（基线不达标 = 服务本来就不行）",
			got.Status.Verdict)
	}
	// 3) 基线数据必须存在 —— 证明确实采样并聚合过，不是半路退出
	if got.Status.Baseline == nil {
		t.Fatal("Baseline 为空：根本没采样就退出了，测的不是「基线失败」")
	}
	if got.Status.Baseline.SampleCount == 0 {
		t.Error("Baseline.SampleCount = 0：一个样本都没采到")
	}
	if got.Status.Baseline.ErrorRate != 1.0 {
		t.Errorf("Baseline.ErrorRate = %v, want 1.0（测试服务全返回 500）",
			got.Status.Baseline.ErrorRate)
	}

	// 4) ★ 核心断言：没有注入
	//
	//   StartedAt 的语义是「故障开始生效的时刻」，只在 advanceToObserving 里设置。
	//
	//   ⚠️ 不能断言「stub.recoverCalls 为空」：markFailed 会无条件调
	//   doRecover 做 best-effort 清理，所以清理一定会被调用。
	//   「没注入」的硬证据是 StartedAt == nil。
	if got.Status.StartedAt != nil {
		t.Errorf("StartedAt 非空（%v）：说明进了注入/观测阶段。\n"+
			"基线不成立时绝不能注入故障", got.Status.StartedAt)
	}
	// InjectedPods 同理，只在注入成功后写
	if len(got.Status.InjectedPods) != 0 {
		t.Errorf("InjectedPods = %v：基线失败却记录了注入目标", got.Status.InjectedPods)
	}

	// 5) 终态要留时间戳
	if got.Status.CompletedAt == nil {
		t.Error("CompletedAt 为空：终态应记录完成时间")
	}
}

// TestEnvtestBaselineWritesPhaseBeforeSampling 验证「采样前先把 Phase 落成 Baseline」。
//
// 这个中间态存在的理由是可观测性 + 可恢复性：
//
//	采样要花 1 秒以上（20 个样本 + 50ms 间隔）。这段窗口里如果不写
//	Phase，kubectl get rt 看到的是 ""/Pending —— 分不清「还在采基线」
//	和「controller 卡住了」。而 PhaseBaseline 在类型里定义了却从没被
//	写过，等于白定义。
//
//	更重要的是：写完就 requeue，中途崩溃重启后能从 Baseline 续跑，
//	而不是从 Pending 重来一遍。
//
// 这条【只有在真 API Server 上才测得准】：fake client 下 generation
// 恒为 0，requeueNow 的行为和真实事件流对不上。
func TestEnvtestBaselineWritesPhaseBeforeSampling(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)
	_, port := newTestTarget(t, http.StatusOK)
	newFakeProbePod(t, ctx, ns.Name)

	rt := newEnvRT(ns.Name, "baseline-phase", port,
		[]resiliencev1alpha1.HypothesisRule{
			{Name: "宽松", Expression: "errorRate < 0.9"},
		})
	createEnvRT(t, ctx, rt)

	key := types.NamespacedName{Namespace: ns.Name, Name: rt.Name}
	r := newEnvReconciler(t, &envRecoverStub{})

	// 第 1 轮：加 finalizer（metadata 变更，generation 不变）→ requeueNow
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("第 1 轮: %v", err)
	}
	// 第 2 轮：进 stepBaseline，先写 Phase=Baseline 再 requeue
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("第 2 轮: %v", err)
	}

	mid := getEnvRT(t, ctx, key)
	if mid.Status.Phase != resiliencev1alpha1.PhaseBaseline {
		t.Fatalf("采样前 phase 必须是 Baseline，实际 %q（Message=%q）",
			mid.Status.Phase, mid.Status.Message)
	}
	// 此刻还没采完样：Baseline 快照应当还没写
	if mid.Status.Baseline != nil {
		t.Logf("注意：第 2 轮已写完基线（%d 个样本），说明采样在这一轮内完成。\n"+
			"这不影响本用例的主断言，但若想观察「采样中」窗口需调整轮次",
			mid.Status.Baseline.SampleCount)
	}

	// 继续跑到 Observing：注入动作走桩（假装成功），因此不会卡在注入阶段。
	//
	// 注意这里不能用 runToTerminal —— duration 是 1m，状态机会老老实实
	// 采满一分钟。测试里必须【快进】，否则一个用例要跑 60 秒以上。
	reconcileN(t, r, key, 3)
	observing := getEnvRT(t, ctx, key)
	if observing.Status.Phase != resiliencev1alpha1.PhaseObserving {
		t.Fatalf("应已进入 Observing，实际 %q（Message=%q）",
			observing.Status.Phase, observing.Status.Message)
	}

	// ★ 快进：把 StartedAt 挪到 2 分钟前，让下一次 Reconcile 直接判到期。
	//   duration=1m < 2m，所以必然到期。这是本项目测试的标准手法（
	//   见 envtest_helpers_test.go 顶部的三条纪律）。
	past := metav1.NewTime(time.Now().Add(-2 * time.Minute))
	observing.Status.StartedAt = &past
	if err := envK8sClient.Status().Update(ctx, observing); err != nil {
		t.Fatalf("快进 StartedAt: %v", err)
	}

	got := runToTerminal(t, r, key)
	if got.Status.Baseline == nil || got.Status.Baseline.SampleCount == 0 {
		t.Fatal("跑到终态后 Baseline 仍为空：状态机没有真的采样")
	}
	if got.Status.Phase != resiliencev1alpha1.PhaseSucceeded {
		t.Errorf("Phase = %q, want Succeeded（服务正常、假设宽松）", got.Status.Phase)
	}
}

// TestEnvtestInjectFailureMustNotEnterObserving 测试「注入全失败不能进观测态」。
//
// 修复前的行为（已实测复现）：
//
//	注入 0 个 Pod 成功（exec 全失败）
//	        ↓
//	inject.Netem 的 Targets 却记了 1 个（因为它在创建临时容器【之前】就 append）
//	        ↓
//	injectNetem 里 len(res.Targets) == 0 的判断不成立
//	        ↓
//	Phase=Observing，"已对 1 个 Pod 注入网络故障"
//	        ↓
//	对一个【没有任何故障】的服务采样 → 假设全通过 → Verdict=Passed
//
// 误报通过比误报失败危险得多：前者让人放心地不去查。
func TestEnvtestInjectFailureMustNotEnterObserving(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)
	_, port := newTestTarget(t, http.StatusOK)
	newFakeProbePod(t, ctx, ns.Name)

	// 基线能过（服务正常），假设放宽到必然成立
	rt := newEnvRT(ns.Name, "inject-fails", port,
		[]resiliencev1alpha1.HypothesisRule{
			{Name: "宽松", Expression: "errorRate < 0.9"},
		})
	createEnvRT(t, ctx, rt)
	key := types.NamespacedName{Namespace: ns.Name, Name: rt.Name}

	// 跑几轮：足够走完 Baseline → Injecting。
	//
	// ★ 这条用例【故意不传桩】——它要的就是真实的 inject.Netem。
	//
	//	envtest 没有 kubelet，临时容器永远不会 Running，
	//	所以真实现必然注入失败。传 &envRecoverStub{} 反而会让
	//	NetemFn 假装成功，测不到「注入失败」这个场景。
	//
	//	（这是引入 NetemFn 缝合点后必须同步调整的地方：
	//	  原来靠「真实现会失败」来构造失败场景，加了桩之后
	//	  传桩 = 成功，不传桩 = 真失败。语义反过来了。）
	reconcileN(t, newEnvReconciler(t, nil), key, 5)

	got := getEnvRT(t, ctx, key)
	t.Logf("Phase=%q Verdict=%q Message=%q", got.Status.Phase, got.Status.Verdict, got.Status.Message)

	// ★ 注入一个都没成功时，绝不能进 Observing
	if got.Status.Phase == resiliencev1alpha1.PhaseObserving {
		t.Fatalf("注入全部失败却进了 Observing！\n"+
			"这会让实验对着一个【没有故障】的服务采样，最终判 Verdict=Passed。\n"+
			"InjectedPods=%v Message=%q", got.Status.InjectedPods, got.Status.Message)
	}
	// 也不该留下「已注入」的痕迹
	if got.Status.StartedAt != nil && got.Status.Phase != resiliencev1alpha1.PhaseFailed {
		t.Errorf("注入失败的实验不应有 StartedAt（Phase=%q）", got.Status.Phase)
	}
}
