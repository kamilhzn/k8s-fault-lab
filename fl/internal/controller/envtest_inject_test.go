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
// envtest · 注入阶段的幂等性（对标 inject.go）
// ────────────────────────────────────────────────────────────
//
// 这三条守的是同一个问题：stepInject 会被【多次调用】，而它必须只生效一次。
//
//	重复调用的真实来源：
//	  · watch 事件重复投递
//	  · requeue 抖动 / 限速队列重放
//	  · controller 重启后从 etcd 重新续跑
//	  · 写 status 失败后的重试
//
// 两种故障的幂等性来源完全不同，所以分开测：
//
//	netem   「确保 tc 规则存在」—— 重跑收敛到同一状态，安全
//	podkill 「删除 Pod」        —— 没有收敛点，重跑会删掉重建出来的新 Pod
//
// podkill 那条更危险，但 fake client 测不了（Pod 的删除语义在
// envtest 里才真实），见 TestEnvtestPodKillIdempotent。

// TestEnvtestReconcile5TimesInjectsOnce 验证「连续 Reconcile 5 次只注入一次」。
//
// 这条不需要 envtest 也能测（fake client 够），但放在这里更真实：
// 走的是真 API Server 的 status 子资源和真实的事件语义。
func TestEnvtestReconcile5TimesInjectsOnce(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)
	newFakeProbePod(t, ctx, ns.Name)

	// 起一个真服务：基线要采样，采样要真的打 HTTP
	_, port := newTestTarget(t, http.StatusOK)

	rt := newEnvRT(ns.Name, "reconcile-five-times", port,
		[]resiliencev1alpha1.HypothesisRule{
			{Name: "err", Expression: "errorRate < 0.01"},
		})
	createEnvRT(t, ctx, rt)

	// 手工推到 Injecting —— 这条用例只测「注入会不会重复」，
	// 不测「怎么走到 Injecting」（那是 baseline 场景的事）。
	//
	// ObservedGeneration 由 pushStatus 自动回填当前 generation，
	// 否则 reconcileNormal 会认为「spec 变了」而重置状态。
	pushStatus(t, ctx, rt, resiliencev1alpha1.ResilienceTestStatus{
		Phase:    resiliencev1alpha1.PhaseInjecting,
		Verdict:  resiliencev1alpha1.VerdictPending,
		Baseline: &resiliencev1alpha1.MetricsSnapshot{ErrorRate: 0.004},
	})

	key := types.NamespacedName{Namespace: ns.Name, Name: rt.Name}
	stub := &envRecoverStub{}
	r := newEnvReconciler(t, stub)

	// 连续调 5 次 —— 模拟 watch 重复投递 / requeue 抖动 / 短暂重复调度。
	reconcileN(t, r, key, 5)

	// ★ 核心断言：注入动作【恰好】发生 1 次
	if got := len(stub.netemCalls); got != 1 {
		t.Fatalf("注入被执行了 %d 次，want 1 次。\n"+
			"重复注入会让 tc 规则被反复下发（netem 幂等所以不致命），\n"+
			"但 podkill 类型会删掉重建出来的新 Pod —— 那才是灾难。", got)
	}

	// 补充断言：走到 Observing 之后，第 2~5 次应该都在观测阶段
	got := getEnvRT(t, ctx, key)
	if got.Status.Phase != resiliencev1alpha1.PhaseObserving {
		t.Errorf("5 轮之后应停在 Observing，实际 %q", got.Status.Phase)
	}
	if len(got.Status.InjectedPods) == 0 {
		t.Error("InjectedPods 为空：注入成功却没记录目标")
	}
}

