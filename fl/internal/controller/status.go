package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 本文件收【所有写 status 的出口】。
//
// 为什么必须集中：Phase / Verdict / Conditions 是用户唯二能看到的东西
// （另一处是 Event）。这四个 mark* 各自对应一种【不同的结论】，
// 散在业务代码里时，最容易被复制粘贴成同一个 —— 而后果是误导用户：
//
//	markInvalid      → 实验没跑，YAML 写错了（改配置）
//	markInconclusive → 跑了但没数据（查可达性 / selector）
//	markFailed       → 服务没扛住（有价值的发现）
//	markInjectedFailed → 注入过但没法判定（先撤销，再判 Inconclusive）
//
// 另一个共同点：它们都【不 requeue】（直接进终态），
// 因此都必须自己释放 Sampler —— predicate 会拦掉这次 status 写入，
// 没有下一轮来顺手清理。

// markInjectedFailed 处理「故障【已经注入】，但实验无法继续」的情况。
//
// ★ 为什么不能直接 markFailed —— 这是本文件里最容易写错的一处。
//
//	markFailed 会撤销故障并进入 Phase=Failed。但在「注入成功之后
//	才发现契约不成立」的场景下，这么做会丢信息：
//
//	  · 注入已经真实生效了（tc 规则挂在网卡上 / Pod 已被删）
//	  · 实验却停在 Recovering 之前 —— 从没观测过一个样本
//	  · 结论被硬写成 Verdict=Failed（「你的服务不行」）
//
//	用户看到的是「实验失败」，而真相是「实验没跑起来，
//	故障也没撤」。两者需要的处置完全不同。
//
//	正确语义：进入 Recovering 走正常撤销流程，结论判 Inconclusive
//	（我不知道，因为一个样本都没采到）。stepRecover 会负责
//	撤销 tc 规则并给出 Verdict。
//
// 目前只有一个调用点：stepObserve 发现 StartedAt 缺失。
// 那种状态说明「注入完成但 status 回写丢了」，按本函数处理
// 比 markFailed 更符合事实。
func (r *ResilienceTestReconciler) markInjectedFailed(ctx context.Context,
	rt *resiliencev1alpha1.ResilienceTest, msg string) (ctrl.Result, error) {

	rt.Status.Phase = resiliencev1alpha1.PhaseRecovering
	rt.Status.Message = msg
	// BreachSince 清零：进入恢复后连击状态没有意义，
	// 留着会让 spec 变更重启时带着上一轮的残值。
	rt.Status.BreachSince = nil
	now := metav1.Now()
	setCondition(rt, ConditionInjected, metav1.ConditionTrue,
		"Recovering", "故障已注入，正在撤销", now)
	setCondition(rt, ConditionCompleted, metav1.ConditionFalse,
		"Recovering", msg, now)

	if err := r.Status().Update(ctx, rt); err != nil {
		return ctrl.Result{}, err
	}
	r.event(rt, corev1.EventTypeWarning, "Recovering", msg)
	// 必须 requeue：否则对象会停在 Recovering，
	// 而 predicate 拦掉了 status 写入事件，没有人再推进它。
	return requeueNow()
}

