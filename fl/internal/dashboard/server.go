package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"faultlab/fl/internal/aiops"
)

// Options 是控制台服务的启动参数。
type Options struct {
	WebDir       string // 静态前端目录（含 index.html）
	DemoFile     string // 演示快照；为空时取 WebDir/demo/snapshot.json
	Kubeconfig   string // 空表示走 KUBECONFIG / ~/.kube/config / in-cluster
	Demo         bool   // 强制演示模式，完全不连集群
	DemoFallback bool   // 集群读取失败时回退演示数据
	Logger       *log.Logger

	// AIOps：检测 → 自动取证 → 模型分析 → 白名单修复 → 报告。
	// 只有 live 模式才启动；demo/静态站没有写权限，前端显示只读样例。
	AIOpsEnabled          bool
	AIOpsInterval         time.Duration
	AIOpsAutoRemediate    bool
	AIOpsNamespaces       []string
	AIOpsDataDir          string
	AIOpsLLMBaseURL       string
	AIOpsLLMModel         string
	AIOpsLLMAPIKey        string
	AIOpsRestartThreshold int32
}

// Server 是控制台的 HTTP 入口。
//
// 读路径是只读快照；写路径只有「创建 / 删除 ResilienceTest」两条，
// 不提供直接操作 Pod 或 tc 的接口。
//
// 缓存 2 秒：浏览器有多个标签页、或用户疯狂点刷新时，
// 不应该把 API Server 打出一串 List。2s 足够让「刷新」
// 有感知，又不会让页面显示过期数据。写操作成功后会主动失效缓存。
type Server struct {
	opts      Options
	log       *log.Logger
	webDir    string
	demoPath  string
	collector *Collector
	aiops     *aiops.Engine

	mu         sync.Mutex
	cache      *Snapshot
	cacheAt    time.Time
	lastErr    string
	startupErr string
}

// NewServer 构造服务。
//
// 默认是「真实集群」模式：kubeconfig 加载失败就直接报错，
// 不会偷偷回退到演示数据。要看演示数据请显式传 -demo；
// 只有显式打开 -demo-fallback 才会在集群不可达时回退。
// 这是刻意的：一个带写操作的控制台，如果用户以为自己在看真实集群、
// 实际却是演示快照，比一行 kubeconfig 报错危险得多。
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

	if opts.AIOpsEnabled {
		engine, err := aiops.NewEngine(aiops.Config{
			Kube:          collector.kube,
			CRD:           collector.crd,
			Namespaces:    opts.AIOpsNamespaces,
			Interval:      opts.AIOpsInterval,
			AutoRemediate: opts.AIOpsAutoRemediate,
			DataDir:       opts.AIOpsDataDir,
			LLM: aiops.LLMConfig{
				BaseURL: opts.AIOpsLLMBaseURL,
				APIKey:  opts.AIOpsLLMAPIKey,
				Model:   opts.AIOpsLLMModel,
			},
			Context:          collector.Context(),
			Logger:           s.log,
			RestartThreshold: opts.AIOpsRestartThreshold,
		})
		if err != nil {
			// AIOps 是旁路能力；数据目录不可写不应该让整个控制台起不来。
			s.log.Printf("AIOps 初始化失败，已禁用: %v", err)
		} else {
			s.aiops = engine
			st := engine.Status()
			s.log.Printf("AIOps 已启用 provider=%s model=%s auto=%t namespaces=%v",
				st.Provider, st.Model, st.AutoRemediate, st.Namespaces)
			if !st.HasAPIKey {
				s.log.Printf("未配置 FAULTLAB_AI_API_KEY，当前使用规则引擎分析（报告会标注来源）")
			}
		}
	}
	return s, nil
}

// Start 启动后台 AIOps 扫描循环。ctx 退出时自动停止；不阻塞 HTTP 服务。
func (s *Server) Start(ctx context.Context) {
	if s.aiops != nil {
		s.aiops.Start(ctx)
	}
}

// WebDir 暴露解析后的前端目录（测试和启动日志用）。
func (s *Server) WebDir() string { return s.webDir }

// Handler 返回完整路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	mux.HandleFunc("GET /api/v1/snapshot", s.handleSnapshot)
	mux.HandleFunc("POST /api/v1/experiments", s.handleCreateExperiment)
	mux.HandleFunc("DELETE /api/v1/experiments/{namespace}/{name}", s.handleDeleteExperiment)
	mux.HandleFunc("GET /api/v1/aiops", s.handleAIOps)
	mux.HandleFunc("POST /api/v1/aiops/scan", s.handleAIOpsScan)
	mux.HandleFunc("GET /api/v1/incidents", s.handleIncidents)
	mux.HandleFunc("GET /api/v1/incidents/{id}", s.handleIncident)
	mux.HandleFunc("GET /api/v1/incidents/{id}/report", s.handleIncidentReport)
	mux.HandleFunc("POST /api/v1/incidents/{id}/actions", s.handleIncidentActions)
	mux.HandleFunc("POST /api/v1/incidents/{id}/ignore", s.handleIncidentIgnore)
	mux.HandleFunc("POST /api/v1/incidents/{id}/reanalyze", s.handleIncidentReanalyze)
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
		"status":   "ok",
		"mode":     mode,
		"writable": s.writable(),
		"aiops":    s.aiops != nil,
		"time":     time.Now().UTC(),
	})
}

