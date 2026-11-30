// Command dashboard 启动一个韧性验证控制台。
//
// 它与 cmd/manager 的关系：
//
//	manager     跑状态机、注入/恢复故障、写 status
//	dashboard   只读快照 + 创建/停止 ResilienceTest + 静态前端
//
// dashboard 的写操作只碰 CR，不直接改 Pod/tc；真正注入和恢复
// 仍然由 manager 执行。dashboard 挂了不影响正在跑的实验。
//
// 为什么单独一个进程而不是塞进 manager：
//   - 监控台崩溃不能连累正在观测的实验；
//   - 前端静态文件更新不需要重启 controller；
//   - 演示模式（-demo）可以在没有 kubeconfig 的机器上直接跑，
//     README 的截图和 GitHub Pages 都靠它。
//
// 用法：
//
//	go run ./cmd/dashboard                       # 读当前 kubeconfig（默认只监听本机）
//	go run ./cmd/dashboard -addr :9090           # 允许局域网访问（无鉴权，谨慎）
//	go run ./cmd/dashboard -demo                 # 纯演示，不连集群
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
		addr           string
		webDir         string
		kubeconfig     string
		demo           bool
		demoFallback   bool
		aiops          bool
		aiInterval     time.Duration
		aiAuto         bool
		aiNamespaces   string
		aiDataDir      string
		aiBaseURL      string
		aiModel        string
		aiRestartAfter int
	)
	flag.StringVar(&addr, "addr", "127.0.0.1:9090", "监听地址；局域网访问用 :9090（无鉴权，慎用）")
	flag.StringVar(&webDir, "web", "", "前端静态目录；默认自动查找 web/ 或 ../web")
	flag.StringVar(&kubeconfig, "kubeconfig", "", "kubeconfig 路径；默认走 KUBECONFIG / ~/.kube/config / in-cluster")
	flag.BoolVar(&demo, "demo", false, "强制演示模式：完全不连接集群")
	flag.BoolVar(&demoFallback, "demo-fallback", false, "集群不可达时回退到演示数据（默认关闭，页面上会明确标注）")
	flag.BoolVar(&aiops, "aiops", true, "启用 AIOps：异常检测、自动取证、模型分析、修复与报告")
	flag.DurationVar(&aiInterval, "ai-interval", 20*time.Second, "AIOps 扫描间隔")
	flag.BoolVar(&aiAuto, "ai-auto-remediate", false, "自动执行低风险修复动作（默认关闭，人工确认是主路径）")
	flag.StringVar(&aiNamespaces, "ai-namespaces", "faultlab", "AIOps 允许检测/操作的 namespace，逗号分隔")
	flag.StringVar(&aiDataDir, "ai-data-dir", "", "事件报告目录；默认 ~/.faultlab/aiops")
	flag.StringVar(&aiBaseURL, "ai-base-url", envOr("FAULTLAB_AI_BASE_URL", "https://api.deepseek.com/v1"), "OpenAI-compatible base URL")
	flag.StringVar(&aiModel, "ai-model", envOr("FAULTLAB_AI_MODEL", "deepseek-flash"), "模型名（默认 flash，避免误用高价模型）")
	flag.IntVar(&aiRestartAfter, "ai-restart-threshold", 5, "容器重启次数达到多少算异常")
	flag.Parse()

	logger := log.New(os.Stderr, "dashboard ", log.LstdFlags)
	if !isLoopbackAddr(addr) {
		logger.Printf("警告：控制台没有鉴权，且允许创建/删除 ResilienceTest；当前监听 %s，请勿直接暴露到公网", addr)
	}

	srv, err := dashboard.NewServer(dashboard.Options{
		WebDir:                webDir,
		Kubeconfig:            kubeconfig,
		Demo:                  demo,
		DemoFallback:          demoFallback,
		Logger:                logger,
		AIOpsEnabled:          aiops,
		AIOpsInterval:         aiInterval,
		AIOpsAutoRemediate:    aiAuto,
		AIOpsNamespaces:       parseNamespaces(aiNamespaces),
		AIOpsDataDir:          aiDataDir,
		AIOpsLLMBaseURL:       aiBaseURL,
		AIOpsLLMModel:         aiModel,
		AIOpsLLMAPIKey:        os.Getenv("FAULTLAB_AI_API_KEY"),
		AIOpsRestartThreshold: int32(aiRestartAfter),
	})
	if err != nil {
		logger.Fatalf("启动失败: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv.Start(ctx)

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		logger.Printf("控制台已启动: %s （web=%s）", browseURL(addr), srv.WebDir())
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatalf("监听失败: %v", err)
		}
	}()

	<-ctx.Done()

	logger.Printf("收到退出信号，正在关闭")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		logger.Printf("关闭超时: %v", err)
	}
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func parseNamespaces(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		out = []string{"faultlab"}
	}
	return out
}

// isLoopbackAddr 判断监听地址是否只在本机。写权限 + 无鉴权时，
// 这个判断决定是否打印安全警告。
func isLoopbackAddr(addr string) bool {
	// ":9090" 表示监听所有网卡，不是 loopback。
	if strings.HasPrefix(addr, ":") {
		return false
	}
	host := addr
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		host = addr[:i]
	}
	host = strings.Trim(host, "[]")
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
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
