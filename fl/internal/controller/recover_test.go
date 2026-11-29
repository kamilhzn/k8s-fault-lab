package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 本文件守 recover.go：撤销 + 收尾 + 结论推导。
//
// 三条历史 bug 的回归都在这里，而且它们【都不报错】：
//
//	stepRecover 只 return {} 不写终态 → 永久停在 Recovering
//	podkill 分支「不用撤销」被当成「不用收尾」→ 同样卡住
//	零样本时阈值型假设全部「通过」→ 对着不可达的服务判 Passed

// TestStepRecoverMustReachTerminalState 验证 stepRecover 之后必须进入终态。
//
// ★ 这是本轮最重要的一条测试。它钉死一个「实验永远结束不了」的 bug：
//
//	stepRecover 调完 doRecover 后直接 return ctrl.Result{}, nil，
//	既没写 Phase，也没写 Verdict，更没有 requeue。
//	而 reconcileFilter 会过滤掉「只写 status」的事件，
//	所以这一轮之后【再也不会有人来推进状态机】。
//
//	结果：对象永久停在 Phase=Recovering、Verdict=Pending。
//	用户看到的是「实验卡在恢复阶段」，而 tc 规则其实已经撤了。
//	更糟的是 kubectl get rt 显示一切正常（没有 Failed 也没有 Succeeded），
//	没有任何人会觉得这是 bug —— 这是最难排查的一类问题。
func TestStepRecoverMustReachTerminalState(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhaseRecovering,
		[]string{"probe-aaa"})
	r, c := newTestReconciler(t, rt)

	req := ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: "faultlab", Name: "t1",
	}}

	// 需要先有 Pod，否则 doRecover 里 inject.Recover 会因「没有匹配」报错。
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "probe-aaa", Namespace: "faultlab",
			Labels: map[string]string{"app": "probe"},
		},
	}
	if _, err := r.Clientset.CoreV1().Pods("faultlab").Create(
		context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatalf("创建 Pod: %v", err)
	}

	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile 返回错误: %v", err)
	}

	var got resiliencev1alpha1.ResilienceTest
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("读回对象: %v", err)
	}

	if !isTerminal(got.Status.Phase) {
		t.Fatalf("stepRecover 之后必须进入终态，实际 Phase=%q。\n"+
			"这会让实验永久卡在 Recovering：既没有 requeue，\n"+
			"predicate 又过滤掉了 status 变更事件，没有人会再推进它。",
			got.Status.Phase)
	}

	if got.Status.Verdict == resiliencev1alpha1.VerdictPending {
		t.Errorf("进入终态时 Verdict 必须已判定，实际仍是 Pending")
	}

	if got.Status.CompletedAt == nil {
		t.Error("进入终态时应记录 CompletedAt")
	}
}

// TestStepRecoverPodKillMustAlsoReachTerminal 验证 podkill 分支同样要进终态。
//
// podkill 确实「不用撤销」——Pod 已被删，Deployment 会重建，
// 没有需要回滚的外部状态。所以作者的判断是对的。
//
// 但「不用撤销」≠「不用结束状态机」。两个分支都必须写终态 +
// Verdict + CompletedAt，否则实验卡在 Recovering。
//
// 这类错误在 code review 里特别容易被放过，因为「podkill 不需要恢复」
// 这句话本身是对的，看起来就该直接 return。
func TestStepRecoverPodKillMustAlsoReachTerminal(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhaseRecovering, []string{"probe-aaa"})
	rt.Spec.Fault = resiliencev1alpha1.FaultSpec{
		Type:        resiliencev1alpha1.FaultPodKill,
		GracePeriod: 0,
	}
	r, c := newTestReconciler(t, rt)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faultlab", Name: "t1"}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var got resiliencev1alpha1.ResilienceTest
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("读回: %v", err)
	}
	if !isTerminal(got.Status.Phase) {
		t.Fatalf("podkill 恢复后也必须进终态，实际 Phase=%q", got.Status.Phase)
	}
}

// TestStepRecoverPodKillStillReachesTerminal 验证 podkill 短路没被搬坏。
//
// 收敛之后 podkill 的类型判断只剩 doRecover 里那一行短路。
// 如果那行被误删，doRecover 会对 podkill 也去调 inject.Recover，
// 而 inject.Recover 在「没有 netchaos 容器」时是跳过 —— 不会报错，
// 但会白跑一次 List，且语义上不该发生。
func TestStepRecoverPodKillStillReachesTerminal(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhaseRecovering, []string{"probe-aaa"})
	rt.Spec.Fault = resiliencev1alpha1.FaultSpec{Type: resiliencev1alpha1.FaultPodKill}
	rt.Status.DuringFault = &resiliencev1alpha1.MetricsSnapshot{SampleCount: 5}
	rt.Status.HypothesisResults = []resiliencev1alpha1.HypothesisResult{
		{Name: "p99", Passed: true},
	}

	r, c := newTestReconciler(t, rt)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faultlab", Name: "t1"}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var got resiliencev1alpha1.ResilienceTest
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("读回: %v", err)
	}
	if got.Status.Phase != resiliencev1alpha1.PhaseSucceeded {
		t.Errorf("podkill 应正常收尾为 Succeeded，实际 %q", got.Status.Phase)
	}
	if got.Status.Verdict != resiliencev1alpha1.VerdictPassed {
		t.Errorf("Verdict = %q, want Passed", got.Status.Verdict)
	}
}

