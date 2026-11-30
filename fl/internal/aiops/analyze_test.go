package aiops

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func sampleIncident() *Incident {
	return &Incident{
		ID: "INC-test", Key: "faultlab/Deployment/crash/CrashLoopBackOff",
		Target: Target{Kind: "Deployment", Namespace: "faultlab", Name: "crash"},
		Alerts: []Alert{{Key: "k", Reason: "CrashLoopBackOff", Severity: SeverityCritical, Message: "back-off", Pod: "crash-1"}},
		Evidence: &Evidence{
			CollectedAt: time.Now().UTC(),
			Workload:    &WorkloadEvidence{Kind: "Deployment", Namespace: "faultlab", Name: "crash", Desired: 1, Ready: 0, Revisions: 3},
			Pods:        []PodEvidence{{Name: "crash-1", Namespace: "faultlab", Phase: "Running", Ready: false, Restarts: 6}},
			Logs:        []LogEvidence{{Pod: "crash-1", Container: "probe", Text: "[FATAL] start failed"}},
		},
	}
}

func TestParseDiagnosisFencedJSON(t *testing.T) {
	body, _ := json.Marshal(map[string]any{
		"summary": "容器反复退出", "rootCause": "启动配置错误", "impact": "单副本不可用",
		"severity": "critical", "confidence": 0.88,
		"evidenceRefs": []string{"alert:CrashLoopBackOff"},
		"actions": []map[string]any{{
			"tool":   "rollback_deployment",
			"args":   map[string]any{"namespace": "faultlab", "name": "crash"},
			"reason": "回滚", "risk": "medium",
		}},
		"verification": "看 Ready", "followUps": []string{"检查配置"},
	})
	fence := strings.Repeat(string(rune(96)), 3)
	raw := fence + "json\n" + string(body) + "\n" + fence
	d, err := parseDiagnosis(raw)
	if err != nil {
		t.Fatal(err)
	}
	if d.Summary != "容器反复退出" || d.Confidence != 0.88 || d.Severity != SeverityCritical {
		t.Errorf("diag = %+v", d)
	}
	if len(d.Actions) != 1 || d.Actions[0].Tool != "rollback_deployment" || d.Actions[0].Risk != "medium" {
		t.Errorf("actions = %+v", d.Actions)
	}
}

func TestParseDiagnosisDropsUnknownTool(t *testing.T) {
	raw := `{"summary":"s","rootCause":"r","severity":"warning","confidence":0.5,"actions":[{"tool":"exec_shell","args":{}},{"tool":"noop","args":{}}]}`
	d, err := parseDiagnosis(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Actions) != 1 || d.Actions[0].Tool != "noop" {
		t.Errorf("actions = %+v", d.Actions)
	}
}

func TestLLMAnalyzerHTTP(t *testing.T) {
	var gotPath, gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		b, _ := json.Marshal(req)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"summary\":\"模型结论\",\"rootCause\":\"根因\",\"severity\":\"warning\",\"confidence\":0.71,\"actions\":[{\"tool\":\"noop\",\"args\":{},\"reason\":\"观察\"}]}"}}],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}}`))
	}))
	defer srv.Close()

	a := NewLLMAnalyzer(LLMConfig{BaseURL: srv.URL + "/v1", APIKey: "test-key", Model: "test-model", Timeout: 2 * time.Second})
	d, err := a.Analyze(context.Background(), sampleIncident())
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("path = %q", gotPath)
	}
	if gotAuth != "Bearer test-key" {
		t.Errorf("auth = %q", gotAuth)
	}
	if !strings.Contains(gotBody, "test-model") || !strings.Contains(gotBody, "evidence") {
		t.Errorf("body missing model/evidence: %s", gotBody)
	}
	if !strings.Contains(gotBody, `"max_tokens":3000`) {
		t.Errorf("body should request enough output tokens: %s", gotBody)
	}
	if d.Source != "llm" || d.Model != "test-model" || d.Usage.TotalTokens != 30 {
		t.Errorf("diag = %+v", d)
	}
	if len(d.Actions) != 1 || d.Actions[0].Tool != "noop" {
		t.Errorf("actions = %+v", d.Actions)
	}
}

func TestLLMAnalyzerRejectsMalformedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"not json"}}]}`))
	}))
	defer srv.Close()
	a := NewLLMAnalyzer(LLMConfig{BaseURL: srv.URL, APIKey: "k", Model: "m", Timeout: time.Second})
	if _, err := a.Analyze(context.Background(), sampleIncident()); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestLLMAnalyzerRejectsTruncatedOutput(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"summary\":\"被截断\"}"},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":3000,"total_tokens":3010}}`))
	}))
	defer srv.Close()
	a := NewLLMAnalyzer(LLMConfig{BaseURL: srv.URL, APIKey: "k", Model: "m", Timeout: time.Second})
	_, err := a.Analyze(context.Background(), sampleIncident())
	if err == nil || !strings.Contains(err.Error(), "max_tokens") {
		t.Fatalf("err = %v, want max_tokens truncation", err)
	}
}

func TestFallbackDiagnosisSuggestsRollback(t *testing.T) {
	inc := sampleIncident()
	d := FallbackDiagnosis(inc)
	if d.Source != "rules" || d.Severity != SeverityCritical {
		t.Errorf("diag = %+v", d)
	}
	if len(d.Actions) != 1 || d.Actions[0].Tool != "rollback_deployment" || d.Actions[0].Risk != "medium" {
		t.Errorf("actions = %+v", d.Actions)
	}
}

func TestFallbackDiagnosisPrefersCurrentLog(t *testing.T) {
	inc := sampleIncident()
	inc.Evidence.Logs = []LogEvidence{
		{Pod: "crash-1", Container: "probe", Previous: true, Text: "unable to retrieve container logs for containerd://abc"},
		{Pod: "crash-1", Container: "probe", Text: "[FATAL] FAIL_ON_START=1"},
	}
	d := FallbackDiagnosis(inc)
	if !strings.Contains(d.RootCause, "FAIL_ON_START=1") {
		t.Errorf("root cause should use current log: %s", d.RootCause)
	}
	if strings.Contains(d.RootCause, "unable to retrieve") {
		t.Errorf("root cause should not use unreadable previous log: %s", d.RootCause)
	}
}

func TestFallbackDiagnosisImagePullNoDangerousAction(t *testing.T) {
	inc := sampleIncident()
	inc.Alerts = []Alert{{Key: "k", Reason: "ImagePullBackOff", Severity: SeverityCritical}}
	inc.Evidence.Workload = nil
	d := FallbackDiagnosis(inc)
	if len(d.Actions) != 0 {
		t.Errorf("image pull should not auto-restart: %+v", d.Actions)
	}
}
