package probe

import (
	"os"
	"testing"

	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// TestCRDSchemaHasAllSnapshotFields 验证 CRD 的 status schema 覆盖了
// MetricsSnapshot 的每个字段。
//
// 为什么这条测试重要：CRD 的 yaml 是【手写的】，而 Go 类型也是手写的，
// 两者一旦漂移，表现是「控制器往 status 里写了字段，但 API Server
// 把它静默丢弃」—— kubectl get rt 看不到 P90，而日志里一切正常。
// 这类问题不会报错，只会让人怀疑「是不是没采到数据」。
func TestCRDSchemaHasAllSnapshotFields(t *testing.T) {
	b, err := os.ReadFile("../../config/crd/resiliencetest.yaml")
	if err != nil {
		t.Fatalf("读取 CRD: %v", err)
	}

	var crd apiextv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(b, &crd); err != nil {
		t.Fatalf("CRD 无法解析（schema 结构写错了？）: %v", err)
	}

	if len(crd.Spec.Versions) != 1 {
		t.Fatalf("期望 1 个版本，实际 %d", len(crd.Spec.Versions))
	}
	if crd.Spec.Versions[0].Subresources == nil ||
		crd.Spec.Versions[0].Subresources.Status == nil {
		t.Error("CRD 必须启用 status 子资源 —— 否则 generation 不递增，" +
			"GenerationChangedPredicate 的判据全部失效")
	}

	statusProps := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.
		Properties["status"].Properties

	// 两个快照字段必须存在且字段完整
	for _, field := range []string{"baseline", "duringFault"} {
		snap, ok := statusProps[field]
		if !ok {
			t.Errorf("status.%s 不在 CRD schema 里", field)
			continue
		}
		// 这些是与 MetricsSnapshot 对应的必填字段
		want := []string{
			"errorRate", "latencyP50", "latencyP90", "latencyP99",
			"latencyMax", "latencyMean", "sampleCount", "successCount",
			"failureCount", "transportFailures", "httpFailures",
			"readyReplicas", "at",
		}
		for _, w := range want {
			if _, ok := snap.Properties[w]; !ok {
				t.Errorf("status.%s 缺少字段 %q —— "+
					"Go 里写了但 CRD 不收，API Server 会静默丢弃", field, w)
			}
		}
	}
}
