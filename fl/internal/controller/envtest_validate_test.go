package controller

import (
	"context"
	"net/http"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// ────────────────────────────────────────────────────────────
// envtest · 配置校验（对标 validate.go）
// ────────────────────────────────────────────────────────────
//
// 场景 7：表达式写错必须判 Invalid，而不是 Failed。
//
// 为什么这条必须用 envtest：
//
//	fake client 完全不做 CRD 校验，所以「apply 阶段被拦住」这件事
//	在 fake client 下根本不存在。而真 API Server + 真实 CRD 下，
//	有一层我们写在 yaml 里的 CEL 规则会先出手。
//
//	也就是说这条用例同时验收两件事：
//	  1. CEL 兜底规则在真 API Server 上确实生效（CRD schema 合法且被加载）
//	  2. CEL 兜不住的那部分（表达式语法 / 变量名）由 controller 自己拦

// TestEnvtestEmptyExpressionRejectedByCRD 验证 CRD 的 CEL 规则拦住空表达式。
//
// 这条【只能在 envtest 里测】：它验证的不是 Go 代码，而是
// config/crd/resiliencetest.yaml 里那行
//
//	x-kubernetes-validations:
//	  - rule: "self.hypothesis.all(h, h.expression.trim().size() > 0)"
//
// 为什么值得单独测：手写 CRD 的 CEL 规则最容易「写了但不生效」——
// 拼错字段路径、写成 x-kubernetes-validations 以外的键、
// 或者 API Server 版本不支持，表现都是【静默失效】，没有任何报错。
//
// 注意这里期望的是 Create 【失败】，而不是「创建成功后被 controller 判 Invalid」。
// 两层防线各管一段：能静态查出来的在 apply 阶段挡掉，剩下的才交给 controller。
func TestEnvtestEmptyExpressionRejectedByCRD(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)

	cases := []struct {
		name       string
		expr       string
		mustReject bool
	}{
		{
			name:       "纯空格表达式",
			expr:       "   ",
			mustReject: true,
		},
		{
			// 空字符串会被 minLength: 1 拦住（这是 schema 层，不是 CEL）
			name:       "空字符串",
			expr:       "",
			mustReject: true,
		},
		{
			// 语法错误 CEL 查不出来（它无法调用我们的表达式编译器），
			// 必须放行到 controller，由 validateResilienceTest 判 Invalid。
			name:       "语法错误但非空（CEL 查不出，放行给 controller）",
			expr:       "p99 < 600",
			mustReject: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := newEnvRT(ns.Name, "cel-"+sanitize(tc.name), 8080,
				[]resiliencev1alpha1.HypothesisRule{
					{Name: "h", Expression: tc.expr},
				})

			err := envK8sClient.Create(ctx, rt)

			if tc.mustReject {
				if err == nil {
					// 清理掉，避免污染同 namespace 的其他子用例
					_ = envK8sClient.Delete(ctx, rt)
					t.Fatalf("表达式 %q 应在 apply 阶段被 CRD 拒绝，实际创建成功。\n"+
						"说明 config/crd 里的 CEL 规则没有生效 —— "+
						"要么字段路径写错，要么 API Server 不支持", tc.expr)
				}
				if !apierrors.IsInvalid(err) {
					t.Logf("拒绝原因（非 Invalid 类型，但已拒绝）: %v", err)
				}
			} else if err != nil {
				t.Fatalf("表达式 %q 不该在 CRD 阶段被拒（CEL 无法校验语法），\n"+
					"它应该放行到 controller 判 Invalid。实际错误: %v", tc.expr, err)
			} else {
				_ = envK8sClient.Delete(ctx, rt)
			}
		})
	}
}

