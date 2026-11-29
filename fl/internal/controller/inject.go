package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ctrl "sigs.k8s.io/controller-runtime"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
	"faultlab/fl/internal/inject"
)

// 本文件只有一件事：把故障注入出去，并证明它真的生效了。
//
// 两条路径的幂等性来源【完全不同】，所以没有统一的入口守卫：
//
//	netem   → 「确保 tc 规则存在」，天然收敛，重跑安全
//	podkill → 「删除 Pod」，没有收敛点，必须靠 status 里的痕迹判断
//
// 把幂等性放进各自的分支里，才说得清每种故障到底靠什么保证。

// stepInject 注入故障。
//
// 这一步的难点不是「怎么调 inject 包」，而是【幂等性】——
// 它可能因为 controller 重启、watch 事件重复投递而被多次调用。
// 但两种故障的幂等性完全不同，必须分开看：
//
//	netem：动作是「确保 tc 规则存在」，天然收敛。
//	       重跑 = 重新下发同样的规则，inject.Netem 内部会复用
//	       已有的 netchaos 临时容器，结果是同一个状态。
//	       → 不需要任何守卫，重跑安全。
//
//	podkill：动作是「删除 Pod」，没有收敛点。
//	       删一次和删两次的效果不同（第二次删的是重建出来的新 Pod）。
//	       → 必须靠 status.injectedPods 记录痕迹 + 核对 Pod 是否还在，
//	         见 injectPodKill 里的详细说明。
//
// 一开始我在这个函数入口写了一个统一的守卫：
//
//	if len(rt.Status.InjectedPods) > 0 && rt.Status.StartedAt != nil { 跳过 }
//
// 后来删掉了。因为它对 podkill 不够（只能挡住「status 写成功了」的情况），
// 对 netem 又是多余的（收敛动作不需要守卫）。更重要的是它会把
// 「netem 部分注入成功」这种需要补注入的场景也一并跳过。
// 把幂等性放在各自的分支里处理，才说得清每种故障到底靠什么保证。
func (r *ResilienceTestReconciler) stepInject(ctx context.Context, rt *resiliencev1alpha1.ResilienceTest) (ctrl.Result, error) {
	switch rt.Spec.Fault.Type {
	case resiliencev1alpha1.FaultNetem:
		return r.injectNetem(ctx, rt)
	case resiliencev1alpha1.FaultPodKill:
		return r.injectPodKill(ctx, rt)
	default:
		// 复用同一份文案，避免两处提示不一致
		return r.markFailed(ctx, rt, validateFaultType(rt.Spec.Fault.Type).Error())
	}
}

// injectNetem 注入网络故障。
func (r *ResilienceTestReconciler) injectNetem(ctx context.Context,
	rt *resiliencev1alpha1.ResilienceTest) (ctrl.Result, error) {

	delay, err := parseOptionalDuration(rt.Spec.Fault.Delay)
	if err != nil {
		return r.markFailed(ctx, rt, fmt.Sprintf("fault.delay 格式非法: %v", err))
	}
	jitter, err := parseOptionalDuration(rt.Spec.Fault.Jitter)
	if err != nil {
		return r.markFailed(ctx, rt, fmt.Sprintf("fault.jitter 格式非法: %v", err))
	}

	// Config 为空说明装配有问题（main.go 忘了传）。
	if r.Config == nil {
		return r.markFailed(ctx, rt,
			"controller 配置错误：Reconciler.Config 为空，无法 exec 进 Pod 下发 tc 规则")
	}

	res, err := r.netem(ctx, rt, delay, jitter)
	if err != nil {
		// 这个错误多半是配置问题（selector 空、没有匹配 Pod、参数非法），
		// 重试也不会变好，所以直接进终态而不是返回 error 让 K8s 无限退避。
		return r.markFailed(ctx, rt, fmt.Sprintf("网络故障注入失败: %v", err))
	}

	// 部分失败必须暴露出来。
	if len(res.Fail) > 0 {
		r.event(rt, corev1.EventTypeWarning, "PartialInject",
			fmt.Sprintf("%d 个 Pod 注入失败: %v", len(res.Fail), res.Fail))
	}
	if len(res.Targets) == 0 {
		return r.markFailed(ctx, rt,
			fmt.Sprintf("没有任何 Pod 注入成功: %v", res.Fail))
	}

	rt.Status.InjectedPods = res.Targets
	return r.advanceToObserving(ctx, rt,
		fmt.Sprintf("已对 %d 个 Pod 注入网络故障", len(res.Targets)))
}