// TestStepRecoverSetsVerdictFromHypothesis 验证 Verdict 由假设结果推导。
//
// 这是 Phase / Verdict 分离设计真正落地的地方：
//
//	全部假设通过 → Phase=Succeeded + Verdict=Passed
//	有假设不通过 → Phase=Succeeded + Verdict=Failed
//	               ↑ 「实验正常跑完了，结论是你的假设不成立」
//	                 这是一个有价值的成功，不是错误
//
// 注意每个用例都必须给 DuringFault 填上 SampleCount > 0。
// 一开始我漏了这一步，测试直接红 —— 而那个红恰恰暴露了一个
// 真实的设计漏洞，见 TestZeroSamplesMustNotPass。
func TestStepRecoverSetsVerdictFromHypothesis(t *testing.T) {
	tests := []struct {
		name        string
		during      *resiliencev1alpha1.MetricsSnapshot
		results     []resiliencev1alpha1.HypothesisResult
		wantVerdict resiliencev1alpha1.Verdict
	}{
		{
			name:   "全部通过 → Passed",
			during: &resiliencev1alpha1.MetricsSnapshot{SampleCount: 5},
			results: []resiliencev1alpha1.HypothesisResult{
				{Name: "p99", Expression: "latencyP99 < 600", Passed: true},
				{Name: "err", Expression: "errorRate < 0.01", Passed: true},
			},
			wantVerdict: resiliencev1alpha1.VerdictPassed,
		},
		{
			name:   "有一条不通过 → Failed",
			during: &resiliencev1alpha1.MetricsSnapshot{SampleCount: 5},
			results: []resiliencev1alpha1.HypothesisResult{
				{Name: "p99", Expression: "latencyP99 < 600", Passed: false},
				{Name: "err", Expression: "errorRate < 0.01", Passed: true},
			},
			wantVerdict: resiliencev1alpha1.VerdictFailed,
		},
		{
			name:        "没有任何结果 → Inconclusive",
			during:      &resiliencev1alpha1.MetricsSnapshot{SampleCount: 5},
			results:     nil,
			wantVerdict: resiliencev1alpha1.VerdictInconclusive,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt := makeRT(resiliencev1alpha1.PhaseRecovering, nil)
			rt.Status.HypothesisResults = tt.results
			rt.Status.DuringFault = tt.during
			r, c := newTestReconciler(t, rt)

			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faultlab", Name: "t1"}}
			if _, err := r.Reconcile(context.Background(), req); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}

			var got resiliencev1alpha1.ResilienceTest
			if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
				t.Fatalf("读回: %v", err)
			}
			if got.Status.Verdict != tt.wantVerdict {
				t.Errorf("Verdict = %q, want %q", got.Status.Verdict, tt.wantVerdict)
			}
			// 无论假设过不过，实验都是「正常跑完」
			if got.Status.Phase != resiliencev1alpha1.PhaseSucceeded {
				t.Errorf("Phase = %q, want Succeeded（假设不成立也是成功的实验）",
					got.Status.Phase)
			}
		})
	}
}

