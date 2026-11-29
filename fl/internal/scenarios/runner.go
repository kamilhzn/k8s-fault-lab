package scenarios

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"faultlab/fl/internal/collect"
	"faultlab/fl/internal/inject"
)

type Runner struct {
	cs  kubernetes.Interface
	cfg *rest.Config
	sc  *Scenario
}

type Executor interface {
	Run(ctx context.Context, env *Env) (string, error)
}

type Env struct {
	CS         kubernetes.Interface
	CFG        *rest.Config
	Scenario   *Scenario
	StageIndex int // 当前阶段下标，供 netem 命名临时容器等使用
}

type waitAction struct{ d time.Duration }

func (a waitAction) Run(ctx context.Context, env *Env) (string, error) {
	select {
	case <-time.After(a.d):
		return fmt.Sprintf("等待 %s 完成", a.d), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

type podkillAction struct {
	one   bool
	grace int64
}

func (a podkillAction) Run(ctx context.Context, env *Env) (string, error) {
	res, err := inject.PodKill(ctx, env.CS, inject.PodKillOptions{
		Namespace:     env.Scenario.Spec.Namespace,
		LabelSelector: env.Scenario.Spec.Selector,
		GracePeriod:   a.grace,
		JustOne:       a.one,
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("删除 %d 个 Pod: %v", len(res.Deleted), res.Deleted), nil
}

type netemAction struct {
	dur    time.Duration
	delay  time.Duration
	jitter time.Duration
	loss   float64
}

// option 把 action 的字段翻译成注入层的选项。
//
// 为什么单独抽成一个函数，而不是在 Run 里内联构造？
//
//	内联构造时，任何字段写错（漏传 namespace、硬编码 DryRun、
//	把 loss 写成 0）都不会被编译器发现——它只是"合法的结构体字面量"。
//	抽出来之后，这个函数是纯的（不碰网络、不碰集群），
//	测试可以直接断言"每个字段到底来自哪里"。
//
// 这是"为可测性而设计"最典型的落地方式：把决策和副作用分开。
func (n netemAction) option(env *Env) inject.NetemOption {
	return inject.NetemOption{
		Namespace:     env.Scenario.Spec.Namespace,
		LabelSelector: env.Scenario.Spec.Selector,
		Delay:         n.delay,
		Jitter:        n.jitter,
		Loss:          n.loss,
		Interface:     "eth0",
		// 场景文件只有在 cmd 层加了 --yes 才会走到这里（见 runScenario），
		// 所以到这里就必须是真注入。曾经这里硬编码 true，
		// 导致"场景跑完、报告写着注入成功、实际延迟没变"。
		DryRun: false,
	}
}

// Run 注入网络故障 → 保持 duration → 自动恢复。
//
// duration 的语义是"故障持续多久"，不是"注入后立刻返回"。
// 这样处理的原因：
//  1. 场景里的 netem 阶段必须能自证——注入完就返回，
//     后续阶段看到的都是已恢复的状态，报告没有信息量；
//  2. 自动恢复是安全兜底。忘了写 recover 阶段也不会留下 tc 规则，
//     避免下一次实验被上一次的残留污染（netem 是覆盖语义，
//     这正是最容易产生"数据说不通"的地方）。
func (n netemAction) Run(ctx context.Context, env *Env) (string, error) {
	res, err := inject.Netem(ctx, env.CS, env.CFG, n.option(env))
	if err != nil {
		return "", err
	}

	desc := fmt.Sprintf("已为 %d 个Pod注入：%v（delay=%s jitter=%s loss=%.0f%%）",
		len(res.Targets), res.Targets, n.delay, n.jitter, n.loss)

	// 保持 duration 期间故障生效。外部测量（measure.sh）应与此并行跑。
	if n.dur > 0 {
		select {
		case <-time.After(n.dur):
		case <-ctx.Done():
			// 被中断时仍要尽力清理，否则 tc 规则会留在集群里
			_ = n.cleanup(env)
			return "", fmt.Errorf("等待故障持续 %s 时被中断: %w", n.dur, ctx.Err())
		}
	}

	if rerr := n.cleanup(env); rerr != nil {
		return desc, fmt.Errorf("注入成功但自动恢复失败（tc 规则可能仍生效，请手动执行 "+
			"`fl inject netem recover`）: %w", rerr)
	}
	return desc + "，已自动恢复", nil
}

// Validate 校验整个场景，包括每个阶段的参数。
//
// 为什么要把"阶段参数校验"从 buildExecutor 里提出来？
//
//	dry-run 的价值就在于**不连集群也能发现参数错误**。
//	如果 validate 只做 YAML 结构检查，用户看到的 dry-run 计划
//	会"看起来没问题"，实际操作时才因为 params 写错而失败——
//	此时已经开始动集群了，前几个阶段可能已经注入过故障。
//
// 这个方法不产生任何副作用（不连集群、不改对象），
// 所以 cmd 层可以放心在 dry-run 分支里调用。
func (s *Scenario) ValidateStages() error {
	r := &Runner{}
	for i, st := range s.Spec.Stages {
		if _, err := r.buildExecutor(st, i); err != nil {
			return err
		}
	}
	return nil
}

// cleanup 撤销本阶段注入的规则。
//
// 刻意用 context.Background()：此时外层 ctx 可能已经取消，
// 用它去恢复会让清理一并被取消，规则反而留在集群里。
func (n netemAction) cleanup(env *Env) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, err := inject.Recover(ctx, env.CS, env.CFG, recoverAction{}.option(env))
	return err
}

type recoverAction struct {
	dur time.Duration
}

// option 同 netemAction.option：把"构造选项"从"执行副作用"里剥离出来。
func (r recoverAction) option(env *Env) inject.NetemOption {
	return inject.NetemOption{
		Namespace:     env.Scenario.Spec.Namespace,
		LabelSelector: env.Scenario.Spec.Selector,
		Interface:     "eth0",
		DryRun:        false,
	}
}

func (r recoverAction) Run(ctx context.Context, env *Env) (string, error) {
	// 曾经这里传的是 inject.NetemOption{} 空结构体，
	// Recover 第一行就因为 Namespace=="" 返回错误 ——
	// 场景里所有 recover 阶段 100% 失败，且报错信息与真实原因无关。
	res, err := inject.Recover(ctx, env.CS, env.CFG, r.option(env))
	if err != nil {
		return "", err
	}
	if len(res.Targets) == 0 {
		return "没有需要恢复的 Pod（未找到 netchaos 容器）", nil
	}
	return fmt.Sprintf("已恢复 %d 个Pod：%v", len(res.Targets), res.Targets), nil
}

func isKnownAction(action string) bool {
	switch action {
	case "wait", "podkill", "netem", "recover":
		return true
	}
	return false
}

type RunResult struct {
	Scenario    string
	Description string
	StartedAt   time.Time
	EndedAt     time.Time
	Stages      []StageResult
}

type StageResult struct {
	Index     int
	Name      string
	Action    string
	StartedAt time.Time
	Duration  time.Duration
	Desc      string
	Error     string
	Snapshot  *collect.Output
}

func NewRunner(scen *Scenario, cs kubernetes.Interface, cfg *rest.Config) *Runner {
	return &Runner{
		cs:  cs,
		cfg: cfg,
		sc:  scen,
	}
}

// buildExecutor 根据 Stage 构造对应执行器
func (r *Runner) buildExecutor(st Stage, idx int) (Executor, error) {
	switch st.Action {
	case "wait":
		if st.Duration == "" {
			return nil, fmt.Errorf("stages[%d] action=wait 必须提供 duration", idx)
		}
		d, err := time.ParseDuration(st.Duration)
		if err != nil {
			return nil, fmt.Errorf("stages[%d].duration=%q 非法: %w", idx, st.Duration, err)
		}
		return waitAction{d: d}, nil

	case "podkill":
		one, err := getBool(st.Params, "one")
		if err != nil {
			return nil, fmt.Errorf("stages[%d]: %w", idx, err)
		}
		// grace 缺失时默认 30 秒，不能默认 0：
		// 0 在 PodKill 里的语义是"立即强杀"，用户漏写会意外升级动作强度
		grace, ok, err := getInt64Opt(st.Params, "grace")
		if err != nil {
			return nil, fmt.Errorf("stages[%d]: %w", idx, err)
		}
		if !ok {
			grace = 30
		}
		return podkillAction{one: one, grace: grace}, nil

	case "netem":
		if st.Duration == "" {
			return nil, fmt.Errorf("stages[%d] action=netem 必须提供 duration（否则 tc 规则会一直生效）", idx)
		}
		d, err := time.ParseDuration(st.Duration)
		if err != nil {
			return nil, fmt.Errorf("stages[%d].duration=%q 非法: %w", idx, st.Duration, err)
		}
		// 参数缺失必须报错，不能有"静默默认值"。
		//
		// 这里的教训：最初 delay 缺失时默认 100ms，结果是
		// 用户写了个 `action: netem` 什么都没填，工具照样注入 100ms 延迟，
		// 报告还写"注入成功"。对故障注入工具来说，
		// "用户没要求的故障"绝不能发生——这比报错危险得多。
		dstr, hasDelay := st.Params["delay"].(string)
		jstr, hasJitter := st.Params["jitter"].(string)
		loss, hasLoss, err := getFloat64Opt(st.Params, "loss")
		if err != nil {
			return nil, fmt.Errorf("stages[%d]: %w", idx, err)
		}

		// 先判 jitter 依赖关系，再判"缺参数"。
		// 顺序很重要：只写 jitter 时，"jitter 必须与 delay 一起使用"
		// 比笼统的"至少要指定 delay 或 loss"更准确地指出问题所在。
		if hasJitter && !hasDelay {
			return nil, fmt.Errorf(
				"stages[%d].params.jitter 必须与 delay 一起使用（netem 语法要求）", idx)
		}
		if !hasDelay && !hasLoss {
			return nil, fmt.Errorf(
				"stages[%d] action=netem 至少要指定 params.delay 或 params.loss", idx)
		}

		var delay time.Duration
		if hasDelay {
			delay, err = time.ParseDuration(dstr)
			if err != nil {
				return nil, fmt.Errorf("stages[%d].params.delay=%q 非法（示例: 200ms）: %w", idx, dstr, err)
			}
			if delay < 0 {
				return nil, fmt.Errorf("stages[%d].params.delay 不能为负: %v", idx, delay)
			}
		}

		// loss 是百分比，取值 0-100。用 float64 解析以支持 loss: 30 和 loss: 12.5。
		// 之前 netemAction 根本没有 loss 字段，场景里写 loss 完全无效，
		// 而且不会报错——典型的"静默失效"。
		if loss < 0 || loss > 100 {
			return nil, fmt.Errorf("stages[%d].params.loss=%v 越界（应在 0-100）", idx, loss)
		}

		var jitter time.Duration
		if hasJitter {
			jitter, err = time.ParseDuration(jstr)
			if err != nil {
				return nil, fmt.Errorf("stages[%d].params.jitter=%q 非法（示例: 50ms）: %w", idx, jstr, err)
			}
			if jitter < 0 {
				return nil, fmt.Errorf("stages[%d].params.jitter 不能为负: %v", idx, jitter)
			}
		}
		return netemAction{dur: d, delay: delay, jitter: jitter, loss: loss}, nil

	case "recover":
		if st.Duration == "" {
			return nil, fmt.Errorf("stages[%d] action=recover 必须提供 duration", idx)
		}
		d, err := time.ParseDuration(st.Duration)
		if err != nil {
			return nil, fmt.Errorf("stages[%d].duration=%q 非法: %w", idx, st.Duration, err)
		}
		return recoverAction{dur: d}, nil
	}
	return nil, fmt.Errorf("未知 action: %q", st.Action)
}

// collect 在每阶段结束后采集一次快照。
//
// 用 collect.Take（不落盘）而不是 collect.Collect（要写文件），
// 避免每阶段都产生临时文件。
func (r *Runner) collect(ctx context.Context) (*collect.Output, error) {
	return collect.Take(ctx, r.cs, r.sc.Spec.Namespace)
}

func (r *Runner) Run(ctx context.Context) (*RunResult, error) {
	res := &RunResult{
		Scenario:    r.sc.Metadata.Name,
		Description: r.sc.Metadata.Description,
		StartedAt:   time.Now(),
	}

	for i, st := range r.sc.Spec.Stages {
		start := time.Now()
		sr := StageResult{
			Index:     i,
			Name:      st.Name,
			Action:    st.Action,
			StartedAt: start,
		}

		exec, err := r.buildExecutor(st, i)
		if err != nil {
			sr.Error = err.Error()
			sr.Duration = time.Since(start)
			res.Stages = append(res.Stages, sr)
			res.EndedAt = time.Now()
			return res, err // 失败即停
		}

		desc, err := exec.Run(ctx, &Env{
			CS:         r.cs,
			CFG:        r.cfg,
			Scenario:   r.sc,
			StageIndex: i,
		})
		if err != nil {
			sr.Error = err.Error()
			sr.Duration = time.Since(start)
			res.Stages = append(res.Stages, sr)
			res.EndedAt = time.Now()
			return res, err
		}

		sr.Desc = desc
		sr.Duration = time.Since(start)

		if snap, serr := r.collect(ctx); serr == nil {
			sr.Snapshot = snap
		}

		res.Stages = append(res.Stages, sr)
	}

	res.EndedAt = time.Now()
	return res, nil
}

// ---- params 解析辅助 ----
//
// YAML 反序列化到 map[string]any 时，数字可能是 int 或 float64，
// 布尔可能是 bool 或 "true" 字符串。这些函数负责统一。
//
// 设计原则：类型非法要报错，不能静默返回零值。
//   之前 getInt64 遇到非法类型返回 0，而 0 在 grace 里意味着"强杀"，
//   用户写错一个字段就可能触发比预期更激进的删除行为。

// getBool 取布尔参数。键不存在时返回 false，不报错。
func getBool(m map[string]any, k string) (bool, error) {
	if m == nil {
		return false, nil
	}
	v, ok := m[k]
	if !ok {
		return false, nil
	}
	switch t := v.(type) {
	case bool:
		return t, nil
	case string:
		b, err := strconv.ParseBool(t)
		if err != nil {
			return false, fmt.Errorf("params.%s=%q 无法解析为布尔值", k, t)
		}
		return b, nil
	case int:
		return t != 0, nil
	}
	return false, fmt.Errorf("params.%s 类型非法: %T（期望 bool）", k, v)
}

// getInt64Opt 取整数参数。
// 第二个返回值表示"键是否存在"，让调用方能区分 0 和未设置。
func getInt64Opt(m map[string]any, k string) (int64, bool, error) {
	if m == nil {
		return 0, false, nil
	}
	v, ok := m[k]
	if !ok {
		return 0, false, nil
	}
	switch t := v.(type) {
	case int:
		return int64(t), true, nil
	case int64:
		return t, true, nil
	case float64:
		return int64(t), true, nil
	case string:
		n, err := strconv.ParseInt(t, 10, 64)
		if err != nil {
			return 0, true, fmt.Errorf("params.%s=%q 无法解析为整数", k, t)
		}
		return n, true, nil
	}
	return 0, true, fmt.Errorf("params.%s 类型非法: %T（期望整数）", k, v)
}

// getFloat64Opt 取浮点参数，第二个返回值表示键是否存在。
//
// 为什么要单独一个函数而不复用 getInt64Opt？
// 因为 loss 需要支持小数（12.5%），而 getInt64Opt 会把 float64 截断成整数。
// 更关键的是：不能用 getBool 那种"找不到就返回零值"的写法——
// loss: 30 和 loss 未设置必须能区分开，否则无法判断"用户到底想不想丢包"。
func getFloat64Opt(m map[string]any, k string) (float64, bool, error) {
	if m == nil {
		return 0, false, nil
	}
	v, ok := m[k]
	if !ok {
		return 0, false, nil
	}
	switch t := v.(type) {
	case float64:
		return t, true, nil
	case int:
		return float64(t), true, nil
	case int64:
		return float64(t), true, nil
	case string:
		f, err := strconv.ParseFloat(t, 64)
		if err != nil {
			return 0, true, fmt.Errorf("params.%s=%q 无法解析为数字", k, t)
		}
		return f, true, nil
	}
	return 0, true, fmt.Errorf("params.%s 类型非法: %T（期望数字）", k, v)
}

// RenderMarkdown 生成时间线报告。
//
// 为什么单独写而不复用 diff.Compare？
//
//	diff.Compare 解决的是"两个快照之间的差异"，而场景报告要的是
//	"按时间顺序发生了什么"。后者需要阶段语义，前者只需要集合差。
func (r *RunResult) RenderMarkdown() string {
	var b strings.Builder

	fmt.Fprintf(&b, "# 场景执行报告：%s\n\n", r.Scenario)
	if r.Description != "" {
		fmt.Fprintf(&b, "> %s\n\n", r.Description)
	}
	fmt.Fprintf(&b, "- 开始时间：%s\n", r.StartedAt.Format(time.RFC3339))
	fmt.Fprintf(&b, "- 结束时间：%s\n", r.EndedAt.Format(time.RFC3339))
	fmt.Fprintf(&b, "- 总耗时　：%s\n\n", r.EndedAt.Sub(r.StartedAt).Round(time.Millisecond))

	b.WriteString("## 时间线\n\n")
	b.WriteString("| # | 阶段 | 动作 | 耗时 | 结果 |\n")
	b.WriteString("|---|---|---|---|---|\n")
	for _, s := range r.Stages {
		result := s.Desc
		if s.Error != "" {
			result = "❌ " + s.Error
		} else if result == "" {
			result = "-"
		}
		fmt.Fprintf(&b, "| %d | %s | %s | %s | %s |\n",
			s.Index+1, s.Name, s.Action,
			s.Duration.Round(time.Millisecond), escapePipe(result))
	}

	return b.String()
}

// escapePipe 转义 Markdown 表格里的竖线，避免破坏表格结构
func escapePipe(s string) string {
	return strings.ReplaceAll(s, "|", "\\|")
}