// markFailed 把对象标记为失败并写 Event。
//
// ⚠️ 这里会【尽力撤销故障】，这不只是洁癖，是一处真实的泄漏：
//
//	markFailed 是直接跳终态的，不经过 Recovering，因此也不经过
//	stepRecover。如果调用它的时候故障已经注入出去了
//	（比如 stepInject 里部分 Pod 成功、部分失败，
//	 或者 stepObserve 探测到配置错误），
//	tc 规则就会永久留在网卡上 —— 而 finalizer 只在「删除 CR」
//	时才会介入，用户不删对象就永远没人清理。
//
//	后果很隐蔽：下一次实验的基线是在「上一次的 tc 规则还在」的
//	前提下测的，基线本身就偏慢，整个实验结论失真，
//	而且没有任何错误提示。
//
// 所以这里 best-effort 清一次。失败也只记日志不阻塞终态——
// 「标记失败」这件事比「清理干净」更紧急，卡在非终态会让
// 用户看不到任何结论。清理失败的信息写进 Message，
// 让用户知道需要手工 kubectl exec 进去 tc qdisc del。
func (r *ResilienceTestReconciler) markFailed(ctx context.Context, rt *resiliencev1alpha1.ResilienceTest, msg string) (ctrl.Result, error) {
	// 先尽力撤销故障，再做任何状态变更。
	//
	// ★ 这里【不再】用 `if len(rt.Status.InjectedPods) > 0` 看守。
	//
	//	那个守卫与 doRecover 自己的契约直接矛盾：doRecover 的注释
	//	（见下方「【一】必须无条件按 selector 清理」）明确写了
	//	「InjectedPods 为空也可能有残留规则」，因为它要覆盖
	//	「注入成功 → 进程崩 → status 没写进去」这个崩溃窗口。
	//	而 markFailed 恰恰是最可能落在这个窗口里的路径：
	//	stepInject 里部分成功、随后进程崩溃，状态机重启后
	//	InjectedPods 是空的，markFailed 就不会清理，
	//	于是 tc 规则一直挂在网卡上，直到用户想起来删这个 CR。
	//
	//	doRecover 本身是幂等的（没 netchaos 容器的 Pod 直接跳过，
	//	代价只是一次 List），所以无条件调用没有额外代价，
	//	却能真正覆盖崩溃窗口。回归测试：
	//	TestMarkFailedCleansUpWhenStatusLost。
	//
	//	顺带把 podkill 也带上：它对 doRecover 是空操作（Pod 已删、
	//	无外部残留），所以不需要按故障类型分支。
	if err := r.doRecover(ctx, rt); err != nil {
		log.FromContext(ctx).Error(err, "标记失败时撤销故障失败，tc 规则可能残留",
			"injectedPods", rt.Status.InjectedPods)
		msg = fmt.Sprintf("%s（另外：撤销故障失败，tc 规则可能仍残留在 %v 上：%v）",
			msg, rt.Status.InjectedPods, err)
	}

	rt.Status.Phase = resiliencev1alpha1.PhaseFailed
	rt.Status.Verdict = resiliencev1alpha1.VerdictFailed
	rt.Status.Message = msg
	now := metav1.Now()
	rt.Status.CompletedAt = &now
	setCondition(rt, ConditionCompleted, metav1.ConditionTrue,
		string(resiliencev1alpha1.VerdictFailed), msg, now)
	// 过程已结束，故障按定义不再处于「生效」状态。
	setCondition(rt, ConditionInjected, metav1.ConditionFalse,
		"Recovered", "实验结束，故障已撤销（或从未注入）", now)

	if err := r.Status().Update(ctx, rt); err != nil {
		// 对象可能在处理期间被删了，这不是错误
		if apierrors.IsNotFound(err) {
			r.Samplers.release(client.ObjectKeyFromObject(rt))
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// 主动释放 Sampler，不依赖「下一轮会走到终态分支」。
	//
	// 精确一点说（之前这里写成「终态分支根本不会被走到」，是错的）：
	//
	//	装了 GenerationChangedPredicate 之后，这次 status 写入不改变
	//	generation，事件在 pkg/internal/source.EventHandler.OnUpdate
	//	里就被 predicate 拦掉了 —— 连 queue.Add 都执行不到。
	//
	//	所以【本次运行期间】不会再为这个对象调 Reconcile，
	//	终态分支也就不会在本进程内执行。它并非死代码：
	//	controller 重启后 informer 会为所有已存在对象补发 Add 事件，
	//	而 GenerationChangedPredicate 没有覆写 Create（默认放行），
	//	那时终态分支就会被走到。
	//
	//	但「重启时才清理」等于放任泄漏整个进程生命周期，
	//	每次实验泄漏一个 Transport（若干 fd + 空闲 TCP）。
	//	所以这里必须主动释放一次。
	r.Samplers.release(client.ObjectKeyFromObject(rt))

	r.event(rt, corev1.EventTypeWarning, "Failed", msg)
	return ctrl.Result{}, nil
}

// markInvalid 把「CR 写错了、实验没开始」的情况标记为终态。
//
// 与 markFailed 的区别只在 Verdict：
//
//	Failed  = 实验跑完了，结论是「服务没扛住」
//	Invalid = 实验一行都没执行，问题是「YAML 写错了」
//
// 为什么不复用 markFailed：那样用户看到「服务未扛住本次故障」，
// 会去排查服务，而真正该做的是改一行表达式。
//
// 与 markInconclusive 的区别：Inconclusive 是「跑了但没数据」，
// Invalid 是「压根没跑」。三者的处置方式完全不同：
//
//	Invalid      → 改 YAML，然后 apply（generation 变化会触发重跑）
//	Inconclusive → 检查目标服务是否可达、selector 是否正确
//	Failed       → 服务确实不够韧性，这是有价值的发现
func (r *ResilienceTestReconciler) markInvalid(ctx context.Context,
	rt *resiliencev1alpha1.ResilienceTest, msg string) (ctrl.Result, error) {

	rt.Status.Phase = resiliencev1alpha1.PhaseFailed
	rt.Status.Verdict = resiliencev1alpha1.VerdictInvalid
	rt.Status.Message = msg
	now := metav1.Now()
	rt.Status.CompletedAt = &now
	setCondition(rt, ConditionCompleted, metav1.ConditionTrue,
		string(resiliencev1alpha1.VerdictInvalid), msg, now)
	// 配置错误时一定没有注入过故障，但 ConditionInjected 仍要写，
	// 否则外部工具看到的是「未知状态」而不是「确定没注入」。
	setCondition(rt, ConditionInjected, metav1.ConditionFalse,
		"NotInjected", "配置非法，实验未开始", now)

	if err := r.Status().Update(ctx, rt); err != nil {
		if apierrors.IsNotFound(err) {
			r.Samplers.release(client.ObjectKeyFromObject(rt))
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	r.Samplers.release(client.ObjectKeyFromObject(rt))

	// 用 Warning：这是用户必须处理的配置错误，不是正常结果。
	r.event(rt, corev1.EventTypeWarning, "Invalid", msg)
	return ctrl.Result{}, nil
}

// markInconclusive 把对象标记为无法判定并写 Event。
//
// ⚠️ 注意 Phase 设的是 PhaseFailed，而不是停在 PhaseBaseline。
//
//	这是个容易犯的错：觉得「无法判定」好像还没失败，就把 Phase
//	留在原阶段。但 Phase 是【过程状态】，必须进入终态，
//	否则 Reconcile 会一直认为实验还在进行，每轮都重新采样，
//	永远结束不了。
//
//	正确语义：Phase=Failed（过程结束了）+ Verdict=Inconclusive（结论不明）。
//	这正是把 Phase 和 Verdict 分开的价值。
func (r *ResilienceTestReconciler) markInconclusive(ctx context.Context, rt *resiliencev1alpha1.ResilienceTest, msg string) (ctrl.Result, error) {
	rt.Status.Phase = resiliencev1alpha1.PhaseFailed
	rt.Status.Verdict = resiliencev1alpha1.VerdictInconclusive
	rt.Status.Message = msg
	now := metav1.Now()
	rt.Status.CompletedAt = &now
	setCondition(rt, ConditionCompleted, metav1.ConditionTrue,
		string(resiliencev1alpha1.VerdictInconclusive), msg, now)
	setCondition(rt, ConditionInjected, metav1.ConditionFalse,
		"Recovered", "实验结束，故障未注入或已撤销", now)

	if err := r.Status().Update(ctx, rt); err != nil {
		// 对象可能在处理期间被删了，这不是错误
		if apierrors.IsNotFound(err) {
			r.Samplers.release(client.ObjectKeyFromObject(rt))
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// 同 markFailed：本次运行期间不会再走到终态分支（predicate 拦掉了
	// status 变更事件），所以必须在这里释放一次。
	r.Samplers.release(client.ObjectKeyFromObject(rt))

	r.event(rt, corev1.EventTypeWarning, "Inconclusive", msg)
	return ctrl.Result{}, nil
}

// setCondition 是 apimeta.SetStatusCondition 的薄包装，统一 ObservedGeneration。
//
// 为什么不直接在业务代码里调 apimeta：那样每个调用点都要重复
// 「填 Type / Status / Reason / Message / ObservedGeneration / LastTransitionTime」
// 六七个参数，漏一个（尤其是 ObservedGeneration）不会有编译错误，
// 但会让条件看起来「永远属于当前版本」。
func setCondition(rt *resiliencev1alpha1.ResilienceTest, condType string,
	status metav1.ConditionStatus, reason, msg string, now metav1.Time) {

	apimeta.SetStatusCondition(&rt.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: rt.Generation,
		LastTransitionTime: now,
	})
}

// event 是写 Event 的安全包装（Recorder 可能为 nil，比如测试时）。
func (r *ResilienceTestReconciler) event(rt *resiliencev1alpha1.ResilienceTest, eventType, reason, msg string) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Event(rt, eventType, reason, msg)
}

// isTerminal 判断阶段是否是终态。
func isTerminal(p resiliencev1alpha1.Phase) bool {
	return p == resiliencev1alpha1.PhaseSucceeded || p == resiliencev1alpha1.PhaseFailed
}
