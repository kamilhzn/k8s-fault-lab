package controller

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// ────────────────────────────────────────────────────────────
// 阶段 4 · 场景 5：删除 CR 时正在 Observing，finalizer 撤销规则
// ────────────────────────────────────────────────────────────
//
// 这是【第一条 envtest 用例】，也是最有价值的一条。选它作为示范的原因：
//
//	它覆盖的路径在 fake client 下【根本测不了】——
//	fake client 直接拒绝设置 deletionTimestamp
//	（实测报错：metadata.deletionTimestamp field is immutable）。
//
// 而这条路径在代码注释里被反复标注「不修就会死」：
//
//	kubectl delete rt xxx
//	        ↓
//	API Server 设置 deletionTimestamp（这是一次 Update）
//	        ↓
//	generation 【不变】（只改了 metadata）→ 被 GenerationChangedPredicate 拦掉
//	        ↓
//	handleDeletion 永远不会被调用 → finalizer 永远摘不掉
//	        ↓
//	对象永久 Terminating，只能手工 kubectl patch
//
// reconcileFilter 里那个 predicate.Or 就是为了补这个洞。但直到现在，
// 它【只被单元测试验证过「函数返回 true」】，从来没在真 API Server 上
// 验证过「删除真的会发生」。

// TestEnvtestDeleteWhileObserving 验证「故障已注入时删 CR」的完整闭环。
//
// 这个用例断言四件事，每件都在 fake client 下做不到：
//
//  1. kubectl delete 之后对象【还在】（被 finalizer 挡住了）
//  2. deletionTimestamp 真的被设置 —— fake client 会直接报错
//  3. handleDeletion 能摘掉 finalizer，且清理动作真的被调用
//  4. 摘掉 finalizer 后对象【真的消失】—— fake client 不会 GC
func TestEnvtestDeleteWhileObserving(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)

	// 造一个「正在观测」的 CR：Phase=Observing，故障已注入
	rt := newEnvRT(ns.Name, "delete-while-observing", 8080,
		[]resiliencev1alpha1.HypothesisRule{
			{Name: "err", Expression: "errorRate < 0.01"},
		})
	// finalizer 必须显式预置：这条用例只管「删除阶段」，
	// 不测「finalizer 是怎么被加上去的」（那是正常路径的事）。
	rt.Finalizers = []string{finalizerName}
	createEnvRT(t, ctx, rt)

	now := metav1.Now()
	pushStatus(t, ctx, rt, resiliencev1alpha1.ResilienceTestStatus{
		Phase:             resiliencev1alpha1.PhaseObserving,
		Verdict:           resiliencev1alpha1.VerdictPending,
		InjectedPods:      []string{"probe-aaa"},
		StartedAt:         &now,
		DuringFault:       &resiliencev1alpha1.MetricsSnapshot{SampleCount: 5},
		HypothesisResults: []resiliencev1alpha1.HypothesisResult{{Name: "err", Passed: true}},
	})

	key := types.NamespacedName{Namespace: ns.Name, Name: rt.Name}

	// ★ 这里验证 fake client 的死穴：真 API Server 下改 status【不递增】generation。
	// 这条断言本身就证明了 GenerationChangedPredicate 的前提成立。
	var afterStatus resiliencev1alpha1.ResilienceTest
	if err := envK8sClient.Get(ctx, key, &afterStatus); err != nil {
		t.Fatalf("读回: %v", err)
	}
	if afterStatus.Generation != rt.Generation {
		t.Errorf("写 status 不应递增 generation：写前 %d，写后 %d。\n"+
			"如果这里变了，GenerationChangedPredicate 的整个前提就不成立",
			rt.Generation, afterStatus.Generation)
	}

	// 构造 Reconciler（两个缝合点换成桩，避免 exec 失败）
	stub := &envRecoverStub{}
	r := newEnvReconciler(t, stub)

	// ── 第一轮：正常观测。会调 sampleRound（集群里没 Pod → 零值快照）
	// 这里不断言结果，只是把状态机跑起来，证明它不至于崩。
	req := ctrl.Request{NamespacedName: key}
	_, _ = r.Reconcile(ctx, req)

	// ── 关键动作：删除 CR
	if err := envK8sClient.Delete(ctx, &afterStatus); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	// ★ 断言 1：对象还在（被 finalizer 挡住）
	var deleting resiliencev1alpha1.ResilienceTest
	err := envK8sClient.Get(ctx, key, &deleting)
	if err != nil {
		if apierrors.IsNotFound(err) {
			t.Fatal("对象被立即删除了 —— 说明 finalizer 没生效。\n" +
				"有 finalizer 时 API Server 必须先把 deletionTimestamp 设上、保留对象")
		}
		t.Fatalf("读回: %v", err)
	}

	// ★ 断言 2：deletionTimestamp 真的被设置了（fake client 连这步都做不到）
	if deleting.DeletionTimestamp.IsZero() {
		t.Fatal("deletionTimestamp 未设置 —— 删除流程没有真正开始")
	}
	if len(deleting.Finalizers) == 0 {
		t.Fatal("finalizer 被意外清空了")
	}

	// ★ 断言 3：Reconcile 走 handleDeletion，摘掉 finalizer 并调清理
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("清理阶段 Reconcile 返回错误: %v", err)
	}

	// 清理动作必须被调用过（这是「撤销规则」的代理指标：
	// 真集群里我们无法验证 tc 规则，但能验证 recover 被调用）
	if len(stub.recoverCalls) == 0 {
		t.Error("handleDeletion 没有调用清理动作 —— 网卡上的 tc 规则会残留")
	} else {
		// 参数也要对：用的必须是 CR 里声明的 namespace/selector
		got := stub.recoverCalls[0]
		if got.Namespace != ns.Name {
			t.Errorf("清理 namespace = %q, want %q", got.Namespace, ns.Name)
		}
		if got.LabelSelector != "app=probe" {
			t.Errorf("清理 selector = %q, want %q", got.LabelSelector, "app=probe")
		}
	}

	// ★ 断言 4：finalizer 摘掉后对象【真的消失】
	// fake client 不会做 GC，这条只有在真 API Server 下才有意义
	waitGone(t, ctx, key)
}

