package collect

import (
	"context"
	"fmt"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type EventGetInfo struct {
	Namespace string
	Selector  string
	Limit     int64
}

func EventGet(ctx context.Context, cs kubernetes.Interface, o EventGetInfo) ([]EventInfo, error) {
	if o.Namespace == "" {
		return nil, fmt.Errorf("namespace 不能为空")
	}

	selector := fmt.Sprintf(
		"involvedObject.kind=Pod,involvedObject.namespace=%s",
		o.Namespace,
	)

	limit := o.Limit
	if limit <= 0 {
		limit = 500
	}

	var all []corev1.Event
	continueToken := ""
	for {
		page, err := cs.CoreV1().Events(o.Namespace).List(ctx, metav1.ListOptions{
			FieldSelector: selector,
			Limit:         limit,
			Continue:      continueToken,
		})
		if err != nil {
			return nil, fmt.Errorf("列出 Events 失败: %w", err)
		}
		all = append(all, page.Items...)
		continueToken = page.Continue
		if continueToken == "" {
			break
		}
	}

	res := make([]EventInfo, 0, len(all))
	for _, e := range all {
		t := eventTime(e)
		res = append(res, EventInfo{
			Time:   t,
			Type:   e.Type,
			Reason: e.Reason,
			Note:   e.Message,             // core/v1 的消息字段叫 Message
			Count:  e.Count,               // 顺手带上聚合次数，排查重复事件很有用
			Object: e.InvolvedObject.Name, // 关联到具体 Pod
		})
	}

	sort.Slice(res, func(i, j int) bool {
		return res[i].Time.Before(res[j].Time)
	})
	return res, nil
}

func eventTime(e corev1.Event) time.Time {
	switch {
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	case !e.FirstTimestamp.IsZero():
		return e.FirstTimestamp.Time
	default:
		return e.CreationTimestamp.Time
	}
}
