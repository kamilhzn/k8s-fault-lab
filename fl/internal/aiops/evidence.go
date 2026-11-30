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

// EvidenceCollector 在告警时刻抓取一份“够用但不过量”的证据包。
//
// 抓什么：目标 Deployment/Pod、相关 Event、容器日志尾部、相关实验；
// 不抓什么：Secret、环境变量、完整 Pod YAML、全量日志。
// 日志可能含业务数据，所以单条截断到 4 KiB、总量 16 KiB，并在页面/报告里注明。
type EvidenceCollector struct {
	kube       kubernetes.Interface
	crd        ctrlclient.Client
	context    string
	maxLogSize int
}

func NewEvidenceCollector(kube kubernetes.Interface, crd ctrlclient.Client, contextName string) *EvidenceCollector {
	return &EvidenceCollector{kube: kube, crd: crd, context: contextName, maxLogSize: 4096}
}

// Collect 使用扫描时的 state（更接近告警时刻），state 为空时再查 API。
func (c *EvidenceCollector) Collect(ctx context.Context, inc *Incident, state *ClusterState) (*Evidence, error) {
	if c.kube == nil {
		return nil, fmt.Errorf("未连接集群")
	}
	if state == nil {
		// 没有扫描快照时，至少把目标相关的 Pod 拉出来。检测器会传 state，
		// 这条路径主要给“重新分析”用。
		state = &ClusterState{}
		pods, err := c.kube.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, fmt.Errorf("读取 Pod 失败: %w", err)
		}
		state.Pods = pods.Items
		deps, err := c.kube.AppsV1().Deployments(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
		if err == nil {
			state.Deployments = deps.Items
		}
		nodes, err := c.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err == nil {
			state.Nodes = nodes.Items
		}
	}

	now := time.Now().UTC()
	ev := &Evidence{CollectedAt: now, Cluster: ClusterEvidence{Context: c.context}}
	for _, n := range state.Nodes {
		ev.Cluster.Nodes++
		for _, cond := range n.Status.Conditions {
			if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
				ev.Cluster.NodesReady++
			}
		}
	}
	if v, err := c.kube.Discovery().ServerVersion(); err == nil {
		ev.Cluster.Version = v.GitVersion
	}

	targetPods, workload, err := c.resolveTarget(ctx, inc, state)
	if err != nil {
		ev.Notes = append(ev.Notes, "解析目标失败: "+shorten(err.Error(), 200))
	}
	ev.Workload = workload
	for i := range targetPods {
		ev.Pods = append(ev.Pods, toPodEvidence(&targetPods[i], now))
	}
	sort.Slice(ev.Pods, func(i, j int) bool { return ev.Pods[i].Name < ev.Pods[j].Name })
	if len(ev.Pods) > 12 {
		ev.Pods = ev.Pods[:12]
		ev.Notes = append(ev.Notes, "目标 Pod 超过 12 个，已截断")
	}

	names := map[string]bool{}
	for _, p := range targetPods {
		names[p.Name] = true
	}
	if workload != nil {
		names[workload.Name] = true
	}
	ev.Events = c.collectEvents(ctx, inc, names)
	ev.Logs = c.collectLogs(ctx, targetPods)
	ev.Experiments = c.collectExperiments(ctx, inc, state, workload)
	if len(ev.Logs) > 0 {
		ev.Notes = append(ev.Notes, "容器日志为尾部截断，可能包含业务数据")
	}
	return ev, nil
}

