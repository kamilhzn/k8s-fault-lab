package probe

import (
	"fmt"
	"strings"

	"github.com/google/cel-go/cel"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 假设表达式可用的变量。
//
// 这些名字是【公开契约】：用户在 CRD 里写 expression 时用的就是它们。
// 改动会破坏所有已有的 CR，所以必须有测试守护。
const (
	VarErrorRate     = "errorRate"
	VarLatencyP50    = "latencyP50"
	VarLatencyP90    = "latencyP90"
	VarLatencyP99    = "latencyP99"
	VarLatencyMax    = "latencyMax"
	VarLatencyMean   = "latencyMean"
	VarSampleCount   = "sampleCount"
	VarReadyReplicas = "readyReplicas"
)

// AllVars 是全部可用变量的名字，按「用户最可能用到」的顺序排列。
//
// 用途：错误提示。用户写了 `p99 < 600` 时，CEL 只会说
// 「变量 p99 未声明」。附上这份清单，用户能立刻看出该写 latencyP99。
// 也用于测试断言「公开契约没被悄悄改名」。
var AllVars = []string{
	VarErrorRate, VarLatencyP50, VarLatencyP90, VarLatencyP99,
	VarLatencyMax, VarLatencyMean, VarSampleCount, VarReadyReplicas,
}

// celEnv 是所有假设表达式共享的 CEL 环境。
//
// 为什么用包级变量：cel.Env 创建有开销（要编译内置函数声明），
// 每次求值都新建会让观测阶段（每 2 秒一次）变得很浪费。
// 它是只读的，并发使用安全。
//
// 类型选择说明：
//   - 延迟类用 double（毫秒）：允许 402.85 这样的精度
//   - sampleCount / readyReplicas 用 int：它们是计数，语义上就是整数
//
// 如果用错类型，用户写 `sampleCount > 100` 会因类型不匹配报错，
// 那种错误信息对用户极不友好。
var celEnv = mustNewCELEnv()

func mustNewCELEnv() *cel.Env {
	// Go 不允许「显式实参 + 展开切片的尾巴」混用，
	// 所以先把基础选项放进切片，再把额外的 append 进来。
	opts := []cel.EnvOption{
		cel.Variable(VarErrorRate, cel.DoubleType),
		cel.Variable(VarLatencyP50, cel.DoubleType),
		cel.Variable(VarLatencyP90, cel.DoubleType),
		cel.Variable(VarLatencyP99, cel.DoubleType),
		cel.Variable(VarLatencyMax, cel.DoubleType),
		cel.Variable(VarLatencyMean, cel.DoubleType),
		cel.Variable(VarSampleCount, cel.IntType),
		cel.Variable(VarReadyReplicas, cel.IntType),

		// ★ 必须开启跨数值类型比较，否则 `latencyP99 < 600` 会编译失败。
		//
		// CEL 是强类型的：`double < int` 在默认配置下【没有匹配的重载】，
		// 报错是 "found no matching overload for '_<_' applied to '(double, int)'"。
		//
		// 而 latencyP99 是 double（毫秒，带小数），用户写阈值时
		// 天然会写 `600` 而不是 `600.0`。要求用户写 600.0 是
		// 【把实现细节泄漏到用户接口上】——这正是我在示例 YAML 里
		// 犯的错，被单元测试抓出来了。
		//
		// 开启这个选项后，CEL 会把 int 提升为 double 再比较；
		// 同时 1.0 < 2 这类常量表达式也能通过。
		cel.CrossTypeNumericComparisons(true),
	}

	env, err := cel.NewEnv(opts...)
	if err != nil {
		// 声明本身是常量，出错说明代码写错了，不是运行时问题。
		// 用 panic 而不是返回 error：这类错误必须在开发期暴露，
		// 不能被悄无声息地降级成「所有假设都失败」。
		panic(fmt.Sprintf("初始化 CEL 环境失败（这是代码 bug）: %v", err))
	}
	return env
}

// Evaluate 求值单条假设表达式。
//
// 返回值：
//   - (true, nil)  假设成立
//   - (false, nil) 假设不成立（这是正常业务结果，不是错误）
//   - (false, err) 表达式本身有问题（语法错、变量名拼错、类型不匹配）
//
// 必须区分后两者：
//   - 假设不成立 → 用户的服务不够韧性，是【有价值的发现】
//   - 表达式报错 → 用户把 YAML 写错了，是【配置错误】
//
// 如果混为一谈，用户看到「实验失败」却不知道是自己写错了表达式。
func Evaluate(expr string, snapshot *resiliencev1alpha1.MetricsSnapshot) (bool, error) {
	return evaluateWithVars(expr, snapshot, nil)
}

// evaluateWithVars 是内部实现，允许额外覆盖变量（供测试注入 readyReplicas 等）。
func evaluateWithVars(expr string, snapshot *resiliencev1alpha1.MetricsSnapshot,
	extra map[string]any) (bool, error) {

	ast, issues := celEnv.Compile(expr)
	if issues != nil && issues.Err() != nil {
		return false, fmt.Errorf("表达式 %q 编译失败: %s%s",
			expr, issues.Err(), typeHint(issues.Err()))
	}

	// 编译后必须检查输出类型是 bool。
	//
	// 不检查的话，用户写了 `latencyP99 < 600 &&` 这种残缺表达式
	// 可能在编译期过、运行期才炸；而写了 `errorRate` 这种
	// 非布尔表达式，强行求值会得到一个数字，
	// 我们却不知道该怎么解释它。
	if ast.OutputType() != cel.BoolType {
		return false, fmt.Errorf(
			"表达式 %q 的求值结果是 %s，必须是 bool（例如：errorRate < 0.01）",
			expr, ast.OutputType())
	}

	prg, err := celEnv.Program(ast)
	if err != nil {
		return false, fmt.Errorf("构建求值程序失败: %w", err)
	}

	vars := map[string]any{
		VarErrorRate:   snapshot.ErrorRate,
		VarLatencyP50:  snapshot.LatencyP50,
		VarLatencyP90:  snapshot.LatencyP90,
		VarLatencyP99:  snapshot.LatencyP99,
		VarLatencyMax:  snapshot.LatencyMax,
		VarLatencyMean: snapshot.LatencyMean,
		VarSampleCount: int64(snapshot.SampleCount),
		// 注意：MetricsSnapshot 里 ReadyReplicas 是 int32，
		// CEL 的 IntType 是 int64，必须转换，否则类型不匹配。
		VarReadyReplicas: int64(snapshot.ReadyReplicas),
	}
	for k, v := range extra {
		vars[k] = v
	}

	out, _, err := prg.Eval(vars)
	if err != nil {
		return false, fmt.Errorf("表达式 %q 求值失败: %w", expr, err)
	}

	b, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("表达式 %q 返回了 %T，不是 bool", expr, out.Value())
	}
	return b, nil
}

