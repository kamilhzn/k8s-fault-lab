package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Options 是控制台服务的启动参数。
type Options struct {
	WebDir       string // 静态前端目录（含 index.html）
	DemoFile     string // 演示快照；为空时取 WebDir/demo/snapshot.json
	Kubeconfig   string // 空表示走 KUBECONFIG / ~/.kube/config / in-cluster
	Demo         bool   // 强制演示模式，完全不连集群
	DemoFallback bool   // 集群读取失败时回退演示数据
	Logger       *log.Logger
}

// Server 是只读控制台的 HTTP 入口。
//
// 缓存 2 秒：浏览器有多个标签页、或用户疯狂点刷新时，
// 不应该把 API Server 打出一串 List。2s 足够让「刷新」
// 有感知，又不会让页面显示过期数据。
type Server struct {
	opts      Options
	log       *log.Logger
	webDir    string
	demoPath  string
	collector *Collector

	mu         sync.Mutex
	cache      *Snapshot
	cacheAt    time.Time
	lastErr    string
	startupErr string
}

// NewServer 构造服务。
//
// 一个刻意的取舍：kubeconfig 不存在时默认不启动失败，而是
// 回退演示模式（DemoFallback 默认 true）。原因是这个仓库的
// 第一读者是简历/面试官 —— 他 clone 下来执行 `go run ./cmd/dashboard`
// 就应该看到页面，而不是一行 kubeconfig 报错。
// 但页面上会明确标注数据来源，不会把演示数据伪装成真实集群。
func NewServer(opts Options) (*Server, error) {
	if opts.Logger == nil {
		opts.Logger = log.New(os.Stderr, "dashboard ", log.LstdFlags)
	}
	webDir, err := FindWebDir(opts.WebDir)
	if err != nil {
		return nil, err
	}
	demoPath := opts.DemoFile
	if demoPath == "" {
		demoPath = filepath.Join(webDir, "demo", "snapshot.json")
	}
	// 只有「强制演示」或「允许回退」时才需要演示快照。
	// 生产部署可以只带 index.html + assets，不要 demo 目录。
	if opts.Demo || opts.DemoFallback {
		if _, err := os.Stat(demoPath); err != nil {
			return nil, fmt.Errorf("演示快照不可用: %w", err)
		}
	}

	s := &Server{opts: opts, log: opts.Logger, webDir: webDir, demoPath: demoPath}

	if opts.Demo {
		s.log.Printf("演示模式：数据来自 %s", demoPath)
		return s, nil
	}

	collector, err := NewCollector(opts.Kubeconfig)
	if err != nil {
		if !opts.DemoFallback {
			return nil, err
		}
		s.log.Printf("无法连接集群，回退演示模式: %v", err)
		s.startupErr = err.Error()
		return s, nil
	}
	s.collector = collector
	s.log.Printf("已连接集群 context=%s", collector.Context())
	return s, nil
}

// WebDir 暴露解析后的前端目录（测试和启动日志用）。
func (s *Server) WebDir() string { return s.webDir }

// Handler 返回完整路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	mux.HandleFunc("GET /api/v1/snapshot", s.handleSnapshot)
	mux.Handle("/", http.HandlerFunc(s.handleStatic))
	return recoverMiddleware(s.log, securityHeaders(mux))
}

// Snapshot 返回当前快照。它不直接暴露给 package 外，
// 但测试用它验证降级路径。
func (s *Server) Snapshot(ctx context.Context) (*Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cache != nil && time.Since(s.cacheAt) < 2*time.Second {
		return s.cache, nil
	}

	now := time.Now()
	if s.collector != nil && !s.opts.Demo {
		snap, err := s.collector.Collect(ctx, now)
		if err == nil {
			s.cache, s.cacheAt, s.lastErr = snap, now, ""
			return snap, nil
		}
		if !s.opts.DemoFallback {
			return nil, err
		}
		// 同一个错误只记一次日志：前端每 10s 轮询，
		// 不节流的话终端会被同一条错误刷屏。
		if err.Error() != s.lastErr {
			s.log.Printf("读取集群失败，回退演示数据: %v", err)
			s.lastErr = err.Error()
		}
		demo, derr := loadDemo(s.demoPath, now)
		if derr != nil {
			return nil, errors.Join(err, derr)
		}
		demo.Notice = "未连接集群，当前展示内置演示数据：" + shortErr(err)
		s.cache, s.cacheAt = demo, now
		return demo, nil
	}

	demo, err := loadDemo(s.demoPath, now)
	if err != nil {
		return nil, err
	}
	// 启动时就没连上集群（kubeconfig 缺失/非法）也要在页面上说明，
	// 否则用户会把演示数据当成真实集群 —— 这是最危险的一种误解。
	if s.startupErr != "" && demo.Notice == "" {
		demo.Notice = "未连接集群，当前展示内置演示数据：" + shortErr(errors.New(s.startupErr))
	}
	s.cache, s.cacheAt = demo, now
	return demo, nil
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	mode := "live"
	if s.collector == nil || s.opts.Demo {
		mode = "demo"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"mode":   mode,
		"time":   time.Now().UTC(),
	})
}

