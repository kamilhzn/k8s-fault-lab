package aiops

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// ClusterState 是一次扫描的结果，检测和证据采集共用，避免在同一个
// 告警上重复 List 三遍。它只在内存里活一次扫描，不落盘。
type ClusterState struct {
	Pods        []corev1.Pod
	Deployments []appsv1.Deployment
	Nodes       []corev1.Node
	Experiments []resiliencev1alpha1.ResilienceTest
}

// Detector 负责“什么算异常”。它只读，不修复；修复是 ActionExecutor 的事。
type Detector struct {
	kube             kubernetes.Interface
	crd              ctrlclient.Client
	namespaces       map[string]bool
	restartThreshold int32
}

// NewDetector 构造检测器。namespaces 为空表示不限制（不建议在真实集群上这么做）。
func NewDetector(kube kubernetes.Interface, crd ctrlclient.Client, namespaces []string, restartThreshold int32) *Detector {
	if restartThreshold <= 0 {
		restartThreshold = 5
	}
	allowed := make(map[string]bool, len(namespaces))
	for _, ns := range namespaces {
		ns = strings.TrimSpace(ns)
		if ns != "" {
			allowed[ns] = true
		}
	}
	return &Detector{kube: kube, crd: crd, namespaces: allowed, restartThreshold: restartThreshold}
}

func (d *Detector) allowed(ns string) bool {
	if len(d.namespaces) == 0 {
		return true
	}
	return d.namespaces[ns]
}