// TestEnvtestBadExpressionVerdictInvalid 验证表达式写错时判 Verdict=Invalid。
//
// ★ 判据：Phase=Failed（过程结束）+ Verdict=Invalid（理由是 YAML 错）。
//
// 不能是 Failed：那等于告诉用户「你的服务不行」，
// 而真相是他少打了一个字母。用户会去查服务、查网络、查 Pod，
// 而真正该做的是改一行表达式。这类误诊成本极高，
// 因为错误结论看起来完全合理（延迟确实可能变高）。
//
// 也不能是 Inconclusive：那是「跑了但没数据」。
func TestEnvtestBadExpressionVerdictInvalid(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)

	// 服务和 Pod 都是正常的 —— 这样能证明「失败原因只可能是配置」
	_, port := newTestTarget(t, http.StatusOK)
	newFakeProbePod(t, ctx, ns.Name)

	rt := newEnvRT(ns.Name, "bad-expression", port,
		[]resiliencev1alpha1.HypothesisRule{
			{Name: "P99", Expression: "latencyP99 < 600"}, // 这条是对的
			{Name: "拼错的变量", Expression: "p99 < 600"},      // 变量名不存在
		})
	createEnvRT(t, ctx, rt)

	key := types.NamespacedName{Namespace: ns.Name, Name: rt.Name}

	// 注意 runToTerminal 会走到终态 —— Invalid 是终态，不需要额外快进
	got := runToTerminal(t, newEnvReconciler(t, &envRecoverStub{}), key)

	if got.Status.Verdict != resiliencev1alpha1.VerdictInvalid {
		t.Fatalf("Verdict = %q, want Invalid\n"+
			"表达式编译失败绝不能判 Failed —— 那等于告诉用户「你的服务不行」，\n"+
			"而实际问题是他的 YAML 写错了。Message=%q",
			got.Status.Verdict, got.Status.Message)
	}
	if got.Status.Phase != resiliencev1alpha1.PhaseFailed {
		t.Errorf("Phase = %q, want Failed（过程必须结束，不能停在 Baseline）",
			got.Status.Phase)
	}

	// ★ 一个请求都没发过 —— 这是「实验压根没跑」的硬证据
	if got.Status.Baseline != nil {
		t.Errorf("配置非法时不应采集基线，实际 Baseline.SampleCount=%d",
			got.Status.Baseline.SampleCount)
	}
	if got.Status.DuringFault != nil {
		t.Error("配置非法时不应进入观测阶段（DuringFault 应为空）")
	}
	if got.Status.StartedAt != nil {
		t.Error("配置非法时不应注入故障（StartedAt 应为空）")
	}

	// 错误信息必须点名具体哪一条 —— 否则用户要在 10 条假设里自己找
	if !containsStr(got.Status.Message, "拼错的变量") {
		t.Errorf("Message 应指出具体哪条假设有问题，实际: %q", got.Status.Message)
	}
	if got.Status.CompletedAt == nil {
		t.Error("终态必须记 CompletedAt")
	}
}

