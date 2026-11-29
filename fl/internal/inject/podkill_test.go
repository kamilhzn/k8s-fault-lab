package inject

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// newPod 构造一个带标签的测试 Pod。
func newPod(ns, name string, labels map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
			Labels:    labels,
		},
	}
}

// TestPodKillRefusesEmptySelector 是最高优先级的一条测试。
//
// selector 为空时 K8s API 会匹配该命名空间的**全部 Pod**。
// 一次手滑 `fl inject podkill -n prod` 就等于把整个生产环境删空。
// 这个防护绝不能只靠 code review 保证——必须有测试钉死。
func TestPodKillRefusesEmptySelector(t *testing.T) {
	// 放 3 个 Pod 进去：如果校验失守，它们会被删掉，测试就能发现
	cs := fake.NewSimpleClientset(
		newPod("faultlab", "p1", map[string]string{"app": "probe"}),
		newPod("faultlab", "p2", map[string]string{"app": "probe"}),
		newPod("faultlab", "p3", map[string]string{"app": "other"}),
	)

	_, err := PodKill(context.Background(), cs, PodKillOptions{
		Namespace:     "faultlab",
		LabelSelector: "", // ★ 空选择器
	})
	if err == nil {
		t.Fatal("空 selector 必须被拒绝，但执行成功了")
	}
	if !strings.Contains(err.Error(), "拒绝执行") {
		t.Errorf("错误信息应明确拒绝，实际: %v", err)
	}

	// 双重保险：确认一个 Pod 都没被删
	list, _ := cs.CoreV1().Pods("faultlab").List(context.Background(), metav1.ListOptions{})
	if len(list.Items) != 3 {
		t.Errorf("空 selector 却删掉了 Pod：剩余 %d 个，期望 3 个", len(list.Items))
	}
}

// TestPodKillRefusesEmptyNamespace 验证 namespace 校验。
func TestPodKillRefusesEmptyNamespace(t *testing.T) {
	cs := fake.NewSimpleClientset()
	_, err := PodKill(context.Background(), cs, PodKillOptions{
		Namespace:     "",
		LabelSelector: "app=probe",
	})
	if err == nil || !strings.Contains(err.Error(), "namespace") {
		t.Errorf("空 namespace 应报错，实际: %v", err)
	}
}

// TestPodKillDryRun 验证 dry-run 只列目标、不真删。
//
// 这是工具的默认行为（cmd 层 !*yes → DryRun=true），
// 所以它是日常使用最频繁的路径，必须保证绝对安全。
func TestPodKillDryRun(t *testing.T) {
	cs := fake.NewSimpleClientset(
		newPod("faultlab", "probe-a", map[string]string{"app": "probe"}),
		newPod("faultlab", "probe-b", map[string]string{"app": "probe"}),
		newPod("faultlab", "other-c", map[string]string{"app": "other"}),
	)

	res, err := PodKill(context.Background(), cs, PodKillOptions{
		Namespace:     "faultlab",
		LabelSelector: "app=probe",
		DryRun:        true,
	})
	if err != nil {
		t.Fatalf("unexpected: %v", err)
	}

	if len(res.Targets) != 2 {
		t.Errorf("应匹配 2 个 Pod，实际 %d: %v", len(res.Targets), res.Targets)
	}
	if len(res.Deleted) != 0 {
		t.Errorf("dry-run 不应删除任何 Pod，实际删了 %v", res.Deleted)
	}
	if !res.DryRun {
		t.Error("结果里 DryRun 应为 true")
	}

	list, _ := cs.CoreV1().Pods("faultlab").List(context.Background(), metav1.ListOptions{})
	if len(list.Items) != 3 {
		t.Errorf("dry-run 后应剩 3 个 Pod，实际 %d", len(list.Items))
	}
}

// TestPodKillJustOne 验证 one=true 只删第一个。
//
// 级联场景里"只杀一个副本"是关键语义：
// 杀全部无法区分"是容量不足还是流量转移"，杀一个才能观察重建。
func TestPodKillJustOne(t *testing.T) {
	cs := fake.NewSimpleClientset(
		newPod("faultlab", "probe-a", map[string]string{"app": "probe"}),
		newPod("faultlab", "probe-b", map[string]string{"app": "probe"}),
		newPod("faultlab", "probe-c", map[string]string{"app": "probe"}),
	)

	res, err := PodKill(context.Background(), cs, PodKillOptions{
		Namespace:     "faultlab",
		LabelSelector: "app=probe",
		JustOne:       true,
	})
	if err != nil {
		t.Fatalf("unexpected: %v", err)
	}

	if len(res.Deleted) != 1 {
		t.Errorf("JustOne 应只删 1 个，实际删了 %d: %v", len(res.Deleted), res.Deleted)
	}
	// Targets 仍然记录全部命中目标，这是设计意图：
	// 报告里要说明"匹配了 3 个，实际删了 1 个"
	if len(res.Targets) != 3 {
		t.Errorf("Targets 应记录全部 3 个命中目标，实际 %d", len(res.Targets))
	}

	list, _ := cs.CoreV1().Pods("faultlab").List(context.Background(), metav1.ListOptions{})
	if len(list.Items) != 2 {
		t.Errorf("应剩 2 个 Pod，实际 %d", len(list.Items))
	}
}

