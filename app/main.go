// probe —— 专为故障演练设计的自研服务
//
// 为什么自己写而不直接用 nginx/busybox？
//  1. 能主动触发指定故障（吃内存/烧 CPU/退出码），而不是"等它自己出问题"
//  2. 面试时可讲"我自己写的服务"，而不是"我起了个 nginx"
//  3. 顺便练 Go：HTTP 服务、context、信号处理、优雅退出
//
// 端点：
//
//	GET /              -> 元信息（hostname/pod/IP），验证负载均衡
//	GET /healthz       -> 存活探针
//	GET /readyz        -> 就绪探针（READY_DELAY 可延迟就绪，用于造 Endpoint 故障）
//	GET /mem?mb=N      -> 吃 N MB 内存并持有 60s（OOMKilled 实验）
//	GET /cpu?ms=N      -> 烧 N 毫秒 CPU（CPU limit/throttling 实验）
//	GET /exit?code=N   -> 指定退出码退出（CrashLoopBackOff 实验）
//	GET /metrics       -> 极简自监控（W3 可换成 Prometheus client）
//
// 环境变量：
//
//	PORT=8080         监听端口
//	FAIL_ON_START=1   启动即退出（CrashLoop 的干净复现）
//	READY_DELAY=30s   延迟多少秒后 /readyz 才返回 200
//	HOLD_RSS=1        内存分配后不释放，常驻（默认持有）
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var (
	version   = "v1"
	startTime = time.Now()

	readyAt  time.Time // 何时开始返回 ready
	memHeld  [][]byte  // 持有内存，防止 GC 回收
	memMu    sync.Mutex
	cpuBusy  int64 // 当前正在烧 CPU 的协程数
	reqTotal int64
)

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return h
}

func localIP() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && ipnet.IP.To4() != nil {
			return ipnet.IP.String()
		}
	}
	return ""
}

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	// 故障开关 1：启动即失败 —— CrashLoopBackOff 的最干净复现方式
	if os.Getenv("FAIL_ON_START") == "1" {
		log.Printf("[FATAL] FAIL_ON_START=1，模拟启动失败，退出码 1")
		os.Exit(1)
	}

	// 故障开关 2：延迟就绪 —— Service 无 Endpoint 实验
	readyAt = startTime
	if d := os.Getenv("READY_DELAY"); d != "" {
		dur, err := time.ParseDuration(d)
		if err != nil {
			log.Printf("[WARN] READY_DELAY 解析失败(%v)，忽略", err)
		} else {
			readyAt = startTime.Add(dur)
			log.Printf("[INFO] 就绪将被延迟到 %s 之后", dur)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", handleIndex)
	mux.HandleFunc("/healthz", handleHealthz)
	mux.HandleFunc("/readyz", handleReadyz)
	mux.HandleFunc("/mem", handleMem)
	mux.HandleFunc("/cpu", handleCPU)
	mux.HandleFunc("/exit", handleExit)
	mux.HandleFunc("/metrics", handleMetrics)

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           withLogging(withCount(mux)),
		ReadHeaderTimeout: 5 * time.Second,
	}

	// 优雅退出：收到 SIGTERM 后停止接收新请求，给在途请求 10s 收尾
	//   —— 这正好对应 K8s 的 terminationGracePeriodSeconds，
	//      也是"为什么滚动更新时会丢请求"的答案（容器不处理 SIGTERM 就会硬杀）
	idleClosed := make(chan struct{})
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		s := <-sig
		log.Printf("[INFO] 收到信号 %v，开始优雅退出", s)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("[WARN] 优雅退出超时: %v", err)
		}
		close(idleClosed)
	}()

	log.Printf("[INFO] probe %s 启动于 :%s hostname=%s ip=%s go=%s",
		version, port, hostname(), localIP(), runtime.Version())

	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("[FATAL] 监听失败: %v", err)
		os.Exit(1)
	}
	<-idleClosed
	log.Printf("[INFO] 已退出")
}

// ---------- 中间件 ----------

func withCount(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&reqTotal, 1)
		next.ServeHTTP(w, r)
	})
}

func withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t0 := time.Now()
		next.ServeHTTP(w, r)
		// 只记非探测请求，避免探针刷屏
		if p := r.URL.Path; p != "/healthz" && p != "/readyz" {
			log.Printf("[REQ] %s %s%s %s", r.Method, p, rawQuery(r), time.Since(t0))
		}
	})
}

func rawQuery(r *http.Request) string {
	if r.URL.RawQuery == "" {
		return ""
	}
	return "?" + r.URL.RawQuery
}

// ---------- 处理器 ----------

func handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	writeJSON(w, http.StatusOK, map[string]any{
		"service":     "probe",
		"version":     version,
		"hostname":    hostname(),
		"ip":          localIP(),
		"uptime":      time.Since(startTime).Round(time.Second).String(),
		"go":          runtime.Version(),
		"goroutines":  runtime.NumGoroutine(),
		"heap_mb":     round2(float64(m.HeapAlloc) / 1024 / 1024),
		"rss_mb":      rssMB(),
		"requests":    atomic.LoadInt64(&reqTotal),
		"server_time": time.Now().Format(time.RFC3339),
	})
}

func handleHealthz(w http.ResponseWriter, r *http.Request) {
	// 存活探针：永远 200（只要进程还活着）
	// 注意：存活探针不该检查依赖（DB/下游），否则下游抖动会导致容器被反复重启
	w.WriteHeader(http.StatusOK)
	fmt.Fprintln(w, "ok")
}

func handleReadyz(w http.ResponseWriter, r *http.Request) {
	// 就绪探针：只有 readyAt 之后才 200
	//   用于制造「Service 无 Endpoint」故障：Pod 是 Running 但永远 NotReady
	if time.Now().Before(readyAt) {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintf(w, "not ready, wait %s\n", time.Until(readyAt).Round(time.Second))
		return
	}
	w.WriteHeader(http.StatusOK)
	fmt.Fprintln(w, "ready")
}

// handleMem 分配指定内存并持有，用于触发容器 OOMKilled
//
//	curl 'localhost:8080/mem?mb=200'
func handleMem(w http.ResponseWriter, r *http.Request) {
	mbStr := r.URL.Query().Get("mb")
	if mbStr == "" {
		mbStr = "100"
	}
	mb, err := strconv.Atoi(mbStr)
	if err != nil || mb <= 0 || mb > 4096 {
		http.Error(w, "mb 需为 1-4096 的整数", http.StatusBadRequest)
		return
	}

	// 一小块一小块地吃，便于观察内存曲线爬升（一次性分配太快看不到过程）
	const chunkMB = 8
	allocated := 0
	for allocated < mb {
		size := chunkMB
		if mb-allocated < chunkMB {
			size = mb - allocated
		}
		buf := make([]byte, size*1024*1024)
		// 真实触碰每一页，否则只是虚拟地址，不会计入 RSS（这是个经典陷阱）
		for i := 0; i < len(buf); i += 4096 {
			buf[i] = 1
		}
		memMu.Lock()
		memHeld = append(memHeld, buf)
		memMu.Unlock()
		allocated += size
		time.Sleep(50 * time.Millisecond)
	}

	log.Printf("[MEM] 已分配并持有 %dMB, 当前 RSS=%.1fMB", allocated, rssMB())

	// 默认持有 60s，让 cgroup 有机会触发 OOM；HOLD_RSS=0 则立刻还回
	hold := 60 * time.Second
	if r.URL.Query().Get("hold") != "" {
		if d, err := time.ParseDuration(r.URL.Query().Get("hold")); err == nil {
			hold = d
		}
	}
	if os.Getenv("HOLD_RSS") == "0" || r.URL.Query().Get("release") == "1" {
		memMu.Lock()
		memHeld = nil
		memMu.Unlock()
		return
	}
	time.Sleep(hold)
	memMu.Lock()
	memHeld = nil
	memMu.Unlock()
	log.Printf("[MEM] 已释放内存")
}

