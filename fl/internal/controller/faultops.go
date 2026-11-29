package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"faultlab/fl/internal/inject"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 本文件是【本包与 inject 包的唯一边界】。
//
// 把「什么时候该撤销」「撤销失败怎么解释」和「怎么调 inject」分在两处，
// 有三个具体好处：
//
//  1. inject 包的签名变更只影响这一个文件；
//  2. 两个缝合点（NetemFn / RecoverFn）成对出现，测试能同时替换注入与撤销；
//  3. doRecover 的「无条件清理」契约只需要在一个地方解释清楚 ——
//     它被 finalizer / stepRecover / markFailed 三个调用点共用，
//     任何一处加上守卫都会让另外两处漏清理。

// doRecover 是纯粹的清理动作，被 stepRecover 和 finalizer 共用。
//
// 它只负责撤销故障，不做状态判断。
// 这样 finalizer 可以在任何阶段调用它，不用关心实验跑到哪了。
//
// ★ 两个必须守住的性质：
//
// 【一】必须【无条件】按 selector 清理，不能因为 status.InjectedPods
// 为空就提前返回。
//
//	崩溃窗口：注入成功 → 进程崩 → status 没写进去。
//	重启后 InjectedPods 是空的，如果这里 `if len == 0 { return nil }`，
//	那批 tc 规则就永久残留 —— 而且没有任何线索可查（status 里也没记录）。
//	下一次实验的基线是在「旧规则还在」的前提下测的，结论失真且无提示。
//
//	inject.Recover 本身对「没有 netchaos 的 Pod」是跳过的，
//	所以多调一次的代价只是一次 List，天然幂等。
//
// 【二】「目标 Pod 不存在」必须当成功，而不是错误。
//
//	这个函数在 finalizer 路径上被调用。如果目标 Deployment 被删了
//	（或缩容到 0），Recover 会 List 到 0 个 Pod 并返回
//	"没有匹配的... 的 Pod"。若把它当错误，handleDeletion 就会
//	一直返回 error、永不摘 finalizer —— CR 永久卡在 Terminating，
//	只能手工 kubectl patch 摘掉。
//
//	正确语义：清理的目标状态是「网卡上没有 tc 规则」。
//	Pod 都不在了，规则随 netns 一起消失 —— 这恰恰已经达标。
//
// 撤销动作按故障类型的对照表（也是本函数唯一的类型判断点）：
//
//	netem   → exec 进 netchaos 临时容器，`tc qdisc del dev eth0 root`
//	podkill → 无操作。Pod 已被删除，Deployment 负责重建，
//	          没有任何控制面之外的残留状态需要回滚。
//
// 为什么 podkill 的短路放在这里、而不是让调用方各自判断：
// 三个调用点（handleDeletion / stepRecover / markFailed）都需要知道
// 「这个类型要不要清理」，它们各自判断就会有三份可能不一致的规则；
// 收在这里之后，新增故障类型只需要改这一个函数。
func (r *ResilienceTestReconciler) doRecover(ctx context.Context, rt *resiliencev1alpha1.ResilienceTest) error {
	// podkill 不需要撤销：Pod 已删，Deployment 会重建，无外部残留。
	if rt.Spec.Fault.Type == resiliencev1alpha1.FaultPodKill {
		return nil
	}

	logger := log.FromContext(ctx)

	res, err := r.recover(ctx, rt)
	if err != nil {
		// 「没有匹配的 Pod」= 目标已不存在 = 已经达到目标状态。
		// 用字符串匹配确实不优雅，但 inject 包没有导出哨兵错误，
		// 而在 inject 里新增一个 export 会牵动它那 118 个测试的
		// 现有契约。这是有意识的取舍，已在 README 记录为待改进项。
		if isNoPodsErr(err) {
			logger.Info("目标 Pod 已不存在，视为已完成清理", "err", err.Error())
			return nil
		}
		return fmt.Errorf("撤销 tc 规则失败: %w", err)
	}

	// 单个 Pod 的清理失败要暴露出来，但不阻断整体。
	//
	// 为什么不算整体失败：inject.Recover 对「netchaos 已终止」的 Pod
	// 会记入 Fail —— 那种情况下规则确实已经随 netns 消失了，
	// 效果上就是恢复成功。真正需要人介入的是「需要重建 Pod 才能
	// 再次注入」这条信息，把它放进日志比让整个实验卡住更合理。
	if len(res.Fail) > 0 {
		logger.Info("部分 Pod 清理未完全成功（规则通常已随 netns 释放）",
			"fail", res.Fail, "cleaned", res.Targets)
		r.event(rt, corev1.EventTypeWarning, "PartialRecover",
			fmt.Sprintf("%d 个 Pod 未完全清理: %v", len(res.Fail), res.Fail))
	}

	logger.Info("故障已撤销", "cleanedPods", res.Targets)
	return nil
}

// netem 调用注入动作，优先走 NetemFn（测试桩），否则用真实实现。
//
// 和 recover() 完全同构 —— 两个缝合点（seam）成对存在，
// 因为「注入」和「撤销」在 envtest 里都会撞上没有 kubelet 这堵墙。
//
// 为什么参数从外面传（delay/jitter）而不是从 rt 解析：
//
//	解析逻辑（parseOptionalDuration + 错误处理）只该在 injectNetem 里
//	做一次。如果这里再解析一遍，两条路径的报错文案就会分叉。
func (r *ResilienceTestReconciler) netem(ctx context.Context,
	rt *resiliencev1alpha1.ResilienceTest, delay, jitter time.Duration) (*inject.NetemResult, error) {

	opts := inject.NetemOption{
		Namespace:     rt.Spec.Target.Namespace,
		LabelSelector: rt.Spec.Target.Selector,
		Delay:         delay,
		Jitter:        jitter,
		Loss:          rt.Spec.Fault.Loss,
	}
	if r.NetemFn != nil {
		return r.NetemFn(ctx, r.Clientset, r.Config, opts)
	}
	return inject.Netem(ctx, r.Clientset, r.Config, opts)
}

// recover 调用撤销动作，优先走 RecoverFn（测试桩），否则用真实实现。
//
// 参数从 rt 里取，而不是让调用方传：doRecover 是唯一调用点，
// 多一层参数传递只会让「撤销时到底用了哪个 selector」更难追踪。
func (r *ResilienceTestReconciler) recover(ctx context.Context,
	rt *resiliencev1alpha1.ResilienceTest) (*inject.NetemResult, error) {

	opts := inject.NetemOption{
		Namespace:     rt.Spec.Target.Namespace,
		LabelSelector: rt.Spec.Target.Selector,
		Interface:     "eth0",
	}
	if r.RecoverFn != nil {
		return r.RecoverFn(ctx, r.Clientset, r.Config, opts)
	}
	return inject.Recover(ctx, r.Clientset, r.Config, opts)
}

// isNoPodsErr 判断错误是否为「selector 匹配不到任何 Pod」。
//
// 这是 inject 包里的固定文案，见 netem.go 的 Recover：
//
//	return nil, fmt.Errorf("没有匹配的命名空间 %s 没有匹配 %q 的 Pod", ...)
//
// 用前缀匹配而不是完整匹配，避免命名空间/selector 内容里的引号
// 让比较失败。
func isNoPodsErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "没有匹配的")
}
