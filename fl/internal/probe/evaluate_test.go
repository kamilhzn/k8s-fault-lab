package probe

import (
	"errors"
	"strings"
	"testing"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// contextDeadline 返回一个超时错误，供 aggregate_test 使用。
func contextDeadline() error {
	return errors.New("context deadline exceeded")
}

func snap(errorRate, p50, p99, max float64, count int, ready int32) *resiliencev1alpha1.MetricsSnapshot {
	return &resiliencev1alpha1.MetricsSnapshot{
		ErrorRate:     errorRate,
		LatencyP50:    p50,
		LatencyP99:    p99,
		LatencyMax:    max,
		SampleCount:   count,
		ReadyReplicas: ready,
	}
}

// TestEvaluateBasic 覆盖正常求值：真 / 假两种情况。
func TestEvaluateBasic(t *testing.T) {
	s := snap(0.005, 1.2, 402.85, 409.28, 100, 3)

	tests := []struct {
		name string
		expr string
		want bool
	}{
		{"错误率达标", "errorRate < 0.01", true},
		{"错误率不达标", "errorRate < 0.001", false},
		{"P99 达标", "latencyP99 < 600", true},
		{"P99 不达标", "latencyP99 < 400", false},
		{"副本数达标", "readyReplicas >= 3", true},
		{"副本数不达标", "readyReplicas >= 4", false},
		{"样本量", "sampleCount >= 100", true},
		// 复合表达式
		{"复合全部成立", "errorRate < 0.01 && latencyP99 < 600 && readyReplicas >= 3", true},
		{"复合有一条不成立", "errorRate < 0.01 && latencyP99 < 400", false},
		{"或运算", "errorRate > 1.0 || latencyP99 < 600", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Evaluate(tt.expr, s)
			if err != nil {
				t.Fatalf("不应报错: %v", err)
			}
			if got != tt.want {
				t.Errorf("Evaluate(%q)=%v, want %v", tt.expr, got, tt.want)
			}
		})
	}
}

// TestEvaluateCompileError 验证语法错误返回 error 而不是 false。
//
// 这个区分极其重要：语法错误是【用户配置错了】，
// 假设不成立是【用户服务不够韧性】。
// 如果混为一谈，用户会去改服务而不是改 YAML。
func TestEvaluateCompileError(t *testing.T) {
	s := snap(0, 1, 1, 1, 10, 1)

	badExprs := []string{
		"errorRate <",       // 语法不完整
		"errorRate <<< 0.1", // 非法运算符
		"unknownVar > 1",    // 变量名拼错
		"(errorRate < 0.01", // 括号不匹配
	}

	for _, expr := range badExprs {
		t.Run(expr, func(t *testing.T) {
			_, err := Evaluate(expr, s)
			if err == nil {
				t.Fatalf("表达式 %q 应报错", expr)
			}
			// 错误信息应包含表达式本身，方便用户定位
			if !strings.Contains(err.Error(), expr) {
				t.Errorf("错误信息应包含表达式 %q，实际: %v", expr, err)
			}
		})
	}
}

// TestEvaluateNonBoolResult 验证非布尔表达式被拒绝。
//
// 用户可能写 "errorRate" 或 "latencyP99 + 100.0"，
// 这些能编译通过，但结果是数字，无法作为「假设」。
//
// 注意这里写 100.0 而不是 100：CEL 不做隐式数值提升，
// double + int 在算术运算中没有重载，会在【编译期】就失败，
// 根本走不到「输出类型不是 bool」这条检查。
// 两条路径都必须被覆盖，所以下面 TestEvaluateArithTypeMismatch 单独测 int 的情况。
func TestEvaluateNonBoolResult(t *testing.T) {
	s := snap(0.01, 1, 1, 1, 10, 1)

	for _, expr := range []string{"errorRate", "latencyP99 + 100.0", "1 + 1"} {
		t.Run(expr, func(t *testing.T) {
			_, err := Evaluate(expr, s)
			if err == nil {
				t.Fatalf("非布尔表达式 %q 应报错", expr)
			}
			if !strings.Contains(err.Error(), "bool") {
				t.Errorf("错误应说明需要 bool，实际: %v", err)
			}
		})
	}
}

// TestEvaluateArithTypeMismatch 验证 double 与 int 混用算术时给出可操作的提示。
//
// 这是被真实场景逼出来的用例：我在示例 YAML 里写了
// `latencyP99 < 600`（比较，可以，已通过 CrossTypeNumericComparisons 支持）
// 和 `latencyP99 + 100`（算术，不行）。
//
// CEL 的原始报错是：
//
//	found no matching overload for '_+_' applied to '(double, int)'
//
// 对写 YAML 的用户来说这几乎无法理解。所以 evaluate.go 里加了
// typeHint()，把它翻译成「加 .0」。
//
// 为什么要测这个：如果哪天 cel-go 升级后支持了隐式提升，
// typeHint 就再也不会被触发，这个测试会失败并提醒我们删掉死代码。
func TestEvaluateArithTypeMismatch(t *testing.T) {
	s := snap(0.01, 1, 1, 1, 10, 1)

	_, err := Evaluate("latencyP99 + 100", s)
	if err == nil {
		t.Fatal("double + int 应报错（CEL 无隐式数值提升）")
	}
	if !strings.Contains(err.Error(), "100.0") {
		t.Errorf("错误应提示改写成小数，实际: %v", err)
	}
}

