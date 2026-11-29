package inject

import (
	"context"
	"fmt"
	"strconv"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type CPUOptions struct {
	Namespace     string
	LabelSelector string
	Duration      time.Duration
	DryRun        bool
}

type CPUResult struct {
	Targets  []string
	Injected []string
	At       time.Time
	DryRun   bool
}

func CPU(ctx context.Context, cs *kubernetes.Clientset, o CPUOptions) (*CPUResult, error) {
	if o.Namespace == "" {
		return nil, fmt.Errorf("namespace 不能为空")
	}
	if o.LabelSelector == "" {
		return nil, fmt.Errorf("拒绝执行：selector 为空会匹配全部 Pod，请显式指定如 app=probe")
	}
	if o.Duration < 0 {
		return nil, fmt.Errorf("持续时间不能为负数")
	}

	list, err := cs.CoreV1().Pods(o.Namespace).List(ctx, metav1.ListOptions{LabelSelector: o.LabelSelector})
	if err != nil {
		return nil, fmt.Errorf("列出 Pod 失败: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, fmt.Errorf("没有匹配 %q 的 Pod", o.LabelSelector)
	}

	res := &CPUResult{At: time.Now(), DryRun: o.DryRun}
	for _, pod := range list.Items {
		res.Targets = append(res.Targets, pod.Name)
	}

	if o.DryRun {
		return res, nil
	}

	ms := o.Duration.Milliseconds()
	for _, pod := range list.Items {
		if err := proxyToPod(ctx, cs, o.Namespace, pod.Name, 8080, ms); err != nil {
			return res, fmt.Errorf("Pod %s 注入失败: %w", pod.Name, err)
		}
		res.Injected = append(res.Injected, pod.Name)
	}
	return res, nil
}

func proxyToPod(ctx context.Context, cs *kubernetes.Clientset, ns, podName string,
	port int, ms int64) error {
	req := cs.CoreV1().RESTClient().
		Get().
		Namespace(ns).
		Resource("pods").
		Name(fmt.Sprintf("%s:%d", podName, port)).
		SubResource("proxy").
		Suffix("cpu").
		Param("ms", strconv.FormatInt(ms, 10))

	_, err := req.DoRaw(ctx)
	if err != nil {
		return fmt.Errorf("proxy 请求失败（可能Pod端口不对或probe 未启动）: %w", err)
	}
	return nil
}