func (c *EvidenceCollector) resolveTarget(ctx context.Context, inc *Incident, state *ClusterState) ([]corev1.Pod, *WorkloadEvidence, error) {
	ns := inc.Target.Namespace
	var pods []corev1.Pod
	for i := range state.Pods {
		if ns == "" || state.Pods[i].Namespace == ns {
			pods = append(pods, state.Pods[i])
		}
	}

	if inc.Target.Kind == "Pod" {
		var out []corev1.Pod
		for i := range pods {
			if pods[i].Name == inc.Target.Name {
				out = append(out, pods[i])
			}
		}
		if len(out) == 0 {
			p, err := c.kube.CoreV1().Pods(ns).Get(ctx, inc.Target.Name, metav1.GetOptions{})
			if err != nil {
				return nil, nil, err
			}
			out = append(out, *p)
		}
		dep := findDeploymentForPods(out, state.Deployments)
		var w *WorkloadEvidence
		if dep != nil {
			w = c.workloadEvidence(ctx, dep)
		}
		return out, w, nil
	}

	if inc.Target.Kind == "Node" {
		var out []corev1.Pod
		for i := range pods {
			if pods[i].Spec.NodeName == inc.Target.Name {
				out = append(out, pods[i])
			}
		}
		return out, nil, nil
	}

	if inc.Target.Kind == "ResilienceTest" {
		if c.crd == nil {
			return nil, nil, fmt.Errorf("未安装 ResilienceTest CRD")
		}
		rt := &resiliencev1alpha1.ResilienceTest{}
		if err := c.crd.Get(ctx, ctrlclient.ObjectKey{Namespace: ns, Name: inc.Target.Name}, rt); err != nil {
			return nil, nil, err
		}
		sel, err := labels.Parse(rt.Spec.Target.Selector)
		if err != nil {
			return nil, nil, err
		}
		var out []corev1.Pod
		for i := range pods {
			if pods[i].Namespace == rt.Spec.Target.Namespace && sel.Matches(labels.Set(pods[i].Labels)) {
				out = append(out, pods[i])
			}
		}
		var w *WorkloadEvidence
		if dep := findDeploymentBySelector(rt.Spec.Target.Namespace, sel, state.Deployments); dep != nil {
			w = c.workloadEvidence(ctx, dep)
		}
		return out, w, nil
	}

	// Deployment / 未知 kind：按 Deployment 名或 selector 找。
	var dep *appsv1.Deployment
	for i := range state.Deployments {
		if state.Deployments[i].Namespace == ns && state.Deployments[i].Name == inc.Target.Name {
			dep = &state.Deployments[i]
			break
		}
	}
	if dep == nil && inc.Target.Kind == "Deployment" {
		got, err := c.kube.AppsV1().Deployments(ns).Get(ctx, inc.Target.Name, metav1.GetOptions{})
		if err != nil {
			return nil, nil, err
		}
		dep = got
	}
	if dep == nil {
		return nil, nil, fmt.Errorf("找不到目标 %s", inc.Target.String())
	}
	sel, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
	if err != nil {
		return nil, nil, err
	}
	var out []corev1.Pod
	for i := range pods {
		if pods[i].Namespace == dep.Namespace && sel.Matches(labels.Set(pods[i].Labels)) {
			out = append(out, pods[i])
		}
	}
	return out, c.workloadEvidence(ctx, dep), nil
}

func (c *EvidenceCollector) workloadEvidence(ctx context.Context, dep *appsv1.Deployment) *WorkloadEvidence {
	desired := int32(1)
	if dep.Spec.Replicas != nil {
		desired = *dep.Spec.Replicas
	}
	image := ""
	if len(dep.Spec.Template.Spec.Containers) > 0 {
		image = dep.Spec.Template.Spec.Containers[0].Image
	}
	selector := ""
	if s, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector); err == nil {
		selector = s.String()
	}
	w := &WorkloadEvidence{
		Kind:      "Deployment",
		Namespace: dep.Namespace,
		Name:      dep.Name,
		Desired:   desired,
		Ready:     dep.Status.ReadyReplicas,
		Available: dep.Status.AvailableReplicas,
		Image:     image,
		Selector:  selector,
		Revision:  dep.Annotations["deployment.kubernetes.io/revision"],
	}
	for _, cond := range dep.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			w.Conditions = append(w.Conditions, string(cond.Type)+"="+string(cond.Status)+" "+cond.Reason+": "+cond.Message)
		}
	}
	// 统计历史 ReplicaSet 数量，供“是否可回滚”的判断使用。
	if rs, err := c.kube.AppsV1().ReplicaSets(dep.Namespace).List(ctx, metav1.ListOptions{}); err == nil {
		for i := range rs.Items {
			if metav1.IsControlledBy(&rs.Items[i], dep) {
				w.Revisions++
			}
		}
	}
	return w
}

