package aiops

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// actionSpecs 是修复工具白名单。它会原样进入 prompt，也会在服务端
// 用于校验模型返回的 tool 名；模型无法通过编造工具名绕过。
var actionSpecs = []ActionSpec{
	{
		Tool:        "restart_deployment",
		Title:       "滚动重启 Deployment",
		Description: "给 Pod 模板加 restartedAt 注解，触发一次滚动重启。适合瞬时故障、探针抖动；不解决配置/镜像错误。",
		Risk:        "low",
		AutoAllowed: true,
		Params: []ParamSpec{
			{Name: "namespace", Type: "string", Required: true},
			{Name: "name", Type: "string", Required: true},
		},
	},
	{
		Tool:        "delete_pod",
		Title:       "删除单个 Pod",
		Description: "删除一个异常 Pod，让 ReplicaSet 重建。适合卡死但控制器未处理的 Pod；CrashLoop 可能只是换一个 Pod 继续崩。",
		Risk:        "low",
		AutoAllowed: true,
		Params: []ParamSpec{
			{Name: "namespace", Type: "string", Required: true},
			{Name: "name", Type: "string", Required: true},
		},
	},
	{
		Tool:        "rollback_deployment",
		Title:       "回滚 Deployment",
		Description: "把 Deployment 的 Pod 模板恢复为上一个历史 ReplicaSet 的模板。适合最近一次发布/配置变更导致的启动失败。",
		Risk:        "medium",
		AutoAllowed: false,
		Params: []ParamSpec{
			{Name: "namespace", Type: "string", Required: true},
			{Name: "name", Type: "string", Required: true},
		},
	},
	{
		Tool:        "scale_deployment",
		Title:       "调整副本数",
		Description: "在 1-20 范围内调整 Deployment 副本数。只在容量不足且节点有余量时使用。",
		Risk:        "medium",
		AutoAllowed: false,
		Params: []ParamSpec{
			{Name: "namespace", Type: "string", Required: true},
			{Name: "name", Type: "string", Required: true},
			{Name: "replicas", Type: "integer", Required: true},
		},
	},
	{
		Tool:        "stop_resilience_test",
		Title:       "停止故障实验",
		Description: "删除 ResilienceTest，由 controller 的 finalizer 撤销 tc/临时容器。适合计划内实验已确认违反假设、继续注入没有价值时。",
		Risk:        "low",
		AutoAllowed: true,
		Params: []ParamSpec{
			{Name: "namespace", Type: "string", Required: true},
			{Name: "name", Type: "string", Required: true},
		},
	},
	{
		Tool:        "noop",
		Title:       "不执行集群变更",
		Description: "只记录分析结论和后续建议。适合证据不足、节点级故障或需要人工修改配置的场景。",
		Risk:        "low",
		AutoAllowed: true,
	},
}

func ActionCatalog() []ActionSpec {
	out := make([]ActionSpec, len(actionSpecs))
	copy(out, actionSpecs)
	return out
}

func lookupAction(tool string) (ActionSpec, bool) {
	for _, spec := range actionSpecs {
		if spec.Tool == tool {
			return spec, true
		}
	}
	return ActionSpec{}, false
}

// ActionExecutor 执行经过白名单校验的修复动作。
// 它没有 shell、没有 exec、没有任意 kubectl；每个分支都是 typed API。
type ActionExecutor struct {
	kube    kubernetes.Interface
	crd     ctrlclient.Client
	allowed map[string]bool
	logger  *log.Logger
}

func NewActionExecutor(kube kubernetes.Interface, crd ctrlclient.Client, namespaces []string, logger *log.Logger) *ActionExecutor {
	if logger == nil {
		logger = log.Default()
	}
	allowed := make(map[string]bool, len(namespaces))
	for _, ns := range namespaces {
		ns = strings.TrimSpace(ns)
		if ns != "" {
			allowed[ns] = true
		}
	}
	return &ActionExecutor{kube: kube, crd: crd, allowed: allowed, logger: logger}
}

// AutoEligible 是自动执行策略：只有 low risk + 目录标记 autoAllowed +
// 通过目标归属校验的动作才允许无人值守执行。
func (e *ActionExecutor) AutoEligible(inc *Incident, action *ProposedAction) bool {
	spec, ok := lookupAction(action.Tool)
	if !ok || !spec.AutoAllowed || strings.ToLower(action.Risk) != "low" {
		return false
	}
	return e.Validate(inc, action) == nil
}

