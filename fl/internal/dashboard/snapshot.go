// Package dashboard 提供集群状态快照与 Web 控制台。
//
// 设计原则（面试要讲）：
//
//  1. 读路径只读，写路径只有「创建 / 删除 ResilienceTest」两条。
//     不提供直接 kill Pod / 改 tc 的按钮：故障必须有 spec、必须走
//     controller 的 finalizer 才能可靠撤销。
//  2. 前端零构建。所有页面用原生 ES Module + 手写 CSS，不依赖
//     node_modules、CDN 或构建步骤 —— clone 下来就能跑，公开仓库
//     不会因为 npm 供应链多出一堆噪音。
//  3. 数据源可降级。连不上集群（或没装 CRD）时回退到
//     web/demo/snapshot.json，保证 README 截图和 GitHub Pages
//     展示永远可用，同时在页面上明确标注「演示数据」。
//
// 与 manager 的关系：这里【不】复用 controller 的缓存，也不注册
// informer。控制台是旁路视图（读快照 + 写 CR），数据新鲜度要求低于
// controller 的状态机；每次请求直接 List 一次 API Server 足够了。
package dashboard

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// Snapshot 是前端唯一的数据入口（GET /api/v1/snapshot）。
//
// 它是为「展示」设计的 DTO，而不是 API 对象的直接序列化：
//   - 时间统一成 RFC3339，方便 JS 解析；
//   - 把 Pod/Node/Deployment 里散落的 status 字段拍平；
//   - 不返回 managedFields、annotations 这些会暴露内部信息、
//     又对监控毫无帮助的字段。
type Snapshot struct {
	GeneratedAt    time.Time    `json:"generatedAt"`
	Source         string       `json:"source"` // live | demo
	Context        string       `json:"context,omitempty"`
	ClusterVersion string       `json:"clusterVersion,omitempty"`
	Notice         string       `json:"notice,omitempty"`
	Warnings       []string     `json:"warnings"`
	Summary        Summary      `json:"summary"`
	Nodes          []Node       `json:"nodes"`
	Namespaces     []Namespace  `json:"namespaces"`
	Deployments    []Deployment `json:"deployments"`
	Pods           []Pod        `json:"pods"`
	Experiments    []Experiment `json:"experiments"`
	Events         []Event      `json:"events"`
}

// Summary 是首页 KPI 的聚合值。
//
// 为什么不在前端现算：集群页和首页都要同一口径。
// 放在服务端算一次，避免「首页说 6 个 Pod、集群页说 5 个」
// 这种两边各算一遍导致的经典不一致。
type Summary struct {
	Nodes       int `json:"nodes"`
	NodesReady  int `json:"nodesReady"`
	Pods        int `json:"pods"`
	PodsRunning int `json:"podsRunning"`
	PodsReady   int `json:"podsReady"`
	PodsPending int `json:"podsPending"`
	PodsFailed  int `json:"podsFailed"`
	Namespaces  int `json:"namespaces"`
	Deployments int `json:"deployments"`
}

// Condition 是 Node / Deployment / CR 条件的最小公共形状。
type Condition struct {
	Type               string     `json:"type"`
	Status             string     `json:"status"`
	Reason             string     `json:"reason,omitempty"`
	Message            string     `json:"message,omitempty"`
	LastTransitionTime *time.Time `json:"lastTransitionTime,omitempty"`
}

// Node 是节点视图。
//
// CPU / Memory 给的是 capacity 而不是实时用量：项目没有依赖
// metrics-server（它并非 k3s 默认组件，装了也未必有权限读）。
// 诚实展示「容量」比伪造一个实时使用率更符合这个项目的调性。
type Node struct {
	Name         string      `json:"name"`
	Ready        bool        `json:"ready"`
	Roles        []string    `json:"roles"`
	InternalIP   string      `json:"internalIP,omitempty"`
	Version      string      `json:"version,omitempty"`
	OS           string      `json:"os,omitempty"`
	Arch         string      `json:"arch,omitempty"`
	CPU          string      `json:"cpu,omitempty"`
	Memory       string      `json:"memory,omitempty"`
	PodsCapacity int         `json:"podsCapacity"`
	PodsUsed     int         `json:"podsUsed"`
	CreatedAt    time.Time   `json:"createdAt"`
	Conditions   []Condition `json:"conditions"`
	Taints       []string    `json:"taints"`
}

