package controller

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
	"faultlab/fl/internal/probe"
)

// 本文件只有一件事：故障生效期间的采样循环。
//
// 它刻意保持「薄」：「采样 + 落盘 + requeue」三件必须碰集群的事留在这里，
// 而所有「这一轮之后该怎么办」的判断在 observe_helpers.go（纯函数，可脱 K8s 测试）。
// 想改中止/到期的口径，只该动那边；想改采样方式，只该动这里。

// stepObserve 在故障生效期间持续采样并比对假设。
//
// 这是整个 controller 最核心的阶段。
//
// 实现要点：
//   - 采样一次，聚合成快照
//   - 跑假设，记录 HypothesisResults（始终反映【最后一轮】）
//   - 任一假设被打破 → 进入确认窗口，持续违反超过 breachWindow 才中止
//   - 未到 duration → 返回 RequeueAfter 继续观测
//   - 到 duration → 进入 Recovering
//
// 决策部分已抽成纯函数 decideObserve（observe_helpers.go），
// 本函数只负责「采样 + 落盘 + requeue」这三件必须碰集群的事。
// 优先级（中止 > 到期）由 TestDecideObservePriority 钉死。
//
// ⚠️ 两个必须想清楚的问题：
//
//  1. 超时判断必须基于 StartedAt 时间戳，不能数调用次数。
//     因为 RequeueAfter 不精确，controller 重启还会打断计数。
//
//  2. 不能用 time.Sleep 等待。worker 数量有限（默认 1），
//     Sleep 会占着 worker 什么都不干，其他对象全被堵住。
//     正确做法是返回 ctrl.Result{RequeueAfter: 2*time.Second}。
func (r *ResilienceTestReconciler) stepObserve(ctx context.Context, rt *resiliencev1alpha1.ResilienceTest) (ctrl.Result, error) {
	start := time.Now()

	// 解析采样时长
	duration, interval, err := parseSpecTimings(rt.Spec)
	if err != nil {
		return r.markFailed(ctx, rt, err.Error())
	}
	// StartedAt 缺失说明「故障注入完成，但 status 回写丢了」。
	//
	// 这时故障【是真的注入出去了】，所以不能走 markFailed ——
	// 那会把 tc 规则留在网卡上，而且判一个 Verdict=Failed 给用户，
	// 仿佛在说「你的服务不行」，实际上一个样本都没采过。
	// 正确做法是进 Recovering：撤销故障，结论判 Inconclusive。
	if rt.Status.StartedAt == nil {
		return r.markInjectedFailed(ctx, rt,
			"startedAt 缺失（故障注入后状态回写丢失）：撤销故障，本次实验无法判定")
	}

	// 进行采样
	pods, err := r.Clientset.CoreV1().Pods(rt.Spec.Target.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: rt.Spec.Target.Selector,
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	snapshot := sampleRound(ctx, r.Samplers.get(client.ObjectKeyFromObject(rt)), pods.Items, rt.Spec)
	rt.Status.DuringFault = snapshot

	// 判定
	result, allPass := probe.EvaluateAll(rt.Spec.Hypothesis, snapshot)
	//
	// ★ 证据与判定必须来自【同一轮】采样。
	//
	//	原来的写法是 `if !allPass || len(HypothesisResults) == 0`，
	//	意思是「失败那轮的结果永久留存，不许被后续通过覆盖」。
	//	出发点是好的（留住最差的一刻），但它会和 finalVerdict 打架：
	//
	//	  · 观测期第 3 轮抖了一下 → HypothesisResults 被钉在「失败」
	//	  · 连击窗口认定为瞬时抖动，不中止，实验继续跑完 1 分钟
	//	  · 结尾 finalVerdict 读到那份「失败」结果 → Verdict=Failed
	//
	//	也就是说：整个观测期内 1 个样本抖动，会把整场实验判成「服务未扛住」。
	//	这与 breachWindow「持续违反才算数」的设计意图直接矛盾 ——
	//	同一份数据被两套口径解释出了不同结论。
	//
	//	现在统一成一个口径：HypothesisResults 始终反映
	//	「最后一轮采样」的事实，而「持续违反」由 BreachSince
	//	单独承载（它是时间戳，能跨轮累计）。
	//
	//	代价：瞬时抖动的细节不会留在 status 里。这是有意识的取舍 ——
	//	如果想保留最差快照，正确的做法是加一个 WorstCase 字段，
	//	而不是让两个字段互相矛盾。
	rt.Status.HypothesisResults = result
	now := metav1.Now()

	// 判定「继续 / 中止 / 到期」的那部分被抽成纯函数 decideObserve，
	// 放在 observe_helpers.go。理由和 markBreach 一样：它是纯逻辑，
	// 应该能脱开 fake client 单测。
	switch decideObserve(rt, allPass, now, interval, duration) {
	case observeAbort:
		return r.advanceToRecovering(ctx, rt,
			fmt.Sprintf("假设持续违反超过%s，自动终止", breachWindow(interval)))
	case observeExpired:
		return r.advanceToRecovering(ctx, rt, "duration 到期，正常结束")
	}

	// 完成
	if err := r.Status().Update(ctx, rt); err != nil {
		return ctrl.Result{}, err
	}

	return requeueAfter(nextTick(time.Since(start), interval))
}