// TestPodKillNoMatch 验证 selector 匹配不到时的错误。
//
// 这条比看上去重要：kubectl delete -l 匹配不到会静默成功，
// 用户以为杀成功了，实际上后面所有观测数据都是无效的。
// 主动报错能避免"实验跑完才发现目标根本不存在"。
func TestPodKillNoMatch(t *testing.T) {
	cs := fake.NewSimpleClientset(
		newPod("faultlab", "p1", map[string]string{"app": "other"}),
	)

	_, err := PodKill(context.Background(), cs, PodKillOptions{
		Namespace:     "faultlab",
		LabelSelector: "app=probe",
	})
	if err == nil {
		t.Fatal("匹配不到 Pod 时应报错")
	}
	if !strings.Contains(err.Error(), "没有匹配") {
		t.Errorf("错误信息应说明无匹配，实际: %v", err)
	}
}

// TestPodKillGracePeriod 验证 grace 传递到 DeleteOptions。
//
// fake clientset 的事件记录里能看到实际下发的删除选项，
// 借此断言"grace=0 真的变成了 0 秒强杀"，而不是被 API 默认值 30 覆盖。
func TestPodKillGracePeriod(t *testing.T) {
	t.Run("grace=0 强杀", func(t *testing.T) {
		cs := fake.NewSimpleClientset(
			newPod("faultlab", "probe-a", map[string]string{"app": "probe"}),
		)
		if _, err := PodKill(context.Background(), cs, PodKillOptions{
			Namespace:     "faultlab",
			LabelSelector: "app=probe",
			GracePeriod:   0,
		}); err != nil {
			t.Fatalf("unexpected: %v", err)
		}

		// 从 fake client 的动作记录里取出 delete 的 options
		var found bool
		for _, act := range cs.Actions() {
			if act.GetVerb() != "delete" {
				continue
			}
			del, ok := act.(interface{ GetDeleteOptions() metav1.DeleteOptions })
			if !ok {
				continue
			}
			opts := del.GetDeleteOptions()
			if opts.GracePeriodSeconds == nil {
				t.Fatal("GracePeriodSeconds 为 nil，会被 API 默认成 30 秒")
			}
			if *opts.GracePeriodSeconds != 0 {
				t.Errorf("GracePeriodSeconds=%d, want 0", *opts.GracePeriodSeconds)
			}
			found = true
		}
		if !found {
			t.Error("没有捕获到 delete 动作")
		}
	})

	t.Run("grace=30 优雅删除", func(t *testing.T) {
		cs := fake.NewSimpleClientset(
			newPod("faultlab", "probe-a", map[string]string{"app": "probe"}),
		)
		if _, err := PodKill(context.Background(), cs, PodKillOptions{
			Namespace:     "faultlab",
			LabelSelector: "app=probe",
			GracePeriod:   30,
		}); err != nil {
			t.Fatalf("unexpected: %v", err)
		}
		// 只要不 panic 且没报错即可；具体值在上一个子测试已覆盖逻辑
	})
}

// TestPodKillOnlyTargetsNamespace 验证不会跨命名空间误伤。
//
// 同名 selector 在别的 namespace 也存在时，绝不能连带删除。
func TestPodKillOnlyTargetsNamespace(t *testing.T) {
	cs := fake.NewSimpleClientset(
		newPod("faultlab", "p1", map[string]string{"app": "probe"}),
		newPod("production", "p2", map[string]string{"app": "probe"}), // 同名标签，不同 ns
	)

	res, err := PodKill(context.Background(), cs, PodKillOptions{
		Namespace:     "faultlab",
		LabelSelector: "app=probe",
		JustOne:       true,
	})
	if err != nil {
		t.Fatalf("unexpected: %v", err)
	}
	if len(res.Deleted) != 1 {
		t.Errorf("应只删 1 个，实际 %v", res.Deleted)
	}

	// production 里的必须还在
	list, _ := cs.CoreV1().Pods("production").List(context.Background(), metav1.ListOptions{})
	if len(list.Items) != 1 {
		t.Errorf("跨命名空间误伤！production 剩 %d 个 Pod", len(list.Items))
	}
}

// TestPodKillResultTimestamps 验证结果里带了时间戳。
//
// 报告要把动作钉在时间线上，没有 At 就无法关联观测数据。
func TestPodKillResultTimestamps(t *testing.T) {
	cs := fake.NewSimpleClientset(
		newPod("faultlab", "p1", map[string]string{"app": "probe"}),
	)
	before := time.Now()
	res, err := PodKill(context.Background(), cs, PodKillOptions{
		Namespace:     "faultlab",
		LabelSelector: "app=probe",
		DryRun:        true,
	})
	if err != nil {
		t.Fatalf("unexpected: %v", err)
	}
	if res.At.Before(before) || res.At.After(time.Now()) {
		t.Errorf("At=%v 不在合理时间范围内", res.At)
	}
}
