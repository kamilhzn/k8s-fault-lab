package inject

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// 本文件测 Recover 的安全检查与"部分成功"语义。
//
// 为什么 Recover 也值得测：
// 它看起来只是"删一条 tc 规则"，但它的边界行为决定了多次实验之间
// 会不会互相污染 —— 这正是 W3 Day5 数据里最容易出问题的地方。

// TestRecoverRefusesEmptySelector 空 selector 必须拒绝。
//
// 虽然删 tc 规则破坏性低，但它会同时"修好"所有正在被观测的 Pod，
// 让正在进行的实验数据作废。这类静默破坏比崩溃更难查。
func TestRecoverRefusesEmptySelector(t *testing.T) {
	cs := fake.NewSimpleClientset(
		newPod("faultlab", "p1", map[string]string{"app": "probe"}),
	)
	_, err := Recover(context.Background(), cs, nil, NetemOption{
		Namespace:     "faultlab",
		LabelSelector: "",
	})
	if err == nil {
		t.Fatal("空 selector 必须被拒绝")
	}
	if !strings.Contains(err.Error(), "拒绝执行") {
		t.Errorf("错误信息应明确拒绝，实际: %v", err)
	}
}

// TestRecoverRefusesEmptyNamespace 验证 namespace 校验。
//
// 这条对应一个真实事故：scenarios 层曾经传 NetemOption{} 空结构体，
// 于是 recover 阶段永远报 "namespace 不能为空"，
// 场景跑完 tc 规则全部残留。
func TestRecoverRefusesEmptyNamespace(t *testing.T) {
	cs := fake.NewSimpleClientset()
	_, err := Recover(context.Background(), cs, nil, NetemOption{
		Namespace:     "",
		LabelSelector: "app=probe",
	})
	if err == nil || !strings.Contains(err.Error(), "namespace") {
		t.Errorf("空 namespace 应报错，实际: %v", err)
	}
}

// TestRecoverNoMatch 匹配不到 Pod 时报错。
func TestRecoverNoMatch(t *testing.T) {
	cs := fake.NewSimpleClientset(
		newPod("faultlab", "p1", map[string]string{"app": "other"}),
	)
	_, err := Recover(context.Background(), cs, nil, NetemOption{
		Namespace:     "faultlab",
		LabelSelector: "app=probe",
	})
	if err == nil || !strings.Contains(err.Error(), "没有匹配") {
		t.Errorf("匹配不到应报错，实际: %v", err)
	}
}

// TestRecoverSkipsPodsWithoutEphemeral 验证没有 netchaos 的 Pod 被跳过而非报错。
//
// 语义说明：recover 的目标状态是"网卡上没有 tc 规则"。
// 一个从未注入过的 Pod 本来就是这个状态，跳过去是正确行为——
// 报错会让"3 个副本里只有 1 个被注入过"这种常见情况直接失败。
//
// 修复前的实现虽然也 continue 了，但失败路径会 return err
// 中断整批，导致后面的 Pod 得不到恢复。
func TestRecoverSkipsPodsWithoutEphemeral(t *testing.T) {
	cs := fake.NewSimpleClientset(
		newPod("faultlab", "probe-ap", map[string]string{"app": "probe"}),
		newPod("faultlab", "probe-bq", map[string]string{"app": "probe"}),
	)

	res, err := Recover(context.Background(), cs, nil, NetemOption{
		Namespace:     "faultlab",
		LabelSelector: "app=probe",
		Interface:     "eth0",
	})
	if err != nil {
		t.Fatalf("全部 Pod 都没有 netchaos 时不应报错，实际: %v", err)
	}
	if len(res.Targets) != 0 {
		t.Errorf("没有 netchaos 的 Pod 不应计入 Target，实际 %v", res.Targets)
	}
	if len(res.Fail) != 0 {
		t.Errorf("跳过不是失败，Fail 应为空，实际 %v", res.Fail)
	}
}