// Namespace 是命名空间汇总，用来看「哪个命名空间在跑东西」。
type Namespace struct {
	Name        string    `json:"name"`
	Phase       string    `json:"phase,omitempty"`
	Pods        int       `json:"pods"`
	Running     int       `json:"running"`
	Pending     int       `json:"pending"`
	Failed      int       `json:"failed"`
	Deployments int       `json:"deployments"`
	CreatedAt   time.Time `json:"createdAt"`
}

// Deployment 是「期望状态 vs 实际状态」的主角。
//
// Desired 来自 spec.replicas，Ready/Available 来自 status。
// 两者放在同一个对象里，前端才能画出「承诺 3 个、实际 2 个」的对比。
type Deployment struct {
	Name       string      `json:"name"`
	Namespace  string      `json:"namespace"`
	Image      string      `json:"image,omitempty"`
	Selector   string      `json:"selector,omitempty"`
	Desired    int32       `json:"desired"`
	Ready      int32       `json:"ready"`
	Available  int32       `json:"available"`
	Updated    int32       `json:"updated"`
	CreatedAt  time.Time   `json:"createdAt"`
	Conditions []Condition `json:"conditions"`
}

// Pod 是 Pod 列表视图。
type Pod struct {
	Name            string            `json:"name"`
	Namespace       string            `json:"namespace"`
	Node            string            `json:"node,omitempty"`
	Phase           string            `json:"phase"`
	Ready           bool              `json:"ready"`
	ReadyContainers int               `json:"readyContainers"`
	TotalContainers int               `json:"totalContainers"`
	Restarts        int32             `json:"restarts"`
	CreatedAt       time.Time         `json:"createdAt"`
	Image           string            `json:"image,omitempty"`
	Containers      []ContainerStatus `json:"containers"`
	Labels          map[string]string `json:"labels,omitempty"`
}

// ContainerStatus 是容器级状态，重启次数和 Waiting.Reason
// （CrashLoopBackOff / ImagePullBackOff）是排障的第一现场。
type ContainerStatus struct {
	Name     string `json:"name"`
	Ready    bool   `json:"ready"`
	Restarts int32  `json:"restarts"`
	Image    string `json:"image,omitempty"`
	State    string `json:"state"` // running | waiting | terminated
	Reason   string `json:"reason,omitempty"`
}

// Experiment 是 ResilienceTest 的展示投影。
//
// Spec 原样保留（它就是用户的「期望状态」）；
// Status 里的 MetricsSnapshot 也原样保留 —— 前端要把
// baseline 和 duringFault 并排比较，任何预聚合都会丢信息。
type Experiment struct {
	Name               string           `json:"name"`
	Namespace          string           `json:"namespace"`
	CreatedAt          time.Time        `json:"createdAt"`
	Generation         int64            `json:"generation"`
	ObservedGeneration int64            `json:"observedGeneration"`
	Spec               ExperimentSpec   `json:"spec"`
	Status             ExperimentStatus `json:"status"`
}

// ExperimentSpec 是用户声明的期望。
type ExperimentSpec struct {
	Target         TargetSpec       `json:"target"`
	Hypothesis     []HypothesisRule `json:"hypothesis"`
	Fault          FaultSpec        `json:"fault"`
	Duration       string           `json:"duration"`
	SampleInterval string           `json:"sampleInterval,omitempty"`
	Endpoint       string           `json:"endpoint,omitempty"`
	Port           int32            `json:"port,omitempty"`
}

// TargetSpec 是被验证的工作负载。
type TargetSpec struct {
	Namespace string `json:"namespace"`
	Selector  string `json:"selector"`
}

