package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ctrl "sigs.k8s.io/controller-runtime"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
	"faultlab/fl/internal/probe"
)

// 本文件只有一件事：进入注入之前的「门槛验证」。
//
// 顺序是不能换的：先查 CR 合法性（不碰集群）→ 落 Phase=Baseline 让状态可观测
// → 再 List Pod / 采样 / 判假设。合法性检查放最前，是因为「YAML 写错」和
// 「服务不行」在用户侧是两种完全不同的处置（见 validate.go）。

// stepBaseline 采集基线并验证假设在无故障时成立。
//
// 为什么必须有这一步：
//
//	如果服务本来就不满足假设（比如启动就很慢），
//	注入故障后失败，你无法区分是「故障导致的」还是「本来就不行」。
//	基线不成立时应该直接 FAILED 且不注入任何故障——
//	这能让用户立刻知道「问题不在故障注入，是你的服务本来就不达标」。
//
// 实现要点：
//   - 采样若干次（至少 5 次），聚合成 MetricsSnapshot
//   - 用 probe.Evaluate 跑一遍所有假设
//   - 全部通过 → Phase=Injecting
//   - 任一不通过 → Phase=Failed, Verdict=Failed，且【不注入故障】
//   - 采样到 0 个 Pod → Verdict=Inconclusive（不是 Failed）
func (r *ResilienceTestReconciler) stepBaseline(ctx context.Context, rt *resiliencev1alpha1.ResilienceTest) (ctrl.Result, error) {
	// 采样之前先把「CR 本身是否合法」查一遍。
	//
	// ★ 这是本函数最重要的一步，也是「给用户错误结论」的唯一入口。
	//
	//	如果表达式编译失败，probe.EvaluateAll 会把它判成 Passed=false
	//	（而不是报错）。于是一路跑到 Recovering，最终 Verdict=Failed，
	//	Message 是「服务未扛住本次故障」。
	//
	//	用户看到这个结论，会去查服务、查网络、查 Pod —— 而真相是
	//	他少写了一个字母。这类误诊成本极高，因为错误结论看起来
	//	完全合理：延迟确实变高了，确实可能有 bug。
	//
	//	所以合法性检查必须【在采样之前】做，并给出 Verdict=Invalid
	//	（不是 Failed）：Failed 是「服务不行」，Invalid 是「YAML 不行」。
	if err := validateResilienceTest(rt); err != nil {
		return r.markInvalid(ctx, rt, err.Error())
	}

	// 先把 Phase 显式落成 Baseline，再开始采样。
	//
	// 为什么这个状态必须真的被写进 status：
	//
	//	采样要花 1 秒以上（20 个样本 + 50ms 间隔）。这段时间里
	//	kubectl get rt 看到的是 ""/Pending —— 分不清「还在采基线」
	//	和「controller 卡住了」。而 CRD 类型里明明定义了 PhaseBaseline，
	//	却从来没有地方写过它，等于白定义。
	//
	// 代价是多一轮 Reconcile：写完就 requeue，下一轮才真正采样。
	// 这一轮只花几毫秒，换来的是状态机的每个阶段都可观测、
	// 而且中途崩溃重启后能从正确的阶段续跑。
	if rt.Status.Phase != resiliencev1alpha1.PhaseBaseline {
		rt.Status.Phase = resiliencev1alpha1.PhaseBaseline
		rt.Status.Message = "正在采集基线（无故障）"
		setCondition(rt, ConditionInjected, metav1.ConditionFalse,
			"NotInjected", "基线阶段，尚未注入故障", metav1.Now())
		if err := r.Status().Update(ctx, rt); err != nil {
			return ctrl.Result{}, err
		}
		r.event(rt, corev1.EventTypeNormal, "BaselineStarted", rt.Status.Message)
		return requeueNow()
	}

	pods, err := r.Clientset.CoreV1().Pods(rt.Spec.Target.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: rt.Spec.Target.Selector,
	})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("采集基线失败: %w", err)
	}
	if len(pods.Items) == 0 {
		return r.markInconclusive(ctx, rt, "没有匹配 selector 的 Pod")
	}

	// 采样。用可复用的 Sampler 而不是每次 NewSampler：
	// 复用同一个 Transport 才能保持长连接，测出的延迟不含 TCP 握手。
	// 每次新建会让每个样本都付一次三次握手的成本，在 netem 延迟下
	// 这个成本约为单程延迟的 2 倍，会严重污染数据。
	const baselineSamples = 20
	sampler := probe.NewSampler("", samplerTimeout)
	defer sampler.Close()

	// 20 个样本、间隔 50ms：让样本在时间上分散开，
	// 否则 20 次挤在几毫秒内，测的其实是同一个瞬间，
	// 分位数就失去了「分布」的意义。
	samples := sampler.Round(ctx, podURLs(pods.Items, rt.Spec),
		baselineSamples, 50*time.Millisecond)

	// 聚合
	snapshot := probe.Aggregate(samples)

	// 补充副本数：这不是 HTTP 采样能得到的，要从 Pod 列表里数。
	//
	// ReadyReplicas 的正确来源是 EndpointSlice 而不是 Pod.status.conditions，
	// 但基线阶段 Pod 列表已经拿到了，直接数 Running+Ready 足够。
	// （观测阶段如果发现 Pod 被摘流，才需要用 EndpointSlice 交叉验证）
	snapshot.ReadyReplicas = countReady(pods.Items)
	rt.Status.Baseline = snapshot

	// 验证结果能在假设下成立
	results, allPass := probe.EvaluateAll(rt.Spec.Hypothesis, snapshot)
	rt.Status.HypothesisResults = results

	if !allPass {
		return r.markFailed(ctx, rt,
			"基线不满足假设：服务本来就不达标，注入故障无意义。请先看 hypothesisResults")
	}

	// 推进状态
	rt.Status.Phase = resiliencev1alpha1.PhaseInjecting
	rt.Status.ObservedGeneration = rt.Generation

	if err := r.Status().Update(ctx, rt); err != nil {
		return ctrl.Result{}, err
	}
	// 显式要求进入下一阶段。
	//
	// 装了 GenerationChangedPredicate 之后，写 status 不会再触发
	// Reconcile（generation 没变），所以每次状态转移都必须自己 requeue。
	return requeueNow()
}
