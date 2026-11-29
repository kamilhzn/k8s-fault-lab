package scenarios

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTempYAML 把 YAML 文本写进临时文件并返回路径。
//
// 两个细节：
//  1. t.TempDir() 会自动清理，不会在仓库里留垃圾文件；
//     每个子测试拿到独立目录，互不干扰。
//  2. t.Helper() 让断言失败时报的行号指向调用处，
//     否则你会看到"scenario_test.go:15 失败"却不知道是哪个用例。
func writeTempYAML(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "scenario.yaml")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("写入临时文件失败: %v", err)
	}
	return p
}

// TestLoadValid 验证一个合法场景能被完整解析出来。
//
// 为什么每个字段都要断言？因为 YAML tag 写错时，
// yaml.Unmarshal 不会报错——它只会把字段留成零值。
// 只断言"没报错"是测不出这个问题的。
func TestLoadValid(t *testing.T) {
	const doc = `
apiVersion: faultlab/v1
kind: Scenario
metadata:
  name: cascade-failure
  description: 延迟升高导致 Pod 重启
spec:
  namespace: faultlab
  selector: app=probe
  stages:
    - name: 注入网络延迟
      action: netem
      duration: 30s
      params:
        delay: 200ms
        jitter: 50ms
    - name: 杀掉一个 Pod
      action: podkill
      params:
        one: true
`
	s, err := Load(writeTempYAML(t, doc))
	if err != nil {
		t.Fatalf("合法场景不应报错，实际: %v", err)
	}

	if s.APIVersion != "faultlab/v1" {
		t.Errorf("APIVersion=%q, want %q", s.APIVersion, "faultlab/v1")
	}
	if s.Kind != "Scenario" {
		t.Errorf("Kind=%q, want Scenario", s.Kind)
	}
	if s.Metadata.Name != "cascade-failure" {
		t.Errorf("Metadata.Name=%q", s.Metadata.Name)
	}
	if s.Metadata.Description == "" {
		t.Error("Metadata.Description 未解析出来（检查 yaml tag）")
	}
	if s.Spec.Namespace != "faultlab" {
		t.Errorf("Spec.Namespace=%q", s.Spec.Namespace)
	}
	if s.Spec.Selector != "app=probe" {
		t.Errorf("Spec.Selector=%q", s.Spec.Selector)
	}

	if len(s.Spec.Stages) != 2 {
		t.Fatalf("阶段数=%d, want 2", len(s.Spec.Stages))
	}

	st := s.Spec.Stages[0]
	if st.Name != "注入网络延迟" || st.Action != "netem" || st.Duration != "30s" {
		t.Errorf("stages[0] 解析错误: %+v", st)
	}
	// params 是 map[string]any，YAML 里的 200ms 没加引号会被当成字符串
	if got := st.Params["delay"]; got != "200ms" {
		t.Errorf("stages[0].params.delay=%v(%T), want \"200ms\"", got, got)
	}
	// 关键：YAML 里的 true 必须解析成 bool，而不是字符串 "true"
	// 这条断言保护的是 runner 里 getBool 的前提假设
	if got := s.Spec.Stages[1].Params["one"]; got != true {
		t.Errorf("stages[1].params.one=%v(%T), want bool true", got, got)
	}
}

// TestLoadInvalid 覆盖所有校验分支。
//
// 这是表驱动测试最典型的用法：一条用例 = 一个错误分支。
// 新增校验规则时，只需在表里加一行。
func TestLoadInvalid(t *testing.T) {
	tests := []struct {
		name    string
		doc     string
		wantErr string // 期望错误信息包含的子串
	}{
		{
			name: "空文件",
			doc:  ``,
			// 空 YAML 解析后全零值，第一个校验（namespace）就会拦下
			wantErr: "namespace",
		},
		{
			name: "YAML 语法错误",
			doc:  "spec:\n  namespace: faultlab\n   selector: [\n",
			// 缩进错乱 → 解析失败，错误信息来自 yaml 库
			wantErr: "解析 YAML 失败",
		},
		{
			name: "缺 namespace",
			doc: `
spec:
  selector: app=probe
  stages:
    - {name: a, action: wait, duration: 1s}
`,
			wantErr: "namespace",
		},
		{
			name: "缺 selector",
			doc: `
spec:
  namespace: faultlab
  stages:
    - {name: a, action: wait, duration: 1s}
`,
			wantErr: "selector",
		},
		{
			name: "缺 stages",
			doc: `
spec:
  namespace: faultlab
  selector: app=probe
`,
			wantErr: "stages",
		},
		{
			name: "stage 缺 action",
			doc: `
spec:
  namespace: faultlab
  selector: app=probe
  stages:
    - {name: a, duration: 1s}
`,
			wantErr: "action",
		},
		{
			// 这个用例最有价值：防止用户手滑写 action: netme
			// 而 runner 里静默跳过
			name: "未知 action",
			doc: `
spec:
  namespace: faultlab
  selector: app=probe
  stages:
    - {name: a, action: netme, duration: 1s}
`,
			wantErr: "不支持",
		},
		{
			name: "duration 非法",
			doc: `
spec:
  namespace: faultlab
  selector: app=probe
  stages:
    - {name: a, action: wait, duration: 30秒}
`,
			wantErr: "duration",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeTempYAML(t, tt.doc))
			if err == nil {
				t.Fatalf("期望报错（含 %q），但返回 nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("错误信息不含 %q，实际: %v", tt.wantErr, err)
			}
		})
	}
}

// TestLoadMissingFile 验证文件不存在时的错误包装（%w 保持错误链）。
func TestLoadMissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "不存在.yaml"))
	if err == nil {
		t.Fatal("文件不存在时应报错")
	}
	if !strings.Contains(err.Error(), "读取场景文件失败") {
		t.Errorf("错误信息应说明是读取失败，实际: %v", err)
	}
}

// TestValidateDirect 直接构造结构体测校验，不经过文件 I/O。
//
// 当被测逻辑本身是纯函数时，绕开 I/O 能让测试更快、意图更清晰。
// Load 的测试关心"文件怎么读进来"，这个测试只关心"规则对不对"。
func TestValidateDirect(t *testing.T) {
	valid := Scenario{
		Spec: Spec{
			Namespace: "faultlab",
			Selector:  "app=probe",
			Stages:    []Stage{{Name: "a", Action: "wait", Duration: "1s"}},
		},
	}

	t.Run("合法场景通过", func(t *testing.T) {
		if err := valid.Validate(); err != nil {
			t.Errorf("不应报错: %v", err)
		}
	})

	t.Run("duration 为空是允许的", func(t *testing.T) {
		// podkill / netem 的可选 duration 场景：空字符串应当放行，
		// 由 buildExecutor 决定是否必须
		s := valid
		s.Spec.Stages = []Stage{{Name: "kill", Action: "podkill"}}
		if err := s.Validate(); err != nil {
			t.Errorf("duration 为空不应在这里报错: %v", err)
		}
	})

	t.Run("四个 action 全部合法", func(t *testing.T) {
		for _, a := range []string{"wait", "podkill", "netem", "recover"} {
			s := valid
			s.Spec.Stages = []Stage{{Name: a, Action: a, Duration: "1s"}}
			if err := s.Validate(); err != nil {
				t.Errorf("action=%s 应合法，实际: %v", a, err)
			}
		}
	})
}
