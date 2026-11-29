package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// 本文件守 podfacts.go：写进 status 的数字口径。
//
// 口径错了不会有任何报错，只会让假设判在错误的事实上 ——
// 「Running 但未 Ready」被算成就绪，会让 readyReplicas 类假设永远通过。

// TestCountReady 验证「就绪副本数」的口径。
//
// 为什么这个数字必须精确：假设 `readyReplicas >= 3` 是
// 大多数示例里的第三条断言。如果口径偏松（把 Running 但未 Ready
// 的 Pod 也算进去），断开会一直通过，用户就会误以为
// 「故障期间没有副本被摘流」，而实际上已经摘掉了一个。
func TestCountReady(t *testing.T) {
	pod := func(name string, phase corev1.PodPhase, ready ...bool) corev1.Pod {
		statuses := make([]corev1.ContainerStatus, 0, len(ready))
		for i, r := range ready {
			statuses = append(statuses, corev1.ContainerStatus{
				Name:  name + "-c" + string(rune('0'+i)),
				Ready: r,
			})
		}
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status:     corev1.PodStatus{Phase: phase, ContainerStatuses: statuses},
		}
	}

	tests := []struct {
		name string
		pods []corev1.Pod
		want int32
	}{
		{
			name: "空列表",
			pods: nil,
			want: 0,
		},
		{
			name: "三个都 Ready",
			pods: []corev1.Pod{
				pod("a", corev1.PodRunning, true),
				pod("b", corev1.PodRunning, true),
				pod("c", corev1.PodRunning, true),
			},
			want: 3,
		},
		{
			name: "Running 但未 Ready 不算",
			pods: []corev1.Pod{
				pod("a", corev1.PodRunning, true),
				pod("b", corev1.PodRunning, false),
			},
			want: 1,
		},
		{
			name: "单容器未 Ready 即整个 Pod 不算（多容器取与）",
			pods: []corev1.Pod{
				pod("a", corev1.PodRunning, true, false),
			},
			want: 0,
		},
		{
			name: "Pending 不算",
			pods: []corev1.Pod{
				pod("a", corev1.PodPending, true),
			},
			want: 0,
		},
		{
			name: "Succeeded/Failed 不算",
			pods: []corev1.Pod{
				pod("a", corev1.PodSucceeded, true),
				pod("b", corev1.PodFailed, true),
			},
			want: 0,
		},
		{
			name: "没有 ContainerStatus 的 Running Pod 视为 Ready",
			// 这是 Kubernetes 的实际行为：状态还没回填时
			// ContainerStatuses 为空，此时不该把它算作故障。
			pods: []corev1.Pod{
				pod("a", corev1.PodRunning),
			},
			want: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := countReady(tt.pods); got != tt.want {
				t.Errorf("countReady() = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestCountReadyUsesPodReadyCondition 验证优先使用 PodReady condition。
//
// 修复前只看 ContainerStatuses，有两个漏洞：
//  1. InitContainer 未完成时容器状态可能是空/部分就绪，会被误算成 Ready；
//  2. 状态尚未回填的空 ContainerStatuses 会被当成「全部就绪」。
//
// PodReady condition 是 kubelet 汇总后的权威结论，也是 EndpointSlice
// 判定是否挂载的依据 —— 它和「是否接流量」严格一致。
func TestCountReadyUsesPodReadyCondition(t *testing.T) {
	pod := func(name string, phase corev1.PodPhase,
		cond *corev1.ConditionStatus, containerReady ...bool) corev1.Pod {
		p := corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status:     corev1.PodStatus{Phase: phase},
		}
		for i, r := range containerReady {
			p.Status.ContainerStatuses = append(p.Status.ContainerStatuses,
				corev1.ContainerStatus{Name: name + "-c" + string(rune('0'+i)), Ready: r})
		}
		if cond != nil {
			p.Status.Conditions = []corev1.PodCondition{
				{Type: corev1.PodReady, Status: *cond},
			}
		}
		return p
	}
	tr, fa := corev1.ConditionTrue, corev1.ConditionFalse

	tests := []struct {
		name string
		pods []corev1.Pod
		want int32
	}{
		{
			name: "PodReady=True 即算就绪",
			pods: []corev1.Pod{pod("a", corev1.PodRunning, &tr, true)},
			want: 1,
		},
		{
			name: "PodReady=False 不算（容器状态显示 Ready 也不算）",
			pods: []corev1.Pod{pod("a", corev1.PodRunning, &fa, true)},
			want: 0,
		},
		{
			name: "condition 优先于容器状态（两者矛盾时以 condition 为准）",
			pods: []corev1.Pod{pod("a", corev1.PodRunning, &fa, true, true)},
			want: 0,
		},
		{
			name: "没有 condition 时退回容器状态判断",
			pods: []corev1.Pod{pod("a", corev1.PodRunning, nil, true)},
			want: 1,
		},
		{
			name: "没有 condition 且容器未 Ready → 不算",
			pods: []corev1.Pod{pod("a", corev1.PodRunning, nil, false)},
			want: 0,
		},
		{
			name: "非 Running 即使 PodReady=True 也不算",
			pods: []corev1.Pod{pod("a", corev1.PodSucceeded, &tr, true)},
			want: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := countReady(tt.pods); got != tt.want {
				t.Errorf("countReady() = %d, want %d", got, tt.want)
			}
		})
	}
}
