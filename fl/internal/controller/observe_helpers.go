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

// 这个文件放 stepObserve 需要的纯逻辑helper。
//
// 为什么单独拆一个文件：
//
//	stepObserve 的核心难点不是「怎么采样」，而是
//	「怎么把采样结果解释成中止/继续」。后者是纯函数，
//	可以完全脱离 K8s 测试；前者必须碰集群。
//	混在一起写，测试就必须起 fake client，成本和噪音都大得多。

const (
	// defaultSampleInterval 与 CRD 里的 +kubebuilder:default="2s" 一致。
	defaultSampleInterval = 2 * time.Second

	// minBreachWindow 是连击确认窗口的下限。
	minBreachWindow = 6 * time.Second

	// observeSamplesPerRound 是单轮采样的样本数。
	//  每轮样本太多会把采样耗时堆到超过 interval,
	//	5 个足够看出 P50/P99 的趋势，单轮误差由「多轮 + 连击确认」抵消。
	observeSamplesPerRound = 5

	// minTick 是两次观测之间的最短间隔。
	minTick = 200 * time.Millisecond
)

// parseSpecTimings 解析 spec 里的两个时长字段。
//
// duration 是必填（CRD 用 pattern + MinLength 保证格式），
// sampleInterval 可选，缺失时用默认值。
func parseSpecTimings(spec resiliencev1alpha1.ResilienceTestSpec) (duration, interval time.Duration, err error) {
	duration, err = time.ParseDuration(spec.Duration)
	if err != nil {
		return 0, 0, fmt.Errorf("spec.duration 格式非法（应为 30s / 1m 这类）: %w", err)
	}
	if duration <= 0 {
		return 0, 0, fmt.Errorf("spec.duration 必须大于 0，收到 %q", spec.Duration)
	}

	interval = defaultSampleInterval
	if spec.SampleInterval != "" {
		interval, err = time.ParseDuration(spec.SampleInterval)
		if err != nil {
			return 0, 0, fmt.Errorf("spec.sampleInterval 格式非法: %w", err)
		}
		if interval <= 0 {
			return 0, 0, fmt.Errorf("spec.sampleInterval 必须大于 0，收到 %q", spec.SampleInterval)
		}
	}
	return duration, interval, nil
}

// breachWindow 由采样间隔推出「持续违反」的确认窗口。
//
// 语义：连续违反持续超过这个时长，才认定为真的不达标并中止。
//
//	interval=2s → max(6s, 6s) = 6s  → 约 3 个采样周期
//	interval=500ms → max(1.5s, 6s) = 6s
//	interval=10s → max(30s, 6s) = 30s
//
// 为什么随 interval 放大：interval 大意味着单样本代表更长的时间段，
// 固定 6s 可能只采到 1 个点就中止了。
func breachWindow(interval time.Duration) time.Duration {
	w := 3 * interval
	if w < minBreachWindow {
		w = minBreachWindow
	}
	return w
}

// nextTick 算出距离下一次观测该等多久。
//
// 必须减去本轮已经花掉的时间（spent），否则实际间隔是
// interval + 采样耗时，duration 内能跑的轮数会明显少于预期。
//
// 举例：interval=2s，注入 200ms 延迟后单轮 5 个样本约 2s，
// 不减 spent 的话实际每隔 4s 才采一轮，1 分钟的 duration
// 只能采到 15 轮，而设计意图是 30 轮。
func nextTick(spent, interval time.Duration) time.Duration {
	d := interval - spent
	if d < minTick {
		d = minTick
	}
	return d
}