func (c *EvidenceCollector) collectEvents(ctx context.Context, inc *Incident, targetNames map[string]bool) []EventEvidence {
	list, err := c.kube.CoreV1().Events(inc.Target.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil
	}
	out := make([]EventEvidence, 0, 30)
	for i := range list.Items {
		ev := &list.Items[i]
		if ev.Namespace != "" && inc.Target.Namespace != "" && ev.Namespace != inc.Target.Namespace {
			continue
		}
		relevant := targetNames[ev.InvolvedObject.Name] || ev.Type == corev1.EventTypeWarning
		if !relevant {
			continue
		}
		count := ev.Count
		if ev.Series != nil {
			count = ev.Series.Count
		}
		if count <= 0 {
			count = 1
		}
		out = append(out, EventEvidence{
			Time:    eventTime(ev),
			Type:    ev.Type,
			Reason:  ev.Reason,
			Object:  ev.InvolvedObject.Kind + "/" + ev.InvolvedObject.Name,
			Message: ev.Message,
			Count:   count,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	if len(out) > 30 {
		out = out[:30]
	}
	return out
}

func (c *EvidenceCollector) collectLogs(ctx context.Context, pods []corev1.Pod) []LogEvidence {
	budget := 16 * 1024
	out := make([]LogEvidence, 0, 6)
	tail := int64(80)
	for i := range pods {
		if len(out) >= 6 || budget <= 0 {
			break
		}
		pod := &pods[i]
		for _, ctr := range pod.Spec.Containers {
			if len(out) >= 6 || budget <= 0 {
				break
			}
			text, err := c.kube.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
				Container: ctr.Name,
				TailLines: &tail,
			}).DoRaw(ctx)
			if err == nil && len(text) > 0 {
				text = truncateBytes(text, c.maxLogSize)
				if len(text) > budget {
					text = truncateBytes(text, budget)
				}
				budget -= len(text)
				out = append(out, LogEvidence{Pod: pod.Name, Container: ctr.Name, Text: string(text)})
			} else if err != nil && len(out) == 0 {
				out = append(out, LogEvidence{Pod: pod.Name, Container: ctr.Name, Error: shorten(err.Error(), 200)})
			}
			// CrashLoop 的当前日志往往只有一行；previous 才是死因。
			if restartOf(pod, ctr.Name) > 0 && budget > 0 && len(out) < 6 {
				prev, perr := c.kube.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
					Container: ctr.Name,
					TailLines: &tail,
					Previous:  true,
				}).DoRaw(ctx)
				if perr == nil && len(prev) > 0 && !strings.Contains(string(prev), "unable to retrieve container logs") {
					prev = truncateBytes(prev, c.maxLogSize)
					if len(prev) > budget {
						prev = truncateBytes(prev, budget)
					}
					budget -= len(prev)
					out = append(out, LogEvidence{Pod: pod.Name, Container: ctr.Name, Previous: true, Text: string(prev)})
				}
			}
		}
	}
	return out
}

