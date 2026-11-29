package collect

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"k8s.io/client-go/kubernetes"
)

type CollectOptions struct {
	Namespace string
	Output    string
}

type CollectResult struct {
	Filename string
}

// Take 采集一次集群状态，返回内存中的快照，不落盘。
//
// 为什么要和 Collect 分开？
//
//	"采集"和"持久化"是两件事。场景编排每阶段都要采集，但只有最终报告
//	才需要写文件；之前 Collect 把两者绑在一起，导致 runner 只能用临时
//	文件来回读写，既慢又容易残留垃圾文件。
func Take(ctx context.Context, cs kubernetes.Interface, namespace string) (*Output, error) {
	if namespace == "" {
		return nil, fmt.Errorf("namespace 不能为空")
	}

	// 采集Pod信息
	pods, err := PodInfoGet(ctx, cs, PodGetOptions{Namespace: namespace})
	if err != nil {
		return nil, fmt.Errorf("获取 Pod 信息失败: %w", err)
	}

	// 采集events信息
	events, err := EventGet(ctx, cs, EventGetInfo{Namespace: namespace})
	if err != nil {
		return nil, fmt.Errorf("获取 Event 信息失败: %w", err)
	}

	// 采集Node信息
	nodes, err := NodeInfoGet(ctx, cs)
	if err != nil {
		return nil, fmt.Errorf("获取 Node信息失败：%w", err)
	}

	// 采集EndpointSlice信息
	slices, err := EndpointInfoGet(ctx, cs, EndpointSliceOption{Namespace: namespace})
	if err != nil {
		return nil, fmt.Errorf("获取 EndpointSlice信息失败：%w", err)
	}

	return &Output{
		Pods:           pods,
		Events:         events,
		Nodes:          nodes,
		EndpointSlices: slices,
		CollectAt:      time.Now(),
	}, nil
}

// Collect 采集并写入文件。内部调用 Take，再负责序列化落盘。
func Collect(ctx context.Context, cs kubernetes.Interface, o CollectOptions) (*CollectResult, error) {
	output, err := Take(ctx, cs, o.Namespace)
	if err != nil {
		return nil, err
	}

	data, err := json.MarshalIndent(output, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("JSON 序列化失败: %w", err)
	}

	if err := os.WriteFile(o.Output, data, 0644); err != nil {
		return nil, fmt.Errorf("写入文件失败: %w", err)
	}

	return &CollectResult{Filename: o.Output}, nil
}

func LoadSnapshot(path string) (*Output, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取文件 %s 失败：%w", path, err)
	}

	var snapshot Output
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, fmt.Errorf("解析 JSON %s 失败: %w", path, err)
	}
	return &snapshot, nil
}