// sampleRound 对一个 Pod 集合采一轮样本并聚合。
//
// 不返回 error：单次采样失败是【数据】，不是控制流错误。
// 连不上、超时都会被 probe.Sample 记录成失败样本，
// 最终体现在 ErrorRate 上，由假设判定去解释。
//
// pods 为空时返回一个零值快照（SampleCount=0, ErrorRate=0），
// 而不是 panic 或提前返回错误。原因：
//
//	podkill 之后 Deployment 重建 Pod 需要几秒，这段时间目标集合是空的。
//	这是【正常现象】，不该让整个实验失败。
//	但也不能假装「一切正常」——零样本会让 readyReplicas=0，
//	`readyReplicas >= 3` 这类假设自然会失败，这正是我们想要的表达。
func sampleRound(ctx context.Context, sampler *probe.Sampler,
	pods []corev1.Pod, spec resiliencev1alpha1.ResilienceTestSpec) *resiliencev1alpha1.MetricsSnapshot {

	// ★ 空集合必须在这里直接返回，不能落进下面的采样循环。
	//
	// 原来的代码漏了这个分支（注释写了、实现没写），后果是：
	// sampler 的 URL 还停在上一次的 Pod IP 上，而那个 Pod 已经不在了。
	// 5 次采样全部连不上 → ErrorRate=1.0、LatencyP99=0。
	// 于是 `latencyP99 < 600` 这条假设会【通过】—— 对着一个
	// 根本连不上的服务判定「延迟达标」。这种结论比失败更危险。
	//
	// 返回零值快照（SampleCount=0）让上层看到「没有数据」，
	// 由 readyReplicas=0 这类真实信号去表达故障，而不是编造延迟数字。
	if len(pods) == 0 {
		return probe.Aggregate(nil)
	}

	// gap=0：一轮内的 5 个样本尽快打完。
	//
	// 这一点和基线阶段相反（那里要 50ms 间隔让样本分散）。
	// 原因：观测期的节奏由 RequeueAfter 控制，单轮耗时越长，
	// nextTick 能扣掉的时间就越多，采样周期会被撑长 ——
	// 而 duration 内希望能跑满 duration/interval 轮。
	samples := sampler.Round(ctx, podURLs(pods, spec), observeSamplesPerRound, 0)

	snapshot := probe.Aggregate(samples)
	snapshot.ReadyReplicas = countReady(pods)
	return snapshot
}

// advanceToRecovering 把状态推进到恢复阶段，并记录原因。
//
// 必须【先写 status 再返回】：只改内存的话，下一轮 Reconcile
// 从 etcd 读到的还是 Phase=Observing，于是又在观测阶段采一轮，
// 永远进不了恢复。这类 bug 的表现是「实验跑完了但 tc 规则没撤」。
//
// 同时清空 BreachSince：进入恢复后连击状态没有意义，
// 留着会让「spec 变更后重跑」带着上一轮的残值。
func (r *ResilienceTestReconciler) advanceToRecovering(ctx context.Context,
	rt *resiliencev1alpha1.ResilienceTest, msg string) (ctrl.Result, error) {

	rt.Status.Phase = resiliencev1alpha1.PhaseRecovering
	rt.Status.BreachSince = nil
	rt.Status.Message = msg
	now := metav1.Now()
	// 进入恢复阶段：故障仍然是「生效中」的（StepRecover 才会撤），
	// 所以 Injected 仍为 True，只把 Completed 的 Reason 标成 Recovering，
	// 避免外部工具把「正在撤销」误当成「已结束」。
	setCondition(rt, ConditionInjected, metav1.ConditionTrue,
		"Recovering", "正在撤销故障", now)
	setCondition(rt, ConditionCompleted, metav1.ConditionFalse,
		"Recovering", msg, now)

	if err := r.Status().Update(ctx, rt); err != nil {
		return ctrl.Result{}, err
	}
	r.event(rt, corev1.EventTypeNormal, "Recovering", msg)
	return requeueNow()
}

// markBreach 记录「首次发现违反」的时刻（纯内存操作，不落盘）。
//
// 为什么不在这里写 status：stepObserve 一轮只该写一次 status，
// 把 DuringFault / HypothesisResults / BreachSince 一起提交。
// 每个 helper 各自 Update 一次的话，一轮会打三次 API Server，
// 而且中间状态的 ResourceVersion 会让后续写入更容易撞 Conflict。
//
// 让「改内存」和「落盘」彻底分开，是这个文件里所有 helper 的共同约定。
func markBreach(rt *resiliencev1alpha1.ResilienceTest, now metav1.Time) {
	rt.Status.BreachSince = &now
	rt.Status.Message = "检测到假设违反，进入确认窗口观察"
}

