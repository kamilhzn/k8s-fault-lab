package aiops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	st, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	inc := sampleIncident()
	inc.ID = "INC-20261130-120000-abcd"
	inc.Report = "# test report"
	inc.CreatedAt = time.Now().UTC()
	inc.UpdatedAt = inc.CreatedAt
	if err := st.Save(inc); err != nil {
		t.Fatal(err)
	}
	got, err := st.Load(inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != inc.ID || got.Target.Name != "crash" || got.Report != "# test report" {
		t.Fatalf("got = %+v", got)
	}
	md, err := st.Report(inc.ID)
	if err != nil || string(md) != "# test report" {
		t.Fatalf("report = %q err=%v", md, err)
	}
	all, errs := st.LoadAll()
	if len(errs) != 0 || len(all) != 1 {
		t.Fatalf("all=%d errs=%v", len(all), errs)
	}
}

func TestStoreRejectsPathTraversal(t *testing.T) {
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Save(&Incident{ID: "../evil"}); err == nil {
		t.Fatal("expected invalid ID error")
	}
	if _, err := st.Load("../../etc/passwd"); err == nil {
		t.Fatal("expected invalid ID error")
	}
}

func TestStorePruneKeepsOpen(t *testing.T) {
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for i := 0; i < 3; i++ {
		inc := sampleIncident()
		inc.ID = "INC-closed-" + string(rune('a'+i))
		inc.CreatedAt = now.Add(-time.Duration(i) * time.Minute)
		inc.UpdatedAt = inc.CreatedAt
		inc.Status = StatusResolved
		if err := st.Save(inc); err != nil {
			t.Fatal(err)
		}
	}
	open := sampleIncident()
	open.ID = "INC-open-1"
	open.CreatedAt = now.Add(-time.Hour)
	open.UpdatedAt = open.CreatedAt
	open.Status = StatusMonitoring
	if err := st.Save(open); err != nil {
		t.Fatal(err)
	}
	st.Prune(1)
	all, _ := st.LoadAll()
	if len(all) != 2 {
		t.Fatalf("after prune len=%d, want 2 (one closed + open)", len(all))
	}
	if _, err := os.Stat(filepath.Join(st.Dir(), "INC-open-1.json")); err != nil {
		t.Fatalf("open incident removed: %v", err)
	}
}

func TestBuildReportSections(t *testing.T) {
	inc := sampleIncident()
	inc.ID = "INC-20261130-120000-abcd"
	inc.CreatedAt = time.Now().UTC()
	inc.UpdatedAt = inc.CreatedAt
	inc.FirstSeen = inc.CreatedAt
	inc.LastSeen = inc.CreatedAt
	inc.Diagnosis = FallbackDiagnosis(inc)
	inc.Actions = inc.Diagnosis.Actions
	inc.Summary = inc.Diagnosis.Summary
	inc.RootCause = inc.Diagnosis.RootCause
	inc.AnalysisSource = "rules"
	inc.Report = BuildReport(inc)
	for _, want := range []string{"# 事件报告", "## 1. 摘要", "## 3. 证据", "## 5. 处置", "## 8. 分析元数据", "Deployment/faultlab/crash", "rollback_deployment", "```text"} {
		if !strings.Contains(inc.Report, want) {
			t.Errorf("report missing %q", want)
		}
	}
	if strings.Contains(inc.Report, "@@") {
		t.Error("report contains unresolved @@ placeholders")
	}
}