// EvaluateAll 对一组假设求值，返回逐项结果和总体是否全部通过。
//
// 为什么不提前 short-circuit（一发现失败就返回）？
//
//	因为报告需要展示【所有】假设的结果。
//	用户看到「3 条里第 2 条失败」比只看到「失败了」有用得多——
//	前者能定位到具体维度（是延迟问题还是错误率问题）。
func EvaluateAll(hypothesis []resiliencev1alpha1.HypothesisRule,
	snapshot *resiliencev1alpha1.MetricsSnapshot) ([]resiliencev1alpha1.HypothesisResult, bool) {

	results := make([]resiliencev1alpha1.HypothesisResult, 0, len(hypothesis))
	allPass := true

	// 实际值快照，附在每条结果里方便用户理解为什么失败。
	actual := map[string]string{
		VarErrorRate:     fmt.Sprintf("%.4f", snapshot.ErrorRate),
		VarLatencyP50:    fmt.Sprintf("%.2f", snapshot.LatencyP50),
		VarLatencyP90:    fmt.Sprintf("%.2f", snapshot.LatencyP90),
		VarLatencyP99:    fmt.Sprintf("%.2f", snapshot.LatencyP99),
		VarLatencyMax:    fmt.Sprintf("%.2f", snapshot.LatencyMax),
		VarLatencyMean:   fmt.Sprintf("%.2f", snapshot.LatencyMean),
		VarSampleCount:   fmt.Sprintf("%d", snapshot.SampleCount),
		VarReadyReplicas: fmt.Sprintf("%d", snapshot.ReadyReplicas),
	}

	for _, rule := range hypothesis {
		passed, err := Evaluate(rule.Expression, snapshot)
		r := resiliencev1alpha1.HypothesisResult{
			Name:       rule.Name,
			Expression: rule.Expression,
			Passed:     passed,
			Actual:     actual,
		}
		if err != nil {
			// 表达式错误：标记为不通过，但把原因写进 Message。
			// 不 panic、不中断——一条写错不该让整个实验崩掉，
			// 用户需要看到其余假设的结果。
			r.Passed = false
			r.Message = err.Error()
			allPass = false
		}
		if !r.Passed {
			allPass = false
		}
		results = append(results, r)
	}

	return results, allPass
}