// Detect 返回当前异常和本次扫描的原始状态。
//
// 只把 Pod / Deployment / Node 的失败当成硬错误；ResilienceTest 读取失败
// 只意味着“看不到实验上下文”，不应该让整个检测停摆。
func (d *Detector) Detect(ctx context.Context) ([]Alert, *ClusterState, error) {
	if d.kube == nil {
		return nil, nil, fmt.Errorf("未连接集群")
	}
	pods, err := d.kube.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("读取 Pod 失败: %w", err)
	}
	deployments, err := d.kube.AppsV1().Deployments(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("读取 Deployment 失败: %w", err)
	}
	nodes, err := d.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("读取 Node 失败: %w", err)
	}

	state := &ClusterState{
		Deployments: make([]appsv1.Deployment, 0, len(deployments.Items)),
		Nodes:       nodes.Items,
	}
	for _, p := range pods.Items {
		if d.allowed(p.Namespace) {
			state.Pods = append(state.Pods, p)
		}
	}
	for _, dep := range deployments.Items {
		if d.allowed(dep.Namespace) {
			state.Deployments = append(state.Deployments, dep)
		}
	}
	if d.crd != nil {
		var list resiliencev1alpha1.ResilienceTestList
		if err := d.crd.List(ctx, &list); err == nil {
			for _, rt := range list.Items {
				if d.allowed(rt.Namespace) {
					state.Experiments = append(state.Experiments, rt)
				}
			}
		}
	}

	now := time.Now().UTC()
	alerts := map[string]*Alert{}
	deploymentAlerted := map[string]bool{}
	selectors := make([]labels.Selector, len(state.Deployments))
	for i := range state.Deployments {
		sel, err := metav1.LabelSelectorAsSelector(state.Deployments[i].Spec.Selector)
		if err == nil {
			selectors[i] = sel
		}
	}

	for i := range state.Pods {
		pod := &state.Pods[i]
		if pod.DeletionTimestamp != nil {
			continue
		}
		targetKind, targetName := "Pod", pod.Name
		if dep := deploymentForPod(pod, state.Deployments, selectors); dep != nil {
			targetKind, targetName = "Deployment", dep.Name
		}
		issues := podIssues(pod, now, d.restartThreshold)
		if len(issues) > 0 && targetKind == "Deployment" {
			// 只有真的报出 Pod 级问题时才抑制 Deployment 级告警；
			// 否则一个刚进入 Error、还没进 CrashLoopBackOff 的 Pod
			// 会把 DeploymentUnavailable 也一起吞掉（实测踩过）。
			deploymentAlerted[pod.Namespace+"/"+targetName] = true
		}
		for _, issue := range issues {
			addAlert(alerts, Alert{
				TargetKind: targetKind,
				Namespace:  pod.Namespace,
				TargetName: targetName,
				Pod:        pod.Name,
				Reason:     issue.reason,
				Message:    issue.message,
				Severity:   issue.severity,
				FirstSeen:  now,
				LastSeen:   now,
			})
		}
	}

	for i := range state.Deployments {
		dep := &state.Deployments[i]
		if deploymentAlerted[dep.Namespace+"/"+dep.Name] {
			continue
		}
		desired := int32(1)
		if dep.Spec.Replicas != nil {
			desired = *dep.Spec.Replicas
		}
		if desired == 0 {
			continue
		}
		reason, severity, msg := "", SeverityInfo, ""
		if dep.Status.AvailableReplicas == 0 {
			reason = "DeploymentUnavailable"
			severity = SeverityCritical
			msg = fmt.Sprintf("Deployment 期望 %d 个副本，当前 0 个可用（ready=%d）", desired, dep.Status.ReadyReplicas)
		} else if dep.Status.ReadyReplicas < desired {
			reason = "ReplicasNotReady"
			severity = SeverityWarning
			msg = fmt.Sprintf("Deployment 期望 %d 个副本，仅 %d 个 Ready", desired, dep.Status.ReadyReplicas)
		}
		for _, c := range dep.Status.Conditions {
			if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse && c.Reason == "ProgressDeadlineExceeded" {
				reason = "RolloutStalled"
				severity = SeverityCritical
				msg = "滚动更新超过 deadline：" + c.Message
				break
			}
		}
		if reason != "" {
			addAlert(alerts, Alert{
				TargetKind: "Deployment",
				Namespace:  dep.Namespace,
				TargetName: dep.Name,
				Reason:     reason,
				Message:    msg,
				Severity:   severity,
				FirstSeen:  now,
				LastSeen:   now,
			})
		}
	}

	for i := range state.Nodes {
		node := &state.Nodes[i]
		for _, c := range node.Status.Conditions {
			switch c.Type {
			case corev1.NodeReady:
				if c.Status != corev1.ConditionTrue {
					addAlert(alerts, Alert{
						TargetKind: "Node",
						TargetName: node.Name,
						Reason:     "NodeNotReady",
						Message:    "Node Ready=" + string(c.Status) + " " + c.Reason + " " + c.Message,
						Severity:   SeverityCritical,
						FirstSeen:  now,
						LastSeen:   now,
					})
				}
			case corev1.NodeMemoryPressure, corev1.NodeDiskPressure, corev1.NodePIDPressure:
				if c.Status == corev1.ConditionTrue {
					addAlert(alerts, Alert{
						TargetKind: "Node",
						TargetName: node.Name,
						Reason:     "NodePressure",
						Message:    string(c.Type) + "=" + string(c.Status),
						Severity:   SeverityWarning,
						FirstSeen:  now,
						LastSeen:   now,
					})
				}
			}
		}
	}

	// 计划内故障实验也可能造成真实异常。这里只把“已确认违反假设”的实验
	// 当成事件；仅仅处于 Injecting/Observing 不算，避免每个实验都刷一条。
	for i := range state.Experiments {
		rt := &state.Experiments[i]
		if rt.Status.Phase != resiliencev1alpha1.PhaseInjecting && rt.Status.Phase != resiliencev1alpha1.PhaseObserving {
			continue
		}
		if rt.Status.BreachSince == nil {
			continue
		}
		addAlert(alerts, Alert{
			TargetKind: "ResilienceTest",
			Namespace:  rt.Namespace,
			TargetName: rt.Name,
			Reason:     "HypothesisBreach",
			Message: "实验 " + rt.Name + " 已确认违反假设，故障仍在注入：" +
				rt.Spec.Target.Namespace + "/" + rt.Spec.Target.Selector,
			Severity:  SeverityCritical,
			FirstSeen: now,
			LastSeen:  now,
		})
	}

	out := make([]Alert, 0, len(alerts))
	for _, a := range alerts {
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Severity.Rank() != out[j].Severity.Rank() {
			return out[i].Severity.Rank() > out[j].Severity.Rank()
		}
		return out[i].Key < out[j].Key
	})
	return out, state, nil
}

type podIssue struct {
	reason   string
	message  string
	severity Severity
}

