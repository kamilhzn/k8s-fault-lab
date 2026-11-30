package dashboard

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testIndex = `<!doctype html><html><body><h1>FaultLab test</h1><script type="module" src="./assets/app.js"></script></body></html>`

const testDemoJSON = `{
  "generatedAt": "2026-11-30T16:56:00+08:00",
  "source": "demo",
  "warnings": [],
  "summary": {"nodes":0,"nodesReady":0,"pods":0,"podsRunning":0,"podsPending":0,"podsFailed":0,"namespaces":0,"deployments":0},
  "nodes": [],
  "namespaces": [],
  "deployments": [],
  "pods": [],
  "experiments": [],
  "events": []
}`

func writeTestWeb(t *testing.T) (root string, demo string) {
	t.Helper()
	root = t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "demo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte(testIndex), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "assets", "app.js"), []byte("export const ok = true;"), 0o644); err != nil {
		t.Fatal(err)
	}
	demo = filepath.Join(root, "demo", "snapshot.json")
	if err := os.WriteFile(demo, []byte(testDemoJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, demo
}

func newTestServer(t *testing.T, opts Options) *Server {
	t.Helper()
	if opts.Logger == nil {
		opts.Logger = log.New(io.Discard, "", 0)
	}
	if opts.WebDir == "" {
		opts.WebDir, opts.DemoFile = writeTestWeb(t)
	}
	srv, err := NewServer(opts)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv
}

func doRequest(t *testing.T, h http.Handler, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, target, nil)
	h.ServeHTTP(rec, req)
	return rec
}

func TestServerDemoMode(t *testing.T) {
	srv := newTestServer(t, Options{Demo: true})
	h := srv.Handler()

	if rec := doRequest(t, h, http.MethodGet, "/"); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), "FaultLab test") {
		t.Errorf("GET / = %d, body=%q", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, h, http.MethodGet, "/assets/app.js"); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), "export const") {
		t.Errorf("GET /assets/app.js = %d", rec.Code)
	}
	if rec := doRequest(t, h, http.MethodGet, "/missing.js"); rec.Code != http.StatusNotFound {
		t.Errorf("GET /missing.js = %d, want 404", rec.Code)
	}
	if rec := doRequest(t, h, http.MethodPost, "/api/v1/snapshot"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/v1/snapshot = %d, want 405", rec.Code)
	}

	rec := doRequest(t, h, http.MethodGet, "/api/v1/health")
	var health map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatalf("health JSON: %v", err)
	}
	if health["mode"] != "demo" || health["status"] != "ok" {
		t.Errorf("health = %+v", health)
	}

	rec = doRequest(t, h, http.MethodGet, "/api/v1/snapshot")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET snapshot = %d, body=%q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q", ct)
	}
	var snap Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("snapshot JSON: %v", err)
	}
	if snap.Source != "demo" {
		t.Errorf("source = %q, want demo", snap.Source)
	}
	if snap.GeneratedAt.IsZero() {
		t.Errorf("generatedAt 不应为零值")
	}
	if snap.Warnings == nil {
		t.Errorf("warnings 应为 [] 而不是 null")
	}

	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "script-src 'self'") {
		t.Errorf("缺少 CSP 关键规则: %q", csp)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("缺少 nosniff")
	}
}

func TestServerFallsBackToDemo(t *testing.T) {
	root, demo := writeTestWeb(t)
	missingConfig := filepath.Join(t.TempDir(), "does-not-exist.yaml")
	srv := newTestServer(t, Options{
		WebDir:       root,
		DemoFile:     demo,
		Kubeconfig:   missingConfig,
		DemoFallback: true,
	})

	snap, err := srv.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.Source != "demo" {
		t.Errorf("source = %q, want demo", snap.Source)
	}
	if !strings.Contains(snap.Notice, "未连接集群") {
		t.Errorf("notice 应说明回退原因，实际 %q", snap.Notice)
	}

	// 回退也走缓存：连续两次请求不应该每次都重新读 patch。
	again, err := srv.Snapshot(context.Background())
	if err != nil || again != snap {
		t.Errorf("第二次 Snapshot 应命中缓存: err=%v same=%v", err, again == snap)
	}
}

func TestFindWebDir(t *testing.T) {
	root, _ := writeTestWeb(t)
	got, err := FindWebDir(root)
	if err != nil {
		t.Fatalf("FindWebDir: %v", err)
	}
	if got != root {
		t.Errorf("FindWebDir = %q, want %q", got, root)
	}

	absRoot, _ := filepath.Abs(root)
	got, err = FindWebDir("")
	if err == nil && got == absRoot {
		t.Errorf("不应依赖测试进程的当前目录找到该临时目录")
	}
}

func TestLoadDemoInvalidJSON(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(p, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadDemo(p, time.Now()); err == nil {
		t.Fatal("非法 JSON 应返回错误")
	}
}

func TestWithinDir(t *testing.T) {
	root := t.TempDir()
	if !withinDir(root, filepath.Join(root, "assets", "app.js")) {
		t.Errorf("子路径应判定为目录内")
	}
	if withinDir(root, filepath.Join(root, "..", "escape.txt")) {
		t.Errorf("父目录逃逸应被拒绝")
	}
}