// ValidateExpression 在 CRD 创建时预校验表达式（供 admission 或阶段4 用）。
//
// CEL 的语法错误可以在 apply 阶段就拦住，
// 但「变量名拼错」这类问题只有编译才能发现。
// 这个函数让 controller 能在 Baseline 之前就给出清晰报错。
func ValidateExpression(expr string) error {
	ast, issues := celEnv.Compile(expr)
	if issues != nil && issues.Err() != nil {
		return fmt.Errorf("表达式 %q 编译失败: %s%s", expr, issues.Err(), typeHint(issues.Err()))
	}
	if ast.OutputType() != cel.BoolType {
		return fmt.Errorf("表达式 %q 的求值结果是 %s，必须是 bool（例如：errorRate < 0.01）",
			expr, ast.OutputType())
	}
	return nil
}

// typeHint 把 CEL 的原始类型错误翻译成用户能直接照做的建议。
//
// 为什么需要它：CEL 的报错是给 Go 程序员看的，
//
//	found no matching overload for '_+_' applied to '(double, int)'
//
// 一个写 YAML 的学生看到这句，第一反应是「我表达式写错了？」而不是
// 「哦，我没把整数写成小数」。这类错误如果不解释，用户会去改表达式结构、
// 甚至以为变量名错了，实际只需要加一个 .0。
//
// 注意这不是「兜底所有 CEL 错误」——只处理已知的、有明确修法的那几种，
// 其余原样透传。宁可少提示，也不要给错提示。
func typeHint(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()

	// 算术运算缺重载：(double, int) 组合。
	// 这是 CEL 不做隐式数值提升导致的，修法是显式写小数。
	if strings.Contains(msg, "no matching overload") &&
		(strings.Contains(msg, "'_+_'") ||
			strings.Contains(msg, "'_-_'") ||
			strings.Contains(msg, "'_*_'") ||
			strings.Contains(msg, "'_/_'")) {
		return "\n提示：算术运算两侧类型必须一致。" +
			"latencyP99 / latencyP50 等延迟变量是 double，" +
			"和整数运算时请写成小数（如 latencyP99 + 100.0）"
	}

	// 未声明的变量：CEL 只会说「变量 X 未声明」，不告诉你有哪些可用。
	// 这是写 YAML 的人最容易卡住的地方 —— 他往往只是记错了名字
	// （p99 / P99 / latency_p99 / p99Latency 都有人写）。
	if strings.Contains(msg, "undeclared reference") {
		return "\n提示：可用的变量只有这几个（区分大小写）：\n  " +
			strings.Join(AllVars, ", ")
	}
	return ""
}
