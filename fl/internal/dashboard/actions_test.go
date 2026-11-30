package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("clientgoscheme: %v", err)
	}
	if err := resiliencev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("resilience scheme: %v", err)
	}
	return scheme
}

func fakeCollector(t *testing.T) (*Collector, ctrlclient.Client) {
	t.Helper()
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	return &Collector{crd: cl}, cl
}

func validCreateRequest() CreateExperimentRequest {
	return CreateExperimentRequest{
		Name: "web-test",
		Target: TargetSpec{
			Namespace: "faultlab",
			Selector:  "app=probe",
		},
		Hypothesis: []HypothesisRule{
			{Name: "错误率低于 1%", Expression: "errorRate < 0.01"},
			{Name: "P99 低于 600ms", Expression: "latencyP99 < 600"},
		},
		Fault:          FaultSpec{Type: "netem", Delay: "200ms", Jitter: "50ms"},
		Duration:       "30s",
		SampleInterval: "2s",
		Endpoint:       "/healthz",
		Port:           8080,
	}
}

func TestBuildCRDValid(t *testing.T) {
	req := validCreateRequest()
	rt, err := req.buildCRD()
	if err != nil {
		t.Fatalf("buildCRD: %v", err)
	}
	if rt.Name != "web-test" || rt.Namespace != "faultlab" {
		t.Errorf("name/ns = %s/%s", rt.Namespace, rt.Name)
	}
	if rt.Spec.Target.Selector != "app=probe" {
		t.Errorf("selector = %q", rt.Spec.Target.Selector)
	}
	if rt.Spec.Fault.Type != resiliencev1alpha1.FaultNetem || rt.Spec.Fault.Delay != "200ms" {
		t.Errorf("fault = %+v", rt.Spec.Fault)
	}
	if rt.Labels["app.kubernetes.io/managed-by"] != "faultlab-dashboard" {
		t.Errorf("labels = %+v", rt.Labels)
	}
	if len(rt.Spec.Hypothesis) != 2 {
		t.Errorf("hypothesis = %d", len(rt.Spec.Hypothesis))
	}
}

func TestBuildCRDGenerateName(t *testing.T) {
	req := validCreateRequest()
	req.Name = ""
	rt, err := req.buildCRD()
	if err != nil {
		t.Fatalf("buildCRD: %v", err)
	}
	if rt.Name != "" || rt.GenerateName != "web-" {
		t.Errorf("name=%q generateName=%q", rt.Name, rt.GenerateName)
	}
}

func TestBuildCRDInvalid(t *testing.T) {
	cases := []struct {
		name string
		edit func(*CreateExperimentRequest)
		want string
	}{
		{"missing target namespace", func(r *CreateExperimentRequest) { r.Target.Namespace = "" }, "target.namespace"},
		{"bad target namespace", func(r *CreateExperimentRequest) { r.Target.Namespace = "Bad_NS" }, "target.namespace"},
		{"missing selector", func(r *CreateExperimentRequest) { r.Target.Selector = "" }, "selector"},
		{"bad selector", func(r *CreateExperimentRequest) { r.Target.Selector = "app in (" }, "selector"},
		{"no hypothesis", func(r *CreateExperimentRequest) { r.Hypothesis = nil }, "hypothesis"},
		{"empty hypothesis name", func(r *CreateExperimentRequest) { r.Hypothesis[0].Name = "" }, "hypothesis[0].name"},
		{"empty expression", func(r *CreateExperimentRequest) { r.Hypothesis[0].Expression = "" }, "expression"},
		{"bad duration", func(r *CreateExperimentRequest) { r.Duration = "1m30s" }, "duration"},
		{"bad sample interval", func(r *CreateExperimentRequest) { r.SampleInterval = "1m" }, "sampleInterval"},
		{"bad endpoint", func(r *CreateExperimentRequest) { r.Endpoint = "healthz" }, "endpoint"},
		{"bad port", func(r *CreateExperimentRequest) { r.Port = 70000 }, "port"},
		{"unknown fault", func(r *CreateExperimentRequest) { r.Fault = FaultSpec{Type: "cpu"} }, "fault.type"},
		{"netem without delay/loss", func(r *CreateExperimentRequest) { r.Fault = FaultSpec{Type: "netem"} }, "delay 或 loss"},
		{"netem bad delay", func(r *CreateExperimentRequest) { r.Fault.Delay = "200" }, "delay"},
		{"netem loss out of range", func(r *CreateExperimentRequest) {
			r.Fault = FaultSpec{Type: "netem", Loss: 101}
		}, "loss"},
		{"jitter without delay", func(r *CreateExperimentRequest) {
			r.Fault = FaultSpec{Type: "netem", Jitter: "50ms"}
		}, "jitter"},
		{"podkill with delay", func(r *CreateExperimentRequest) {
			r.Fault = FaultSpec{Type: "podkill", Delay: "200ms"}
		}, "podkill"},
		{"bad exp name", func(r *CreateExperimentRequest) { r.Name = "Bad_Name" }, "实验名称"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := validCreateRequest()
			tc.edit(&req)
			_, err := req.buildCRD()
			if err == nil {
				t.Fatal("expected error")
			}
			if !isInputError(err) {
				t.Errorf("error type = %T, want inputError", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want contains %q", err, tc.want)
			}
		})
	}
}

