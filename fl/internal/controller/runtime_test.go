package controller

import (
	"testing"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 本文件守 runtime.go：事件过滤 + Reconcile 返回值的分派语义。
//
// 这两件事都不属于业务逻辑，但任何一处写错都会让状态机【静默停住】：
// 事件被 predicate 拦掉 → 没有 reconcile.Request；
// 返回零值 Result → 队列 Forget，同样没有下一轮。
// 两条链同时断开时，唯一的症状是「对象卡在某个 phase」。

// TestStatusWriteIsFilteredByPredicate 证明「写 status 不会触发下一轮 Reconcile」。
//
// ★ 这条测试是理解整个状态机能否推进的关键。
//
// 事件流的实际路径（我读了 controller-runtime 的源码确认）：
//
//	informer 收到 Update
//	     ↓
//	pkg/internal/source.EventHandler.OnUpdate
//	     ↓
//	for _, p := range preds { if !p.Update(u) { return } }   ← 在这里就 return 了
//	     ↓
//	e.handler.Update(...) → queue.Add(req)                    ← 根本走不到
//
// 也就是说 predicate 是【在入队之前】拦截的。被拦掉的事件
// 不会产生任何 reconcile.Request，Reconcile 函数压根不会被调用。
//
// 所以「写 status 之后 reconcileNormal 的终态分支会跑」这个
// 设想只在【没有 predicate】时成立。一旦装了 GenerationChangedPredicate，
// 而 status 写入不改变 generation，这条链就断了。
//
// 唯一的例外是 Create 事件（controller 重启后 informer 会为
// 所有已存在对象补发 Add）—— GenerationChangedPredicate 没有
// 覆写 Create，所以重启时会放行。这也是为什么终态分支
// 并非死代码，但它【只在重启时】才会执行，不能依赖它做
// 即时清理。
func TestStatusWriteIsFilteredByPredicate(t *testing.T) {
	f := reconcileFilter()

	// 模拟 stepRecover 里那次 Status().Update：generation 不变
	oldObj := rtWithGeneration(1, false)
	oldObj.Status.Phase = resiliencev1alpha1.PhaseRecovering
	newObj := rtWithGeneration(1, false)
	newObj.Status.Phase = resiliencev1alpha1.PhaseSucceeded

	if f.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: newObj}) {
		t.Fatal("写 status（generation 不变）必须被 predicate 拦截，" +
			"否则观测阶段会因写 status 而无限自我触发")
	}

	// 反面确认：spec 变了才会放行
	changed := rtWithGeneration(2, false)
	if !f.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: changed}) {
		t.Error("generation 变化必须放行")
	}
}