func (c *EvidenceCollector) collectExperiments(ctx context.Context, inc *Incident, state *ClusterState, workload *WorkloadEvidence) []ExperimentEvidence {
	var list []resiliencev1alpha1.ResilienceTest
	if c.crd != nil {
		var rts resiliencev1alpha1.ResilienceTestList
		if err := c.crd.List(ctx, &rts); err == nil {
			list = rts.Items
		}
	} else {
		list = state.Experiments
	}
	out := make([]ExperimentEvidence, 0, 5)
	for i := range list {
		rt := &list[i]
		if inc.Target.Namespace != "" && rt.Namespace != inc.Target.Namespace {
			continue
		}
		related := rt.Name == inc.Target.Name && inc.Target.Kind == "ResilienceTest"
		if !related && workload != nil && rt.Spec.Target.Namespace == workload.Namespace && rt.Spec.Target.Selector == workload.Selector {
			related = true
		}
		if !related {
			continue
		}
		out = append(out, toExperimentEvidence(rt))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if len(out) > 5 {
		out = out[:5]
	}
	return out
}

func toExperimentEvidence(rt *resiliencev1alpha1.ResilienceTest) ExperimentEvidence {
	fault := string(rt.Spec.Fault.Type)
	if rt.Spec.Fault.Delay != "" {
		fault += " delay=" + rt.Spec.Fault.Delay
	}
	if rt.Spec.Fault.Jitter != "" {
		fault += " jitter=" + rt.Spec.Fault.Jitter
	}
	if rt.Spec.Fault.Loss > 0 {
		fault += fmt.Sprintf(" loss=%.0f%%", rt.Spec.Fault.Loss)
	}
	e := ExperimentEvidence{
		Name:      rt.Name,
		Namespace: rt.Namespace,
		Phase:     string(rt.Status.Phase),
		Verdict:   string(rt.Status.Verdict),
		Target:    rt.Spec.Target.Namespace + "/" + rt.Spec.Target.Selector,
		Fault:     fault,
		Duration:  rt.Spec.Duration,
		Message:   rt.Status.Message,
	}
	if rt.Status.BreachSince != nil {
		t := rt.Status.BreachSince.Time
		e.BreachSince = &t
	}
	if rt.Status.StartedAt != nil {
		t := rt.Status.StartedAt.Time
		e.StartedAt = &t
	}
	if rt.Status.CompletedAt != nil {
		t := rt.Status.CompletedAt.Time
		e.CompletedAt = &t
	}
	e.Baseline = metricEvidence(rt.Status.Baseline)
	e.DuringFault = metricEvidence(rt.Status.DuringFault)
	return e
}

func metricEvidence(m *resiliencev1alpha1.MetricsSnapshot) *MetricEvidence {
	if m == nil {
		return nil
	}
	return &MetricEvidence{
		ErrorRate:  m.ErrorRate,
		LatencyP50: m.LatencyP50,
		LatencyP90: m.LatencyP90,
		LatencyP99: m.LatencyP99,
		LatencyMax: m.LatencyMax,
		Samples:    m.SampleCount,
		Success:    m.SuccessCount,
		Failure:    m.FailureCount,
	}
}

func toPodEvidence(pod *corev1.Pod, now time.Time) PodEvidence {
	p := PodEvidence{
		Name:       pod.Name,
		Namespace:  pod.Namespace,
		Node:       pod.Spec.NodeName,
		Phase:      string(pod.Status.Phase),
		Ready:      podReady(pod),
		AgeSeconds: int64(now.Sub(pod.CreationTimestamp.Time).Seconds()),
		Labels:     pod.Labels,
	}
	for _, cs := range pod.Status.ContainerStatuses {
		p.Restarts += cs.RestartCount
		state, reason := "waiting", ""
		switch {
		case cs.State.Running != nil:
			state = "running"
		case cs.State.Waiting != nil:
			reason = cs.State.Waiting.Reason
		case cs.State.Terminated != nil:
			state = "terminated"
			reason = cs.State.Terminated.Reason
		}
		p.Containers = append(p.Containers, ContainerEvidence{
			Name:     cs.Name,
			Image:    cs.Image,
			State:    state,
			Reason:   reason,
			Ready:    cs.Ready,
			Restarts: cs.RestartCount,
		})
	}
	return p
}

func findDeploymentForPods(pods []corev1.Pod, deps []appsv1.Deployment) *appsv1.Deployment {
	if len(pods) == 0 {
		return nil
	}
	for i := range deps {
		sel, err := metav1.LabelSelectorAsSelector(deps[i].Spec.Selector)
		if err != nil || deps[i].Namespace != pods[0].Namespace {
			continue
		}
		if sel.Matches(labels.Set(pods[0].Labels)) {
			return &deps[i]
		}
	}
	return nil
}

func findDeploymentBySelector(ns string, sel labels.Selector, deps []appsv1.Deployment) *appsv1.Deployment {
	for i := range deps {
		if deps[i].Namespace != ns {
			continue
		}
		own, err := metav1.LabelSelectorAsSelector(deps[i].Spec.Selector)
		if err == nil && own.String() == sel.String() {
			return &deps[i]
		}
	}
	return nil
}

func eventTime(ev *corev1.Event) time.Time {
	switch {
	case !ev.LastTimestamp.IsZero():
		return ev.LastTimestamp.Time
	case !ev.EventTime.IsZero():
		return ev.EventTime.Time
	case !ev.FirstTimestamp.IsZero():
		return ev.FirstTimestamp.Time
	default:
		return ev.CreationTimestamp.Time
	}
}

func restartOf(pod *corev1.Pod, container string) int32 {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == container {
			return cs.RestartCount
		}
	}
	return 0
}

func truncateBytes(b []byte, max int) []byte {
	if len(b) <= max {
		return b
	}
	cut := b[:max]
	if i := strings.LastIndexByte(string(cut), '\n'); i > 0 {
		cut = cut[:i]
	}
	return append(append([]byte{}, cut...), []byte("\n…(truncated)")...)
}

func shorten(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
