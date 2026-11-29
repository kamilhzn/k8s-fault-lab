package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 本文件只有一件事：结束一场实验 —— 撤销副作用，然后给出结论。
//
// ★ 三件事必须区分开，混在一起是本项目历史上最大的坑：
//
//	撤销动作       doRecover       只撤副作用，不做任何状态判断
//	状态机收尾     stepRecover     先撤再收尾；未知类型不许收尾
//	结论推导       finalVerdict    只由「数据量 + 假设结果」决定
//
// 历史教训：曾经在这里直接 return ctrl.Result{}, nil，
// 于是对象永久停在 Phase=Recovering、Verdict=Pending —— 而且不报错。
// 回归测试：TestStepRecoverMustEnqueueOrFinish / TestStepRecoverMustReachTerminalState。

// stepRecover 撤销故障并给出最终判定。
//
// 职责有两件，缺一不可：
//
//	① 撤销外部副作用（tc 规则）
//	② 结束状态机：写 Phase / Verdict / CompletedAt，然后【不再】requeue
//
// ★ 第 ② 件是本函数最容易漏的部分，而且漏了不会报错。
//
// 我之前写的版本是「调完 doRecover 就 return ctrl.Result{}, nil」，
// 结果对象会永久停在 Phase=Recovering、Verdict=Pending。
// 原因是加了 reconcileFilter 之后，只写 status 的 Update
// 【不再触发 Reconcile】，而这里又没 requeue —— 状态机就停住了。
//
// 之所以危险：kubectl get rt 看到的是「实验还在恢复中」，
// 而 tc 规则其实已经撤干净了。既没 Failed 也没 Succeeded，
// 没人会认为这是 bug，只会觉得「好像卡住了」。
//
// 关于 Verdict 的语义（Phase/Verdict 分离的价值所在）：
//
//	全通过      → Phase=Succeeded + Verdict=Passed
//	有假设不通过 → Phase=Succeeded + Verdict=Failed
//	             ↑ 仍然是 Succeeded！实验本身跑完了，
//	               结论是「你的假设不成立」——这是有价值的成功
//	没有结果    → Phase=Succeeded + Verdict=Inconclusive
//	             （比如观测期太短，一个样本都没采到）
//
// 只有「撤销动作失败」才是真正的 Phase=Failed ——
// 那是执行出错，不是结论。
func (r *ResilienceTestReconciler) stepRecover(ctx context.Context, rt *resiliencev1alpha1.ResilienceTest) (ctrl.Result, error) {
	// 未知故障类型不能进 finishExperiment：doRecover 对它是空操作，
	// 于是实验会被判成「正常完成」，而实际上什么都没撤。
	// 这类错误必须在进入收尾之前拦住。
	if err := validateFaultType(rt.Spec.Fault.Type); err != nil {
		return r.markFailed(ctx, rt, err.Error())
	}

	// 撤销动作本身按故障类型分派，全部收在 doRecover 里。
	//
	// 这里曾经写着一个 switch（netem 调 doRecover、podkill 空分支、
	// default 报错）。那个 switch 是多余的：
	//
	//	· 「哪些类型需要撤销」本来就是清理逻辑的一部分；
	//	· 它的 default 分支与 stepInject 的重复，改支持列表要改两处；
	//	· 而且它按 rt.Spec.Fault.Type 分派 —— 如果用户在实验进行中
	//	  把 type 从 netem 改成 podkill，这里会跳过 netem 的清理，
	//	  而网卡上的规则是按【旧】spec 注入的。
	//
	// 现在 doRecover 无条件按 selector 清理（内部只对 podkill 短路，
	// 因为那是唯一真正「无外部残留」的类型），判断集中在一处。
	if err := r.doRecover(ctx, rt); err != nil {
		return ctrl.Result{}, fmt.Errorf("撤销故障失败（将重试）: %w", err)
	}

	return r.finishExperiment(ctx, rt)
}

