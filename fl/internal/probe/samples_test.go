package probe

import (
	"os"
	"testing"

	"sigs.k8s.io/yaml"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// TestSampleCRExpressionsAreValid 验证 config/samples 里每个表达式都能编译。
//
// 为什么值得放在 probe 包的测试里：这三份 YAML 是用户复制粘贴的模板。
// 如果某个表达式写错了（变量名拼错、类型不匹配），用户 apply 之后
// 会得到一个「假设不成立」的结论，而不是「你的表达式写错了」——
// 那会让他去排查一个根本不存在的问题。
func TestSampleCRExpressionsAreValid(t *testing.T) {
	files := []string{
		"../../config/samples/01-tolerates-latency.yaml",
		"../../config/samples/02-tolerates-loss.yaml",
		"../../config/samples/03-fail-fast-demo.yaml",
	}

	loaded := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("读取 %s: %v", f, err)
		}
		var rt resiliencev1alpha1.ResilienceTest
		if err := yaml.UnmarshalStrict(b, &rt); err != nil {
			t.Errorf("%s 无法解析成 ResilienceTest: %v", f, err)
			continue
		}
		if len(rt.Spec.Hypothesis) == 0 {
			t.Errorf("%s 没有任何假设", f)
		}
		for _, h := range rt.Spec.Hypothesis {
			if err := ValidateExpression(h.Expression); err != nil {
				t.Errorf("%s 的假设 %q 表达式非法: %v", f, h.Name, err)
			}
		}
		loaded++
	}
	if loaded != len(files) {
		t.Errorf("只加载了 %d/%d 个样例", loaded, len(files))
	}
}