// HypothesisRule 是一条可证伪的承诺。
type HypothesisRule struct {
	Name       string `json:"name"`
	Expression string `json:"expression"`
}

// FaultSpec 是验证手段。
type FaultSpec struct {
	Type        string  `json:"type"`
	Delay       string  `json:"delay,omitempty"`
	Jitter      string  `json:"jitter,omitempty"`
	Loss        float64 `json:"loss,omitempty"`
	GracePeriod int64   `json:"gracePeriod,omitempty"`
}

// ExperimentStatus 是控制器写入的观测结果。
type ExperimentStatus struct {
	Phase             string             `json:"phase"`
	Verdict           string             `json:"verdict"`
	Baseline          *MetricsSnapshot   `json:"baseline,omitempty"`
	DuringFault       *MetricsSnapshot   `json:"duringFault,omitempty"`
	HypothesisResults []HypothesisResult `json:"hypothesisResults"`
	InjectedPods      []string           `json:"injectedPods"`
	BreachSince       *time.Time         `json:"breachSince,omitempty"`
	StartedAt         *time.Time         `json:"startedAt,omitempty"`
	CompletedAt       *time.Time         `json:"completedAt,omitempty"`
	Message           string             `json:"message,omitempty"`
	Conditions        []Condition        `json:"conditions"`
}

// MetricsSnapshot 是一轮采样的聚合结果。
type MetricsSnapshot struct {
	ErrorRate         float64    `json:"errorRate"`
	LatencyP50        float64    `json:"latencyP50"`
	LatencyP90        float64    `json:"latencyP90"`
	LatencyP99        float64    `json:"latencyP99"`
	LatencyMax        float64    `json:"latencyMax"`
	LatencyMean       float64    `json:"latencyMean"`
	SampleCount       int        `json:"sampleCount"`
	SuccessCount      int        `json:"successCount"`
	FailureCount      int        `json:"failureCount"`
	TransportFailures int        `json:"transportFailures"`
	HTTPFailures      int        `json:"httpFailures"`
	ReadyReplicas     int32      `json:"readyReplicas"`
	At                *time.Time `json:"at,omitempty"`
}

// HypothesisResult 是单条承诺的判定 + 实测值。
type HypothesisResult struct {
	Name       string            `json:"name"`
	Expression string            `json:"expression"`
	Passed     bool              `json:"passed"`
	Actual     map[string]string `json:"actual,omitempty"`
	Message    string            `json:"message,omitempty"`
}

// Event 是集群事件流。
type Event struct {
	Time      time.Time `json:"time"`
	Type      string    `json:"type"`
	Reason    string    `json:"reason"`
	Object    string    `json:"object"`
	Namespace string    `json:"namespace"`
	Message   string    `json:"message"`
	Count     int32     `json:"count"`
	Component string    `json:"component,omitempty"`
}

// Collector 持有三套客户端：
//
//	kube      core / apps 资源
//	crd       ResilienceTest（controller-runtime client，直接吃 typed Scheme）
//	discovery 集群版本
//
// 为什么不用 mgr.GetClient()：dashboard 是独立进程，没有 manager，
// 也不需要 cache/informer。直接用 controller-runtime 的
// client.New（非缓存、直连）最省事，还不用手写 REST 路径。
type Collector struct {
	kube      kubernetes.Interface
	crd       ctrlclient.Client
	discovery discovery.DiscoveryInterface
	context   string
}

// LoadConfig 按 kubectl 的同一套规则加载配置（KUBECONFIG / ~/.kube/config / in-cluster）。
func LoadConfig(kubeconfig string) (*rest.Config, string, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		rules.ExplicitPath = kubeconfig
	}
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{})
	cfg, err := cc.ClientConfig()
	if err != nil {
		return nil, "", err
	}
	raw, err := cc.RawConfig()
	if err != nil {
		return cfg, "", nil
	}
	return cfg, raw.CurrentContext, nil
}

