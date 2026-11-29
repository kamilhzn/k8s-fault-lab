package collect

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type PodGetOptions struct {
	Namespace string
	Selector  string
}

func PodInfoGet(ctx context.Context, cs kubernetes.Interface, o PodGetOptions) ([]PodInfo, error) {
	if o.Namespace == "" {
		return nil, fmt.Errorf("namespace 不能为空")
	}

	lists, err := cs.CoreV1().Pods(o.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("列出 Pod 失败: %w", err)
	}

	res := make([]PodInfo, 0, len(lists.Items))

	for _, p := range lists.Items {

		var restarts int32
		for _, cs := range p.Status.ContainerStatuses {
			restarts += cs.RestartCount
		}

		var st *time.Time
		if !p.Status.StartTime.IsZero() {
			t := p.Status.StartTime.Time
			st = &t
		}

		containers := make([]ContainerInfo, 0, len(p.Status.ContainerStatuses))
		laststates := make([]LastStateInfo, 0, len(p.Status.ContainerStatuses))
		for _, c := range p.Status.ContainerStatuses {
			ci := ContainerInfo{
				Name:         c.Name,
				Ready:        c.Ready,
				RestartCount: c.RestartCount,
			}
			laststate := LastStateInfo{}
			if t := c.LastTerminationState.Terminated; t != nil {
				laststate = LastStateInfo{
					Reason:     t.Reason,
					Exitcode:   t.ExitCode,
					Signal:     t.Signal,
					StartedAt:  &t.StartedAt.Time,
					FinishedAt: &t.FinishedAt.Time,
					Message:    t.Message,
				}
			}
			laststates = append(laststates, laststate)
			containers = append(containers, ci)
		}
		res = append(res, PodInfo{
			UID:          string(p.UID),
			Name:         p.Name,
			Namespace:    p.Namespace,
			Status:       string(p.Status.Phase),
			NodeName:     p.Spec.NodeName,
			Ip:           p.Status.PodIP,
			StartTime:    st,
			Containers:   containers,
			RestartCount: restarts,
			LastState:    laststates,
		})
	}

	return res, nil
}
