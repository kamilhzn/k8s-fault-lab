// Package kube 封装 client-go 的客户端构造。
//
// 为什么单独一个包？
//
//	后面 inject / collect / report 都要用客户端，
//	集中在一处便于加超时、加日志、将来换成 ServiceAccount 认证。
package kube

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Options 客户端构造参数。
type Options struct {
	// Kubeconfig 路径；为空时按 KUBECONFIG 环境变量 → ~/.kube/config 顺序查找
	Kubeconfig string
	// Timeout 单次请求超时
	Timeout time.Duration
}

// New 返回一个可用的 Clientset。
//
// 默认走 kubeconfig（本机开发）。
// 如果检测到 KUBERNETES_SERVICE_HOST（Pod 内运行），自动改用 InClusterConfig —— 这是个很实用的模式。
func New(o Options) (*kubernetes.Clientset, *rest.Config, error) {
	if o.Timeout == 0 {
		o.Timeout = 30 * time.Second
	}

	var (
		cfg *rest.Config
		err error
	)

	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		// 在集群内运行：用 ServiceAccount 的 token
		cfg, err = rest.InClusterConfig()
		if err != nil {
			return nil, nil, fmt.Errorf("集群内配置加载失败: %w", err)
		}
	} else {
		path := o.Kubeconfig
		if path == "" {
			path = os.Getenv("KUBECONFIG")
		}
		if path == "" {
			home, herr := os.UserHomeDir()
			if herr != nil {
				return nil, nil, herr
			}
			path = filepath.Join(home, ".kube", "config")
		}
		if _, serr := os.Stat(path); serr != nil {
			return nil, nil, fmt.Errorf("找不到 kubeconfig: %s（用 -kubeconfig 指定）", path)
		}
		cfg, err = clientcmd.BuildConfigFromFlags("", path)
		if err != nil {
			return nil, nil, fmt.Errorf("解析 kubeconfig 失败: %w", err)
		}
	}

	cfg.Timeout = o.Timeout
	// 限制 QPS，避免误操作时把 API Server 打爆（真实运维工具都会设）
	cfg.QPS = 20
	cfg.Burst = 40

	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("构造 Clientset 失败: %w", err)
	}
	return cs, cfg, nil
}