// NewCollector 建立连接。注意它不访问网络，所以「kubeconfig 存在但
// 集群连不上」要等到第一次 Collect 才会暴露。
func NewCollector(kubeconfig string) (*Collector, error) {
	cfg, ctxName, err := LoadConfig(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("加载 kubeconfig 失败: %w", err)
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("创建 clientset 失败: %w", err)
	}
	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("创建 discovery client 失败: %w", err)
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := resiliencev1alpha1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	crd, err := ctrlclient.New(cfg, ctrlclient.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("创建 CRD client 失败: %w", err)
	}
	return &Collector{kube: kube, crd: crd, discovery: disc, context: ctxName}, nil
}

// Context 返回当前 kubeconfig context 名，用于页面顶部标注「连的是哪个集群」。
func (c *Collector) Context() string { return c.context }

// Collect 拉取一次完整快照。
//
// 必需资源（Pod / Node / Namespace / Deployment）失败时返回错误，
// 因为缺了它们页面没有意义；ResilienceTest 和 Event 的失败降级为
// warning —— CRD 没装、或 ServiceAccount 没有 events 权限时，
// 仍然应该能看集群状态。这个边界是刻意设计的：
// **监控台自己不能因为「监控对象缺失」而整个白屏。**
func (c *Collector) Collect(ctx context.Context, now time.Time) (*Snapshot, error) {
	snap := &Snapshot{
		GeneratedAt: now.UTC(),
		Source:      "live",
		Context:     c.context,
		Warnings:    []string{},
	}

	pods, err := c.kube.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("读取 Pod 失败: %w", err)
	}
	nodes, err := c.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("读取 Node 失败: %w", err)
	}
	namespaces, err := c.kube.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("读取 Namespace 失败: %w", err)
	}
	deployments, err := c.kube.AppsV1().Deployments(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("读取 Deployment 失败: %w", err)
	}

	snap.Pods = buildPods(pods.Items)
	snap.Nodes = buildNodes(nodes.Items, pods.Items)
	snap.Deployments = buildDeployments(deployments.Items)
	snap.Namespaces = buildNamespaces(namespaces.Items, pods.Items, deployments.Items)
	snap.Summary = buildSummary(snap)

	var rts resiliencev1alpha1.ResilienceTestList
	if err := c.crd.List(ctx, &rts); err != nil {
		snap.Warnings = append(snap.Warnings,
			"读取 ResilienceTest 失败（CRD 可能未安装）: "+shortErr(err))
	} else {
		snap.Experiments = make([]Experiment, 0, len(rts.Items))
		for i := range rts.Items {
			snap.Experiments = append(snap.Experiments, convertExperiment(&rts.Items[i]))
		}
		sort.Slice(snap.Experiments, func(i, j int) bool {
			return snap.Experiments[i].CreatedAt.After(snap.Experiments[j].CreatedAt)
		})
	}

	events, err := c.kube.CoreV1().Events(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		snap.Warnings = append(snap.Warnings, "读取 Event 失败: "+shortErr(err))
	} else {
		snap.Events = buildEvents(events.Items)
	}

	if v, err := c.discovery.ServerVersion(); err != nil {
		snap.Warnings = append(snap.Warnings, "读取集群版本失败: "+shortErr(err))
	} else {
		snap.ClusterVersion = v.GitVersion
	}

	return snap, nil
}

func buildSummary(s *Snapshot) Summary {
	sum := Summary{
		Nodes:       len(s.Nodes),
		Pods:        len(s.Pods),
		Namespaces:  len(s.Namespaces),
		Deployments: len(s.Deployments),
	}
	for _, n := range s.Nodes {
		if n.Ready {
			sum.NodesReady++
		}
	}
	for _, p := range s.Pods {
		// Running 不等于 Ready：CrashLoopBackOff / 探针失败时
		// phase 仍是 Running，但容器没就绪。首页的「就绪 Pod」
		// 和健康判断必须用 Ready，否则会把坏 Pod 显示成健康。
		if p.Ready {
			sum.PodsReady++
		}
		switch p.Phase {
		case "Running":
			sum.PodsRunning++
		case "Pending":
			sum.PodsPending++
		case "Failed":
			sum.PodsFailed++
		}
	}
	return sum
}