// writable 表示写接口是否可用。演示模式（包括静态站）永远不可写：
// 页面上看到的操作按钮必须和后端的真实能力一致，不能点下去才发现 409。
func (s *Server) writable() bool {
	return s.collector != nil && !s.opts.Demo
}

// handleCreateExperiment 接收前端「运行实验」表单。
//
// 安全边界：
//  1. 只接受 application/json，拒绝表单跨站提交；
//  2. Origin 必须与 Host 一致（没有 Origin 的 curl 例外）；
//  3. 请求体限制 64 KiB；
//  4. 所有校验在创建 CR 之前完成，错误返回 400 而不是 500。
func (s *Server) handleCreateExperiment(w http.ResponseWriter, r *http.Request) {
	if !s.writable() {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "当前是演示模式，不能创建实验；请连接真实集群后重试",
		})
		return
	}
	if !sameOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "拒绝跨站请求"})
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{
			"error": "Content-Type 必须是 application/json",
		})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	defer r.Body.Close()
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req CreateExperimentRequest
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求 JSON 不合法: " + shortErr(err)})
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体只能包含一个 JSON 对象"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	exp, err := s.collector.CreateExperiment(ctx, req)
	if err != nil {
		writeJSON(w, actionStatus(err), map[string]string{"error": shortErr(err)})
		return
	}
	s.invalidate()
	s.log.Printf("创建实验 %s/%s target=%s/%s fault=%s",
		exp.Namespace, exp.Name, exp.Spec.Target.Namespace, exp.Spec.Target.Selector, exp.Spec.Fault.Type)
	writeJSON(w, http.StatusCreated, map[string]any{"experiment": exp})
}

// handleDeleteExperiment 删除 CR = 停止实验。controller 的 finalizer
// 负责撤销 tc / 清理临时容器，dashboard 不做任何直接清理。
func (s *Server) handleDeleteExperiment(w http.ResponseWriter, r *http.Request) {
	if !s.writable() {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "当前是演示模式，不能停止实验",
		})
		return
	}
	if !sameOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "拒绝跨站请求"})
		return
	}
	namespace := r.PathValue("namespace")
	name := r.PathValue("name")
	if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "namespace 不合法"})
		return
	}
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "实验名称不合法"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := s.collector.DeleteExperiment(ctx, namespace, name); err != nil {
		writeJSON(w, actionStatus(err), map[string]string{"error": shortErr(err)})
		return
	}
	s.invalidate()
	s.log.Printf("停止实验 %s/%s", namespace, name)
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted":   true,
		"namespace": namespace,
		"name":      name,
	})
}

// sameOrigin 防 CSRF 的最后一道低成本防线。
// 没有 Origin 的请求（curl / 本机脚本）放行；有 Origin 时 host 必须一致。
// 真正的防误用仍然靠「默认只监听 127.0.0.1 + 无鉴权时不要暴露公网」。
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// invalidate 在写操作后清掉 2s 快照缓存，避免前端刚创建实验
// 跳到详情页却看到「找不到」。
func (s *Server) invalidate() {
	s.mu.Lock()
	s.cache = nil
	s.cacheAt = time.Time{}
	s.mu.Unlock()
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

var incidentIDPattern = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$")

// handleAIOps 返回运营状态 + 事件列表（不携带日志正文）。
func (s *Server) handleAIOps(w http.ResponseWriter, _ *http.Request) {
	if s.demoMode() {
		if data, err := s.demoAIOpsData(); err == nil {
			writeJSON(w, http.StatusOK, data)
			return
		}
	}
	status := aiops.Status{Enabled: false, Mode: "live"}
	if s.collector == nil {
		status.Mode = "demo"
	}
	incidents := []aiops.IncidentSummary{}
	if s.aiops != nil {
		status = s.aiops.Status()
		incidents = s.aiops.List()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    status,
		"incidents": incidents,
	})
}

func (s *Server) handleIncidents(w http.ResponseWriter, _ *http.Request) {
	if s.demoMode() {
		if data, err := s.demoAIOpsData(); err == nil {
			writeJSON(w, http.StatusOK, map[string]any{"incidents": data["incidents"]})
			return
		}
	}
	out := []aiops.IncidentSummary{}
	if s.aiops != nil {
		out = s.aiops.List()
	}
	writeJSON(w, http.StatusOK, map[string]any{"incidents": out})
}