// TestEnvtestRestartWontInjectAgain 验证「控制器重启不重复注入」。
//
// 「重启」在这里的含义只有一件事：Reconciler 是【全新构造的】，
// 内存态（Samplers 缓存、限速队列）全部丢失，一切从 etcd 重新读。
// 不需要真的重启进程 —— 恰恰是这个「构造一个新实例」的动作就够了，
// 因为 Reconciler 除 Samplers 外没有内存状态。
//
// ★ 这条的真正价值：验证「重启后从 etcd 读到的 status 足够恢复状态机」。
// 它是 status 字段设计的验收 —— 少存一个字段，实验就会重启后重跑。
//
// ⚠️ 千万不能写 t = &testing.T{}。
//
//	t 是测试的句柄，重新赋值只是让【后面的断言发到一个没人看的 t 上】——
//	失败不会让测试红，测试变成空的。实测：throwaway 上的 Errorf 只是
//	把 inner.Failed() 置 true，外层毫无感知；Fatalf 则会直接 panic 掉整个进程。
func TestEnvtestRestartWontInjectAgain(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)
	newFakeProbePod(t, ctx, ns.Name)
	_, port := newTestTarget(t, http.StatusOK)

	rt := newEnvRT(ns.Name, "restart-while-observing", port,
		[]resiliencev1alpha1.HypothesisRule{
			{Name: "err", Expression: "errorRate < 0.01"},
		})
	rt.Finalizers = []string{finalizerName}
	createEnvRT(t, ctx, rt)

	// 预置一个「上一轮采样过」的痕迹，时间戳故意设在 10 秒前。
	//
	// 后面要靠它判断「重启这一轮到底有没有重新采样」：
	// 如果状态机真的进了 stepObserve，DuringFault.At 会被更新的
	// metav1.Now() 覆盖；如果它直接跳过采样，时间戳原封不动。
	now := metav1.Now()
	preStatusAt := secondsAgo(10)
	pushStatus(t, ctx, rt, resiliencev1alpha1.ResilienceTestStatus{
		Phase:             resiliencev1alpha1.PhaseObserving,
		Verdict:           resiliencev1alpha1.VerdictPending,
		InjectedPods:      []string{"probe-aaa"},
		StartedAt:         &now,
		DuringFault:       &resiliencev1alpha1.MetricsSnapshot{SampleCount: 5, At: &preStatusAt},
		HypothesisResults: []resiliencev1alpha1.HypothesisResult{{Name: "err", Passed: true}},
	})

	key := types.NamespacedName{Namespace: ns.Name, Name: rt.Name}

	stub := &envRecoverStub{}
	r := newEnvReconciler(t, stub) // ← 全新实例 = 重启

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile 返回错误: %v", err)
	}

	// ★ 核心断言 1：没有重新注入
	//
	//	重启后台状态是 Observing，状态机应该直接进 stepObserve，
	//	而不是回头再走一次 stepInject。
	if got := len(stub.netemCalls); got != 0 {
		t.Fatalf("重启后重新注入了 %d 次，want 0 次。\n"+
			"状态机应该从 status.phase 续跑，不该回头重做已完成的事", got)
	}

	got := getEnvRT(t, ctx, key)

	// ★ 核心断言 2：续跑到了观测阶段，且确实采样了
	//
	//	光看 Phase 不够 —— 它本来就是 Observing（我们手工设的）。
	//	真正能证明「续跑了」的是 DuringFault 被这一轮采样覆盖了：
	//	我们预置的 At 是 10 秒前，如果这轮真的采了样，
	//	它会被新的 metav1.Now() 覆盖成更晚的时间。
	if got.Status.Phase != resiliencev1alpha1.PhaseObserving {
		t.Fatalf("重启后应停在 Observing，实际 %q（Message=%q）",
			got.Status.Phase, got.Status.Message)
	}
	if got.Status.DuringFault == nil {
		t.Fatal("DuringFault 为空：这轮根本没采样")
	}
	if got.Status.DuringFault.SampleCount == 0 {
		t.Error("这一轮一个样本都没采到（目标不可达？）")
	}
	if got.Status.DuringFault.At == nil || !got.Status.DuringFault.At.After(preStatusAt.Time) {
		t.Errorf("DuringFault.At 没有变新（预置 %v，现在 %v）：\n"+
			"说明这轮没有真正采样，而是直接跳过了",
			preStatusAt.Time, got.Status.DuringFault.At)
	}

	// 顺带确认：InjectedPods 保持原样，没被清空也没被改写
	if len(got.Status.InjectedPods) != 1 || got.Status.InjectedPods[0] != "probe-aaa" {
		t.Errorf("InjectedPods 被改动了：%v（重启不应动它）", got.Status.InjectedPods)
	}
}