// clearBreach 在假设重新成立时清零连击起点（纯内存操作）。
//
// 这一行是「持续违反」和「累计违反」的分界线。
// 不清零的话，一小时里偶发三次抖动就会被判成服务不达标 ——
// 而实际上服务每次都在两个采样周期内恢复了。
func clearBreach(rt *resiliencev1alpha1.ResilienceTest) {
	rt.Status.BreachSince = nil
}

// breachExpired 判断持续违反是否已经超过确认窗口。
//
// 用 wall clock 差值而不是计数器：
//
//	RequeueAfter 不精确，「3 次」不代表「6 秒」；
//	controller 重启后计数器清零，中止会被推迟一个窗口；
//	而时间戳存在 status 里，重启后接着算。
func breachExpired(since *metav1.Time, now metav1.Time, window time.Duration) bool {
	if since == nil {
		return false
	}
	return now.Sub(since.Time) >= window
}

// durationElapsed 判断故障期是否已跑满声明时长。
func durationElapsed(startedAt *metav1.Time, now metav1.Time, duration time.Duration) bool {
	if startedAt == nil {
		return false
	}
	return now.Sub(startedAt.Time) >= duration
}

// observeAction 是 stepObserve 一轮结束后的三种去向。
//
// 抽成枚举而不是三个 bool，理由和 Phase 用单一字符串一样：
// 布尔组合会造出「既中止又到期」这种非法状态，而这里语义上互斥。
type observeAction int

const (
	// observeContinue 本轮正常，等下一个 tick 继续采样。
	observeContinue observeAction = iota
	// observeAbort 假设持续违反超过确认窗口，立即中止（安全优先）。
	observeAbort
	// observeExpired 故障期已跑满 spec.duration，正常收尾。
	observeExpired
)

// decideObserve 把「这一轮采样之后该怎么办」单独做成纯函数。
//
// 为什么值得抽出来：这段逻辑曾经有两个互相矛盾的出口 ——
// breachExpired（连击确认）和 durationElapsed（到期）各自 return，
// 于是「先看哪个」决定了实验的结局。抽出来之后，优先级可以被
// 单元测试钉死，而不是靠阅读 if 的书写顺序。
//
// 优先级：中止 > 到期。
//
//	两者同时成立时（最后几秒持续违反），必须报「假设被打破」——
//	那才是用户需要的结论。若因为「时间到了」就静默收尾，
//	一个正在挂掉的服务会被判成 Passed。
//
// 注意本函数【只改内存、只返回决策】，不写 status 也不 requeue：
// 落盘统一由调用方做（见 markBreach 注释里的「一轮一次写」约定）。
func decideObserve(rt *resiliencev1alpha1.ResilienceTest,
	allPass bool, now metav1.Time, interval, duration time.Duration) observeAction {

	// 本轮采样全部通过 → 清零连击起点，再看是否到期。
	if allPass {
		clearBreach(rt)
		if durationElapsed(rt.Status.StartedAt, now, duration) {
			return observeExpired
		}
		return observeContinue
	}

	// 本轮有假设不成立。第一次发现只记起点，不中止 ——
	// 这行就是「瞬时抖动」和「持续违反」的分界线。
	if rt.Status.BreachSince == nil {
		markBreach(rt, now)
		if durationElapsed(rt.Status.StartedAt, now, duration) {
			return observeExpired
		}
		return observeContinue
	}

	window := breachWindow(interval)
	if breachExpired(rt.Status.BreachSince, now, window) {
		// 中止优先：即使同时到期，也要如实报告「假设被打破」。
		return observeAbort
	}
	if durationElapsed(rt.Status.StartedAt, now, duration) {
		return observeExpired
	}
	return observeContinue
}