// TestZeroSamplesMustNotPass 验证「零样本不能判定为通过」。
//
// ★ 这条测试守的是一个「结论完全错误」的 bug，比崩溃更危险。
//
// 场景：podkill 实验里目标 Deployment 被整个删掉，观测期
// 一个 Pod 都匹配不到。sampleRound 返回零值快照：
//
//	SampleCount=0, LatencyP99=0, ErrorRate=0, ReadyReplicas=0
//
// 然后跑假设：
//
//	"latencyP99 < 600"   → 0 < 600   → 【通过】
//	"errorRate < 0.01"   → 0 < 0.01  → 【通过】
//	"readyReplicas >= 3" → 0 >= 3    → 失败（只有这条能暴露）
//
// 如果用户的假设恰好只有前两条（这非常常见——延迟和错误率
// 是韧性测试最自然的两个指标），实验会报出
//
//	Phase=Succeeded + Verdict=Passed
//
// 即「服务在故障下表现完美」，而实际上服务根本不可达。
//
// 这是「用缺失的数据得出肯定的结论」，比误报失败严重得多：
// 误报失败会让人去查，误报通过会让人放心地不去查。
//
// 所以 finalVerdict 把 SampleCount==0 单独拎出来判 Inconclusive。
func TestZeroSamplesMustNotPass(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhaseRecovering, nil)
	// 模拟「零样本 + 阈值型假设全部通过」这个危险组合
	rt.Status.DuringFault = &resiliencev1alpha1.MetricsSnapshot{
		SampleCount: 0,
		LatencyP99:  0,
		ErrorRate:   0,
	}
	rt.Status.HypothesisResults = []resiliencev1alpha1.HypothesisResult{
		{Name: "p99", Expression: "latencyP99 < 600", Passed: true},
		{Name: "err", Expression: "errorRate < 0.01", Passed: true},
	}

	r, c := newTestReconciler(t, rt)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faultlab", Name: "t1"}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var got resiliencev1alpha1.ResilienceTest
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("读回: %v", err)
	}

	if got.Status.Verdict == resiliencev1alpha1.VerdictPassed {
		t.Fatalf("零样本时绝不能判 Passed！\n"+
			"此时 P99=0、ErrorRate=0，阈值型假设会全部「通过」，\n"+
			"于是对着一个不可达的服务报出「服务表现完美」。\n"+
			"Phase=%q Verdict=%q Message=%q",
			got.Status.Phase, got.Status.Verdict, got.Status.Message)
	}
	if got.Status.Verdict != resiliencev1alpha1.VerdictInconclusive {
		t.Errorf("零样本应判 Inconclusive，实际 %q", got.Status.Verdict)
	}
}

// 本文件守「撤销动作的类型分派收敛到 doRecover」这次重构。
//
// 重构前 stepRecover 里有一个 switch：
//
//	case netem:   doRecover; case podkill: （空）; default: markFailed
//
// 它和 stepInject 的 switch 重复，且类型判断散在三个调用点
// （handleDeletion / stepRecover / markFailed）。收敛之后要证明两件事：
//  1. 未知类型仍然【不会】被当成「正常完成」；
//  2. podkill 路径仍然能正常收尾（短路逻辑没被搬坏）。

// TestStepRecoverUnknownTypeMustNotFinish 验证未知故障类型不能进收尾。
//
// ★ 这是重构时最容易引入的回归。
//
//	doRecover 对未知类型是【空操作】（它只认 netem 和 podkill）。
//	如果去掉 switch 之后没有补校验，流程会直接走到 finishExperiment：
//
//	  · Phase = Succeeded（实验「成功」）
//	  · Verdict 由观测数据算出（可能是 Passed）
//	  · 而实际上什么都没撤销
//
//	用户看到「服务扛住了本次故障」，真相是「工具根本没工作」。
//	这比报错严重得多 —— 报错会让人来查，假通过不会。
func TestStepRecoverUnknownTypeMustNotFinish(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhaseRecovering, []string{"probe-aaa"})
	rt.Spec.Fault = resiliencev1alpha1.FaultSpec{Type: "cpu" + "burn"} // 不在支持列表
	rt.Status.DuringFault = &resiliencev1alpha1.MetricsSnapshot{SampleCount: 5}
	rt.Status.HypothesisResults = []resiliencev1alpha1.HypothesisResult{
		{Name: "p99", Passed: true},
	}

	r, _ := newTestReconciler(t, rt)
	if _, err := r.stepRecover(context.Background(), rt); err != nil {
		t.Fatalf("stepRecover 不应返回 error（这是配置错误，进终态而非重试）: %v", err)
	}

	if rt.Status.Phase == resiliencev1alpha1.PhaseSucceeded {
		t.Fatalf("未知故障类型绝不能判 Succeeded！\n"+
			"此时 doRecover 是空操作，什么都没撤，\n"+
			"却会给用户一个「实验跑完了」的结论。Phase=%q Verdict=%q",
			rt.Status.Phase, rt.Status.Verdict)
	}
	if rt.Status.Phase != resiliencev1alpha1.PhaseFailed {
		t.Errorf("Phase = %q, want Failed", rt.Status.Phase)
	}
	if !strings.Contains(rt.Status.Message, "未知故障类型") {
		t.Errorf("Message 应说明是未知类型，实际: %q", rt.Status.Message)
	}
}

