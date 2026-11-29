package probe

import (
	"strings"
	"testing"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 本文件覆盖阶段 3「假设验证器」的对外契约：
// 变量名是公开 API（用户写在 YAML 里）、表达式错误要能指导用户修。

// TestAllVarsIsStable 钉死可用变量清单。
//
// 变量名是【公开契约】：用户写在 CR 的 hypothesis.expression 里。
// 改一个名字会让所有已有 CR 静默失效（编译失败 → 假设判 false →
// 实验报「你的服务不达标」，而真正原因是名字改了）。
//
// 所以这份清单必须有测试守护，改它必须先改这里。
func TestAllVarsIsStable(t *testing.T) {
	want := []string{
		"errorRate",
		"latencyP50",
		"latencyP90",
		"latencyP99",
		"latencyMax",
		"latencyMean",
		"sampleCount",
		"readyReplicas",
	}
	if len(AllVars) != len(want) {
		t.Fatalf("变量数量变了：got %d, want %d\n  got  %v\n  want %v",
			len(AllVars), len(want), AllVars, want)
	}
	for i := range want {
		if AllVars[i] != want[i] {
			t.Errorf("第 %d 个变量 = %q, want %q", i, AllVars[i], want[i])
		}
	}
}

// TestEvaluateNewVars 验证新增的 latencyP90 / latencyMean 可被求值。
func TestEvaluateNewVars(t *testing.T) {
	snap := &resiliencev1alpha1.MetricsSnapshot{
		LatencyP50:  10,
		LatencyP90:  40,
		LatencyP99:  100,
		LatencyMax:  200,
		LatencyMean: 25,
		SampleCount: 50,
	}

	tests := []struct {
		expr string
		want bool
	}{
		{"latencyP90 < 50", true},
		{"latencyP90 > 50", false},
		{"latencyMean < 30", true},
		{"latencyMean > latencyP50", true},         // 均值通常大于 P50
		{"latencyP90 < latencyP99", true},          // 新变量能和旧变量组合
		{"latencyMean + latencyP90 < 100.0", true}, // 跨类型算术（double+double）
	}

	for _, tt := range tests {
		t.Run(tt.expr, func(t *testing.T) {
			got, err := Evaluate(tt.expr, snap)
			if err != nil {
				t.Fatalf("求值 %q 出错: %v", tt.expr, err)
			}
			if got != tt.want {
				t.Errorf("Evaluate(%q) = %v, want %v", tt.expr, got, tt.want)
			}
		})
	}
}

// TestUndeclaredVariableHint 验证写错变量名时能给出可用的变量清单。
//
// 这是纯用户体验问题，但值得测：用户写了 readyReplica（少个 s）
// 收到的若是 CEL 原生的 "undeclared reference to 'readyReplica'"，
// 他多半会去怀疑整个 CRD 坏了，而不是意识到自己少打了个字母。
func TestUndeclaredVariableHint(t *testing.T) {
	bad := []string{
		"p99 < 600",         // 常见简写
		"readyReplica >= 3", // 少个 s
		"latency_p99 < 600", // snake_case
		"P99 < 600",         // 大写
	}

	snap := &resiliencev1alpha1.MetricsSnapshot{SampleCount: 5}
	for _, expr := range bad {
		t.Run(expr, func(t *testing.T) {
			_, err := Evaluate(expr, snap)
			if err == nil {
				t.Fatalf("%q 应报错（变量未声明）", expr)
			}
			// 提示里必须出现正确变量名，否则用户还是不知道该写什么
			if !strings.Contains(err.Error(), "latencyP99") &&
				!strings.Contains(err.Error(), "readyReplicas") {
				t.Errorf("错误信息应列出可用变量，实际: %v", err)
			}
		})
	}
}

// TestEvaluateAllAttachesActual 验证每条结果都带上了实际值。
//
// 用户看到「P99 延迟低于 600ms 未通过」时，下一步必然是问
// 「那实际是多少？」。status 里如果没有 actual，他只能自己去翻日志。
func TestEvaluateAllAttachesActual(t *testing.T) {
	snap := &resiliencev1alpha1.MetricsSnapshot{
		LatencyP50:  10,
		LatencyP90:  40,
		LatencyP99:  900, // 故意超过阈值
		LatencyMean: 25,
		SampleCount: 100,
		ErrorRate:   0.02,
	}
	rules := []resiliencev1alpha1.HypothesisRule{
		{Name: "P99", Expression: "latencyP99 < 600"},
		{Name: "错误率", Expression: "errorRate < 0.01"},
	}

	results, allPass := EvaluateAll(rules, snap)

	if allPass {
		t.Fatal("两条假设都不成立，allPass 应为 false")
	}
	if len(results) != 2 {
		t.Fatalf("应返回 2 条结果，实际 %d", len(results))
	}
	for _, r := range results {
		if r.Passed {
			t.Errorf("%q 不应通过", r.Name)
		}
		// 新字段也必须出现在 actual 里
		for _, key := range []string{"latencyP90", "latencyMean", "latencyP99"} {
			if _, ok := r.Actual[key]; !ok {
				t.Errorf("%q 的 actual 缺少 %s", r.Name, key)
			}
		}
	}
}

// TestValidateExpressionAcceptsAllVars 验证清单里每个变量都能通过校验。
//
// 这条测试的价值：如果哪天给 AllVars 加了名字但忘了在 celEnv 里注册，
// 用户按提示写出来的表达式会编译失败 —— 那比一开始就不提示更糟。
func TestValidateExpressionAcceptsAllVars(t *testing.T) {
	for _, v := range AllVars {
		expr := v + " < 1"
		// readyReplicas / sampleCount 是 int，用 < 1 合法
		if err := ValidateExpression(expr); err != nil {
			t.Errorf("变量 %q 在 AllVars 里但 CEL 环境未注册: %v", v, err)
		}
	}
}