// podIssues 只返回一个 Pod 最值得报的问题，避免 CrashLoopBackOff 同时
// 再报一条 NotReady / HighRestartCount，把同一个故障拆成三个事件。
func podIssues(pod *corev1.Pod, now time.Time, restartThreshold int32) []podIssue {
	age := now.Sub(pod.CreationTimestamp.Time)
	if pod.Status.Phase == corev1.PodFailed {
		return []podIssue{{reason: "PodFailed", severity: SeverityCritical, message: "Pod phase=Failed: " + pod.Status.Message}}
	}

	issues := make([]podIssue, 0, 2)
	seen := map[string]bool{}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0 && !seen["ContainerError"] {
			seen["ContainerError"] = true
			issues = append(issues, podIssue{
				reason:   "ContainerError",
				severity: SeverityCritical,
				message: fmt.Sprintf("容器 %s 以退出码 %d 结束（%s）",
					cs.Name, cs.State.Terminated.ExitCode, firstNonEmpty(cs.State.Terminated.Reason, "Error")),
			})
		}
		if cs.State.Waiting != nil {
			reason := cs.State.Waiting.Reason
			switch reason {
			case "CrashLoopBackOff", "ImagePullBackOff", "ErrImagePull", "CreateContainerConfigError", "RunContainerError":
				if !seen[reason] {
					seen[reason] = true
					msg := "容器 " + cs.Name + " 处于 " + reason
					if cs.State.Waiting.Message != "" {
						msg += "：" + cs.State.Waiting.Message
					}
					issues = append(issues, podIssue{reason: reason, severity: SeverityCritical, message: msg})
				}
			case "ContainerCreating":
				if age > 5*time.Minute && !seen[reason] {
					seen[reason] = true
					issues = append(issues, podIssue{
						reason:   "ContainerCreating",
						severity: SeverityWarning,
						message:  "容器 " + cs.Name + " 创建超过 5 分钟仍未启动",
					})
				}
			}
		}
		if cs.LastTerminationState.Terminated != nil {
			term := cs.LastTerminationState.Terminated
			recent := !term.FinishedAt.IsZero() && now.Sub(term.FinishedAt.Time) < 15*time.Minute
			if term.Reason == "OOMKilled" && recent && !seen["OOMKilled"] {
				seen["OOMKilled"] = true
				issues = append(issues, podIssue{
					reason:   "OOMKilled",
					severity: SeverityCritical,
					message:  fmt.Sprintf("容器 %s 最近因 OOMKilled 退出（exit=%d）", cs.Name, term.ExitCode),
				})
			}
			if cs.RestartCount >= restartThreshold && recent && !seen["HighRestartCount"] && len(issues) == 0 {
				seen["HighRestartCount"] = true
				issues = append(issues, podIssue{
					reason:   "HighRestartCount",
					severity: SeverityWarning,
					message:  fmt.Sprintf("容器 %s 重启 %d 次，最近一次退出码 %d", cs.Name, cs.RestartCount, term.ExitCode),
				})
			}
		}
	}
	if len(issues) > 0 {
		return issues
	}
	if pod.Status.Phase == corev1.PodPending && age > 2*time.Minute {
		return []podIssue{{reason: "Pending", severity: SeverityWarning, message: "Pod Pending 超过 2 分钟，可能无法调度"}}
	}
	if pod.Status.Phase == corev1.PodRunning && !podReady(pod) && age > time.Minute {
		return []podIssue{{reason: "NotReady", severity: SeverityWarning, message: "Pod Running 但 Readiness 未通过"}}
	}
	return nil
}

func podReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func deploymentForPod(pod *corev1.Pod, deps []appsv1.Deployment, selectors []labels.Selector) *appsv1.Deployment {
	for i := range deps {
		if deps[i].Namespace != pod.Namespace || selectors[i] == nil {
			continue
		}
		if selectors[i].Matches(labels.Set(pod.Labels)) {
			return &deps[i]
		}
	}
	return nil
}

func addAlert(m map[string]*Alert, a Alert) {
	// 事件按“目标”聚合，而不是按 reason。否则同一个 CrashLoop 会先在
	// NotReady 上开一条、再在 ContainerError 上开一条，运营视图被拆碎。
	key := a.Namespace + "/" + a.TargetKind + "/" + a.TargetName
	if old, ok := m[key]; ok {
		mergeAlertValue(old, a)
		return
	}
	a.Key = key
	if a.Count == 0 {
		a.Count = 1
	}
	m[key] = &a
}

func mergeAlertValue(old *Alert, a Alert) {
	old.Count++
	old.LastSeen = a.LastSeen
	if a.Severity.Rank() > old.Severity.Rank() || old.Reason == "" {
		old.Severity = a.Severity
		old.Reason = a.Reason
		old.Message = a.Message
	} else if a.Reason != old.Reason && !strings.Contains(old.Message, a.Message) {
		old.Message = old.Message + "；" + a.Message
	}
	if a.Pod != "" && !strings.Contains(old.Pod, a.Pod) {
		if old.Pod == "" {
			old.Pod = a.Pod
		} else {
			old.Pod = old.Pod + "," + a.Pod
		}
	}
}