// TestReconcileResultDeterminesNextRound 记录 controller-runtime
// 对 Reconcile 返回值的三条分派路径。
//
// 源码位置：pkg/internal/controller/controller.go
//
//	case result.RequeueAfter > 0:  c.Queue.AddAfter(req, result.RequeueAfter)
//	case result.Requeue:           c.Queue.AddRateLimited(req)
//	default:                       c.Queue.Forget(req)   ← 不加回队列
//
// 三条路径里只有前两条会产生「下一轮」。
// 返回零值 ctrl.Result{} 走 default，队列 Forget 掉这个 key，
// 之后除非有【新事件】入队，否则不会再有 Reconcile。
//
// 这就是 stepRecover 必须自己 requeue（或直接写终态）的原因：
//
//	如果它只改 status 就返回 {}，那么
//	  ① 写 status 不产生合格事件（被 predicate 拦）
//	  ② 返回 {} 不入队
//	两条链同时断开 = 状态机永久停在这一步。
func TestReconcileResultDeterminesNextRound(t *testing.T) {
	// 零值 Result：不会产生下一轮
	if zero := (reconcile.Result{}); zero.Requeue || zero.RequeueAfter > 0 {
		t.Fatal("零值 Result 应同时满足 Requeue=false 且 RequeueAfter=0")
	}

	// requeueNow 必须让 Requeue 为 true（走 AddRateLimited）
	res, err := requeueNow()
	if err != nil {
		t.Fatalf("requeueNow 不应返回 error: %v", err)
	}
	if !res.Requeue {
		t.Error("requeueNow 必须设 Requeue=true，否则会被 Forget")
	}

	// requeueAfter(0) 曾经是个静默空操作：RequeueAfter=0 不满足 >0，
	// 于是落到 default → Forget。现在必须转成 Requeue=true。
	res, err = requeueAfter(0)
	if err != nil {
		t.Fatalf("requeueAfter(0) 不应返回 error: %v", err)
	}
	if !res.Requeue && res.RequeueAfter == 0 {
		t.Fatal("requeueAfter(0) 不能返回零值 Result —— " +
			"那会被 controller-runtime Forget，变成「再也不跑」且无任何报错")
	}

	// 正常定时：只设 RequeueAfter
	res, err = requeueAfter(2e9) // 2s
	if err != nil {
		t.Fatalf("requeueAfter 不应返回 error: %v", err)
	}
	if res.RequeueAfter <= 0 {
		t.Error("requeueAfter(正数) 必须设 RequeueAfter")
	}
}

// TestStepRecoverMustEnqueueOrFinish 是「停住」这个 bug 的最小复现。
//
// 判据：stepRecover 返回之后，状态机必须二选一
//
//	① status 已经是终态 —— 那就不需要下一轮，停在这里是对的
//	② 返回了非零 Result —— 那下一轮会继续推进
//
// 两者都不满足 = 永久卡死。这正是原实现的处境：
// Phase 还是 Recovering（不是终态），Result 又是零值（不入队）。
func TestStepRecoverMustEnqueueOrFinish(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhaseRecovering, nil)
	rt.Status.DuringFault = &resiliencev1alpha1.MetricsSnapshot{SampleCount: 5}
	rt.Status.HypothesisResults = []resiliencev1alpha1.HypothesisResult{
		{Name: "p99", Passed: true},
	}
	r, c := newTestReconciler(t, rt)

	res, err := r.stepRecover(newCtx(), rt)
	if err != nil {
		// 返回 error 也算「会有下一轮」（走 AddRateLimited 退避重试）
		return
	}

	finished := isTerminal(rt.Status.Phase)
	enqueued := res.Requeue || res.RequeueAfter > 0

	if !finished && !enqueued {
		t.Fatalf("状态机卡死：Phase=%q 不是终态，返回的 Result 也没入队。\n"+
			"两条推进会同时断开：\n"+
			"  ① 写 status 不改变 generation → 被 predicate 拦截\n"+
			"  ② 返回零值 Result → 队列 Forget\n"+
			"结果：对象永久停在 Recovering，且不会报任何错。",
			rt.Status.Phase)
	}

	// 落盘也要一致，否则内存判断对了、etcd 里还是旧值
	var got resiliencev1alpha1.ResilienceTest
	if err := c.Get(newCtx(), types.NamespacedName{Namespace: "faultlab", Name: "t1"}, &got); err != nil {
		t.Fatalf("读回: %v", err)
	}
	if isTerminal(rt.Status.Phase) && !isTerminal(got.Status.Phase) {
		t.Errorf("内存里已进终态（%q）但 status 没落盘（%q）",
			rt.Status.Phase, got.Status.Phase)
	}
}

// TestReconcileFilter_GenerationalChange 验证 spec 变化会放行。
//
// 这是最基础的路径：用户改 hypothesis / fault / duration，
// generation 递增，controller 必须收到事件。
func TestReconcileFilter_GenerationalChange(t *testing.T) {
	f := reconcileFilter()

	oldObj := rtWithGeneration(1, false)
	newObj := rtWithGeneration(2, false)

	if !f.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: newObj}) {
		t.Error("generation 变化（spec 被改）时必须放行")
	}
}

