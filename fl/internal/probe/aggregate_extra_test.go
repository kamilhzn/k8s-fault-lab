package probe

import (
	"context"
	"testing"
	"time"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 本文件覆盖 Aggregate 新增字段（P90 / 均值 / 成功失败拆分），
// 以及「分位数口径」这个曾经撒谎的地方。

// TestAggregateNewFields 验证 P90 / 均值 / 成功失败拆分。
//
// 这些字段是为了对齐 stats.sh 的输出列而补的。
// 补齐之前，「同一份 CSV 用 awk 脚本分析」和「用 controller 输出」
// 会给出不同的数字 —— 而这种不一致只在需要对比历史数据时才暴露。
func TestAggregateNewFields(t *testing.T) {
	// 10 个成功样本：1..10 ms
	var samples []Sample
	for i := 1; i <= 10; i++ {
		samples = append(samples, Sample{
			Duration:   time.Duration(i) * time.Millisecond,
			StatusCode: 200,
		})
	}

	got := Aggregate(samples)

	// 最近秩法 N=10：P90 → ceil(9.0)=9 → sorted[8] = 9ms
	if !approx(got.LatencyP90, 9, 0.01) {
		t.Errorf("LatencyP90=%v, want 9", got.LatencyP90)
	}
	// 均值 = (1+...+10)/10 = 5.5ms
	if !approx(got.LatencyMean, 5.5, 0.01) {
		t.Errorf("LatencyMean=%v, want 5.5", got.LatencyMean)
	}
	if got.SuccessCount != 10 {
		t.Errorf("SuccessCount=%d, want 10", got.SuccessCount)
	}
	if got.FailureCount != 0 {
		t.Errorf("FailureCount=%d, want 0", got.FailureCount)
	}
}

// TestAggregateFailureBreakdown 验证失败按传输层/HTTP 两类拆分。
//
// 为什么要拆：这两类失败的根因和处置完全不同。
//
//	传输层失败 → 网络不通 / 服务不可达（可能正是我们注入的 netem 生效了）
//	HTTP 失败  → 网络通，应用自己在报错
//
// 混成一个数字，报告读者无法区分「服务挂了」和「服务在报错」。
func TestAggregateFailureBreakdown(t *testing.T) {
	samples := []Sample{
		{Duration: 1 * time.Millisecond, StatusCode: 200},                      // OK
		{Duration: 2 * time.Millisecond, StatusCode: 200},                      // OK
		{Duration: 3 * time.Second, Err: context.DeadlineExceeded},             // 传输层
		{Duration: 5 * time.Millisecond, StatusCode: 503},                      // HTTP
		{Duration: 5 * time.Millisecond, StatusCode: 404},                      // HTTP
		{Duration: 1 * time.Millisecond, Err: context.Canceled, StatusCode: 0}, // 传输层
	}

	got := Aggregate(samples)

	if got.SampleCount != 6 {
		t.Errorf("SampleCount=%d, want 6", got.SampleCount)
	}
	if got.SuccessCount != 2 {
		t.Errorf("SuccessCount=%d, want 2", got.SuccessCount)
	}
	if got.FailureCount != 4 {
		t.Errorf("FailureCount=%d, want 4", got.FailureCount)
	}
	if got.TransportFailures != 2 {
		t.Errorf("TransportFailures=%d, want 2", got.TransportFailures)
	}
	if got.HTTPFailures != 2 {
		t.Errorf("HTTPFailures=%d, want 2", got.HTTPFailures)
	}
	if !approx(got.ErrorRate, 4.0/6.0, 0.0001) {
		t.Errorf("ErrorRate=%v, want 0.6667", got.ErrorRate)
	}
	// 分位数只基于 2 个成功样本 1,2ms
	if !approx(got.LatencyMax, 2, 0.01) {
		t.Errorf("LatencyMax=%v, want 2（失败样本不应污染分位数）", got.LatencyMax)
	}
	if !approx(got.LatencyMean, 1.5, 0.01) {
		t.Errorf("LatencyMean=%v, want 1.5（只算成功样本）", got.LatencyMean)
	}
}

// TestPercentileMatchesNearestRank 用最近秩法的【定义】逐点验算。
//
// 这条测试守的是「口径不能漂移」。stats.sh 用的是 int(N*p)，
// 在 p*N 非整数时会比最近秩法少取一档：
//
//	N=10, p=0.90 → stats.sh: int(9.0)=9 → 第 9 个（1-based）= 9ms
//	              最近秩法: ceil(9.0)=9  → 第 9 个 = 9ms   ← 这里恰好一致
//	N=10, p=0.95 → stats.sh: int(9.5)=9 → 第 9 个 = 9ms
//	              最近秩法: ceil(9.5)=10 → 第 10 个 = 10ms ← 差一档
//
// 本实现取最近秩法。Aggregate 的注释里明确写了这个选择，
// 不假装「和脚本完全一致」。
func TestPercentileMatchesNearestRank(t *testing.T) {
	// 1..10 ms
	sorted := make([]time.Duration, 0, 10)
	for i := 1; i <= 10; i++ {
		sorted = append(sorted, time.Duration(i)*time.Millisecond)
	}

	tests := []struct {
		p    float64
		want time.Duration // 第 ceil(p*N) 个，1-based
	}{
		// ceil(0.5*10)=5  → 第 5 个 = 5ms
		{p: 0.50, want: 5 * time.Millisecond},
		// ceil(0.9*10)=9  → 第 9 个 = 9ms
		{p: 0.90, want: 9 * time.Millisecond},
		// ceil(0.95*10)=10 → 第 10 个 = 10ms（stats.sh 会给 9ms）
		{p: 0.95, want: 10 * time.Millisecond},
		// ceil(0.99*10)=10 → 第 10 个 = 10ms
		{p: 0.99, want: 10 * time.Millisecond},
		// 边界：p=0 → 第 1 个
		{p: 0, want: 1 * time.Millisecond},
		// p=1 → 最后一个
		{p: 1, want: 10 * time.Millisecond},
	}

	for _, tt := range tests {
		if got := percentile(sorted, tt.p); got != tt.want {
			t.Errorf("percentile(p=%v) = %v, want %v（最近秩法：第 ceil(p*N) 个）",
				tt.p, got, tt.want)
		}
	}
}

// TestAggregateZeroSampleCountSemantics 确认「没有样本」和「全部失败」的区别。
//
// 这两种情况在 Snapshot 上是不同的信号：
//
//	SampleCount=0            → 一个请求都没发出（目标列表为空）
//	SampleCount>0, Success=0 → 请求都失败了（服务不可达）
//
// 前者是「没数据」，后者是「明确的全挂」。finalVerdict 用 SampleCount
// 判 Inconclusive，用 ErrorRate 判 Failed —— 如果两者混淆，
// 「服务完全不可达」会被误判成「无法判定」。
func TestAggregateZeroSampleCountSemantics(t *testing.T) {
	empty := Aggregate(nil)
	if empty.SampleCount != 0 || empty.SuccessCount != 0 || empty.FailureCount != 0 {
		t.Errorf("空输入应全为 0，实际 %+v", empty)
	}
	if empty.ErrorRate != 0 {
		t.Errorf("空输入的 ErrorRate 应为 0（不是 100%%），实际 %v", empty.ErrorRate)
	}

	allFail := Aggregate([]Sample{
		{Duration: time.Second, Err: context.DeadlineExceeded},
	})
	if allFail.SampleCount != 1 {
		t.Errorf("SampleCount=%d, want 1", allFail.SampleCount)
	}
	if allFail.SuccessCount != 0 {
		t.Errorf("SuccessCount=%d, want 0", allFail.SuccessCount)
	}
	if !approx(allFail.ErrorRate, 1.0, 0.0001) {
		t.Errorf("全部失败时 ErrorRate 应为 1，实际 %v", allFail.ErrorRate)
	}
	// 全失败时分位数保持 0，而不是超时值
	if allFail.LatencyP90 != 0 || allFail.LatencyMean != 0 {
		t.Errorf("全失败时分位数/均值应为 0，实际 P90=%v mean=%v",
			allFail.LatencyP90, allFail.LatencyMean)
	}
}

// TestAggregateMeanSensitiveToOutlier 验证均值对长尾敏感而 P50 不敏感。
//
// 这正是「均值 + 分位数一起看」的价值：
//
//	只有 P50 → 看不出少数请求变慢
//	只有均值 → 会被单个离群值带偏，误判成「整体变慢」
func TestAggregateMeanSensitiveToOutlier(t *testing.T) {
	// 9 个 1ms + 1 个 1000ms
	var samples []Sample
	for i := 0; i < 9; i++ {
		samples = append(samples, Sample{Duration: time.Millisecond, StatusCode: 200})
	}
	samples = append(samples, Sample{Duration: 1000 * time.Millisecond, StatusCode: 200})

	got := Aggregate(samples)

	if !approx(got.LatencyP50, 1, 0.01) {
		t.Errorf("P50 应仍为 1ms（不受离群值影响），实际 %v", got.LatencyP50)
	}
	// 均值 = (9*1 + 1000)/10 = 100.9ms
	if !approx(got.LatencyMean, 100.9, 0.01) {
		t.Errorf("均值应被离群值拉高到 100.9ms，实际 %v", got.LatencyMean)
	}
	if got.LatencyMean <= got.LatencyP50 {
		t.Error("有长尾时均值必须大于 P50 —— 否则说明均值算错了")
	}
}

// TestSnapshotsAreComparable 验证基线快照与故障快照的字段口径一致。
//
// 这是整个阶段最重要的一条：如果基线用 A 口径、故障期用 B 口径，
// 「P99 从 1.7ms 涨到 402ms」这个结论根本站不住。
//
// 这里不比较数值大小（那是实验的结果），只比较「哪些字段被填了」。
func TestSnapshotsAreComparable(t *testing.T) {
	mk := func(d time.Duration) []Sample {
		return []Sample{
			{Duration: d, StatusCode: 200},
			{Duration: d, StatusCode: 200},
			{Duration: d, StatusCode: 200},
		}
	}

	baseline := Aggregate(mk(time.Millisecond))
	during := Aggregate(mk(200 * time.Millisecond))

	// 逐字段确认两边都被填了（非零值）
	type pair struct {
		name string
		b, d float64
	}
	pairs := []pair{
		{"P50", baseline.LatencyP50, during.LatencyP50},
		{"P90", baseline.LatencyP90, during.LatencyP90},
		{"P99", baseline.LatencyP99, during.LatencyP99},
		{"Max", baseline.LatencyMax, during.LatencyMax},
		{"Mean", baseline.LatencyMean, during.LatencyMean},
	}
	for _, p := range pairs {
		if p.b <= 0 || p.d <= 0 {
			t.Errorf("%s 两边都必须被填充：baseline=%v during=%v", p.name, p.b, p.d)
		}
	}
	if baseline.SampleCount != during.SampleCount {
		t.Errorf("同样 3 个样本，SampleCount 应一致：%d vs %d",
			baseline.SampleCount, during.SampleCount)
	}
}

var _ = resiliencev1alpha1.MetricsSnapshot{}
