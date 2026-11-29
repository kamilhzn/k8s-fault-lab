package controller

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 本文件守 faultops.go：doRecover 的「无条件清理」契约，
// 以及类型分派收敛到一处之后的行为。
//
// 这一组的共同点是【用「必然失败的参数」当探针】：
// namespace 置空 → 真调 Recover 必报错。于是「返回 nil」就等于
// 「确实短路了」，「返回错误」就等于「确实调用了」。
// 这是唯一能观察「有没有碰集群」的手段 —— exec 在测试里做不到。

// TestDoRecoverIsIdempotentWhenNothingInjected 验证没注入过时清理是空操作。
//
// 这是 finalizer 在「基线阶段就被删掉」时走到的路径。
// 必须不报错，否则对象删不掉。
func TestDoRecoverIsIdempotentWhenNothingInjected(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhaseFailed, nil)
	r, _ := newTestReconciler(t, rt)

	if err := r.doRecover(context.Background(), rt); err != nil {
		t.Errorf("没有注入过时 doRecover 不应报错: %v", err)
	}
}

// TestDoRecoverCleansUpEvenIfStatusLost 验证 status 丢失时仍能清理。
//
// ★ 崩溃窗口：注入成功 → 进程崩了 → status.InjectedPods 没写进去。
// 重启后 status 是空的。
//
// 如果 doRecover 用 `len(InjectedPods) == 0 → return nil` 提前返回，
// 那批 tc 规则就永久残留，而且没有任何线索。
//
// 正确做法：无条件按 selector 清理。inject.Recover 本身对
// 「没有 netchaos 的 Pod」是跳过的，所以它天然幂等，
// 多调一次的代价只是一次 List。
func TestDoRecoverCleansUpEvenIfStatusLost(t *testing.T) {
	// status 里没有记录（模拟崩溃窗口），但集群里有带 netchaos 的 Pod
	rt := makeRT(resiliencev1alpha1.PhaseSucceeded, nil)
	r, _ := newTestReconciler(t, rt)

	podWithNetchaos := podWithNetchaos("faultlab", "probe-aaa", "app=probe")
	if _, err := r.Clientset.CoreV1().Pods("faultlab").Create(
		context.Background(), podWithNetchaos, metav1.CreateOptions{}); err != nil {
		t.Fatalf("创建 Pod: %v", err)
	}

	// doRecover 必须真的去 List + 尝试清理，而不是因为
	// InjectedPods 为空就直接 return。
	//
	// 判定方式：如果在 status 为空时提前返回，那么这里的
	// 调用不会碰集群。我们用一个「namespace 不存在」的探针
	// 无法区分，所以改用直接观察行为：
	// 让 Recover 因为「Pod 没有 Running 的 netchaos」而进 Fail，
	// 结果里会有记录 —— 但那需要真 exec，测试环境做不到。
	//
	// 所以这里退一步，只断言「不会被 InjectedPods 为空短路」：
	// 用一个必然失败的 namespace 验证它确实调用了 Recover。
	bad := makeRT(resiliencev1alpha1.PhaseSucceeded, nil)
	bad.Spec.Target.Namespace = "" // 空 namespace → Recover 必报错
	err := r.doRecover(context.Background(), bad)
	if err == nil {
		t.Fatal("status 为空时 doRecover 也必须真的调用 Recover；" +
			"提前 return 会让崩溃窗口遗留的 tc 规则永久残留")
	}
	if !strings.Contains(err.Error(), "namespace") {
		t.Errorf("期望 namespace 校验错误，实际: %v", err)
	}
}

// TestFinalizerNotStuckWhenPodsGone 验证「Pod 已消失」时 finalizer 仍能摘除。
//
// ★ 这是一条会让 CR 永久删不掉的路径，必须先想清楚再动手。
//
// 场景：netem 实验跑完了，用户把 Deployment 缩到 0 或整个删掉，
// 然后 kubectl delete rt。
//
//	handleDeletion → doRecover → inject.Recover(selector)
//	                                     ↓
//	                    Recover 内部 List 到 0 个 Pod
//	                                     ↓
//	                    return error "没有匹配的..."
//	                                     ↓
//	handleDeletion 收到 err → 不移除 finalizer → 永久 Terminating
//
// 也就是说：只要目标 Pod 不在了，这个 CR 就永远删不掉，
// 只能 kubectl patch 手工摘 finalizer。
//
// 正确语义应该是：清理的目标状态是「网卡上没有 tc 规则」。
// 目标 Pod 都不存在了，那些规则随 netns 一起消失了 ——
// 这恰恰【已经】是目标状态，不该算失败。
func TestFinalizerNotStuckWhenPodsGone(t *testing.T) {
	// InjectedPods 非空（说明上次确实注入过），但集群里一个 Pod 都没有
	rt := makeRT(resiliencev1alpha1.PhaseSucceeded, []string{"probe-aaa"})
	now := metav1.Now()
	rt.SetDeletionTimestamp(&now)

	r, c := newTestReconciler(t, rt)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "faultlab", Name: "t1"}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile 不应返回错误（否则会无限退避重试）: %v", err)
	}

	var got resiliencev1alpha1.ResilienceTest
	err := c.Get(context.Background(), req.NamespacedName, &got)
	if err == nil {
		// 对象还在 → 检查 finalizer 是否被摘掉
		for _, f := range got.Finalizers {
			if f == finalizerName {
				t.Fatalf("目标 Pod 已不存在时 finalizer 应被摘除，否则 CR 永久 Terminating。\n"+
					"根因：doRecover 把「没有匹配的 Pod」当成错误了。\n"+
					"但 tc 规则随 netns 消失，本来就已是目标状态。current finalizers=%v",
					got.Finalizers)
			}
		}
	}
}

// TestDoRecoverSkipsPodKill 直接验证 doRecover 对 podkill 的短路。
//
// 用一个【必然失败】的 namespace 当探针：如果 podkill 没有短路、
// 真的去调了 inject.Recover，就会因为 namespace 为空而报错。
// 返回 nil 就证明短路生效了。
func TestDoRecoverSkipsPodKill(t *testing.T) {
	rt := makeRT(resiliencev1alpha1.PhaseSucceeded, nil)
	rt.Spec.Fault = resiliencev1alpha1.FaultSpec{Type: resiliencev1alpha1.FaultPodKill}
	rt.Spec.Target.Namespace = "" // 真的调 Recover 必报错

	r, _ := newTestReconciler(t, rt)
	if err := r.doRecover(context.Background(), rt); err != nil {
		t.Fatalf("podkill 应短路返回 nil（不做任何清理），实际报错: %v", err)
	}
}

// TestValidateFaultType 验证类型校验本身。
func TestValidateFaultType(t *testing.T) {
	for _, ok := range []resiliencev1alpha1.FaultType{
		resiliencev1alpha1.FaultNetem,
		resiliencev1alpha1.FaultPodKill,
	} {
		if err := validateFaultType(ok); err != nil {
			t.Errorf("%q 应通过校验: %v", ok, err)
		}
	}

	for _, bad := range []resiliencev1alpha1.FaultType{"", "Netem", "netem ", "cpuburn", "podkill2"} {
		if err := validateFaultType(bad); err == nil {
			t.Errorf("%q 不应通过校验", bad)
		}
	}

	// 错误信息必须列出支持的类型 —— 否则用户不知道该写什么
	err := validateFaultType("xxx")
	if err == nil {
		t.Fatal("应报错")
	}
	for _, want := range []string{"netem", "podkill"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误信息应列出 %q，实际: %v", want, err)
		}
	}
}