// Validate 是执行前的最后一道闸：
//   - tool 必须在白名单；
//   - namespace 必须在 allowlist，且与事件 namespace 一致；
//   - name 必须是事件 target / 证据里出现过的资源，防止模型幻觉到别的服务；
//   - 参数类型/范围合法。
func (e *ActionExecutor) Validate(inc *Incident, action *ProposedAction) error {
	if inc == nil || action == nil {
		return fmt.Errorf("事件或动作为空")
	}
	spec, ok := lookupAction(action.Tool)
	if !ok {
		return fmt.Errorf("未知工具 %q（不在白名单）", action.Tool)
	}
	if action.Tool == "noop" {
		return nil
	}
	ns := argString(action.Args, "namespace")
	name := argString(action.Args, "name")
	if ns == "" || name == "" {
		return fmt.Errorf("%s 需要 namespace 和 name", spec.Tool)
	}
	if !e.allowedNamespace(ns) {
		return fmt.Errorf("namespace %q 不在 AIOps 白名单内", ns)
	}
	if inc.Target.Namespace != "" && ns != inc.Target.Namespace {
		return fmt.Errorf("动作 namespace %q 与事件 namespace %q 不一致", ns, inc.Target.Namespace)
	}

	switch action.Tool {
	case "restart_deployment", "rollback_deployment", "scale_deployment":
		if !e.isWorkloadOf(inc, ns, name) {
			return fmt.Errorf("Deployment %s/%s 不属于当前事件，拒绝执行", ns, name)
		}
		if action.Tool == "scale_deployment" {
			n, err := argInt(action.Args, "replicas")
			if err != nil || n < 1 || n > 20 {
				return fmt.Errorf("replicas 必须是 1-20 的整数")
			}
		}
	case "delete_pod":
		if !e.isPodOf(inc, ns, name) {
			return fmt.Errorf("Pod %s/%s 不在当前事件的证据里，拒绝执行", ns, name)
		}
	case "stop_resilience_test":
		if !e.isExperimentOf(inc, ns, name) {
			return fmt.Errorf("ResilienceTest %s/%s 不属于当前事件，拒绝执行", ns, name)
		}
	}
	if action.Risk == "" {
		action.Risk = spec.Risk
	}
	return nil
}

// Execute 执行动作并返回人类可读的结果。错误会由 engine 记录到动作历史。
func (e *ActionExecutor) Execute(ctx context.Context, inc *Incident, action *ProposedAction) (string, error) {
	if e.kube == nil {
		return "", fmt.Errorf("未连接集群")
	}
	if err := e.Validate(inc, action); err != nil {
		return "", err
	}
	ns := argString(action.Args, "namespace")
	name := argString(action.Args, "name")
	switch action.Tool {
	case "noop":
		return "按策略不执行集群变更：" + action.Reason, nil
	case "restart_deployment":
		if err := e.restartDeployment(ctx, ns, name); err != nil {
			return "", err
		}
		return fmt.Sprintf("已触发 Deployment %s/%s 滚动重启", ns, name), nil
	case "delete_pod":
		if err := e.kube.CoreV1().Pods(ns).Delete(ctx, name, metav1.DeleteOptions{GracePeriodSeconds: int64Ptr(0)}); err != nil && !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("删除 Pod 失败: %w", err)
		}
		return fmt.Sprintf("已删除 Pod %s/%s，等待控制器重建", ns, name), nil
	case "scale_deployment":
		n, _ := argInt(action.Args, "replicas")
		if err := e.scaleDeployment(ctx, ns, name, int32(n)); err != nil {
			return "", err
		}
		return fmt.Sprintf("已把 Deployment %s/%s 调整为 %d 副本", ns, name, n), nil
	case "rollback_deployment":
		rev, rs, err := e.rollbackDeployment(ctx, ns, name)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("已把 Deployment %s/%s 回滚到 revision %d（模板来自 %s）", ns, name, rev, rs), nil
	case "stop_resilience_test":
		if e.crd == nil {
			return "", fmt.Errorf("未安装 ResilienceTest CRD")
		}
		rt := &resiliencev1alpha1.ResilienceTest{}
		if err := e.crd.Get(ctx, ctrlclient.ObjectKey{Namespace: ns, Name: name}, rt); err != nil {
			if apierrors.IsNotFound(err) {
				return "实验已不存在（可能已被停止）", nil
			}
			return "", fmt.Errorf("读取实验失败: %w", err)
		}
		if err := e.crd.Delete(ctx, rt); err != nil && !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("停止实验失败: %w", err)
		}
		return fmt.Sprintf("已删除 ResilienceTest %s/%s，controller finalizer 将撤销故障", ns, name), nil
	}
	return "", fmt.Errorf("未实现工具 %q", action.Tool)
}

func (e *ActionExecutor) allowedNamespace(ns string) bool {
	if len(e.allowed) == 0 {
		return true
	}
	return e.allowed[ns]
}

