package scenarios

import (
	"strings"
	"testing"
	"time"

	"faultlab/fl/internal/inject"
)

// 本文件验证 executor 把字段翻译成 inject.NetemOption 的过程。
//
// 为什么测 option() 而不是 Run()？
//
//	Run() 会真的调 inject.Netem → UpdateEphemeralContainers → 轮询等容器 Running。
//	用 fake client 跑 Run() 会卡在轮询里（fake client 不会让容器变成 Running），
//	测试一挂就是 90 秒超时。这不是测试写得不好，是**被测函数没被正确切分**。
//
//	把"决策"（构造什么选项）和"副作用"（真的去下发）分开之后：
//	  - option() 是纯函数 → 毫秒级、无依赖、覆盖全部字段
//	  - Run() 只剩接线逻辑 → 真集群验证，属于集成测试范畴
//
// 这个重构本身就是 Day6 最值得写进简历的一条：为了可测性而重构。

// TestNetemOptionNotDryRun 验证场景里的注入是"真注入"。
//
// 修复前 netemAction.Run 内联写死了 DryRun: true，
// 导致场景文件跑完，报告写着"注入网络延迟"，
// 但 tc 规则一条都没下发 —— 延迟根本没变。
//
// 这种 bug 编译器不管、vet 不管，只有真跑一遍或逐字段追溯才会暴露。
func TestNetemOptionNotDryRun(t *testing.T) {
	env := &Env{Scenario: &Scenario{
		Spec: Spec{Namespace: "faultlab", Selector: "app=probe"},
	}}

	o := netemAction{delay: 200 * time.Millisecond}.option(env)
	if o.DryRun {
		t.Fatal("场景内的 netem 必须真注入；DryRun=true 会让 tc 规则永远不下发")
	}
}

// TestNetemOptionCarriesNamespaceAndSelector 验证 namespace/selector 透传。
//
// 曾经 recoverAction 传的是 inject.NetemOption{} 空结构体，
// Recover 第一行就因 Namespace=="" 直接返回错误。
func TestNetemOptionCarriesNamespaceAndSelector(t *testing.T) {
	env := &Env{Scenario: &Scenario{
		Spec: Spec{Namespace: "faultlab", Selector: "app=probe"},
	}}

	o := netemAction{}.option(env)
	if o.Namespace != "faultlab" {
		t.Errorf("Namespace=%q, want faultlab", o.Namespace)
	}
	if o.LabelSelector != "app=probe" {
		t.Errorf("LabelSelector=%q, want app=probe", o.LabelSelector)
	}

	r := recoverAction{}.option(env)
	if r.Namespace != "faultlab" {
		t.Errorf("recover.Namespace=%q, want faultlab", r.Namespace)
	}
	if r.LabelSelector != "app=probe" {
		t.Errorf("recover.LabelSelector=%q, want app=probe", r.LabelSelector)
	}
	if r.DryRun {
		t.Error("recover 必须真执行")
	}
}

// TestNetemOptionCarriesLoss 验证 loss 能传下去。
//
// 修复前 netemAction 结构体里没有 loss 字段，Run 里硬编码 Loss: 0，
// 场景文件写 loss: 30 完全无效且不报错。
//
// 这条测试在修复前是**编译失败**的（a.loss undefined），
// 也就是说编译器其实能拦住——前提是你写了这条测试。
func TestNetemOptionCarriesLoss(t *testing.T) {
	env := &Env{Scenario: &Scenario{
		Spec: Spec{Namespace: "faultlab", Selector: "app=probe"},
	}}

	n := netemAction{delay: 100 * time.Millisecond, loss: 30}
	o := n.option(env)
	if o.Loss != 30 {
		t.Errorf("Loss=%v, want 30", o.Loss)
	}
}

// TestValidateStages 验证 dry-run 能查出阶段参数错误。
//
// 这条测试的动机来自一次实测：dry-run 打印的计划看起来正常，
// 加 --yes 跑起来才在第 2 个阶段报错——那时第 1 个阶段已经注入过故障，
// 集群里留下了 tc 规则。
//
// dry-run 的核心承诺是"零副作用地发现所有问题"，
// 所以参数校验必须能在不连集群的情况下完成。
func TestValidateStages(t *testing.T) {
	t.Run("合法场景通过", func(t *testing.T) {
		s := &Scenario{Spec: Spec{
			Namespace: "faultlab",
			Selector:  "app=probe",
			Stages: []Stage{
				{Name: "延迟", Action: "netem", Duration: "30s",
					Params: map[string]any{"delay": "200ms"}},
				{Name: "观察", Action: "wait", Duration: "10s"},
				{Name: "杀 Pod", Action: "podkill", Params: map[string]any{"one": true}},
				{Name: "恢复", Action: "recover", Duration: "5s"},
			},
		}}
		if err := s.ValidateStages(); err != nil {
			t.Errorf("合法场景不应报错: %v", err)
		}
	})

	t.Run("netem 缺参数被发现", func(t *testing.T) {
		s := &Scenario{Spec: Spec{
			Namespace: "faultlab",
			Selector:  "app=probe",
			Stages: []Stage{
				{Name: "好阶段", Action: "wait", Duration: "1s"},
				{Name: "坏阶段", Action: "netem", Duration: "10s"},
			},
		}}
		err := s.ValidateStages()
		if err == nil {
			t.Fatal("netem 缺参数应被 dry-run 拦住")
		}
		// 错误必须能定位到具体阶段
		if !strings.Contains(err.Error(), "stages[1]") {
			t.Errorf("错误应指到 stages[1]，实际: %v", err)
		}
	})

	t.Run("未知 action 被发现", func(t *testing.T) {
		s := &Scenario{Spec: Spec{
			Namespace: "faultlab",
			Selector:  "app=probe",
			Stages:    []Stage{{Name: "x", Action: "dns", Duration: "1s"}},
		}}
		if err := s.ValidateStages(); err == nil {
			t.Error("未知 action 应被发现")
		}
	})
}