func TestCreateAndDeleteExperiment(t *testing.T) {
	collector, cl := fakeCollector(t)
	ctx := context.Background()
	exp, err := collector.CreateExperiment(ctx, validCreateRequest())
	if err != nil {
		t.Fatalf("CreateExperiment: %v", err)
	}
	if exp.Name != "web-test" || exp.Namespace != "faultlab" {
		t.Errorf("created exp = %s/%s", exp.Namespace, exp.Name)
	}

	var rt resiliencev1alpha1.ResilienceTest
	if err := cl.Get(ctx, ctrlclient.ObjectKey{Namespace: "faultlab", Name: "web-test"}, &rt); err != nil {
		t.Fatalf("CR not created: %v", err)
	}
	if rt.Spec.Duration != "30s" || rt.Spec.Port != 8080 {
		t.Errorf("spec = %+v", rt.Spec)
	}

	if err := collector.DeleteExperiment(ctx, "faultlab", "web-test"); err != nil {
		t.Fatalf("DeleteExperiment: %v", err)
	}
	if err := cl.Get(ctx, ctrlclient.ObjectKey{Namespace: "faultlab", Name: "web-test"}, &rt); !apierrors.IsNotFound(err) {
		t.Errorf("after delete err = %v, want NotFound", err)
	}
	if err := collector.DeleteExperiment(ctx, "faultlab", "missing"); !apierrors.IsNotFound(err) {
		t.Errorf("delete missing err = %v, want NotFound", err)
	}
}

func actionTestServer(t *testing.T, collector *Collector, demo bool) *Server {
	t.Helper()
	root, demoPath := writeTestWeb(t)
	return &Server{
		opts:      Options{Demo: demo, DemoFallback: false},
		log:       log.New(io.Discard, "", 0),
		webDir:    root,
		demoPath:  demoPath,
		collector: collector,
	}
}

func doAction(t *testing.T, h http.Handler, method, target string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, target, rdr)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestCreateExperimentHTTP(t *testing.T) {
	collector, cl := fakeCollector(t)
	srv := actionTestServer(t, collector, false)
	h := srv.Handler()

	headers := map[string]string{"Content-Type": "application/json"}
	rec := doAction(t, h, http.MethodPost, "/api/v1/experiments", validCreateRequest(), headers)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Experiment Experiment `json:"experiment"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response JSON: %v", err)
	}
	if resp.Experiment.Name != "web-test" {
		t.Errorf("response exp = %+v", resp.Experiment)
	}
	var rt resiliencev1alpha1.ResilienceTest
	if err := cl.Get(context.Background(), ctrlclient.ObjectKey{Namespace: "faultlab", Name: "web-test"}, &rt); err != nil {
		t.Errorf("CR not created: %v", err)
	}

	if rec := doAction(t, h, http.MethodPost, "/api/v1/experiments", validCreateRequest(), map[string]string{"Content-Type": "text/plain"}); rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain POST = %d, want 415", rec.Code)
	}
	evil := map[string]string{"Content-Type": "application/json", "Origin": "http://evil.example"}
	if rec := doAction(t, h, http.MethodPost, "/api/v1/experiments", validCreateRequest(), evil); rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin POST = %d, want 403", rec.Code)
	}
}

func TestDemoModeRejectsWrites(t *testing.T) {
	srv := actionTestServer(t, nil, true)
	h := srv.Handler()
	rec := doAction(t, h, http.MethodPost, "/api/v1/experiments", validCreateRequest(), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusConflict {
		t.Errorf("demo POST = %d, want 409", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "演示模式") {
		t.Errorf("body = %s", rec.Body.String())
	}
	rec = doAction(t, h, http.MethodDelete, "/api/v1/experiments/faultlab/web-test", nil, nil)
	if rec.Code != http.StatusConflict {
		t.Errorf("demo DELETE = %d, want 409", rec.Code)
	}
}

func TestDeleteExperimentHTTP(t *testing.T) {
	collector, cl := fakeCollector(t)
	rt := &resiliencev1alpha1.ResilienceTest{
		ObjectMeta: metav1.ObjectMeta{Name: "web-test", Namespace: "faultlab"},
	}
	if err := cl.Create(context.Background(), rt); err != nil {
		t.Fatal(err)
	}
	srv := actionTestServer(t, collector, false)
	h := srv.Handler()

	rec := doAction(t, h, http.MethodDelete, "/api/v1/experiments/faultlab/web-test", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE = %d body=%s", rec.Code, rec.Body.String())
	}
	rec = doAction(t, h, http.MethodDelete, "/api/v1/experiments/faultlab/web-test", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("second DELETE = %d, want 404", rec.Code)
	}
}

func TestSameOrigin(t *testing.T) {
	cases := []struct {
		origin string
		host   string
		want   bool
	}{
		{"", "127.0.0.1:9090", true},
		{"http://127.0.0.1:9090", "127.0.0.1:9090", true},
		{"http://192.168.79.130:9090", "192.168.79.130:9090", true},
		{"http://evil.example", "127.0.0.1:9090", false},
		{"://bad", "127.0.0.1:9090", false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "http://"+tc.host+"/api/v1/experiments", nil)
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		if got := sameOrigin(req); got != tc.want {
			t.Errorf("origin=%q host=%q = %v, want %v", tc.origin, tc.host, got, tc.want)
		}
	}
}