func buildNodes(items []corev1.Node, pods []corev1.Pod) []Node {
	used := make(map[string]int, len(items))
	for i := range pods {
		if pods[i].Spec.NodeName != "" {
			used[pods[i].Spec.NodeName]++
		}
	}
	out := make([]Node, 0, len(items))
	for i := range items {
		n := &items[i]
		node := Node{
			Name:       n.Name,
			InternalIP: nodeInternalIP(n),
			Version:    n.Status.NodeInfo.KubeletVersion,
			OS:         n.Status.NodeInfo.OperatingSystem,
			Arch:       n.Status.NodeInfo.Architecture,
			CPU:        n.Status.Capacity.Cpu().String(),
			Memory:     n.Status.Capacity.Memory().String(),
			PodsUsed:   used[n.Name],
			CreatedAt:  n.CreationTimestamp.Time,
			Roles:      nodeRoles(n),
			Conditions: []Condition{},
			Taints:     []string{},
		}
		if capacity, ok := n.Status.Capacity[corev1.ResourcePods]; ok {
			if v, err := strconv.Atoi(capacity.String()); err == nil {
				node.PodsCapacity = v
			}
		}
		for _, c := range n.Status.Conditions {
			cond := convertCondition(string(c.Type), string(c.Status), c.Reason, c.Message, c.LastTransitionTime)
			node.Conditions = append(node.Conditions, cond)
			if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
				node.Ready = true
			}
		}
		for _, t := range n.Spec.Taints {
			if t.Value == "" {
				node.Taints = append(node.Taints, fmt.Sprintf("%s:%s", t.Key, t.Effect))
			} else {
				node.Taints = append(node.Taints, fmt.Sprintf("%s=%s:%s", t.Key, t.Value, t.Effect))
			}
		}
		out = append(out, node)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func nodeInternalIP(n *corev1.Node) string {
	for _, a := range n.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			return a.Address
		}
	}
	return ""
}

func nodeRoles(n *corev1.Node) []string {
	seen := map[string]bool{}
	for k := range n.Labels {
		const prefix = "node-role.kubernetes.io/"
		if strings.HasPrefix(k, prefix) {
			role := strings.TrimPrefix(k, prefix)
			if role != "" && !seen[role] {
				seen[role] = true
			}
		}
	}
	roles := make([]string, 0, len(seen))
	for r := range seen {
		roles = append(roles, r)
	}
	sort.Strings(roles)
	if len(roles) == 0 {
		return []string{"worker"}
	}
	return roles
}