// TestRecoverRecordsTerminatedEphemeral 验证已终止的 netchaos 记入 Fail 而非中断。
//
// 为什么这算"失败"而不是"跳过"：
// 容器的 netns 已经随容器销毁，tc 规则确实没了（效果上等于恢复成功），
// 但这个 Pod 后续无法再次注入（临时容器不能删也不能重建），
// 用户必须知道这一点，否则下次注入会莫名其妙失败。
func TestRecoverRecordsTerminatedEphemeral(t *testing.T) {
	terminated := newPod("faultlab", "probe-ap", map[string]string{"app": "probe"})
	terminated.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{
		{
			Name: "netchaos",
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{
					ExitCode: 137,
					Reason:   "OOMKilled",
				},
			},
		},
	}
	// 第二个 Pod 正常（有 Running 的 netchaos 也会尝试 exec，
	// 但 fake client 不支持 exec —— 所以这里只放一个终止的）
	cs := fake.NewSimpleClientset(terminated)

	res, err := Recover(context.Background(), cs, nil, NetemOption{
		Namespace:     "faultlab",
		LabelSelector: "app=probe",
	})
	if err != nil {
		t.Fatalf("unexpected: %v", err)
	}
	if len(res.Fail) != 1 {
		t.Fatalf("终止的 netchaos 应记入 Fail，实际 Fail=%v Target=%v", res.Fail, res.Targets)
	}
	if !strings.Contains(res.Fail[0], "需重建 Pod") {
		t.Errorf("Fail 信息应提示需要重建 Pod，实际: %q", res.Fail[0])
	}
}

// TestRecoverDefaultsInterface 验证 Interface 为空时补 eth0。
//
// 不补的话会生成 "tc qdisc del dev  root"（缺设备名），
// tc 的报错信息极难懂，排查会绕很久。
func TestRecoverDefaultsInterface(t *testing.T) {
	// 没有 netchaos 的 Pod 会跳过，但 interface 默认值在循环前就设好了，
	// 所以这里只断言不 panic、不报错即可（值本身在 netem_test 覆盖）
	cs := fake.NewSimpleClientset(newPod("faultlab", "p1", map[string]string{"app": "probe"}))
	_, err := Recover(context.Background(), cs, nil, NetemOption{
		Namespace:     "faultlab",
		LabelSelector: "app=probe",
		Interface:     "", // 空
	})
	if err != nil {
		t.Fatalf("unexpected: %v", err)
	}
}

// TestNetemRefusesNoFaultParam 验证 netem 拒绝"没有任何故障参数"。
func TestNetemRefusesNoFaultParam(t *testing.T) {
	cs := fake.NewSimpleClientset(newPod("faultlab", "p1", map[string]string{"app": "probe"}))
	_, err := Netem(context.Background(), cs, nil, NetemOption{
		Namespace:     "faultlab",
		LabelSelector: "app=probe",
		// 什么都不给
	})
	if err == nil {
		t.Fatal("没有任何故障参数时应报错")
	}
	if !strings.Contains(err.Error(), "延迟或丢包") {
		t.Errorf("错误信息应说明缺参数，实际: %v", err)
	}
}

// TestNetemDryRunDoesNotTouchCluster 验证 dry-run 不改任何对象。
//
// 这是默认模式（不加 --yes），也是用户最常走的路径。
func TestNetemDryRunDoesNotTouchCluster(t *testing.T) {
	cs := fake.NewSimpleClientset(newPod("faultlab", "probe-ap", map[string]string{"app": "probe"}))

	res, err := Netem(context.Background(), cs, nil, NetemOption{
		Namespace:     "faultlab",
		LabelSelector: "app=probe",
		Delay:         200 * 1000 * 1000, // 200ms，避免引入 time 依赖歧义
		Interface:     "eth0",
		DryRun:        true,
	})
	if err != nil {
		t.Fatalf("unexpected: %v", err)
	}
	if !res.DryRun {
		t.Error("结果应标记 DryRun")
	}
	if len(res.Targets) != 1 {
		t.Errorf("应列出 1 个目标，实际 %v", res.Targets)
	}

	// 关键断言：Pod 的 ephemeralContainers 必须没变
	pod, err := cs.CoreV1().Pods("faultlab").Get(context.Background(), "probe-ap", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("查询 Pod 失败: %v", err)
	}
	if len(pod.Spec.EphemeralContainers) != 0 {
		t.Errorf("dry-run 不应添加临时容器，实际 %d 个", len(pod.Spec.EphemeralContainers))
	}
}
