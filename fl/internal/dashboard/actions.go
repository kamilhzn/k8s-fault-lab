package dashboard

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 控制台只做两件写操作：创建 ResilienceTest、删除（停止）ResilienceTest。
//
// 故意不提供「直接 kill Pod」「直接 tc netem」这种按钮：
//   - 所有故障都必须有 spec（目标、假设、持续时间），否则无法归因；
//   - 撤销也必须走 controller 的 finalizer，直接操作集群会留下无法清理的 tc 规则。
// 所以这里的写路径只碰 CR，真正的注入/恢复仍然由 cmd/manager 执行。

var (
	durationPattern = regexp.MustCompile(`^[0-9]+(s|m)$`)
	samplePattern   = regexp.MustCompile(`^[0-9]+(ms|s)$`)
	delayPattern    = regexp.MustCompile(`^[0-9]+ms$`)
)

// CreateExperimentRequest 是 POST /api/v1/experiments 的请求体。
//
// 字段与 CRD spec 一一对应，但把「实验放在哪个 namespace」独立出来：
// 默认与 target.namespace 相同，允许高级用户把 CR 放到别的 namespace。
type CreateExperimentRequest struct {
	Namespace      string           `json:"namespace,omitempty"`
	Name           string           `json:"name,omitempty"`
	Target         TargetSpec       `json:"target"`
	Hypothesis     []HypothesisRule `json:"hypothesis"`
	Fault          FaultSpec        `json:"fault"`
	Duration       string           `json:"duration"`
	SampleInterval string           `json:"sampleInterval,omitempty"`
	Endpoint       string           `json:"endpoint,omitempty"`
	Port           int32            `json:"port,omitempty"`
}

// inputError 区分「用户输入不合法」和「API Server / 网络错误」。
// 前者返回 400，后者返回 5xx/409/403，前端才能给出正确提示。
type inputError struct{ msg string }

func (e *inputError) Error() string { return e.msg }

func invalidf(format string, args ...any) error {
	return &inputError{msg: fmt.Sprintf(format, args...)}
}

func isInputError(err error) bool {
	var ie *inputError
	return errors.As(err, &ie)
}

