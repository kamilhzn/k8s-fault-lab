package scenarios

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestBuildExecutorParams 验证每个 action 的参数解析与默认值。
//
// 这里不碰集群、不碰文件——buildExecutor 只做"Stage → Executor"的翻译，
// 是纯函数，所以能测得很彻底。
//
// 重点保护的是默认值语义：
//   - podkill 的 grace 缺失 → 30 秒（不是 0！0 是强杀）
//   - netem 的 delay 缺失   → 100ms
//
// 这两条都是曾经出过事故/差点出事故的地方。
func TestBuildExecutorParams(t *testing.T) {
	r := &Runner{}

	t.Run("wait 必须给 duration", func(t *testing.T) {
		_, err := r.buildExecutor(Stage{Name: "w", Action: "wait"}, 0)
		if err == nil {
			t.Fatal("wait 缺 duration 应报错")
		}
		if !strings.Contains(err.Error(), "stages[0]") {
			t.Errorf("错误应带下标定位，实际: %v", err)
		}
	})

	t.Run("wait 正常构造", func(t *testing.T) {
		ex, err := r.buildExecutor(Stage{Name: "w", Action: "wait", Duration: "5s"}, 0)
		if err != nil {
			t.Fatalf("unexpected: %v", err)
		}
		a, ok := ex.(waitAction)
		if !ok {
			t.Fatalf("类型应为 waitAction，实际 %T", ex)
		}
		if a.d != 5*time.Second {
			t.Errorf("d=%v, want 5s", a.d)
		}
	})

	t.Run("podkill 缺省 grace 应为 30 而非 0", func(t *testing.T) {
		// 0 在 PodKill 里意味着"宽限期 0 秒 = 立即强杀"。
		// 如果这里默认成 0，用户只是忘了写 grace 就会得到比预期
		// 激进得多的删除行为——这是语义安全事故，必须钉死。
		ex, err := r.buildExecutor(Stage{Name: "k", Action: "podkill"}, 1)
		if err != nil {
			t.Fatalf("unexpected: %v", err)
		}
		a, ok := ex.(podkillAction)
		if !ok {
			t.Fatalf("类型应为 podkillAction，实际 %T", ex)
		}
		if a.grace != 30 {
			t.Errorf("缺省 grace=%d, want 30", a.grace)
		}
		if a.one {
			t.Error("缺省 one 应为 false")
		}
	})

	t.Run("podkill 显式 grace=0 应保留 0", func(t *testing.T) {
		// 这是 getInt64Opt 双返回值的意义：区分"用户写了 0"和"用户没写"
		ex, err := r.buildExecutor(Stage{
			Action: "podkill",
			Params: map[string]any{"grace": 0, "one": true},
		}, 0)
		if err != nil {
			t.Fatalf("unexpected: %v", err)
		}
		a := ex.(podkillAction)
		if a.grace != 0 {
			t.Errorf("显式 grace=0 被改成了 %d", a.grace)
		}
		if !a.one {
			t.Error("one 应为 true")
		}
	})

	t.Run("netem 缺 delay 和 loss 应报错而非用默认值", func(t *testing.T) {
		// 这里曾经断言"缺省 delay=100ms"。后来改了设计：
		// 故障注入工具绝不能在用户没要求的情况下注入故障。
		// 写 `action: netem` 却一个参数都不给，正确行为是报错，
		// 而不是静默注入 100ms ——后者会让报告和现实不符。
		_, err := r.buildExecutor(Stage{Action: "netem", Duration: "10s"}, 0)
		if err == nil {
			t.Fatal("既无 delay 也无 loss 应报错")
		}
		if !strings.Contains(err.Error(), "至少要指定") {
			t.Errorf("错误信息应说明缺参数，实际: %v", err)
		}
	})

	t.Run("netem 只给 delay 时 jitter 为 0", func(t *testing.T) {
		ex, err := r.buildExecutor(Stage{
			Action:   "netem",
			Duration: "10s",
			Params:   map[string]any{"delay": "100ms"},
		}, 0)
		if err != nil {
			t.Fatalf("unexpected: %v", err)
		}
		a := ex.(netemAction)
		if a.jitter != 0 {
			t.Errorf("未指定 jitter 时应为 0，实际 %v", a.jitter)
		}
	})

	t.Run("netem 显式参数覆盖默认值", func(t *testing.T) {
		ex, err := r.buildExecutor(Stage{
			Action:   "netem",
			Duration: "30s",
			Params:   map[string]any{"delay": "200ms", "jitter": "50ms"},
		}, 0)
		if err != nil {
			t.Fatalf("unexpected: %v", err)
		}
		a := ex.(netemAction)
		if a.delay != 200*time.Millisecond || a.jitter != 50*time.Millisecond {
			t.Errorf("delay=%v jitter=%v, want 200ms/50ms", a.delay, a.jitter)
		}
	})

	t.Run("netem 参数写错要报错而不是静默用默认值", func(t *testing.T) {
		// 用户写 delay: 200（数字而非 "200ms" 字符串）时会走到
		// "!ok → 用默认 100ms" 的分支，行为是静默降级。
		// 这里断言 delay: "abc"（是字符串但解析不了）必须报错。
		_, err := r.buildExecutor(Stage{
			Action:   "netem",
			Duration: "10s",
			Params:   map[string]any{"delay": "abc"},
		}, 0)
		if err == nil {
			t.Fatal("非法 delay 应报错")
		}
	})

	t.Run("recover 需要 duration", func(t *testing.T) {
		if _, err := r.buildExecutor(Stage{Action: "recover"}, 0); err == nil {
			t.Error("recover 缺 duration 应报错")
		}
	})

	t.Run("未知 action 报错", func(t *testing.T) {
		_, err := r.buildExecutor(Stage{Action: "dns"}, 0)
		if err == nil || !strings.Contains(err.Error(), "未知 action") {
			t.Errorf("应报未知 action，实际: %v", err)
		}
	})
}