func (e *ActionExecutor) isWorkloadOf(inc *Incident, ns, name string) bool {
	if inc.Target.Kind == "Deployment" && inc.Target.Namespace == ns && inc.Target.Name == name {
		return true
	}
	if inc.Evidence != nil && inc.Evidence.Workload != nil {
		w := inc.Evidence.Workload
		if w.Namespace == ns && w.Name == name {
			return true
		}
	}
	return false
}

func (e *ActionExecutor) isPodOf(inc *Incident, ns, name string) bool {
	if inc.Target.Kind == "Pod" && inc.Target.Namespace == ns && inc.Target.Name == name {
		return true
	}
	if inc.Evidence != nil {
		for _, p := range inc.Evidence.Pods {
			if p.Namespace == ns && p.Name == name {
				return true
			}
		}
	}
	return false
}

func (e *ActionExecutor) isExperimentOf(inc *Incident, ns, name string) bool {
	if inc.Target.Kind == "ResilienceTest" && inc.Target.Namespace == ns && inc.Target.Name == name {
		return true
	}
	if inc.Evidence != nil {
		for _, x := range inc.Evidence.Experiments {
			if x.Namespace == ns && x.Name == name {
				return true
			}
		}
	}
	return false
}

func (e *ActionExecutor) restartDeployment(ctx context.Context, ns, name string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		dep, err := e.kube.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if dep.Spec.Template.Annotations == nil {
			dep.Spec.Template.Annotations = map[string]string{}
		}
		dep.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] = time.Now().UTC().Format(time.RFC3339)
		_, err = e.kube.AppsV1().Deployments(ns).Update(ctx, dep, metav1.UpdateOptions{})
		return err
	})
}

func (e *ActionExecutor) scaleDeployment(ctx context.Context, ns, name string, replicas int32) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		dep, err := e.kube.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		dep.Spec.Replicas = &replicas
		_, err = e.kube.AppsV1().Deployments(ns).Update(ctx, dep, metav1.UpdateOptions{})
		return err
	})
}

func (e *ActionExecutor) rollbackDeployment(ctx context.Context, ns, name string) (int64, string, error) {
	dep, err := e.kube.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return 0, "", err
	}
	rsList, err := e.kube.AppsV1().ReplicaSets(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, "", fmt.Errorf("列出 ReplicaSet 失败: %w", err)
	}
	type revision struct {
		rev int64
		rs  *appsv1.ReplicaSet
	}
	var revisions []revision
	for i := range rsList.Items {
		rs := &rsList.Items[i]
		if !metav1.IsControlledBy(rs, dep) {
			continue
		}
		rev, _ := strconv.ParseInt(rs.Annotations["deployment.kubernetes.io/revision"], 10, 64)
		revisions = append(revisions, revision{rev: rev, rs: rs})
	}
	if len(revisions) < 2 {
		return 0, "", fmt.Errorf("Deployment %s/%s 没有可回滚的历史版本", ns, name)
	}
	sort.Slice(revisions, func(i, j int) bool { return revisions[i].rev > revisions[j].rev })
	current, _ := strconv.ParseInt(dep.Annotations["deployment.kubernetes.io/revision"], 10, 64)
	var prev *revision
	for i := range revisions {
		if revisions[i].rev != current {
			prev = &revisions[i]
			break
		}
	}
	if prev == nil {
		prev = &revisions[1]
	}
	template := prev.rs.Spec.Template.DeepCopy()
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		dep, err := e.kube.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		dep.Spec.Template = *template
		if dep.Spec.Template.Annotations == nil {
			dep.Spec.Template.Annotations = map[string]string{}
		}
		dep.Spec.Template.Annotations["faultlab.io/rolled-back-to"] = strconv.FormatInt(prev.rev, 10)
		_, err = e.kube.AppsV1().Deployments(ns).Update(ctx, dep, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		return 0, "", fmt.Errorf("回滚失败: %w", err)
	}
	return prev.rev, prev.rs.Name, nil
}

func argString(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	switch v := args[key].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatInt(int64(v), 10)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	default:
		return ""
	}
}

func argInt(args map[string]any, key string) (int, error) {
	if args == nil {
		return 0, fmt.Errorf("缺少 %s", key)
	}
	switch v := args[key].(type) {
	case float64:
		if v != float64(int(v)) {
			return 0, fmt.Errorf("%s 不是整数", key)
		}
		return int(v), nil
	case int:
		return v, nil
	case int64:
		return int(v), nil
	case string:
		return strconv.Atoi(strings.TrimSpace(v))
	default:
		return 0, fmt.Errorf("%s 类型不支持", key)
	}
}

func int64Ptr(v int64) *int64 { return &v }
