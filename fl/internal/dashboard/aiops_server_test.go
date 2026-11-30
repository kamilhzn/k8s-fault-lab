package dashboard

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testAIOpsJSON = `{
  "generatedAt": "2026-11-30T13:40:00Z",
  "status": {"enabled": true, "mode": "demo", "provider": "openai-compatible", "model": "deepseek-chat", "namespaces": ["faultlab"], "intervalSeconds": 20, "counts": {"total": 1, "open": 1}},
  "incidents": [{
    "id": "INC-test-1", "key": "faultlab/Deployment/crash/CrashLoopBackOff", "status": "awaiting_approval",
    "severity": "critical", "target": {"kind": "Deployment", "namespace": "faultlab", "name": "crash"},
    "summary": "容器反复退出", "rootCause": "启动配置错误", "confidence": 0.8, "analysisSource": "llm",
    "alerts": [], "actions": [], "report": "# 事件报告\n\n测试报告",
    "createdAt": "2026-11-30T13:22:00Z", "updatedAt": "2026-11-30T13:23:00Z"
  }]
}`

func TestServerDemoAIOps(t *testing.T) {
	root, demo := writeTestWeb(t)
	if err := os.WriteFile(filepath.Join(root, "demo", "aiops.json"), []byte(testAIOpsJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(t, Options{WebDir: root, DemoFile: demo, Demo: true})
	h := srv.Handler()

	rec := doRequest(t, h, http.MethodGet, "/api/v1/aiops")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/aiops = %d, body=%q", rec.Code, rec.Body.String())
	}
	var data struct {
		Status struct {
			Mode    string `json:"mode"`
			Enabled bool   `json:"enabled"`
		} `json:"status"`
		Incidents []struct {
			ID     string `json:"id"`
			Report string `json:"report"`
		} `json:"incidents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	if data.Status.Mode != "demo" || !data.Status.Enabled || len(data.Incidents) != 1 {
		t.Fatalf("data = %+v", data)
	}

	rec = doRequest(t, h, http.MethodGet, "/api/v1/incidents/INC-test-1")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "容器反复退出") {
		t.Fatalf("incident = %d %s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, h, http.MethodGet, "/api/v1/incidents/INC-test-1/report")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "测试报告") {
		t.Fatalf("report = %d %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/markdown") {
		t.Errorf("report Content-Type = %q", ct)
	}

	rec = doRequest(t, h, http.MethodPost, "/api/v1/aiops/scan")
	if rec.Code != http.StatusConflict {
		t.Errorf("POST scan in demo = %d, want 409", rec.Code)
	}
}