// TestReconcileFilter_StatusOnlyChange 验证只改 status 被拦截。
//
// ★ 这是整个 predicate 存在的理由。
//
// 观测阶段每轮都会写 status。如果这些写入都触发 Reconcile，
// 采样间隔就完全失控 —— 变成「能跑多快跑多快」，
// 而不是声明的 sampleInterval。后果：
//
//	① 数据不可用：样本间隔不对，netem 的统计特性完全错位
//	② 把被测服务打成 DDOS：每秒几百轮 × 每轮 5 个请求
//	③ 独占 worker：这个 CR 在 duration 内堵死队列
func TestReconcileFilter_StatusOnlyChange(t *testing.T) {
	f := reconcileFilter()

	// generation 相同 = 只动了 status
	oldObj := rtWithGeneration(3, false)
	newObj := rtWithGeneration(3, false)

	if f.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: newObj}) {
		t.Error("只改 status（generation 不变）时必须拦截，" +
			"否则观测阶段会因为写 status 而无限自我触发")
	}
}

// TestReconcileFilter_DeletionTimestampSet 验证删除事件放行。
//
// ★ 这是不修就会死的路径（我第一版就漏了）。
//
// kubectl delete 时会设置 deletionTimestamp，这只是一次
// metadata 更新，generation 不变。如果只装
// GenerationChangedPredicate：
//
//	delete → 事件被过滤 → handleDeletion 永不执行
//	       → finalizer 永不摘除 → 对象永久 Terminating
//
// 而且【不会】有 Delete 事件兜底：对象还在，只是带删除时间戳。
// 结果是每个 CR 都删不掉，必须手工 patch 摘 finalizer。
func TestReconcileFilter_DeletionTimestampSet(t *testing.T) {
	f := reconcileFilter()

	oldObj := rtWithGeneration(5, false)
	newObj := rtWithGeneration(5, true)
	newObj.SetFinalizers([]string{finalizerName})

	if !f.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: newObj}) {
		t.Error("deletionTimestamp 从无到有时必须放行，否则 finalizer 永远摘不掉")
	}
}

// TestReconcileFilter_DeletionInProgress 验证删除进行中的后续更新被拦截。
//
// 为什么要拦：清理动作是幂等的，但删除期间 Pod 状态变化、
// 其他 controller 改 metadata 都可能产生 update 事件。
// 每次放行就多一轮 doRecover（要 exec 进容器，很贵）。
// 只放行「从无到有」那一次跳变就够了。
func TestReconcileFilter_DeletionInProgress(t *testing.T) {
	f := reconcileFilter()

	// 两边都已经带 deletionTimestamp
	oldObj := rtWithGeneration(5, true)
	newObj := rtWithGeneration(5, true)
	oldObj.SetFinalizers([]string{finalizerName})
	newObj.SetFinalizers([]string{finalizerName})

	if f.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: newObj}) {
		t.Error("删除进行中的重复更新应被拦截，避免反复 exec 清理")
	}
}

// TestReconcileFilter_CreateAndDelete 验证创建/删除事件不受影响。
//
// predicate.Or 里第一个是 GenerationChangedPredicate，
// 它只覆写 Update；Create/Delete/Generic 走 TypedFuncs 的默认
// 实现（返回 true）。如果哪天换成一个会覆写 Delete 的 predicate，
// 这里会立刻失败，提醒我们「新对象创建后收不到事件」。
func TestReconcileFilter_CreateAndDelete(t *testing.T) {
	f := reconcileFilter()

	if !f.Create(event.CreateEvent{Object: rtWithGeneration(1, false)}) {
		t.Error("创建事件必须放行，否则新 CR 永远不会被处理")
	}
	if !f.Delete(event.DeleteEvent{Object: rtWithGeneration(1, false)}) {
		t.Error("删除事件必须放行")
	}
}
