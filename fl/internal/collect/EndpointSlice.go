package collect

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type EndpointSliceOption struct {
	Namespace string
}

func EndpointInfoGet(ctx context.Context, cs kubernetes.Interface, o EndpointSliceOption) ([]EndpointSliceInfo, error) {
	if o.Namespace == "" {
		return nil, fmt.Errorf("Namespace不能为空")
	}

	slices, err := cs.DiscoveryV1().EndpointSlices(o.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("获取EndpointSlice失败：%w", err)
	}

	res := make([]EndpointSliceInfo, 0, len(slices.Items))
	for _, s := range slices.Items {
		ed := make([]EndpointInfo, 0, len(s.Endpoints))
		for _, ep := range s.Endpoints {
			var nodename string
			if ep.NodeName == nil {
				nodename = ""
			} else {
				nodename = *ep.NodeName
			}
			ed = append(ed, EndpointInfo{
				Addresses:   ep.Addresses,
				Ready:       ep.Conditions.Ready,
				Serving:     ep.Conditions.Serving,
				Terminating: ep.Conditions.Terminating,
				TargetRef:   ep.TargetRef,
				Nodename:    nodename,
			})
		}
		res = append(res, EndpointSliceInfo{
			AddressType: string(s.AddressType),
			Endpoints:   ed,
			Name:        s.Name,
		})
	}

	return res, nil
}
