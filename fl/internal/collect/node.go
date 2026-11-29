package collect

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

func NodeInfoGet(ctx context.Context, cs kubernetes.Interface) ([]NodeInfo, error) {
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("列出Node失败：%w", err)
	}

	res := make([]NodeInfo, 0, len(nodes.Items))
	for _, n := range nodes.Items {
		nf := NodeInfo{
			Capacity:    n.Status.Capacity,
			Allocatable: n.Status.Allocatable,
			Conditions:  n.Status.Conditions,
			System:      n.Status.NodeInfo,
			Addresses:   n.Status.Addresses,
		}
		res = append(res, nf)
	}
	return res, nil
}
