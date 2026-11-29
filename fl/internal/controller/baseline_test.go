package controller

import (
	"context"
	"testing"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 本文件守 baseline.go + inject.go 里那些不碰集群的判断。
//
// 真正「从 Pending 跑到终态」的路径由 envtest_baseline_test.go 覆盖
// （fake client 下 generation 恒为 0，跑不出真实的状态机），
// 这里只钉住单点的语义。

// ---------- 修复 ④：PhaseBaseline 必须真的出现 ----------

// TestBaselinePhaseIsWritten 验证进入采样前 status.phase 变成 Baseline。
func TestBaselinePhaseIsWritten(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhasePending, nil)
	r, c := newTestReconciler(t, rt)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faultlab", Name: "t1"}}

	// 第一轮：只把 phase 写成 Baseline 并 requeue（不采样）。
	res, err := r.Reconcile(context.Background(), req)
	if err != nil {
		t.Fatalf("第一轮 Reconcile: %v", err)
	}
	if res.IsZero() {
		t.Fatal("写完 Baseline 必须 requeue，否则状态机停在这里，永远不会采样")
	}

	var mid resiliencev1alpha1.ResilienceTest
	if err := c.Get(context.Background(), req.NamespacedName, &mid); err != nil {
		t.Fatalf("读回: %v", err)
	}
	if mid.Status.Phase != resiliencev1alpha1.PhaseBaseline {
		t.Fatalf("采样前 phase 必须是 Baseline，实际 %q", mid.Status.Phase)
	}

	// 第二轮：集群里没有 Pod → markInconclusive 终态。
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("第二轮 Reconcile: %v", err)
	}

	var got resiliencev1alpha1.ResilienceTest
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("读回: %v", err)
	}
	if got.Status.Phase != resiliencev1alpha1.PhaseFailed {
		t.Errorf("没有匹配 Pod 时 Phase 应为 Failed，实际 %q", got.Status.Phase)
	}
	if got.Status.Verdict != resiliencev1alpha1.VerdictInconclusive {
		t.Errorf("没有匹配 Pod 时 Verdict 应为 Inconclusive，实际 %q", got.Status.Verdict)
	}
	if apimeta.FindStatusCondition(got.Status.Conditions, ConditionCompleted) == nil {
		t.Error("终态必须写 Completed condition")
	}
}

// TestParseOptionalDuration 验证可选时长字段的解析。
//
// 这个函数是为了修一个真 bug 而生的：
//
//	原实现直接 time.ParseDuration(rt.Spec.Fault.Delay)
//	而 02-tolerates-loss.yaml 只配了 loss，delay 是空字符串
//	→ time.ParseDuration("") 返回 error "time: invalid duration """
//	→ 「纯丢包」这个最基础的场景完全跑不起来。
//
// 所以核心用例是【空字符串必须返回 0 而不是 error】。
func TestParseOptionalDuration(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    time.Duration
		wantErr bool
	}{
		{name: "空字符串是合法的（纯丢包场景）", in: "", want: 0},
		{name: "毫秒", in: "200ms", want: 200 * time.Millisecond},
		{name: "秒", in: "2s", want: 2 * time.Second},
		{name: "零值", in: "0ms", want: 0},
		{name: "非法格式应报错", in: "abc", wantErr: true},
		{name: "缺单位应报错", in: "200", wantErr: true},
		{name: "负值语法上合法（语义由 CRD pattern 拦）", in: "-5ms", want: -5 * time.Millisecond},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseOptionalDuration(tt.in)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("输入 %q 应报错，实际得到 %v", tt.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("输入 %q 不应报错: %v", tt.in, err)
			}
			if got != tt.want {
				t.Errorf("输入 %q 得到 %v，期望 %v", tt.in, got, tt.want)
			}
		})
	}
}
