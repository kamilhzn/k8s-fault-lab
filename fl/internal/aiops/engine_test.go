package aiops

import (
	"context"
	"io"
	"log"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"
)

func TestEngineScanCreatesAndIgnoresIncident(t *testing.T) {
	pod := crashPod("crash-1", "faultlab", 5)
	dep := crashDeployment("faultlab", 0)
	kube := fake.NewSimpleClientset(pod, dep)
	eng, err := NewEngine(Config{
		Kube:         kube,
		Namespaces:   []string{"faultlab"},
		Interval:     30 * time.Second,
		ConfirmScans: 1,
		DataDir:      t.TempDir(),
		Logger:       log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	eng.ctx = ctx
	if err := eng.Scan(ctx); err != nil {
		t.Fatal(err)
	}

	var inc *Incident
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		list := eng.List()
		if len(list) == 1 {
			inc = eng.Get(list[0].ID)
			if inc.Status == StatusAwaitingApproval || inc.Status == StatusMonitoring {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if inc == nil {
		t.Fatal("no incident created")
	}
	if inc.Evidence == nil {
		t.Fatal("evidence not collected")
	}
	if inc.Summary == "" || inc.Report == "" {
		t.Fatalf("summary/report empty: %+v", inc)
	}
	if len(inc.Actions) == 0 {
		t.Fatal("expected remediation actions")
	}
	if eng.Status().Counts.Total != 1 {
		t.Fatalf("status = %+v", eng.Status())
	}

	ignored, err := eng.Ignore(inc.ID, "test noise")
	if err != nil {
		t.Fatal(err)
	}
	if ignored.Status != StatusIgnored || ignored.IgnoredReason != "test noise" {
		t.Fatalf("ignored = %+v", ignored)
	}
}