// TestEnvtestInvalidThenFixRetriggers 验证「改好 YAML 后能自动重跑」。
//
// 这是 Invalid 与 Failed 的另一个实际差别：
// 用户修好表达式后 apply，generation 递增，必须能自动重跑 ——
// 否则「报错了但不告诉你改完就好」，等于死路一条。
//
// ★ 这条只有在真 API Server 上才成立：fake client 下 generation
// 恒为 0，spec 改了也不递增，那个「重置」分支永远进不去。
func TestEnvtestInvalidThenFixRetriggers(t *testing.T) {
	requireEnvtest(t)
	ctx := context.Background()

	ns := newNamespace(t, ctx)
	_, port := newTestTarget(t, http.StatusOK)
	newFakeProbePod(t, ctx, ns.Name)

	rt := newEnvRT(ns.Name, "invalid-then-fix", port,
		[]resiliencev1alpha1.HypothesisRule{
			{Name: "坏变量", Expression: "p99 < 600"},
		})
	createEnvRT(t, ctx, rt)

	key := types.NamespacedName{Namespace: ns.Name, Name: rt.Name}
	r := newEnvReconciler(t, &envRecoverStub{})

	// ── 第一步：跑到 Invalid
	before := runToTerminal(t, r, key)
	if before.Status.Verdict != resiliencev1alpha1.VerdictInvalid {
		t.Fatalf("前置条件：应先判 Invalid，实际 %q", before.Status.Verdict)
	}
	genBefore := before.Generation

	// ── 第二步：用户改好表达式（等价于 kubectl apply）
	before.Spec.Hypothesis[0].Expression = "latencyP99 < 600"
	if err := envK8sClient.Update(ctx, before); err != nil {
		t.Fatalf("修正 spec: %v", err)
	}

	afterFix := getEnvRT(t, ctx, key)
	if afterFix.Generation <= genBefore {
		t.Fatalf("改 spec 后 generation 必须递增：before=%d after=%d",
			genBefore, afterFix.Generation)
	}

	// ── 第三步：下一轮 Reconcile 必须重置状态并重新开始
	//
	//   重置的判据是 isTerminal(phase) && observedGeneration != generation。
	//   如果不重置，对象永远停在 Invalid，用户改好了也没反应。
	//
	//   这里不跑到终态 —— 因为我们只关心「重置发生了」。
	//   （跑到终态也行，但会让用例多花一秒采样，收益不大。）
	reconcileN(t, r, key, 1)

	reloaded := getEnvRT(t, ctx, key)
	if reloaded.Status.Verdict == resiliencev1alpha1.VerdictInvalid &&
		reloaded.Status.ObservedGeneration != reloaded.Generation {
		t.Errorf("spec 已修正但状态没重置：Verdict 仍是 Invalid，"+
			"observedGeneration=%d generation=%d",
			reloaded.Status.ObservedGeneration, reloaded.Generation)
	}
	if reloaded.Status.ObservedGeneration != reloaded.Generation {
		t.Errorf("重置后必须采纳当前 generation：observed=%d current=%d",
			reloaded.Status.ObservedGeneration, reloaded.Generation)
	}

	// ── 第四步：确认真的能用新配置跑起来
	//
	//   重跑会依次经过 Baseline（采样约 1 秒）→ Injecting（走桩）→ Observing。
	//   不能直接 runToTerminal：duration 是 1m，观测期会老老实实采满一分钟。
	//   所以先快进 StartedAt，再收尾。
	reconcileN(t, r, key, 3)

	running := getEnvRT(t, ctx, key)
	if running.Status.Verdict == resiliencev1alpha1.VerdictInvalid {
		t.Fatalf("表达式已修正，不应再判 Invalid。Message=%q", running.Status.Message)
	}
	if running.Status.Baseline == nil {
		t.Fatal("重新跑之后应采集到基线")
	}
	if running.Status.Phase != resiliencev1alpha1.PhaseObserving {
		t.Fatalf("修正后应能进入 Observing，实际 %q（Message=%q）",
			running.Status.Phase, running.Status.Message)
	}
	t.Logf("修正后基线：P99=%.1fms errorRate=%.3f，已进入观测期",
		running.Status.Baseline.LatencyP99, running.Status.Baseline.ErrorRate)

	// 快进到期后收尾，确认整条链路能走完
	past := secondsAgo(2 * 60)
	running.Status.StartedAt = &past
	if err := envK8sClient.Status().Update(ctx, running); err != nil {
		t.Fatalf("快进 StartedAt: %v", err)
	}

	got := runToTerminal(t, r, key)
	if got.Status.Verdict == resiliencev1alpha1.VerdictInvalid {
		t.Fatalf("跑到终态后仍判 Invalid，说明旧判定没被重置干净。Message=%q",
			got.Status.Message)
	}
	if !isTerminal(got.Status.Phase) {
		t.Errorf("应进终态，实际 Phase=%q", got.Status.Phase)
	}
	if got.Status.CompletedAt == nil {
		t.Error("终态必须记 CompletedAt")
	}
	t.Logf("修正后的最终结论：Phase=%q Verdict=%q", got.Status.Phase, got.Status.Verdict)
}

// sanitize 把用例名转成合法的 K8s 对象名（小写 + 连字符）。
func sanitize(s string) string {
	out := make([]rune, 0, len(s))
	prevDash := false
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			out = append(out, r)
			prevDash = false
		default:
			if !prevDash && len(out) > 0 {
				out = append(out, '-')
				prevDash = true
			}
		}
	}
	for len(out) > 0 && out[len(out)-1] == '-' {
		out = out[:len(out)-1]
	}
	if len(out) == 0 {
		return "case"
	}
	return string(out)
}