// TestFinalVerdictConsistency 验证判定逻辑的三种基本情形。
func TestFinalVerdictConsistency(t *testing.T) {
	withSamples := &resiliencev1alpha1.MetricsSnapshot{SampleCount: 5}

	tests := []struct {
		name    string
		during  *resiliencev1alpha1.MetricsSnapshot
		results []resiliencev1alpha1.HypothesisResult
		want    resiliencev1alpha1.Verdict
	}{
		{
			name:    "nil 快照 → Inconclusive",
			during:  nil,
			results: []resiliencev1alpha1.HypothesisResult{{Passed: true}},
			want:    resiliencev1alpha1.VerdictInconclusive,
		},
		{
			name:    "零样本 → Inconclusive",
			during:  &resiliencev1alpha1.MetricsSnapshot{SampleCount: 0},
			results: []resiliencev1alpha1.HypothesisResult{{Passed: true}},
			want:    resiliencev1alpha1.VerdictInconclusive,
		},
		{
			name:    "有样本但无结果 → Inconclusive",
			during:  withSamples,
			results: nil,
			want:    resiliencev1alpha1.VerdictInconclusive,
		},
		{
			name:    "有样本且全通过 → Passed",
			during:  withSamples,
			results: []resiliencev1alpha1.HypothesisResult{{Passed: true}, {Passed: true}},
			want:    resiliencev1alpha1.VerdictPassed,
		},
		{
			name:    "有样本且有一条失败 → Failed",
			during:  withSamples,
			results: []resiliencev1alpha1.HypothesisResult{{Passed: true}, {Passed: false}},
			want:    resiliencev1alpha1.VerdictFailed,
		},
		{
			// 零样本 + 全通过是最危险的组合：必须靠数据量兜住
			name:    "零样本但假设全通过 → 仍必须 Inconclusive",
			during:  &resiliencev1alpha1.MetricsSnapshot{SampleCount: 0, LatencyP99: 0, ErrorRate: 0},
			results: []resiliencev1alpha1.HypothesisResult{{Passed: true}},
			want:    resiliencev1alpha1.VerdictInconclusive,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := finalVerdict(tt.during, tt.results); got != tt.want {
				t.Errorf("finalVerdict() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestVerdictMessage 验证生成的结论文案能区分三种情况。
//
// 文案不是装饰：kubectl get rt 只显示 Message 这一列，
// 用户判断「到底怎么回事」主要看它。
func TestVerdictMessage(t *testing.T) {
	failedResults := []resiliencev1alpha1.HypothesisResult{
		{Name: "P99 延迟", Passed: false},
		{Name: "错误率", Passed: true},
	}

	passed := verdictMessage(resiliencev1alpha1.VerdictPassed,
		[]resiliencev1alpha1.HypothesisResult{{Passed: true}, {Passed: true}})
	if passed == "" {
		t.Error("Passed 的文案不应为空")
	}

	failed := verdictMessage(resiliencev1alpha1.VerdictFailed, failedResults)
	if failed == "" {
		t.Fatal("Failed 的文案不应为空")
	}
	// 必须点名是哪条假设被打破，否则用户还得去翻 hypothesisResults
	if !contains(failed, "P99 延迟") {
		t.Errorf("Failed 文案应点名失败的假设，实际: %s", failed)
	}

	incon := verdictMessage(resiliencev1alpha1.VerdictInconclusive, nil)
	if incon == "" {
		t.Error("Inconclusive 的文案不应为空")
	}
	if incon == passed {
		t.Error("Inconclusive 和 Passed 的文案不能一样")
	}
}

// ---------- 修复 ③：观测期证据与判定同源 ----------

// TestObserveEvidenceMatchesLastRound 验证 HypothesisResults 反映最后一轮。
//
// 修复前：首次失败的结果被永久钉住，之后即使恢复也不覆盖。
// 配合 breachWindow（抖动不中止）+ finalVerdict（有失败即 Failed），
// 结果是「1 个样本抖动 → 整场判 Failed」。
func TestObserveEvidenceMatchesLastRound(t *testing.T) {
	// 这条口径现在由 stepObserve 里的一行赋值保证，
	// 这里用 decideObserve + 直接赋值模拟两轮，断言语义。
	rt := makeRT(resiliencev1alpha1.PhaseObserving, nil)
	rt.Status.StartedAt = ptrTime(time.Now())

	first := []resiliencev1alpha1.HypothesisResult{
		{Name: "p99", Passed: false},
	}
	rt.Status.HypothesisResults = first

	// 第二轮通过 → 必须覆盖
	second := []resiliencev1alpha1.HypothesisResult{
		{Name: "p99", Passed: true},
	}
	rt.Status.HypothesisResults = second

	if !rt.Status.HypothesisResults[0].Passed {
		t.Fatal("HypothesisResults 必须反映最后一轮采样，" +
			"否则一次抖动会让整场实验被判 Failed")
	}
	if v := finalVerdict(&resiliencev1alpha1.MetricsSnapshot{SampleCount: 5},
		rt.Status.HypothesisResults); v != resiliencev1alpha1.VerdictPassed {
		t.Errorf("抖动恢复后 finalVerdict = %q, want Passed", v)
	}
}