// injectPodKill 删除目标 Pod。
//
//	    记录意图后再动手（本实现采用，配合 stepInject 开头的守卫）：
//		   先把目标写进 status，再执行删除。这样 crash 重入时能看到痕迹。
//		   残留窗口：status 写成功、删除前崩溃 → 重入时以为已注入，跳过，
//		   实际没删。表现为「实验跑完但故障没发生」，结论偏乐观。
func (r *ResilienceTestReconciler) injectPodKill(ctx context.Context,
	rt *resiliencev1alpha1.ResilienceTest) (ctrl.Result, error) {

	grace := rt.Spec.Fault.GracePeriod

	// 第一步：如果 status 里已经记过目标，说明上一次已经走到「准备删除」了。
	// 先确认那批 Pod 还在不在，再决定是补删还是已经删完。
	if len(rt.Status.InjectedPods) > 0 {
		remaining, err := r.alivePods(ctx, rt.Spec.Target.Namespace, rt.Status.InjectedPods)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("核对已注入 Pod 状态失败（将重试）: %w", err)
		}
		if len(remaining) == 0 {
			// 已经删干净了。这是 crash 后重入的正常路径：
			// 上次删成功但 status 没来得及写，不能重杀一遍。
			return r.advanceToObserving(ctx, rt, "检测到上一轮已完成删除，跳过重复注入")
		}
	}

	// 第二步：先记录
	dry, err := inject.PodKill(ctx, r.Clientset, inject.PodKillOptions{
		Namespace:     rt.Spec.Target.Namespace,
		LabelSelector: rt.Spec.Target.Selector,
		DryRun:        true, // 只列目标，不删
	})
	if err != nil {
		return r.markFailed(ctx, rt, fmt.Sprintf("列举待删除 Pod 失败: %v", err))
	}
	if len(dry.Targets) == 0 {
		return r.markFailed(ctx, rt, "没有匹配 selector 的 Pod")
	}

	rt.Status.InjectedPods = dry.Targets
	now := metav1.Now()
	rt.Status.StartedAt = &now
	if err := r.Status().Update(ctx, rt); err != nil {
		return ctrl.Result{}, err
	}

	// 第三步：真的删。
	res, err := inject.PodKill(ctx, r.Clientset, inject.PodKillOptions{
		Namespace:     rt.Spec.Target.Namespace,
		LabelSelector: rt.Spec.Target.Selector,
		GracePeriod:   grace,
		DryRun:        false,
	})
	if err != nil {
		// 删除本身出错：可能删了一部分。返回 error 让 K8s 退避重试，因为 Pod 可能正在 Terminating，稍后就好了。
		return ctrl.Result{}, fmt.Errorf("删除 Pod 失败（将重试）: %w", err)
	}
	if len(res.Deleted) == 0 {
		return r.markFailed(ctx, rt, "没有任何 Pod 被删除")
	}

	rt.Status.InjectedPods = res.Deleted
	return r.advanceToObserving(ctx, rt,
		fmt.Sprintf("已删除 %d 个 Pod: %v", len(res.Deleted), res.Deleted))
}

// alivePods 返回 names 中仍然存在的 Pod 名。
//
// 判断「上一次的删除动作到底做了没有」。
// 逐个 Get 而不是 List 全量，是因为 names 通常就几个（副本数），
// 而 List 会把命名空间里所有 Pod 拉回来，在 Pod 多的集群上没必要。
// IsNotFound 是【正常】结果，不是错误。
func (r *ResilienceTestReconciler) alivePods(ctx context.Context, ns string, names []string) ([]string, error) {
	alive := make([]string, 0, len(names))
	for _, name := range names {
		_, err := r.Clientset.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			alive = append(alive, name)
			continue
		}
		if apierrors.IsNotFound(err) {
			continue
		}
		return nil, err
	}
	return alive, nil
}

// advanceToObserving 是对「推进到观测阶段」这一步的封装。
//
//	把 Phase 推进，不动 ObservedGeneration。
func (r *ResilienceTestReconciler) advanceToObserving(ctx context.Context,
	rt *resiliencev1alpha1.ResilienceTest, msg string) (ctrl.Result, error) {

	rt.Status.Phase = resiliencev1alpha1.PhaseObserving
	// StartedAt 的语义是「故障开始生效的时刻」，stepObserve 用它算是否到期。
	// 只有第一次进入时才设，避免重复注入时把它往后推，让 duration 被无限延长。
	if rt.Status.StartedAt == nil {
		now := metav1.Now()
		rt.Status.StartedAt = &now
	}
	rt.Status.Message = msg
	setCondition(rt, ConditionInjected, metav1.ConditionTrue,
		"Injected", msg, metav1.Now())
	setCondition(rt, ConditionCompleted, metav1.ConditionFalse,
		"Running", "实验进行中", metav1.Now())

	if err := r.Status().Update(ctx, rt); err != nil {
		return ctrl.Result{}, err
	}
	r.event(rt, corev1.EventTypeNormal, "Injected", msg)
	// 显式推进：predicate 会过滤掉「只写 status」的事件，
	// 不 requeue 的话状态机会停在 Observing 之前不再前进。
	return requeueNow()
}

// parseOptionalDuration 解析可选时长字段。
//
// 空字符串返回 0 而不是 error：CRD 里 delay/jitter 都是
// omitempty + 可选，缺失是合法配置（纯丢包场景就没有 delay）。
// 用 time.ParseDuration 直接解析空串会报错，这是原实现的真 bug。
func parseOptionalDuration(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	return time.ParseDuration(s)
}
