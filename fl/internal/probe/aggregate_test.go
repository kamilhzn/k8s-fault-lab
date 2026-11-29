package probe

import (
	"math"
	"testing"
	"time"
)

// approx 比较浮点数，允许微小误差。
func approx(a, b, eps float64) bool {
	return math.Abs(a-b) < eps
}

// TestAggregateEmpty 验证空输入不 panic、不除零。
func TestAggregateEmpty(t *testing.T) {
	got := Aggregate(nil)
	if got == nil {
		t.Fatal("空输入也应返回非 nil 快照")
	}
	if got.SampleCount != 0 {
		t.Errorf("SampleCount=%d, want 0", got.SampleCount)
	}
	if got.ErrorRate != 0 {
		t.Errorf("ErrorRate=%v, want 0", got.ErrorRate)
	}
}

// TestAggregateAllSuccess 验证全成功场景的分位数。
//
// 构造 100 个样本，延迟 1ms..100ms，验证：
//   - P50 取第 50 个（index 49）→ 50ms
//   - P99 取第 99 个（index 98）→ 99ms
//   - Max 取最后一个 → 100ms
//
// 这个用例钉死了 percentile 的「最近秩法」实现。
// 如果改成线性插值，P50 会变成 50.5——测试就会红，
// 提醒你「口径变了，W3 的历史数据不可比了」。
func TestAggregateAllSuccess(t *testing.T) {
	samples := make([]Sample, 0, 100)
	for i := 1; i <= 100; i++ {
		samples = append(samples, Sample{
			Duration:   time.Duration(i) * time.Millisecond,
			StatusCode: 200,
		})
	}

	got := Aggregate(samples)

	if got.SampleCount != 100 {
		t.Errorf("SampleCount=%d, want 100", got.SampleCount)
	}
	if got.ErrorRate != 0 {
		t.Errorf("ErrorRate=%v, want 0", got.ErrorRate)
	}
	if !approx(got.LatencyP50, 50, 0.01) {
		t.Errorf("LatencyP50=%v, want 50", got.LatencyP50)
	}
	if !approx(got.LatencyP99, 99, 0.01) {
		t.Errorf("LatencyP99=%v, want 99", got.LatencyP99)
	}
	if !approx(got.LatencyMax, 100, 0.01) {
		t.Errorf("LatencyMax=%v, want 100", got.LatencyMax)
	}
}

// TestAggregateErrorRate 验证错误率计算。
//
// 关键：失败样本【不参与】分位数计算。
//
// 为什么？因为超时样本的 Duration 是超时值（如 3s），
// 把它算进分位数会把 P99 拉到 3000ms，
// 完全掩盖了「成功请求的延迟分布」这个更有用的信息。
//
// W3 的 stats.sh 就是这么处理的，保持一致才能对比历史数据。
func TestAggregateErrorRate(t *testing.T) {
	samples := []Sample{
		{Duration: 1 * time.Millisecond, StatusCode: 200},
		{Duration: 2 * time.Millisecond, StatusCode: 200},
		{Duration: 3 * time.Millisecond, StatusCode: 200},
		{Duration: 3 * time.Second, Err: contextDeadline()}, // 超时
		{Duration: 100 * time.Millisecond, StatusCode: 500}, // 服务端错误
	}

	got := Aggregate(samples)

	// 5 个里 2 个失败
	if !approx(got.ErrorRate, 0.4, 0.0001) {
		t.Errorf("ErrorRate=%v, want 0.4", got.ErrorRate)
	}
	if got.SampleCount != 5 {
		t.Errorf("SampleCount=%d, want 5", got.SampleCount)
	}

	// 分位数只基于 3 个成功样本：1,2,3 ms
	// P50 → index int(3*0.5)=1 → 2ms
	if !approx(got.LatencyP50, 2, 0.01) {
		t.Errorf("LatencyP50=%v, want 2（失败样本应被排除）", got.LatencyP50)
	}
	// 如果错误地把 3000ms 算进来，Max 会是 3000
	if !approx(got.LatencyMax, 3, 0.01) {
		t.Errorf("LatencyMax=%v, want 3（超时样本不应污染分位数）", got.LatencyMax)
	}
}

// TestAggregateAllFailed 验证全部失败时不会算出荒谬的分位数。
func TestAggregateAllFailed(t *testing.T) {
	samples := []Sample{
		{Duration: time.Second, Err: contextDeadline()},
		{Duration: time.Second, Err: contextDeadline()},
	}

	got := Aggregate(samples)

	if !approx(got.ErrorRate, 1.0, 0.0001) {
		t.Errorf("ErrorRate=%v, want 1.0", got.ErrorRate)
	}
	// 全失败时分位数应为 0，而不是 1000ms 或 NaN
	if got.LatencyP50 != 0 {
		t.Errorf("LatencyP50=%v, want 0", got.LatencyP50)
	}
	if got.LatencyP99 != 0 {
		t.Errorf("LatencyP99=%v, want 0", got.LatencyP99)
	}
}

