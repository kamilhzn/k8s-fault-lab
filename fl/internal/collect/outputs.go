package collect

import (
	"time"

	v1 "k8s.io/api/core/v1"
)

type Output struct {
	Pods           []PodInfo           `json:"pods"`
	Events         []EventInfo         `json:"events"`
	Nodes          []NodeInfo          `json:"nodes"`
	EndpointSlices []EndpointSliceInfo `json:"endpointslices"`
	CollectAt      time.Time           `json:"collectat"`
}

type PodInfo struct {
	UID          string          `json:"uid"`
	Name         string          `json:"name"`
	Namespace    string          `json:"namespace"`
	Status       string          `json:"status"`
	NodeName     string          `json:"nodeName"`
	Ip           string          `json:"ip"`
	StartTime    *time.Time      `json:"startTime,omitempty"`
	Containers   []ContainerInfo `json:"containers"`
	RestartCount int32           `json:"restartCount"`
	LastState    []LastStateInfo `json:"lastState,omitempty"`
}

type ContainerInfo struct {
	Name         string `json:"name"`
	Ready        bool   `json:"state"`
	RestartCount int32  `json:"restartCount"`
}

type LastStateInfo struct {
	Reason     string     `json:"reason"`
	Exitcode   int32      `json:"exitCode"`
	Signal     int32      `json:"signal"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
	Message    string     `json:"message"`
}

type EventInfo struct {
	Time   time.Time `json:"time"`
	Type   string    `json:"type"`
	Reason string    `json:"reason"`
	Note   string    `json:"note"`
	Count  int32     `json:"count"`
	Object string    `json:"object"`
}

type NodeInfo struct {
	Capacity    v1.ResourceList    `json:"capacity"`    // 总量cpu/memory/ephemeral-storage/pods，静态的
	Allocatable v1.ResourceList    `json:"allocatable"` // 可分配量，动态
	Conditions  []v1.NodeCondition `json:"conditions"`
	System      v1.NodeSystemInfo  `json:"system"`
	Addresses   []v1.NodeAddress   `json:"addresses"`
}

type EndpointSliceInfo struct {
	AddressType string         `json:"addresstype"` // 地址类型
	Endpoints   []EndpointInfo `json:"endpoints"`
	Name        string         `json:"name"`
}

type EndpointInfo struct {
	Addresses   []string            `json:"addresses"`   // IP地址列表
	Hostname    string              `json:"hostname"`    // 主机名
	Ready       *bool               `json:"ready"`       // 端点状态是否就绪
	Serving     *bool               `json:"serving"`     // 是否正在服务
	Terminating *bool               `json:"terminating"` // 是否正在终止
	TargetRef   *v1.ObjectReference `json:"targetref"`   // 目标对象引用指向对应的Pod对象
	Nodename    string              `json:"nodename"`    // 端点所在Node的名字
}
