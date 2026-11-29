package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// ────────────────────────────────────────────────────────────
// envtest · podkill 注入（对标 inject.go 的 injectPodKill）
// ────────────────────────────────────────────────────────────
//
// podkill 与 netem 在 envtest 里的可测性【完全不同】，值得说明：
//
//	netem   要 exec 进临时容器 → 没有 kubelet 必然失败 → 必须打桩
//	podkill 只是调 API 删 Pod → 真 API Server 上完全可用 → 不需要桩
//
// 所以这一组是全项目唯一【不打桩、走完整真实路径】的注入测试，
// 也因此特别有价值：它验证的是 DeletionTimestamp / GracePeriod /
// 实际删除语义，这些在 fake client 下全是假的。

// TestEnvtestPodKillDeletesPods 验证 podkill 真的删掉了 Pod 并记录目标。
//
// 断言三件事，每件都依赖真 API Server：
//
//  1. Pod 真的从 API Server 消失（fake client 不做真删除流程）
//  2. status.injectedPods 记录了被删的 Pod 名（finalizer 的清理线索）
//  3. Phase 进到 Observing 且 StartedAt 被设置（duration 起算点）
func TestEnvtestPodKillDeletesPods(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)

	// 造两个匹配 selector 的 Pod：验证「删的是全部目标，不是只删一个」
	podA := newFakeProbePodNamed(t, ctx, ns.Name, "probe-a")
	podB := newFakeProbePodNamed(t, ctx, ns.Name, "probe-b")

	_, port := newTestTarget(t, 200)
	rt := newEnvRT(ns.Name, "podkill-deletes", port,
		[]resiliencev1alpha1.HypothesisRule{
			{Name: "err", Expression: "errorRate < 0.01"},
		})
	rt.Spec.Fault = resiliencev1alpha1.FaultSpec{
		Type:        resiliencev1alpha1.FaultPodKill,
		GracePeriod: 0, // 0 = 立即强杀，避免用例等 30 秒
	}
	// 直接推到 Injecting：这条用例只测注入动作，
	// 「怎么走到 Injecting」由 baseline 场景覆盖。
	rt.Finalizers = []string{finalizerName}
	createEnvRT(t, ctx, rt)

	pushStatus(t, ctx, rt, resiliencev1alpha1.ResilienceTestStatus{
		Phase:    resiliencev1alpha1.PhaseInjecting,
		Verdict:  resiliencev1alpha1.VerdictPending,
		Baseline: &resiliencev1alpha1.MetricsSnapshot{ErrorRate: 0.001, SampleCount: 20},
	})

	key := types.NamespacedName{Namespace: ns.Name, Name: rt.Name}
	// podkill 不需要桩 —— 但它也不该走 NetemFn，所以传空桩最安全：
	// 万一有人把 podkill 错接到 netem 注入上，netemCalls 会立刻暴露它。
	stub := &envRecoverStub{}
	r := newEnvReconciler(t, stub)

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// ★ 断言 1：Pod 真的被删了
	for _, p := range []*corev1.Pod{podA, podB} {
		var gone corev1.Pod
		err := envK8sClient.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: p.Name}, &gone)
		if !apierrors.IsNotFound(err) {
			t.Errorf("Pod %s 应当已被删除，实际 Get 返回: %v", p.Name, err)
		}
	}

	got := getEnvRT(t, ctx, key)

	// ★ 断言 2：目标被记录（这是删除 CR 时 finalizer 唯一的线索）
	if len(got.Status.InjectedPods) != 2 {
		t.Errorf("InjectedPods = %v, want 2 个（probe-a / probe-b）",
			got.Status.InjectedPods)
	}

	// ★ 断言 3：进入观测阶段，且 StartedAt 已设
	if got.Status.Phase != resiliencev1alpha1.PhaseObserving {
		t.Errorf("Phase = %q, want Observing", got.Status.Phase)
	}
	if got.Status.StartedAt == nil {
		t.Error("进入 Observing 必须设 StartedAt（duration 起算点）")
	}

	// podkill 路径绝不该触碰 netem 注入器
	if len(stub.netemCalls) != 0 {
		t.Errorf("podkill 实验却调用了 netem 注入 %d 次 —— 故障类型分派错了",
			len(stub.netemCalls))
	}
}