func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()

	snap, err := s.Snapshot(ctx)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": shortErr(err),
		})
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

// handleStatic 只服务真实存在的文件。
//
// 三个细节：
//  1. 不支持目录列表 —— http.FileServer 默认会列 /assets/ 下的文件，
//     对一个公开演示站点没有必要，也少一个信息面。
//  2. 路径先 Clean 再拼，配合 EvalSymlinks 防止 ../ 与符号链接逃逸。
//  3. 没有做 SPA fallback：前端用 hash 路由，服务端路径永远是 /。
func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	clean := path.Clean("/" + r.URL.Path)
	if clean == "/" {
		clean = "/index.html"
	}
	rel := strings.TrimPrefix(clean, "/")
	full := filepath.Join(s.webDir, filepath.FromSlash(rel))

	if !withinDir(s.webDir, full) {
		http.NotFound(w, r)
		return
	}
	info, err := os.Stat(full)
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	// 符号链接可能把 webDir 内的文件指向外部，再校验一次真实路径。
	if realRoot, err := filepath.EvalSymlinks(s.webDir); err == nil {
		if real, err := filepath.EvalSymlinks(full); err == nil && !withinDir(realRoot, real) {
			http.NotFound(w, r)
			return
		}
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFile(w, r, full)
}

func withinDir(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// FindWebDir 依次尝试显式路径、当前目录、上一级和可执行文件旁边。
//
// 为什么需要「上一级」：README 让用户从 fl/ 目录执行 go run ./cmd/dashboard，
// 而前端在 k8s-fault-lab/web，正好是上一级。如果只写死 ./web，
// 按文档操作的人会看到 404，然后以为程序坏了。
func FindWebDir(explicit string) (string, error) {
	var candidates []string
	if explicit != "" {
		candidates = append(candidates, explicit)
	}
	candidates = append(candidates,
		"web",
		filepath.Join("..", "web"),
		filepath.Join("..", "..", "web"),
	)
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(dir, "web"),
			filepath.Join(dir, "..", "web"),
		)
	}
	tried := make([]string, 0, len(candidates))
	for _, c := range candidates {
		abs, err := filepath.Abs(c)
		if err != nil {
			continue
		}
		tried = append(tried, abs)
		if st, err := os.Stat(filepath.Join(abs, "index.html")); err == nil && !st.IsDir() {
			return abs, nil
		}
	}
	return "", fmt.Errorf("找不到前端目录（需要包含 index.html），已尝试: %s；可用 -web 指定",
		strings.Join(tried, ", "))
}

func loadDemo(p string, now time.Time) (*Snapshot, error) {
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("读取演示快照失败: %w", err)
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, fmt.Errorf("解析演示快照失败: %w", err)
	}
	if snap.Source == "" {
		snap.Source = "demo"
	}
	if snap.Warnings == nil {
		snap.Warnings = []string{}
	}
	if snap.GeneratedAt.IsZero() {
		snap.GeneratedAt = now.UTC()
	}
	return &snap, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		// 响应头已经发出，只能记日志；没有 logger 的 context，
		// 这里保持静默，避免把错误写进已经半截的响应体。
		_, _ = io.WriteString(w, "{}")
	}
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		// 前端用 hash 路由、无内联脚本；样式里用 style="--bar:42%" 画图，
		// 所以 style-src 需要 unsafe-inline，脚本仍然只允许同源文件。
		h.Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; "+
				"script-src 'self'; connect-src 'self'; font-src 'self'; "+
				"base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

func recoverMiddleware(logger *log.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				logger.Printf("panic serving %s %s: %v", r.Method, r.URL.Path, rec)
				http.Error(w, "internal server error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}