// TestNetemOptionAllFields 一次性锚定全部字段，防止将来改结构体时漏接。
func TestNetemOptionAllFields(t *testing.T) {
	env := &Env{Scenario: &Scenario{
		Spec: Spec{Namespace: "ns1", Selector: "app=x"},
	}}

	n := netemAction{
		delay:  150 * time.Millisecond,
		jitter: 20 * time.Millisecond,
		loss:   12.5,
	}
	o := n.option(env)

	want := inject.NetemOption{
		Namespace:     "ns1",
		LabelSelector: "app=x",
		Delay:         150 * time.Millisecond,
		Jitter:        20 * time.Millisecond,
		Loss:          12.5,
		Interface:     "eth0",
		DryRun:        false,
	}
	if o != want {
		t.Errorf("option 字段不匹配\n got: %+v\nwant: %+v", o, want)
	}
}

// TestBuildExecutorCarriesLoss 验证 YAML 里的 loss 能被解析进 action。
//
// 这条覆盖"YAML → Stage.params → buildExecutor → action.loss"整条链路中
// 最容易被忽略的一环：params 是 map[string]any，数字可能是 int 或 float64。
func TestBuildExecutorCarriesLoss(t *testing.T) {
	tests := []struct {
		name string
		loss any
		want float64
	}{
		{"int 30", 30, 30},
		{"float 12.5", 12.5, 12.5},
		{"字符串 \"30\"", "30", 30},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ex, err := (&Runner{}).buildExecutor(Stage{
				Action:   "netem",
				Duration: "10s",
				Params:   map[string]any{"loss": tt.loss},
			}, 0)
			if err != nil {
				t.Fatalf("unexpected: %v", err)
			}
			a, ok := ex.(netemAction)
			if !ok {
				t.Fatalf("类型应为 netemAction，实际 %T", ex)
			}
			if a.loss != tt.want {
				t.Errorf("loss=%v, want %v", a.loss, tt.want)
			}
		})
	}
}

// TestBuildExecutorNetemValidation 覆盖 netem 阶段的参数校验分支。
func TestBuildExecutorNetemValidation(t *testing.T) {
	tests := []struct {
		name    string
		stage   Stage
		wantErr string
	}{
		{
			name:    "缺 duration",
			stage:   Stage{Action: "netem", Params: map[string]any{"delay": "100ms"}},
			wantErr: "duration",
		},
		{
			name:    "既无 delay 也无 loss",
			stage:   Stage{Action: "netem", Duration: "10s"},
			wantErr: "至少要指定",
		},
		{
			name:    "loss 越界",
			stage:   Stage{Action: "netem", Duration: "10s", Params: map[string]any{"loss": 150.0}},
			wantErr: "越界",
		},
		{
			name:    "loss 为负",
			stage:   Stage{Action: "netem", Duration: "10s", Params: map[string]any{"loss": -5.0}},
			wantErr: "越界",
		},
		{
			name:    "delay 非法",
			stage:   Stage{Action: "netem", Duration: "10s", Params: map[string]any{"delay": "abc"}},
			wantErr: "delay",
		},
		{
			name:    "jitter 非法",
			stage:   Stage{Action: "netem", Duration: "10s", Params: map[string]any{"delay": "100ms", "jitter": "xyz"}},
			wantErr: "jitter",
		},
		{
			name: "jitter 单独使用应报错",
			// netem 语法里 jitter 是 delay 的第二个位置参数，
			// 没有 delay 时单独写会被 tc 当成非法参数
			stage:   Stage{Action: "netem", Duration: "10s", Params: map[string]any{"jitter": "50ms"}},
			wantErr: "jitter",
		},
		{
			name:    "loss 类型非法",
			stage:   Stage{Action: "netem", Duration: "10s", Params: map[string]any{"loss": []int{1}}},
			wantErr: "类型非法",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := (&Runner{}).buildExecutor(tt.stage, 0)
			if err == nil {
				t.Fatalf("期望报错（含 %q），实际 nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("错误信息不含 %q，实际: %v", tt.wantErr, err)
			}
		})
	}
}