// TestAggregateSingleSample 验证单样本的边界。
func TestAggregateSingleSample(t *testing.T) {
	got := Aggregate([]Sample{{Duration: 42 * time.Millisecond, StatusCode: 200}})

	if !approx(got.LatencyP50, 42, 0.01) {
		t.Errorf("LatencyP50=%v, want 42", got.LatencyP50)
	}
	if !approx(got.LatencyP99, 42, 0.01) {
		t.Errorf("LatencyP99=%v, want 42", got.LatencyP99)
	}
	if got.ErrorRate != 0 {
		t.Errorf("ErrorRate=%v, want 0", got.ErrorRate)
	}
}

// TestAggregateSubMillisecond 验证亚毫秒精度不丢失。
//
// 基线 P50 只有 0.78ms（W3 实测），如果用整数毫秒会变成 0 或 1，
// 后续「2.004 倍」这种精确结论就没了。
func TestAggregateSubMillisecond(t *testing.T) {
	samples := []Sample{
		{Duration: 780 * time.Microsecond, StatusCode: 200},
		{Duration: 790 * time.Microsecond, StatusCode: 200},
		{Duration: 800 * time.Microsecond, StatusCode: 200},
	}

	got := Aggregate(samples)

	if got.LatencyP50 < 0.7 || got.LatencyP50 > 0.9 {
		t.Errorf("LatencyP50=%v, 应在 0.7~0.9ms 之间（亚毫秒精度丢失？）", got.LatencyP50)
	}
}

// TestAggregate4xxAsFailure 验证 4xx 被算作失败。
func TestAggregate4xxAsFailure(t *testing.T) {
	samples := []Sample{
		{Duration: time.Millisecond, StatusCode: 200},
		{Duration: time.Millisecond, StatusCode: 404},
	}
	got := Aggregate(samples)
	if !approx(got.ErrorRate, 0.5, 0.0001) {
		t.Errorf("4xx 应算失败，ErrorRate=%v, want 0.5", got.ErrorRate)
	}
}

// TestAggregate3xxNotFailure 验证 3xx 不算失败。
//
// 因为 Sampler 不跟随重定向，收到 302 是正常响应，
// 不代表服务有问题。若算失败会产生假阳性。
func TestAggregate3xxNotFailure(t *testing.T) {
	samples := []Sample{
		{Duration: time.Millisecond, StatusCode: 302},
	}
	got := Aggregate(samples)
	if got.ErrorRate != 0 {
		t.Errorf("3xx 不应算失败，ErrorRate=%v", got.ErrorRate)
	}
}

// TestPercentileBoundaries 直接验证 percentile 的边界。
//
// ⚠️ 这份期望值是从【定义】推出来的，不是从实现抄的。
//
// 最早这组用例写的是 {0.25 → 2ms, 0.5 → 3ms}，
// 注释还老实写着 "int(4*0.25)=1 → index1" —— 也就是说
// 期望值是照着当时的实现（int(N*p)）反推出来的。
// 实现把 P50 算成第 51 个值，测试就跟着认定第 51 个是对的，
// 于是 bug 被"固化成基准"，CI 一路绿灯。
//
// 这是「从实现倒推测试」的经典陷阱：
// 测试不再验证行为是否符合规格，只验证实现有没有变。
// 正确做法是从定义出发——最近秩法（nearest-rank）：
//
//	rank = ceil(p * N)，取值 sorted[rank-1]
//
// 手工验算 N=4：
//
//	p=0.25 → ceil(1.0)=1 → index0 → 1ms
//	p=0.50 → ceil(2.0)=2 → index1 → 2ms
//	p=0.99 → ceil(3.96)=4 → index3 → 4ms
//
// 再和 TestAggregateAllSuccess 的 N=100 对齐：
//
//	p=0.50 → ceil(50)=50 → index49 → 50ms ✓
//	p=0.99 → ceil(99)=99 → index98 → 99ms ✓
//
// 两处口径一致，才说明实现是对的。如果只改一处，
// 就会出现"小样本偏大一档、大样本正常"的隐性不一致。
func TestPercentileBoundaries(t *testing.T) {
	sorted := []time.Duration{
		1 * time.Millisecond,
		2 * time.Millisecond,
		3 * time.Millisecond,
		4 * time.Millisecond,
	}

	tests := []struct {
		p    float64
		want time.Duration
	}{
		{0, 1 * time.Millisecond},
		{0.25, 1 * time.Millisecond}, // ceil(1.0)=1 → index0
		{0.5, 2 * time.Millisecond},  // ceil(2.0)=2 → index1
		{0.99, 4 * time.Millisecond}, // ceil(3.96)=4 → index3
		{1.0, 4 * time.Millisecond},
		{-0.5, 1 * time.Millisecond}, // 负值兜底
		{1.5, 4 * time.Millisecond},  // 超 1 兜底
	}
	for _, tt := range tests {
		if got := percentile(sorted, tt.p); got != tt.want {
			t.Errorf("percentile(p=%v)=%v, want %v", tt.p, got, tt.want)
		}
	}

	if got := percentile(nil, 0.5); got != 0 {
		t.Errorf("空切片应返回 0，实际 %v", got)
	}
}