// finishExperiment 写终态并给出 Verdict。
//
// 抽出来是因为 netem 和 podkill 两条路径的收尾完全一样，
// 复制两遍必然有一天只改了一处。
func (r *ResilienceTestReconciler) finishExperiment(ctx context.Context,
	rt *resiliencev1alpha1.ResilienceTest) (ctrl.Result, error) {

	rt.Status.Phase = resiliencev1alpha1.PhaseSucceeded
	rt.Status.Verdict = finalVerdict(rt.Status.DuringFault, rt.Status.HypothesisResults)
	rt.Status.Message = verdictMessage(rt.Status.Verdict, rt.Status.HypothesisResults)
	rt.Status.InjectedPods = nil // 已撤销，不再需要清理线索

	now := metav1.Now()
	rt.Status.CompletedAt = &now
	setCondition(rt, ConditionCompleted, metav1.ConditionTrue,
		string(rt.Status.Verdict), rt.Status.Message, now)
	setCondition(rt, ConditionInjected, metav1.ConditionFalse,
		"Recovered", "故障已撤销", now)

	if err := r.Status().Update(ctx, rt); err != nil {
		if apierrors.IsNotFound(err) {
			r.Samplers.release(client.ObjectKeyFromObject(rt))
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// 终态之后没有下一轮了，主动释放连接池。
	r.Samplers.release(client.ObjectKeyFromObject(rt))

	eventType := corev1.EventTypeNormal
	if rt.Status.Verdict == resiliencev1alpha1.VerdictFailed {
		// 假设不成立仍算「实验成功」，用 Warning 只为在 kubectl describe
		// 里更显眼——这正是用户最该看的一条结论。
		eventType = corev1.EventTypeWarning
	}
	r.event(rt, eventType, "Completed", rt.Status.Message)

	// 不需要 requeue：已经到终态，任何 requeue 都会让
	// 一个已完成的实验反复占用 worker。
	// 这里必须返回零值 Result —— 而【不是】requeueNow()。
	//
	// 注意区别：前面的 step 都要 requeueNow() 是因为
	// 状态机还要往前走；终态就是终点。
	return ctrl.Result{}, nil
}

// finalVerdict 由「观测期数据量 + 假设结果」共同推导判定。
//
// ★ 为什么不能只看 HypothesisResults —— 这是 sampleRound 返回
// 零值快照后必须补上的一道防线：
//
//	Pod 全部消失时，snapshot 是零值：LatencyP99=0、ErrorRate=0。
//	而 `latencyP99 < 600` 在 P99=0 时【成立】，
//	`errorRate < 0.01` 在 ErrorRate=0 时也【成立】。
//	于是所有假设都"通过"了 —— 对着一个根本不存在的服务
//	判定「它扛住了故障」。
//
//	这是本函数存在的最强理由：结论正确性不能依赖
//	「用户恰好写了 readyReplicas 这类能暴露问题的假设」。
//
// 所以先看数据够不够，再看假设过不过：
//
//	观测期一个样本都没采到 → Inconclusive（我不知道）
//	有样本且全通过         → Passed
//	有样本且有失败         → Failed
//
// Inconclusive 单列，绝不并入 Failed：前者是「没数据」，
// 后者是「确定不行」。混在一起会让用户去排查一个
// 可能根本不存在的问题。
func finalVerdict(during *resiliencev1alpha1.MetricsSnapshot,
	results []resiliencev1alpha1.HypothesisResult) resiliencev1alpha1.Verdict {

	// 数据不足优先判定。SampleCount==0 或 nil 都表示没采到东西。
	if during == nil || during.SampleCount == 0 {
		return resiliencev1alpha1.VerdictInconclusive
	}

	if len(results) == 0 {
		return resiliencev1alpha1.VerdictInconclusive
	}
	for _, r := range results {
		if !r.Passed {
			return resiliencev1alpha1.VerdictFailed
		}
	}
	return resiliencev1alpha1.VerdictPassed
}

// verdictMessage 生成人能直接读懂的结论。
func verdictMessage(v resiliencev1alpha1.Verdict,
	results []resiliencev1alpha1.HypothesisResult) string {

	switch v {
	case resiliencev1alpha1.VerdictPassed:
		return fmt.Sprintf("实验完成：%d 条假设全部成立，服务扛住了本次故障", len(results))
	case resiliencev1alpha1.VerdictFailed:
		var failed []string
		for _, r := range results {
			if !r.Passed {
				failed = append(failed, r.Name)
			}
		}
		return fmt.Sprintf("实验完成：%d/%d 条假设被打破（%v），服务未扛住本次故障",
			len(failed), len(results), failed)
	case resiliencev1alpha1.VerdictInvalid:
		// 理论上走不到（Invalid 由 markInvalid 直接写 Message），
		// 但保留分支以免将来被别处误用时报出误导性文案。
		return "实验未开始：CR 配置有误，请检查 hypothesis 表达式与 fault 配置"
	default:
		return "实验完成但无法判定：观测期没有采集到有效数据"
	}
}