// demoMode 表示这个 dashboard 没有任何实时数据源；AIOps 读内置样例。
func (s *Server) demoMode() bool {
	return s.opts.Demo || s.collector == nil
}

func (s *Server) demoAIOpsData() (map[string]any, error) {
	raw, err := os.ReadFile(filepath.Join(s.webDir, "demo", "aiops.json"))
	if err != nil {
		return nil, err
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	return data, nil
}

func (s *Server) demoIncident(id string) (map[string]any, bool) {
	data, err := s.demoAIOpsData()
	if err != nil {
		return nil, false
	}
	list, _ := data["incidents"].([]any)
	for _, item := range list {
		m, ok := item.(map[string]any)
		if ok && m["id"] == id {
			return m, true
		}
	}
	return nil, false
}

func (s *Server) handleIncident(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !incidentIDPattern.MatchString(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "事件 ID 不合法"})
		return
	}
	if s.demoMode() {
		if inc, ok := s.demoIncident(id); ok {
			writeJSON(w, http.StatusOK, map[string]any{"incident": inc})
			return
		}
	}
	if s.aiops == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "AIOps 未启用"})
		return
	}
	inc := s.aiops.Get(id)
	if inc == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "事件不存在"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"incident": inc})
}

func (s *Server) handleIncidentReport(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !incidentIDPattern.MatchString(id) {
		http.Error(w, "bad incident id", http.StatusBadRequest)
		return
	}
	if s.demoMode() {
		if inc, ok := s.demoIncident(id); ok {
			report, _ := inc["report"].(string)
			if report == "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", id+".md"))
			w.Header().Set("Cache-Control", "no-store")
			_, _ = io.WriteString(w, report)
			return
		}
	}
	if s.aiops == nil {
		http.NotFound(w, r)
		return
	}
	inc := s.aiops.Get(id)
	if inc == nil || strings.TrimSpace(inc.Report) == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", inc.ID+".md"))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, inc.Report)
}

func (s *Server) handleAIOpsScan(w http.ResponseWriter, r *http.Request) {
	if !s.aiopsWritable(w, r) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := s.aiops.Scan(ctx); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, aiops.ErrScanning) {
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]string{"error": shortErr(err)})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"status": s.aiops.Status()})
}

func (s *Server) handleIncidentActions(w http.ResponseWriter, r *http.Request) {
	if !s.aiopsWritable(w, r) {
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "Content-Type 必须是 application/json"})
		return
	}
	id := r.PathValue("id")
	if !incidentIDPattern.MatchString(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "事件 ID 不合法"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	defer r.Body.Close()
	var req struct {
		ActionIDs []string `json:"actionIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求 JSON 不合法: " + shortErr(err)})
		return
	}
	inc, err := s.aiops.Approve(id, req.ActionIDs)
	if err != nil {
		writeJSON(w, aiopsErrStatus(err), map[string]string{"error": shortErr(err)})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"incident": inc})
}

func (s *Server) handleIncidentIgnore(w http.ResponseWriter, r *http.Request) {
	if !s.aiopsWritable(w, r) {
		return
	}
	id := r.PathValue("id")
	if !incidentIDPattern.MatchString(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "事件 ID 不合法"})
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	defer r.Body.Close()
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求 JSON 不合法: " + shortErr(err)})
			return
		}
	}
	inc, err := s.aiops.Ignore(id, req.Reason)
	if err != nil {
		writeJSON(w, aiopsErrStatus(err), map[string]string{"error": shortErr(err)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"incident": inc})
}

func (s *Server) handleIncidentReanalyze(w http.ResponseWriter, r *http.Request) {
	if !s.aiopsWritable(w, r) {
		return
	}
	id := r.PathValue("id")
	if !incidentIDPattern.MatchString(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "事件 ID 不合法"})
		return
	}
	inc, err := s.aiops.Reanalyze(id)
	if err != nil {
		writeJSON(w, aiopsErrStatus(err), map[string]string{"error": shortErr(err)})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"incident": inc})
}

// aiopsWritable 统一写接口的安全检查：只读模式、跨站、未启动引擎都要拒绝。
func (s *Server) aiopsWritable(w http.ResponseWriter, r *http.Request) bool {
	if !s.writable() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前是演示模式，不能执行 AIOps 写操作"})
		return false
	}
	if s.aiops == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "AIOps 未启用；用 -aiops=true 启动 dashboard"})
		return false
	}
	if !sameOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "拒绝跨站请求"})
		return false
	}
	return true
}

func aiopsErrStatus(err error) int {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "不存在"):
		return http.StatusNotFound
	case strings.Contains(msg, "不允许"), strings.Contains(msg, "没有可执行"):
		return http.StatusConflict
	case strings.Contains(msg, "不合法"), strings.Contains(msg, "缺少"), strings.Contains(msg, "必须是"):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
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
