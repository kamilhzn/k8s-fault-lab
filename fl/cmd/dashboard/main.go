// Command dashboard 启动一个只读的韧性验证控制台。
//
// 它与 cmd/manager 的关系：
//
//	manager     跑状态机、写 status —— 唯一会改集群的进程
//	dashboard   只读快照 + 静态前端 —— 挂了也不影响任何实验
//
// 为什么单独一个进程而不是塞进 manager：
//   - 监控台崩溃不能连累正在观测的实验；
//   - 前端静态文件更新不需要重启 controller；
//   - 演示模式（-demo）可以在没有 kubeconfig 的机器上直接跑，
//     README 的截图和 GitHub Pages 都靠它。
//
// 用法：
//
//	go run ./cmd/dashboard -demo                 # 纯演示，不连集群
//	go run ./cmd/dashboard                       # 读当前 kubeconfig
//	go run ./cmd/dashboard -addr 127.0.0.1:9090  # 指定监听地址
//	go run ./cmd/dashboard -web ../web           # 指定前端目录
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"faultlab/fl/internal/dashboard"
)

func main() {
	var (
		addr         string
		webDir       string
		kubeconfig   string
		demo         bool
		demoFallback bool
	)
	flag.StringVar(&addr, "addr", ":9090", "监听地址，例如 :9090 或 127.0.0.1:9090")
	flag.StringVar(&webDir, "web", "", "前端静态目录；默认自动查找 web/ 或 ../web")
	flag.StringVar(&kubeconfig, "kubeconfig", "", "kubeconfig 路径；默认走 KUBECONFIG / ~/.kube/config / in-cluster")
	flag.BoolVar(&demo, "demo", false, "强制演示模式：完全不连接集群")
	flag.BoolVar(&demoFallback, "demo-fallback", true, "集群不可达时回退到演示数据（页面上会明确标注）")
	flag.Parse()

	logger := log.New(os.Stderr, "dashboard ", log.LstdFlags)

	srv, err := dashboard.NewServer(dashboard.Options{
		WebDir:       webDir,
		Kubeconfig:   kubeconfig,
		Demo:         demo,
		DemoFallback: demoFallback,
		Logger:       logger,
	})
	if err != nil {
		logger.Fatalf("启动失败: %v", err)
	}

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		logger.Printf("控制台已启动: %s （web=%s）", browseURL(addr), srv.WebDir())
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatalf("监听失败: %v", err)
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()

	logger.Printf("收到退出信号，正在关闭")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		logger.Printf("关闭超时: %v", err)
	}
}

// browseURL 把 ":9090" 这种监听地址变成能直接点开的 URL。
// 监听 0.0.0.0 / [::] 时用 127.0.0.1 提示本机访问。
func browseURL(addr string) string {
	if strings.HasPrefix(addr, ":") {
		return "http://127.0.0.1" + addr
	}
	if strings.HasPrefix(addr, "0.0.0.0:") {
		return "http://127.0.0.1:" + strings.TrimPrefix(addr, "0.0.0.0:")
	}
	if strings.HasPrefix(addr, "[::]:") {
		return "http://127.0.0.1:" + strings.TrimPrefix(addr, "[::]:")
	}
	return "http://" + addr
}
