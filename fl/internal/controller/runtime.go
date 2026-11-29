package controller

import (
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 本文件收「controller 怎么被注册、什么时候被唤醒、返回什么 Result」这三件事。
// 它们都属于【和 state machine 无关的外围机制】—— 改这些代码不会影响
// 任何一步的业务判断，但改错了会让整个状态机静默停住。

// SetupWithManager 把 controller 注册到 manager。
//
// ★ WithEventFilter(predicate.GenerationChangedPredicate{}) 不能省。
//
// 如果不加：观测阶段的每一轮都会写 status，而写 status 会触发
// watch 事件 → 立刻又进 Reconcile → 又采样 → 又写 status……
// 于是采样间隔完全不受 RequeueAfter 控制，变成「能跑多快就跑多快」
// （每轮毫秒级），目标是每 2 秒采一次，实际每秒采几百次：
//
//	① 数据全废：样本间隔不是声明的 sampleInterval，delay/loss 的
//	   统计特性完全不对（netem 的抖动是随时间分布的）
//	② 把被测服务打成 DDOS：一轮 5 个请求 × 每秒几百轮
//	③ worker 被独占：这个 CR 在 duration 内一直占着 worker，
//	   其他 CR 全都排队
//
// GenerationChangedPredicate 只放行 metadata.generation 变化的
// update 事件。而 CRD 开了 status 子资源后，generation 只在
// 写 spec 时才递增 —— 我读过 apiextensions-apiserver 的
// status_strategy.go：走 status 子资源更新时，PrepareForUpdate
// 会用旧对象整体覆盖新对象再贴回 status，比较的是同一份 spec，
// 因此不递增 generation。
//
// ⚠️ 代价：所有状态转移都必须【显式】requeue。
// 原来靠「写 status 顺带触发下一轮」续命的地方会静默停住，
// 而且没有任何报错。所以每个 step 的末尾都改成了 requeueNow()。
func (r *ResilienceTestReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&resiliencev1alpha1.ResilienceTest{}).
		WithEventFilter(reconcileFilter()).
		Complete(r)
}

// reconcileFilter 是「只关心 spec 变化，但绝不能漏掉删除」的事件过滤器。
//
// 为什么不能只写 GenerationChangedPredicate —— 这是个不修就会死的 bug：
//
//	kubectl delete rt xxx
//	        ↓
//	API Server 设置 deletionTimestamp（这是一次 Update）
//	        ↓
//	但 generation 【不变】（只改了 metadata，没改 spec）
//	        ↓
//	GenerationChangedPredicate.Update 返回 false → 事件被丢弃
//	        ↓
//	handleDeletion 永远不会被调用
//	        ↓
//	finalizer 永远不会被移除 → 对象永久卡在 Terminating
//	        ↓
//	而且此时【不会】有 Delete 事件来兜底：对象还在，只是带删除时间戳
//
// 也就是说：只加 GenerationChangedPredicate 的后果是
// 「每一个 CR 删不掉」，必须 kubectl patch 手工摘 finalizer 才能清理。
// 这个错误非常隐蔽 —— 实验本身跑得好好的，只有删除时才炸。
//
// 所以要用 Or 补一个条件：deletionTimestamp 从「无」变「有」时放行。
// 只放行「从无到有」这一个跳变，而不是「只要有删除时间戳就放行」，
// 否则删除期间的每一次 metadata 变更都会重新触发清理，
// 白白消耗 API 调用（清理动作本身是幂等的，但没必要）。
func reconcileFilter() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				return e.ObjectOld.GetDeletionTimestamp().IsZero() &&
					!e.ObjectNew.GetDeletionTimestamp().IsZero()
			},
		},
	)
}

// requeueAfter 是一个语义化的小包装，表示「定个闹钟，d 之后再来」。
//
// ⚠️ 这里有个必须知道的陷阱（已修复）：
//
// 原来写的是 ctrl.Result{RequeueAfter: d}，d<=0 时是 RequeueAfter: 0。
// 看 controller-runtime 的分派逻辑（internal/controller/controller.go:317）：
//
//	case result.RequeueAfter > 0:  c.Queue.AddAfter(req, result.RequeueAfter)
//	case result.Requeue:           c.Queue.AddRateLimited(req)
//	default:                       c.Queue.Forget(req)
//
// `0 > 0` 是 false，于是落到 default → Forget → 【什么都不做】。
// 也就是说 requeueAfter(0) 是个静默的空操作，调用方以为
// 「立刻重跑」，实际是「再也不跑」，而没有任何报错。
//
// 所以 d<=0 时必须走 Requeue: true 这条路。
func requeueAfter(d time.Duration) (ctrl.Result, error) {
	if d <= 0 {
		return requeueNow()
	}
	return ctrl.Result{RequeueAfter: d}, nil
}

// requeueNow 要求「别等，马上再来一轮」。
//
// 用 Requeue: true 而不是 RequeueAfter 一个很小的值，
// 因为后者仍然要过定时器，而这里语义上就是「本轮没做完，
// 立刻继续」，交给限速队列即可（它自带失败退避）。
func requeueNow() (ctrl.Result, error) {
	return ctrl.Result{Requeue: true}, nil
}
