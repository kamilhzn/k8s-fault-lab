package controller

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 本文件收「从 Pod 对象里读出事实」的纯函数。
//
// 抽出来的共同理由：它们不碰集群、不发请求，却直接决定写进 status 的数字。
// 数字口径错了不会有任何报错，只会让假设判在错误的事实上 —— 这是最难发现
// 的一类 bug，所以必须能脱开 fake client 单测。

// podURLs 把 Pod 列表拼成采样 URL 列表。
//
// 抽成纯函数的原因：这段格式化在 baseline 和 observe 两处都要用，
// 而且它是「构造被测地址」这个动作的唯一定义点 —— 一处写错
// （比如拼成 https、漏端口、把 PodIP 当指针打印）会同时污染
// 基线数据和故障期数据，而两边的错误会互相抵消，极难发现。
func podURLs(pods []corev1.Pod, spec resiliencev1alpha1.ResilienceTestSpec) []string {
	urls := make([]string, 0, len(pods))
	for i := range pods {
		// PodIP 是 string，直接拼即可。
		// （历史上这里写过 &pod.Status.PodIP，会打印出指针地址而不是 IP）
		urls = append(urls, fmt.Sprintf("http://%s:%d%s",
			pods[i].Status.PodIP, spec.Port, spec.Endpoint))
	}
	return urls
}

// findPodCondition 按类型查找 Pod condition，找不到返回 nil。
func findPodCondition(p *corev1.Pod, t corev1.PodConditionType) *corev1.PodCondition {
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == t {
			return &p.Status.Conditions[i]
		}
	}
	return nil
}

// countReady 统计处于 Running 且所有容器都 Ready 的 Pod 数。
//
// 为什么不用 len(pods)：
//
//	Running ≠ Ready。一个 Pod 可能进程在跑但 readinessProbe 失败，
//	这时它已经被 EndpointSlice 摘掉了，不接流量。
//	把它算进「就绪副本」会让假设 readyReplicas >= 3 产生假阳性。
func countReady(pods []corev1.Pod) int32 {
	var n int32
	for i := range pods {
		p := &pods[i]
		if p.Status.Phase != corev1.PodRunning {
			continue
		}
		// 优先看 Pod 级的 Ready condition —— 这才是 kubelet
		// 汇总「所有容器（含 init 容器）都就绪」的权威结论，
		// 也是 EndpointSlice 判定是否挂载的依据。
		//
		// 只有 condition 还没被回填时（状态刚创建）才退回到
		// 逐个 ContainerStatus 判断。
		if c := findPodCondition(p, corev1.PodReady); c != nil {
			if c.Status == corev1.ConditionTrue {
				n++
			}
			continue
		}
		ready := true
		for _, cs := range p.Status.ContainerStatuses {
			if !cs.Ready {
				ready = false
				break
			}
		}
		if ready {
			n++
		}
	}
	return n
}