// TestEnvtestPodKillRestartDoesNotReKill 验证「重启后不会重复删 Pod」。
//
// ★ 这是两种故障里【唯一真正危险】的重复注入。
//
//	netem 重跑 = 重新下发同样的 tc 规则，收敛到同一状态
//	podkill 重跑 = 删掉重建出来的【新】Pod
//
//	后者会让「一次实验删一个 Pod」变成「一次实验删两个」，
//	而且第二次删的是刚起来的 Pod —— 服务永远恢复不了。
//
// 保护机制在 injectPodKill 开头：status.injectedPods 里的名字
// 如果全都不存在了，说明上次已经删完，跳过重复删除直接进观测。
//
// 这条也顺带验收了「status 足以让状态机从任意点续跑」——
// 因为注入意图（injectedPods）只存在 status 里。
func TestEnvtestPodKillRestartDoesNotReKill(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)

	// 造一个「重建出来的新 Pod」：名字和已记录的不同，
	// 但 selector 匹配。如果实现是「按 selector 再删一次」，
	// 这个新 Pod 就会被误杀 —— 那正是本用例要抓的 bug。
	newFakeProbePodNamed(t, ctx, ns.Name, "probe-recreated")

	_, port := newTestTarget(t, 200)
	rt := newEnvRT(ns.Name, "podkill-restart", port,
		[]resiliencev1alpha1.HypothesisRule{
			{Name: "err", Expression: "errorRate < 0.01"},
		})
	rt.Spec.Fault = resiliencev1alpha1.FaultSpec{
		Type:        resiliencev1alpha1.FaultPodKill,
		GracePeriod: 0,
	}
	rt.Finalizers = []string{finalizerName}
	createEnvRT(t, ctx, rt)

	// 预置「已注入」痕迹：记录的 Pod 名已经不存在（上次删掉了）
	started := secondsAgo(5)
	pushStatus(t, ctx, rt, resiliencev1alpha1.ResilienceTestStatus{
		Phase:        resiliencev1alpha1.PhaseInjecting,
		Verdict:      resiliencev1alpha1.VerdictPending,
		InjectedPods: []string{"probe-old-a", "probe-old-b"}, // 都已不存在
		StartedAt:    &started,
		Baseline:     &resiliencev1alpha1.MetricsSnapshot{ErrorRate: 0.001},
	})

	key := types.NamespacedName{Namespace: ns.Name, Name: rt.Name}
	r := newEnvReconciler(t, &envRecoverStub{})

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// ★ 核心断言：重建出来的新 Pod 【必须还活着】
	var survivor corev1.Pod
	err := envK8sClient.Get(ctx,
		types.NamespacedName{Namespace: ns.Name, Name: "probe-recreated"}, &survivor)
	if err != nil {
		t.Fatalf("重建出的新 Pod 被误删了！\n"+
			"这就是 podkill 重复注入的灾难：第二次删的是刚起来的 Pod，\n"+
			"服务永远恢复不了。错误: %v", err)
	}

	got := getEnvRT(t, ctx, key)
	if got.Status.Phase != resiliencev1alpha1.PhaseObserving {
		t.Errorf("应进入 Observing，实际 %q（Message=%q）",
			got.Status.Phase, got.Status.Message)
	}
	// 记录不该被新 Pod 覆盖 —— 它是「上次删了谁」的历史
	if len(got.Status.InjectedPods) != 2 {
		t.Errorf("InjectedPods 被改动了：%v（重启不应改写历史记录）",
			got.Status.InjectedPods)
	}
}

// TestEnvtestDeleteCleansBySelectorNotByNames 验证清理按 selector 而非按名单。
//
// ★ 这是 doRecover 注释里「【一】必须无条件按 selector 清理」的端到端验证。
//
// 场景（崩溃窗口）：
//
//	注入成功 → 进程崩 → status.InjectedPods 没写进去（或写的是旧名字）
//	重启后删 CR → 如果按 injectedPods 名单清理，那批规则永远残留
//
// 正确行为：按 CR 里的 namespace + selector 清理，与名单无关。
//
// 判定方式：让 status 里的名单指向【不存在的】Pod 名，
// 同时集群里放一个 selector 匹配的 Pod。
// 如果清理走的是名单，stub 收到的 selector 会缺失或不对；
// 走 selector 则一定会带上 "app=probe"。
func TestEnvtestDeleteCleansBySelectorNotByNames(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)

	// 集群里有真实 Pod（模拟「规则真的挂在网卡上」）
	newFakeProbePodNamed(t, ctx, ns.Name, "probe-real")

	rt := newEnvRT(ns.Name, "clean-by-selector", 8080,
		[]resiliencev1alpha1.HypothesisRule{
			{Name: "err", Expression: "errorRate < 0.01"},
		})
	rt.Finalizers = []string{finalizerName}
	createEnvRT(t, ctx, rt)

	// status 里的名单和集群事实【不一致】——这正是崩溃窗口的样子
	now := metav1.Now()
	pushStatus(t, ctx, rt, resiliencev1alpha1.ResilienceTestStatus{
		Phase:        resiliencev1alpha1.PhaseObserving,
		Verdict:      resiliencev1alpha1.VerdictPending,
		InjectedPods: []string{"probe-stale-name"}, // 不存在
		StartedAt:    &now,
	})

	key := types.NamespacedName{Namespace: ns.Name, Name: rt.Name}

	stub := &envRecoverStub{}
	r := newEnvReconciler(t, stub)

	// 删 CR
	var toDelete resiliencev1alpha1.ResilienceTest
	if err := envK8sClient.Get(ctx, key, &toDelete); err != nil {
		t.Fatalf("读回: %v", err)
	}
	if err := envK8sClient.Delete(ctx, &toDelete); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	// handleDeletion
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("清理 Reconcile: %v", err)
	}

	if len(stub.recoverCalls) == 0 {
		t.Fatal("删 CR 时没有调用任何清理动作 —— tc 规则会残留")
	}

	// ★ 核心断言：清理参数来自 spec，不是 status 名单
	opts := stub.recoverCalls[0]
	if opts.LabelSelector != "app=probe" {
		t.Errorf("清理 selector = %q, want \"app=probe\"\n"+
			"如果这里是空或来自 status.List，说明清理走的是名单而不是 selector ——\n"+
			"崩溃窗口（status 没写进去）下 tc 规则会永久残留，且无任何线索",
			opts.LabelSelector)
	}
	if opts.Namespace != ns.Name {
		t.Errorf("清理 namespace = %q, want %q", opts.Namespace, ns.Name)
	}

	// 清理完必须真的删掉对象（否则 CR 永久 Terminating）
	waitGone(t, ctx, key)
}