// TestGetBool 覆盖 YAML 反序列化的各种类型形态。
//
// 为什么需要它：yaml.v3 会把 true 解析成 bool，但有人可能写成 "true" 字符串；
// 更常见的是写 1/0。这些都应该被正确识别，而完全非法的类型必须报错
// ——静默返回 false 会让 one:true 变成杀全部 Pod 或一个都不杀。
func TestGetBool(t *testing.T) {
	tests := []struct {
		name    string
		m       map[string]any
		want    bool
		wantErr bool
	}{
		{"nil map", nil, false, false},
		{"键不存在", map[string]any{}, false, false},
		{"bool true", map[string]any{"one": true}, true, false},
		{"bool false", map[string]any{"one": false}, false, false},
		{"字符串 true", map[string]any{"one": "true"}, true, false},
		{"字符串 false", map[string]any{"one": "false"}, false, false},
		{"int 1", map[string]any{"one": 1}, true, false},
		{"int 0", map[string]any{"one": 0}, false, false},
		{"非法字符串", map[string]any{"one": "maybe"}, false, true},
		{"非法类型", map[string]any{"one": []string{"x"}}, false, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := getBool(tt.m, "one")
			if tt.wantErr {
				if err == nil {
					t.Fatalf("期望报错，实际 nil（返回 %v）", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// TestGetInt64Opt 重点验证"键是否存在"这个第二返回值。
//
// 它就是 grace 默认值能安全工作的基础：
// 没有它就无法区分"用户写了 0"和"用户没写"。
func TestGetInt64Opt(t *testing.T) {
	tests := []struct {
		name   string
		m      map[string]any
		want   int64
		wantOK bool
		isErr  bool
	}{
		{"nil map", nil, 0, false, false},
		{"键不存在", map[string]any{}, 0, false, false},
		{"int", map[string]any{"grace": 30}, 30, true, false},
		{"int64", map[string]any{"grace": int64(15)}, 15, true, false},
		{"float64（yaml 常见）", map[string]any{"grace": float64(20)}, 20, true, false},
		{"字符串数字", map[string]any{"grace": "10"}, 10, true, false},
		{"显式零值", map[string]any{"grace": 0}, 0, true, false},
		{"非法字符串", map[string]any{"grace": "abc"}, 0, true, true},
		{"非法类型", map[string]any{"grace": true}, 0, true, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok, err := getInt64Opt(tt.m, "grace")
			if tt.isErr {
				if err == nil {
					t.Fatal("期望报错，实际 nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected: %v", err)
			}
			if ok != tt.wantOK {
				t.Errorf("ok=%v, want %v", ok, tt.wantOK)
			}
			if got != tt.want {
				t.Errorf("got=%d, want %d", got, tt.want)
			}
		})
	}
}

// TestWaitAction 验证 wait 能被 context 打断。
//
// 这条测试的实际意义：场景跑起来可能要好几分钟，
// 用户中途 Ctrl+C 必须立刻退出，而不是等 wait 睡完。
func TestWaitAction(t *testing.T) {
	t.Run("正常等待", func(t *testing.T) {
		start := time.Now()
		desc, err := waitAction{d: 20 * time.Millisecond}.Run(context.Background(), &Env{})
		if err != nil {
			t.Fatalf("unexpected: %v", err)
		}
		if elapsed := time.Since(start); elapsed < 20*time.Millisecond {
			t.Errorf("实际只等了 %v，不足 20ms", elapsed)
		}
		if !strings.Contains(desc, "等待") {
			t.Errorf("描述异常: %q", desc)
		}
	})

	t.Run("被 context 取消", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()

		start := time.Now()
		// 睡 5 秒，但 10ms 后就该被打断
		_, err := waitAction{d: 5 * time.Second}.Run(ctx, &Env{})
		if err == nil {
			t.Fatal("context 取消时应返回错误")
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Errorf("取消后仍耗时 %v，说明没响应 ctx.Done()", elapsed)
		}
	})
}

// TestRenderMarkdown 验证报告结构。
//
// 断言"包含关键片段"而不是整串比对：
// 报告是给人看的，格式微调（多一个空格）不该让测试红，
// 但阶段丢失、错误没渲染、表格被竖线破坏必须红。
func TestRenderMarkdown(t *testing.T) {
	start := time.Now()
	res := &RunResult{
		Scenario:    "cascade-failure",
		Description: "级联故障演示",
		StartedAt:   start,
		EndedAt:     start.Add(42 * time.Second),
		Stages: []StageResult{
			{Index: 0, Name: "注入延迟", Action: "netem", Duration: 30 * time.Second, Desc: "成功"},
			{Index: 1, Name: "杀 Pod", Action: "podkill", Duration: time.Second, Error: "没有匹配的 Pod"},
		},
	}

	md := res.RenderMarkdown()

	for _, want := range []string{
		"# 场景执行报告：cascade-failure",
		"级联故障演示",
		"## 时间线",
		"| 1 | 注入延迟 | netem |",
		"❌ 没有匹配的 Pod",
		"42s", // 总耗时（Round 到 ms）
	} {
		if !strings.Contains(md, want) {
			t.Errorf("报告缺少片段 %q\n---\n%s", want, md)
		}
	}
}

// TestEscapePipe 保护 Markdown 表格结构。
//
// 真实触发场景：错误信息里带 selector，形如
//
//	"没有匹配 namespace=faultlab 匹配 app=probe|x 的 Pod"
//
// 或者 diff 输出里带 |。不转义会让整张表错位。
func TestEscapePipe(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"普通文本", "普通文本"},
		{"a|b", `a\|b`},
		{"a|b|c", `a\|b\|c`},
		{"无竖线", "无竖线"},
		{"", ""},
	}
	for _, tt := range tests {
		if got := escapePipe(tt.in); got != tt.want {
			t.Errorf("escapePipe(%q)=%q, want %q", tt.in, got, tt.want)
		}
	}
}