// TestEvaluateTypeMismatch 验证类型不匹配被捕获。
//
// 用户可能写 "sampleCount > 1.5"（int vs double），
// CEL 会报类型错误，应转成清晰的错误信息而不是 panic。
func TestEvaluateTypeMismatch(t *testing.T) {
	s := snap(0, 1, 1, 1, 10, 1)

	_, err := Evaluate("sampleCount > 'abc'", s)
	if err == nil {
		t.Fatal("类型不匹配应报错")
	}
}

// TestEvaluateAll 验证批量求值。
func TestEvaluateAll(t *testing.T) {
	s := snap(0.005, 1.2, 402.85, 409.28, 100, 3)

	hypothesis := []resiliencev1alpha1.HypothesisRule{
		{Name: "错误率", Expression: "errorRate < 0.01"},
		{Name: "P99", Expression: "latencyP99 < 400"}, // 这条会失败
		{Name: "副本", Expression: "readyReplicas >= 3"},
	}

	results, allPass := EvaluateAll(hypothesis, s)

	if allPass {
		t.Error("有假设失败时 allPass 应为 false")
	}
	if len(results) != 3 {
		t.Fatalf("应返回 3 条结果，实际 %d", len(results))
	}

	// 关键：失败后【不短路】，三条结果都要有
	// 否则用户只能看到第一条失败，无法知道其他维度的状况
	if !results[0].Passed {
		t.Error("第 1 条应通过")
	}
	if results[1].Passed {
		t.Error("第 2 条应失败")
	}
	if !results[2].Passed {
		t.Error("第 3 条应通过")
	}

	// Actual 应填充，方便用户理解为什么失败
	if results[1].Actual["latencyP99"] == "" {
		t.Error("Actual 应包含 latencyP99 实际值")
	}
	if results[1].Actual["latencyP99"] != "402.85" {
		t.Errorf("Actual[latencyP99]=%q, want 402.85", results[1].Actual["latencyP99"])
	}
}

// TestEvaluateAllWithBadExpression 验证单条表达式错误不影响其他条。
//
// 设计原则：一条 YAML 写错不该让整个实验崩掉，
// 用户需要看到其余假设的结果来定位问题。
func TestEvaluateAllWithBadExpression(t *testing.T) {
	s := snap(0, 1, 1, 1, 10, 3)

	hypothesis := []resiliencev1alpha1.HypothesisRule{
		{Name: "正常的", Expression: "readyReplicas >= 3"},
		{Name: "写错的", Expression: "errorRate <<"},
		{Name: "也正常", Expression: "latencyP99 < 100"},
	}

	results, allPass := EvaluateAll(hypothesis, s)

	if allPass {
		t.Error("有错误表达式时 allPass 应为 false")
	}
	if len(results) != 3 {
		t.Fatalf("应返回 3 条，实际 %d", len(results))
	}
	if !results[0].Passed {
		t.Error("第 1 条（正常的）应通过")
	}
	if results[1].Passed {
		t.Error("第 2 条（写错的）不应通过")
	}
	if results[1].Message == "" {
		t.Error("写错的表达式应在 Message 里说明原因")
	}
	if !results[2].Passed {
		t.Error("第 3 条（也正常）应通过——一条写错不该影响其他条")
	}
}

// TestEvaluateAllEmpty 验证空假设列表。
func TestEvaluateAllEmpty(t *testing.T) {
	s := snap(0, 1, 1, 1, 10, 3)
	results, allPass := EvaluateAll(nil, s)

	if len(results) != 0 {
		t.Errorf("空列表应返回 0 条，实际 %d", len(results))
	}
	// 空假设视为通过（没有要求就没有违反）
	// 但这在 CRD 层已被 MinItems=1 拦住，走不到这里
	if !allPass {
		t.Error("空假设列表 allPass 应为 true")
	}
}

// TestValidateExpression 验证预校验函数。
func TestValidateExpression(t *testing.T) {
	valid := []string{
		"errorRate < 0.01",
		"latencyP99 < 600 && readyReplicas >= 3",
		"sampleCount > 10",
	}
	for _, e := range valid {
		if err := ValidateExpression(e); err != nil {
			t.Errorf("合法表达式 %q 不应报错: %v", e, err)
		}
	}

	invalid := []string{
		"errorRate <",
		"unknownVariable > 1",
		"errorRate", // 非 bool
	}
	for _, e := range invalid {
		if err := ValidateExpression(e); err == nil {
			t.Errorf("非法表达式 %q 应报错", e)
		}
	}
}

// TestVariableNamesAreContract 守护变量名不被意外改动。
//
// 变量名是公开契约：用户已经在 YAML 里写了 errorRate 等，
// 改名会破坏所有现存 CR。这条测试让改名必须是有意识的决定
// （改常量就要改这里，逼你确认）。
func TestVariableNamesAreContract(t *testing.T) {
	want := map[string]string{
		"errorRate":     VarErrorRate,
		"latencyP50":    VarLatencyP50,
		"latencyP99":    VarLatencyP99,
		"latencyMax":    VarLatencyMax,
		"sampleCount":   VarSampleCount,
		"readyReplicas": VarReadyReplicas,
	}
	for expected, actual := range want {
		if expected != actual {
			t.Errorf("变量名被改动：期望 %q，实际 %q。这是破坏性变更，需同步更新文档和所有 CR",
				expected, actual)
		}
	}
}