// buildCRD 校验并把请求转成 CR。校验尽量与 CRD 的 kubebuilder 标记对齐，
// 但错误信息是给人看的中文，而不是 API Server 的 OpenAPI 报错。
func (r CreateExperimentRequest) buildCRD() (*resiliencev1alpha1.ResilienceTest, error) {
	r.Namespace = strings.TrimSpace(r.Namespace)
	r.Target.Namespace = strings.TrimSpace(r.Target.Namespace)
	r.Target.Selector = strings.TrimSpace(r.Target.Selector)
	r.Duration = strings.TrimSpace(r.Duration)
	r.SampleInterval = strings.TrimSpace(r.SampleInterval)
	r.Endpoint = strings.TrimSpace(r.Endpoint)
	r.Name = strings.TrimSpace(r.Name)

	if r.Target.Namespace == "" {
		return nil, invalidf("target.namespace 不能为空")
	}
	if errs := validation.IsDNS1123Label(r.Target.Namespace); len(errs) > 0 {
		return nil, invalidf("target.namespace 不合法: %s", strings.Join(errs, "; "))
	}
	if r.Namespace == "" {
		r.Namespace = r.Target.Namespace
	}
	if errs := validation.IsDNS1123Label(r.Namespace); len(errs) > 0 {
		return nil, invalidf("namespace 不合法: %s", strings.Join(errs, "; "))
	}
	if r.Name != "" {
		if len(r.Name) > 253 {
			return nil, invalidf("实验名称不能超过 253 个字符")
		}
		if errs := validation.IsDNS1123Subdomain(r.Name); len(errs) > 0 {
			return nil, invalidf("实验名称不合法: %s", strings.Join(errs, "; "))
		}
	}

	if r.Target.Selector == "" {
		return nil, invalidf("target.selector 不能为空：空选择器会匹配整个命名空间")
	}
	if _, err := labels.Parse(r.Target.Selector); err != nil {
		return nil, invalidf("target.selector 不是合法的 label selector: %v", err)
	}

	if len(r.Hypothesis) == 0 {
		return nil, invalidf("至少需要一条 hypothesis")
	}
	if len(r.Hypothesis) > 10 {
		return nil, invalidf("hypothesis 最多 10 条")
	}
	for i, h := range r.Hypothesis {
		h.Name = strings.TrimSpace(h.Name)
		h.Expression = strings.TrimSpace(h.Expression)
		r.Hypothesis[i] = h
		if h.Name == "" {
			return nil, invalidf("hypothesis[%d].name 不能为空", i)
		}
		if utf8.RuneCountInString(h.Name) > 63 {
			return nil, invalidf("hypothesis[%d].name 不能超过 63 个字符", i)
		}
		if h.Expression == "" {
			return nil, invalidf("hypothesis[%d].expression 不能为空", i)
		}
		if len(h.Expression) > 1024 {
			return nil, invalidf("hypothesis[%d].expression 太长（最多 1024 字节）", i)
		}
	}

	if r.Duration == "" {
		return nil, invalidf("duration 不能为空，例如 30s / 1m")
	}
	if !durationPattern.MatchString(r.Duration) {
		return nil, invalidf("duration 只支持秒或分钟，例如 30s / 1m")
	}
	if d, err := time.ParseDuration(r.Duration); err != nil || d <= 0 {
		return nil, invalidf("duration 必须是正数，例如 30s / 1m")
	}

	if r.SampleInterval == "" {
		r.SampleInterval = "2s"
	}
	if !samplePattern.MatchString(r.SampleInterval) {
		return nil, invalidf("sampleInterval 只支持毫秒或秒，例如 500ms / 2s")
	}
	if d, err := time.ParseDuration(r.SampleInterval); err != nil || d <= 0 {
		return nil, invalidf("sampleInterval 必须是正数，例如 500ms / 2s")
	}

	if r.Endpoint == "" {
		r.Endpoint = "/healthz"
	}
	if !strings.HasPrefix(r.Endpoint, "/") {
		return nil, invalidf("endpoint 必须以 / 开头，例如 /healthz")
	}
	if strings.ContainsAny(r.Endpoint, " \t\r\n?") {
		return nil, invalidf("endpoint 不能包含空白或查询参数")
	}
	if r.Port == 0 {
		r.Port = 8080
	}
	if r.Port < 1 || r.Port > 65535 {
		return nil, invalidf("port 必须在 1-65535 之间")
	}

	fault := resiliencev1alpha1.FaultSpec{Type: resiliencev1alpha1.FaultType(r.Fault.Type)}
	switch fault.Type {
	case resiliencev1alpha1.FaultNetem:
		fault.Delay = strings.TrimSpace(r.Fault.Delay)
		fault.Jitter = strings.TrimSpace(r.Fault.Jitter)
		fault.Loss = r.Fault.Loss
		if fault.Jitter != "" && fault.Delay == "" {
			return nil, invalidf("设置 jitter 时必须同时设置 delay")
		}
		if fault.Delay == "" && fault.Loss <= 0 {
			return nil, invalidf("netem 至少需要 delay 或 loss 之一")
		}
		if fault.Delay != "" && !delayPattern.MatchString(fault.Delay) {
			return nil, invalidf("delay 只支持毫秒，例如 200ms")
		}
		if fault.Jitter != "" && !delayPattern.MatchString(fault.Jitter) {
			return nil, invalidf("jitter 只支持毫秒，例如 50ms")
		}
		if fault.Loss < 0 || fault.Loss > 100 {
			return nil, invalidf("loss 必须在 0-100 之间（百分比）")
		}
	case resiliencev1alpha1.FaultPodKill:
		if r.Fault.Delay != "" || r.Fault.Jitter != "" || r.Fault.Loss != 0 {
			return nil, invalidf("podkill 不支持 delay / jitter / loss")
		}
		fault.GracePeriod = r.Fault.GracePeriod
		if fault.GracePeriod < 0 || fault.GracePeriod > 3600 {
			return nil, invalidf("gracePeriod 必须在 0-3600 秒之间")
		}
		// CRD 的默认值是 30s；请求里 0 也表示「用默认」，避免用户
		// 以为 0 是「立即强杀」而实际被 API Server 改成 30。
		if fault.GracePeriod == 0 {
			fault.GracePeriod = 30
		}
	default:
		return nil, invalidf("fault.type 只支持 netem / podkill")
	}

	hyp := make([]resiliencev1alpha1.HypothesisRule, 0, len(r.Hypothesis))
	for _, h := range r.Hypothesis {
		hyp = append(hyp, resiliencev1alpha1.HypothesisRule{Name: h.Name, Expression: h.Expression})
	}

	rt := &resiliencev1alpha1.ResilienceTest{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: r.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "faultlab-dashboard",
			},
		},
		Spec: resiliencev1alpha1.ResilienceTestSpec{
			Target: resiliencev1alpha1.TargetSpec{
				Namespace: r.Target.Namespace,
				Selector:  r.Target.Selector,
			},
			Hypothesis:     hyp,
			Fault:          fault,
			Duration:       r.Duration,
			SampleInterval: r.SampleInterval,
			Endpoint:       r.Endpoint,
			Port:           r.Port,
		},
	}
	if r.Name != "" {
		rt.Name = r.Name
	} else {
		rt.GenerateName = "web-"
	}
	return rt, nil
}

// CreateExperiment 创建一条 ResilienceTest。返回创建后的对象，
// 让前端可以立即跳到详情页（status 还是空的，下一次轮询会补上）。
func (c *Collector) CreateExperiment(ctx context.Context, req CreateExperimentRequest) (*Experiment, error) {
	if c == nil || c.crd == nil {
		return nil, errors.New("未连接集群，不能创建实验")
	}
	rt, err := req.buildCRD()
	if err != nil {
		return nil, err
	}
	if err := c.crd.Create(ctx, rt); err != nil {
		return nil, err
	}
	exp := convertExperiment(rt)
	return &exp, nil
}

// DeleteExperiment 删除 CR。真正撤销注入的是 controller 的 finalizer：
// 这里只负责让删除请求进去，不能直接删 Pod 或 tc 规则。
func (c *Collector) DeleteExperiment(ctx context.Context, namespace, name string) error {
	if c == nil || c.crd == nil {
		return errors.New("未连接集群，不能停止实验")
	}
	rt := &resiliencev1alpha1.ResilienceTest{}
	if err := c.crd.Get(ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: name}, rt); err != nil {
		return err
	}
	return c.crd.Delete(ctx, rt)
}

// actionStatus 把错误映射成 HTTP 状态码。输入错误 400，K8s 语义错误
// 用对应的 4xx，其余按 500 处理；前端只需要展示 error 字段。
func actionStatus(err error) int {
	switch {
	case isInputError(err):
		return 400
	case apierrors.IsNotFound(err):
		return 404
	case apierrors.IsAlreadyExists(err):
		return 409
	case apierrors.IsForbidden(err):
		return 403
	case apierrors.IsInvalid(err):
		return 422
	case apierrors.IsConflict(err):
		return 409
	case apierrors.IsServiceUnavailable(err), apierrors.IsTimeout(err), apierrors.IsServerTimeout(err):
		return 503
	default:
		return 500
	}
}