// TestEnvtestStatusWriteFailureThenRetry 验证「注入成功但写 status 失败」后可恢复。
//
// ★ 这条是「netem 天然幂等，不需要守卫」这个论断的唯一证据链。
//
//	场景：注入成功 → Status().Update 返回 Conflict → Reconcile 返回 error
//	      ↓
//	K8s 退避重试，restart 后重新进 stepInject
//	      ↓
//	netem 收敛：tc 规则已在，重复下发是同一状态
//	      ↓
//	第二轮 status 写入成功 → 正常进 Observing
//
// 如果没有幂等性，这里会变成「注入了两次」或「永久卡在 Injecting」。
//
// 注意：这里失败的是【advanceToObserving 那次写入】，
// 也就是「动作已经做完、记不下来」这个最坏的窗口。
func TestEnvtestStatusWriteFailureThenRetry(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)
	newFakeProbePod(t, ctx, ns.Name)
	_, port := newTestTarget(t, http.StatusOK)

	rt := newEnvRT(ns.Name, "status-write-fails", port,
		[]resiliencev1alpha1.HypothesisRule{
			{Name: "err", Expression: "errorRate < 0.01"},
		})
	// ★ 必须预置 finalizer。
	//
	//	不加的话，第一轮 Reconcile 只会做「AddFinalizer → Update → requeueNow」，
	//	根本走不到注入那一步 —— 于是用例「通过」了，但它测的
	//	其实是 finalizer 的添加，不是 status 写入失败。
	//
	//	这类假阴性很隐蔽：断言写的是「应该返回 error」，而第一轮
	//	恰好也可能因为别的原因返回 error。所以必须把前置状态
	//	钉死到「下一步就是注入」。
	rt.Finalizers = []string{finalizerName}
	createEnvRT(t, ctx, rt)

	pushStatus(t, ctx, rt, resiliencev1alpha1.ResilienceTestStatus{
		Phase:    resiliencev1alpha1.PhaseInjecting,
		Verdict:  resiliencev1alpha1.VerdictPending,
		Baseline: &resiliencev1alpha1.MetricsSnapshot{ErrorRate: 0.004},
	})

	key := types.NamespacedName{Namespace: ns.Name, Name: rt.Name}

	// 桩假装注入成功，但【第一次】status 写入会失败
	stub := &envRecoverStub{}
	flaky := newFailStatusClient(envK8sClient, 1)
	r := newEnvReconcilerWithClient(t, flaky, stub)

	// ── 第一轮：注入被调用，但写 status 时撞 Conflict → 返回 error
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err == nil {
		t.Fatal("status 写入失败时 Reconcile 必须返回 error，\n" +
			"否则 K8s 不会退避重试，实验永久卡在 Injecting")
	}
	if len(stub.netemCalls) != 1 {
		t.Fatalf("第一轮应调用一次注入，实际 %d 次", len(stub.netemCalls))
	}
	afterFirst := getEnvRT(t, ctx, key)
	if afterFirst.Status.Phase != resiliencev1alpha1.PhaseInjecting {
		t.Errorf("status 写入失败后 Phase 不该变（还是 %q），实际 %q",
			resiliencev1alpha1.PhaseInjecting, afterFirst.Status.Phase)
	}

	// ── 第二轮：status 写入恢复正常，状态机应能收敛到 Observing
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("重试轮不应再报错: %v", err)
	}

	got := getEnvRT(t, ctx, key)
	if got.Status.Phase != resiliencev1alpha1.PhaseObserving {
		t.Fatalf("重试后应进入 Observing，实际 %q（Message=%q）",
			got.Status.Phase, got.Status.Message)
	}
	if got.Status.StartedAt == nil {
		t.Error("进入 Observing 必须记 StartedAt（duration 起算点）")
	}

	// ★ 关键：注入确实被重放了 —— 这正说明「netem 幂等」是必需的，
	//   而不是可有可无的优化。两次调用收敛到同一个 tc 状态。
	if n := len(stub.netemCalls); n != 2 {
		t.Errorf("注入调用次数 = %d，期望 2（第一轮 1 次 + 重试 1 次）。\n"+
			"如果只有 1 次，说明状态机没有重放 —— 那 status 就永远补不上了", n)
	}
	t.Logf("确认：status 写入失败导致注入被重放 %d 次，netem 幂等使其安全",
		len(stub.netemCalls))
}