// handleCPU 烧 CPU 指定时长，用于观察 CFS throttling
//
//	curl 'localhost:8080/cpu?ms=30000'
func handleCPU(w http.ResponseWriter, r *http.Request) {
	msStr := r.URL.Query().Get("ms")
	if msStr == "" {
		msStr = "10000"
	}
	ms, err := strconv.Atoi(msStr)
	if err != nil || ms <= 0 || ms > 600000 {
		http.Error(w, "ms 需为 1-600000 的整数", http.StatusBadRequest)
		return
	}

	go func() {
		atomic.AddInt64(&cpuBusy, 1)
		defer atomic.AddInt64(&cpuBusy, -1)
		// 注意：这里故意不检查 context —— 造故障要的就是"无论如何都占着 CPU"
		//       生产代码应该：select { case <-ctx.Done(): return; default: }
		deadline := time.Now().Add(time.Duration(ms) * time.Millisecond)
		var x uint64
		for time.Now().Before(deadline) {
			for i := 0; i < 100000; i++ {
				x += uint64(i) * x
			}
			runtime.Gosched()
		}
		_ = x
		log.Printf("[CPU] 烧了 %dms 结束", ms)
	}()

	writeJSON(w, http.StatusAccepted, map[string]any{
		"msg":  "CPU 燃烧中，用另一个终端观察 kubectl top / cpu.stat",
		"ms":   ms,
		"busy": atomic.LoadInt64(&cpuBusy),
	})
}

// handleExit 以指定退出码退出，用于 CrashLoopBackOff
//
//	curl 'localhost:8080/exit?code=1'
func handleExit(w http.ResponseWriter, r *http.Request) {
	codeStr := r.URL.Query().Get("code")
	if codeStr == "" {
		codeStr = "1"
	}
	code, err := strconv.Atoi(codeStr)
	if err != nil || code < 0 || code > 255 {
		http.Error(w, "code 需为 0-255", http.StatusBadRequest)
		return
	}
	fmt.Fprintf(w, "即将以退出码 %d 退出\n", code)
	log.Printf("[EXIT] 按请求以退出码 %d 退出", code)

	// 给 HTTP 响应一点时间刷出去，否则客户端看到的是连接重置
	go func() {
		time.Sleep(200 * time.Millisecond)
		os.Exit(code)
	}()
}

// handleMetrics 极简 Prometheus 文本格式（W3 可替换为 prometheus/client_golang）
func handleMetrics(w http.ResponseWriter, r *http.Request) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, "# HELP probe_uptime_seconds 服务运行时长\n")
	fmt.Fprintf(w, "# TYPE probe_uptime_seconds gauge\n")
	fmt.Fprintf(w, "probe_uptime_seconds %.0f\n", time.Since(startTime).Seconds())
	fmt.Fprintf(w, "probe_requests_total %d\n", atomic.LoadInt64(&reqTotal))
	fmt.Fprintf(w, "probe_heap_bytes %d\n", m.HeapAlloc)
	fmt.Fprintf(w, "probe_rss_bytes %.0f\n", rssMB()*1024*1024)
	fmt.Fprintf(w, "probe_goroutines %d\n", runtime.NumGoroutine())
	ready := 0
	if !time.Now().Before(readyAt) {
		ready = 1
	}
	fmt.Fprintf(w, "probe_ready %d\n", ready)
}

// ---------- 工具 ----------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func round2(f float64) float64 {
	return float64(int(f*100)) / 100
}

// rssMB 读 /proc/self/status 的 VmRSS
//
//	为什么不用 runtime.MemStats？因为 Go 的 HeapAlloc 只统计 Go 堆，
//	而 OOMKilled 看的是进程 RSS（含 runtime 开销、栈、mmap）。这两个数字经常差很多。
func rssMB() float64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	var kb float64
	for _, line := range splitLines(string(data)) {
		if len(line) > 6 && line[:6] == "VmRSS:" {
			fields := splitFields(line)
			if len(fields) >= 2 {
				if v, err := strconv.ParseFloat(fields[1], 64); err == nil {
					kb = v
				}
			}
			break
		}
	}
	return round2(kb / 1024)
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func splitFields(s string) []string {
	var out []string
	inField := false
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' {
			if inField {
				out = append(out, s[start:i])
				inField = false
			}
		} else if !inField {
			start = i
			inField = true
		}
	}
	if inField {
		out = append(out, s[start:])
	}
	return out
}