func buildPods(items []corev1.Pod) []Pod {
	out := make([]Pod, 0, len(items))
	for i := range items {
		p := &items[i]
		pod := Pod{
			Name:       p.Name,
			Namespace:  p.Namespace,
			Node:       p.Spec.NodeName,
			Phase:      string(p.Status.Phase),
			CreatedAt:  p.CreationTimestamp.Time,
			Labels:     p.Labels,
			Containers: []ContainerStatus{},
			Ready:      podReady(p),
		}
		if len(p.Spec.Containers) > 0 {
			pod.Image = p.Spec.Containers[0].Image
		}
		pod.TotalContainers = len(p.Spec.Containers)

		byName := make(map[string]corev1.ContainerStatus, len(p.Status.ContainerStatuses))
		for _, cs := range p.Status.ContainerStatuses {
			byName[cs.Name] = cs
		}
		for _, c := range p.Spec.Containers {
			cs, ok := byName[c.Name]
			state, reason := containerState(cs)
			item := ContainerStatus{
				Name:     c.Name,
				Image:    c.Image,
				State:    state,
				Reason:   reason,
				Ready:    false,
				Restarts: 0,
			}
			if ok {
				item.Ready = cs.Ready
				item.Restarts = cs.RestartCount
				item.Image = cs.Image
				if cs.Ready {
					pod.ReadyContainers++
				}
				pod.Restarts += cs.RestartCount
			}
			pod.Containers = append(pod.Containers, item)
		}
		out = append(out, pod)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func podReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func containerState(cs corev1.ContainerStatus) (state, reason string) {
	switch {
	case cs.State.Running != nil:
		return "running", ""
	case cs.State.Waiting != nil:
		return "waiting", cs.State.Waiting.Reason
	case cs.State.Terminated != nil:
		return "terminated", cs.State.Terminated.Reason
	default:
		return "waiting", ""
	}
}

func buildDeployments(items []appsv1.Deployment) []Deployment {
	out := make([]Deployment, 0, len(items))
	for i := range items {
		d := &items[i]
		desired := int32(1)
		if d.Spec.Replicas != nil {
			desired = *d.Spec.Replicas
		}
		image := ""
		if len(d.Spec.Template.Spec.Containers) > 0 {
			image = d.Spec.Template.Spec.Containers[0].Image
		}
		selector := ""
		if s, err := metav1.LabelSelectorAsSelector(d.Spec.Selector); err == nil {
			selector = s.String()
		}
		dep := Deployment{
			Name:       d.Name,
			Namespace:  d.Namespace,
			Image:      image,
			Selector:   selector,
			Desired:    desired,
			Ready:      d.Status.ReadyReplicas,
			Available:  d.Status.AvailableReplicas,
			Updated:    d.Status.UpdatedReplicas,
			CreatedAt:  d.CreationTimestamp.Time,
			Conditions: []Condition{},
		}
		for _, c := range d.Status.Conditions {
			dep.Conditions = append(dep.Conditions,
				convertCondition(string(c.Type), string(c.Status), c.Reason, c.Message, c.LastTransitionTime))
		}
		out = append(out, dep)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func buildNamespaces(items []corev1.Namespace, pods []corev1.Pod, deps []appsv1.Deployment) []Namespace {
	podCount := map[string]*Namespace{}
	out := make([]Namespace, 0, len(items))
	for i := range items {
		ns := Namespace{
			Name:      items[i].Name,
			Phase:     string(items[i].Status.Phase),
			CreatedAt: items[i].CreationTimestamp.Time,
		}
		out = append(out, ns)
		podCount[ns.Name] = &out[len(out)-1]
	}
	for i := range pods {
		ns := podCount[pods[i].Namespace]
		if ns == nil {
			continue
		}
		ns.Pods++
		switch pods[i].Status.Phase {
		case corev1.PodRunning:
			ns.Running++
		case corev1.PodPending:
			ns.Pending++
		case corev1.PodFailed:
			ns.Failed++
		}
	}
	for i := range deps {
		if ns := podCount[deps[i].Namespace]; ns != nil {
			ns.Deployments++
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func buildEvents(items []corev1.Event) []Event {
	out := make([]Event, 0, len(items))
	for i := range items {
		ev := &items[i]
		count := ev.Count
		if ev.Series != nil {
			count = ev.Series.Count
		}
		if count <= 0 {
			count = 1
		}
		component := ev.Source.Component
		if component == "" {
			component = ev.ReportingController
		}
		out = append(out, Event{
			Time:      eventTime(ev),
			Type:      ev.Type,
			Reason:    ev.Reason,
			Object:    ev.InvolvedObject.Kind + "/" + ev.InvolvedObject.Name,
			Namespace: ev.Namespace,
			Message:   ev.Message,
			Count:     count,
			Component: component,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	if len(out) > 80 {
		out = out[:80]
	}
	return out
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

func convertExperiment(rt *resiliencev1alpha1.ResilienceTest) Experiment {
	hyp := make([]HypothesisRule, 0, len(rt.Spec.Hypothesis))
	for _, h := range rt.Spec.Hypothesis {
		hyp = append(hyp, HypothesisRule{Name: h.Name, Expression: h.Expression})
	}

	spec := ExperimentSpec{
		Target: TargetSpec{
			Namespace: rt.Spec.Target.Namespace,
			Selector:  rt.Spec.Target.Selector,
		},
		Hypothesis: hyp,
		Fault: FaultSpec{
			Type:        string(rt.Spec.Fault.Type),
			Delay:       rt.Spec.Fault.Delay,
			Jitter:      rt.Spec.Fault.Jitter,
			Loss:        rt.Spec.Fault.Loss,
			GracePeriod: rt.Spec.Fault.GracePeriod,
		},
		Duration:       rt.Spec.Duration,
		SampleInterval: rt.Spec.SampleInterval,
		Endpoint:       rt.Spec.Endpoint,
		Port:           rt.Spec.Port,
	}

	results := make([]HypothesisResult, 0, len(rt.Status.HypothesisResults))
	for _, r := range rt.Status.HypothesisResults {
		actual := make(map[string]string, len(r.Actual))
		for k, v := range r.Actual {
			actual[k] = v
		}
		results = append(results, HypothesisResult{
			Name:       r.Name,
			Expression: r.Expression,
			Passed:     r.Passed,
			Actual:     actual,
			Message:    r.Message,
		})
	}

	conds := make([]Condition, 0, len(rt.Status.Conditions))
	for _, c := range rt.Status.Conditions {
		conds = append(conds, convertCondition(c.Type, string(c.Status), c.Reason, c.Message, c.LastTransitionTime))
	}

	status := ExperimentStatus{
		Phase:             string(rt.Status.Phase),
		Verdict:           string(rt.Status.Verdict),
		Baseline:          convertMetrics(rt.Status.Baseline),
		DuringFault:       convertMetrics(rt.Status.DuringFault),
		HypothesisResults: results,
		InjectedPods:      append([]string{}, rt.Status.InjectedPods...),
		BreachSince:       timePtr(rt.Status.BreachSince),
		StartedAt:         timePtr(rt.Status.StartedAt),
		CompletedAt:       timePtr(rt.Status.CompletedAt),
		Message:           rt.Status.Message,
		Conditions:        conds,
	}
	if status.InjectedPods == nil {
		status.InjectedPods = []string{}
	}

	return Experiment{
		Name:               rt.Name,
		Namespace:          rt.Namespace,
		CreatedAt:          rt.CreationTimestamp.Time,
		Generation:         rt.Generation,
		ObservedGeneration: rt.Status.ObservedGeneration,
		Spec:               spec,
		Status:             status,
	}
}

func convertMetrics(m *resiliencev1alpha1.MetricsSnapshot) *MetricsSnapshot {
	if m == nil {
		return nil
	}
	out := &MetricsSnapshot{
		ErrorRate:         m.ErrorRate,
		LatencyP50:        m.LatencyP50,
		LatencyP90:        m.LatencyP90,
		LatencyP99:        m.LatencyP99,
		LatencyMax:        m.LatencyMax,
		LatencyMean:       m.LatencyMean,
		SampleCount:       m.SampleCount,
		SuccessCount:      m.SuccessCount,
		FailureCount:      m.FailureCount,
		TransportFailures: m.TransportFailures,
		HTTPFailures:      m.HTTPFailures,
		ReadyReplicas:     m.ReadyReplicas,
	}
	if m.At != nil {
		t := m.At.Time
		out.At = &t
	}
	return out
}

func convertCondition(typ, status, reason, message string, transition metav1.Time) Condition {
	c := Condition{Type: typ, Status: status, Reason: reason, Message: message}
	if !transition.IsZero() {
		t := transition.Time
		c.LastTransitionTime = &t
	}
	return c
}

func timePtr(t *metav1.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.Time
	return &v
}

func shortErr(err error) string {
	msg := err.Error()
	// 用字节 10 而不是换行转义，避免源码里的转义在不同工具链下被展开。
	if i := strings.IndexByte(msg, 10); i >= 0 {
		msg = msg[:i]
	}
	runes := []rune(msg)
	if len(runes) > 300 {
		return string(runes[:300]) + "…"
	}
	return msg
}
