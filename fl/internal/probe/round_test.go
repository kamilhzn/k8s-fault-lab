package probe

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// 本文件覆盖 Sampler.Round —— 「按间隔打目标」这件事的唯一定义点。
//
// 为什么它值得单独的测试文件：这段逻辑原先在 controller 里写了两遍
// （基线 20 次带 50ms 间隔、观测期 5 次不带间隔），两处的目标轮换
// 和取消语义各写各的。抽成 Round 之后，这些性质只需要在一个地方证明。

// TestRoundRotatesTargets 验证多目标轮换。
//
// 为什么要轮换：多副本场景下只打同一个 Pod，会把「个别副本劣化」
// 误判成「整个服务劣化」。轮换是让样本覆盖所有副本的最小手段。
func TestRoundRotatesTargets(t *testing.T) {
	var aHits, bHits int32
	mk := func(name string, ctr *int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(ctr, 1)
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, name)
		}))
	}
	srvA := mk("a", &aHits)
	defer srvA.Close()
	srvB := mk("b", &bHits)
	defer srvB.Close()

	s := NewSampler("", 2*time.Second)
	defer s.Close()

	samples := s.Round(context.Background(), []string{srvA.URL, srvB.URL}, 4, 0)

	if len(samples) != 4 {
		t.Fatalf("应返回 4 个样本，实际 %d", len(samples))
	}
	if got := atomic.LoadInt32(&aHits); got != 2 {
		t.Errorf("目标 A 应被命中 2 次，实际 %d", got)
	}
	if got := atomic.LoadInt32(&bHits); got != 2 {
		t.Errorf("目标 B 应被命中 2 次，实际 %d", got)
	}
}

// TestRoundEmptyTargets 验证空目标集合返回 nil，不 panic、不起请求。
//
// 这是 podkill 之后的正常状态：Pod 被删、Deployment 还没重建。
// 返回 nil（而不是零长度 slice）让调用方能用 len()==0 统一判断。
func TestRoundEmptyTargets(t *testing.T) {
	s := NewSampler("http://127.0.0.1:1", 100*time.Millisecond)
	defer s.Close()

	if got := s.Round(context.Background(), nil, 5, 0); got != nil {
		t.Errorf("空目标应返回 nil，实际 %v", got)
	}
	if got := s.Round(context.Background(), []string{}, 5, 0); got != nil {
		t.Errorf("空目标应返回 nil，实际 %v", got)
	}
}

// TestRoundZeroOrNegativeN 验证非法次数不产生样本。
func TestRoundZeroOrNegativeN(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	s := NewSampler("", time.Second)
	defer s.Close()

	for _, n := range []int{0, -1} {
		if got := s.Round(context.Background(), []string{srv.URL}, n, 0); got != nil {
			t.Errorf("n=%d 应返回 nil，实际 %v", n, got)
		}
	}
}

// TestRoundHonorsGap 验证 gap 会真正拉开样本间隔。
//
// 基线阶段依赖这个间隔让样本在时间上分散：如果 20 个样本挤在
// 几毫秒内，测的其实是同一个瞬间，分位数就失去了「分布」的意义。
func TestRoundHonorsGap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	s := NewSampler("", time.Second)
	defer s.Close()

	const gap = 20 * time.Millisecond
	start := time.Now()
	samples := s.Round(context.Background(), []string{srv.URL}, 4, gap)
	elapsed := time.Since(start)

	// 4 个样本之间 3 个 gap
	minWant := 3 * gap
	if elapsed < minWant {
		t.Errorf("4 个样本应至少耗时 %v（3 个 gap），实际 %v", minWant, elapsed)
	}
	if len(samples) != 4 {
		t.Errorf("应返回 4 个样本，实际 %d", len(samples))
	}
}

// TestRoundNoGapIsFast 验证 gap=0 时不等待。
//
// 观测期依赖这一点：一轮 5 个样本必须尽快打完，
// 否则单轮耗时会把 nextTick 的可用时间吃掉，采样周期被撑长。
func TestRoundNoGapIsFast(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	s := NewSampler("", time.Second)
	defer s.Close()

	start := time.Now()
	samples := s.Round(context.Background(), []string{srv.URL}, 20, 0)
	elapsed := time.Since(start)

	if len(samples) != 20 {
		t.Fatalf("应返回 20 个样本，实际 %d", len(samples))
	}
	// 20 个本机回环请求远不到这个数；阈值放宽到 2s 只为避免 CI 抖动误报，
	// 真正的意图是「不能是 20 × gap 那种量级」。
	if elapsed > 2*time.Second {
		t.Errorf("gap=0 时 20 个本机请求不应耗时 %v", elapsed)
	}
}

// TestRoundRecordsFailuresAsSamples 验证失败也是数据。
//
// 这一点很关键：连不上不能中断采样，否则
// 「服务在故障下完全不可达」这种最需要被记录的结论会变成
// 「采样出错」而不是「错误率 100%」。
func TestRoundRecordsFailuresAsSamples(t *testing.T) {
	// 指向一个已关闭的端口，必然连接失败
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := srv.URL
	srv.Close()

	s := NewSampler("", 200*time.Millisecond)
	defer s.Close()

	samples := s.Round(context.Background(), []string{deadURL}, 3, 0)
	if len(samples) != 3 {
		t.Fatalf("失败样本也应被返回，期望 3 个，实际 %d", len(samples))
	}
	for i, sm := range samples {
		if sm.Err == nil {
			t.Errorf("第 %d 个样本应有 Err（目标已关闭）", i)
		}
	}

	snap := Aggregate(samples)
	if snap.SampleCount != 3 {
		t.Errorf("SampleCount=%d, want 3", snap.SampleCount)
	}
	if snap.ErrorRate != 1.0 {
		t.Errorf("ErrorRate=%v, want 1.0", snap.ErrorRate)
	}
	if snap.TransportFailures != 3 {
		t.Errorf("TransportFailures=%d, want 3", snap.TransportFailures)
	}
	if snap.HTTPFailures != 0 {
		t.Errorf("连接失败不应算 HTTP 失败，实际 %d", snap.HTTPFailures)
	}
}

// TestRoundStopsOnCancel 验证 ctx 取消时提前返回已有样本。
//
// 丢掉已经花掉的测量是浪费；而且调用方（观测阶段）通常正需要
// 这批数据来判断 Inconclusive。
func TestRoundStopsOnCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	s := NewSampler("", time.Second)
	defer s.Close()

	ctx, cancel := context.WithCancel(context.Background())
	// 在第一个 gap 开始前就取消：Round 会在 gap 的 select 里看到 Done
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()

	samples := s.Round(ctx, []string{srv.URL}, 100, 50*time.Millisecond)

	if len(samples) >= 100 {
		t.Errorf("取消后应提前返回，实际仍采了 %d 个", len(samples))
	}
	if len(samples) == 0 {
		t.Error("取消时也应返回已经采到的样本，而不是丢光")
	}
}
