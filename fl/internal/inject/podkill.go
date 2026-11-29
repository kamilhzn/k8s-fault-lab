// Package inject 实现各类故障注入器。
//
// 设计约定（很重要，面试可讲）：
//  1. 每个注入器都返回「已执行的动作」，供报告记录
//  2. 默认 dry-run，必须显式 --yes 才真的动手
//  3. 任何注入器都不允许"无选择器全量操作"——防误伤
package inject

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// PodKillOptions Pod 删除注入参数。
type PodKillOptions struct {
	Namespace     string
	LabelSelector string
	GracePeriod   int64 // GracePeriod 秒；0 表示强制删除
	DryRun        bool  // DryRun 为 true 时只列出目标不删除
	JustOne       bool
}

// PodKillResult 注入结果。
type PodKillResult struct {
	Targets []string
	Deleted []string
	At      time.Time
	DryRun  bool
}

// PodKill 删除匹配 selector 的 Pod。
//
// 为什么用 client-go 而不是 exec kubectl？
//   - 可以直接拿到结构化结果（不需要解析文本输出）
//   - 能精确控制 GracePeriod、dry-run
//   - 后面做 Operator 时是同一套 API
func PodKill(ctx context.Context, cs kubernetes.Interface, o PodKillOptions) (*PodKillResult, error) {
	if o.Namespace == "" {
		return nil, fmt.Errorf("namespace 不能为空")
	}
	// 安全检查：空 selector 会匹配所有 Pod，绝不允许
	if o.LabelSelector == "" {
		return nil, fmt.Errorf("拒绝执行：selector 为空会匹配全部 Pod，请显式指定如 app=probe")
	}

	list, err := cs.CoreV1().Pods(o.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: o.LabelSelector,
	})
	if err != nil {
		return nil, fmt.Errorf("列出 Pod 失败: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, fmt.Errorf("没有匹配的命名空间 %s 没有匹配 %q 的 Pod", o.Namespace, o.LabelSelector)
	}

	res := &PodKillResult{At: time.Now(), DryRun: o.DryRun}
	for _, p := range list.Items {
		res.Targets = append(res.Targets, p.Name)
	}

	if o.DryRun {
		return res, nil
	}

	for _, p := range list.Items {
		gp := o.GracePeriod
		opts := metav1.DeleteOptions{GracePeriodSeconds: &gp}
		if gp == 0 {
			// 0 秒宽限期 = 立即杀，模拟"进程被 SIGKILL"
			zero := int64(0)
			opts.GracePeriodSeconds = &zero
		}
		if derr := cs.CoreV1().Pods(o.Namespace).Delete(ctx, p.Name, opts); derr != nil {
			return res, fmt.Errorf("删除 %s 失败: %w", p.Name, derr)
		}
		res.Deleted = append(res.Deleted, p.Name)

		if o.JustOne {
			break
		}
	}
	return res, nil
}