// TestEnvtestGenerationIncrementsOnSpecChange 验证 spec 变更会递增 generation。
//
// 这是「fake client 下 generation 恒为 0」的反向证明。
// 单独成一条，是因为它是 GenerationChangedPredicate 的【唯一前提】：
// 如果 spec 变了 generation 不变，整个「只关心 spec 变化」的设计就失效了。
//
// 三条断言对应三个不同的事件来源：
//
//	改 spec     → 递增（必须放行，否则用户改配置没反应）
//	改 metadata → 不变（加 finalizer 不能触发下一轮，否则 requeueNow 是多余的）
//	写 status   → 不变（否则观测阶段会自我触发，采样间隔失控）
func TestEnvtestGenerationIncrementsOnSpecChange(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)

	rt := newEnvRT(ns.Name, "gen", 8080,
		[]resiliencev1alpha1.HypothesisRule{
			{Name: "err", Expression: "errorRate < 0.01"},
		})
	createEnvRT(t, ctx, rt)

	key := types.NamespacedName{Namespace: ns.Name, Name: "gen"}
	created := getEnvRT(t, ctx, key)
	genBefore := created.Generation

	// 改 spec
	created.Spec.Duration = "2m"
	if err := envK8sClient.Update(ctx, created); err != nil {
		t.Fatalf("Update: %v", err)
	}

	afterSpec := getEnvRT(t, ctx, key)
	if afterSpec.Generation <= genBefore {
		t.Errorf("改 spec 后 generation 必须递增：before=%d after=%d",
			genBefore, afterSpec.Generation)
	}

	// 改 metadata 不该递增（这是「加 finalizer 不触发下一轮」的依据）
	genBeforeMeta := afterSpec.Generation
	afterSpec.Labels = map[string]string{"touched": "yes"}
	if err := envK8sClient.Update(ctx, afterSpec); err != nil {
		t.Fatalf("Update metadata: %v", err)
	}
	afterMeta := getEnvRT(t, ctx, key)
	if afterMeta.Generation != genBeforeMeta {
		t.Errorf("改 metadata 不应递增 generation：before=%d after=%d。\n"+
			"如果不成立，加 finalizer 会自动触发下一轮，requeueNow 就是多余的",
			genBeforeMeta, afterMeta.Generation)
	}

	// 写 status 不该递增 —— 这是贯穿全项目的那条约束的实证
	genBeforeStatus := afterMeta.Generation
	pushStatus(t, ctx, afterMeta, resiliencev1alpha1.ResilienceTestStatus{
		Phase:   resiliencev1alpha1.PhaseBaseline,
		Verdict: resiliencev1alpha1.VerdictPending,
	})
	afterStatus := getEnvRT(t, ctx, key)
	if afterStatus.Generation != genBeforeStatus {
		t.Errorf("写 status 不应递增 generation：before=%d after=%d。\n"+
			"如果不成立，观测阶段每一轮采样都会触发下一轮，采样间隔彻底失控",
			genBeforeStatus, afterStatus.Generation)
	}
}
