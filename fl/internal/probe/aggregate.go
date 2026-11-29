package probe

import (
	"math"
	"sort"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// Aggregate 把一组采样聚合成一个快照。
//
// 这是 W3 那个 stats.sh 里 awk 算法的 Go 版本。但两者有【两处刻意的
// 差异】，都写在下面，因为它们决定了「新数据和 W3 历史数据能不能直接比」。
//
// 聚合规则（与 stats.sh 一致的部分）：
//   - 分位数只统计【成功且非超时】的样本
//     否则 3 秒超时的样本会把 P99 拉到 3000ms，掩盖真实的延迟分布
//   - 错误率 = 失败数 / 总数（包含超时和连接失败）
//   - 失败再拆成「传输层失败」和「HTTP 失败」两类
//
// 差异一：分位数用最近秩法（nearest-rank），stats.sh 用的是 int(N*p)。
//
//	stats.sh 的 awk:  idx = int(n * p)，取 arr[idx]（1-based）
//	本实现:           rank = ceil(n * p)，取 sorted[rank-1]
//
//	n=506 时 P90：stats.sh 取第 floor(455.4)=455 个，本实现取第 456 个。
//	baseline.csv 上实测 1.10ms vs 1.11ms —— 差一档。
//
//	谁对？最近秩法的定义是「第 ceil(p*N) 个样本」，本实现正确；
//	stats.sh 在 p*N 非整数时会少取一档。这是 W3 脚本的一个小缺陷，
//	不影响当时「200ms 延迟 → P50 ≈ 400ms」这类数量级结论，
//	但不能声称「两边完全一致」。回归测试：TestPercentileMatchesNearestRank。
//
// 差异二：多了 P90 / 均值 / 成功失败拆分。
//
//	stats.sh 一直输出这些列，Go 侧最初只存了 P50/P99/Max，
//	导致「同一份 CSV 用脚本和用 controller 分析，结论对不上」。
//	现在补齐，字段含义与 stats.sh 的列一一对应。
func Aggregate(samples []Sample) *resiliencev1alpha1.MetricsSnapshot {
	now := metav1.Now()
	snap := &resiliencev1alpha1.MetricsSnapshot{
		SampleCount: len(samples),
		At:          &now,
	}

	if len(samples) == 0 {
		// 空输入：返回零值快照而不是 nil，
		// 让调用方能安全地读字段，不用到处判空。
		return snap
	}

	// 分离成功与失败样本，同时把失败按类型拆开。
	var (
		okDurations []time.Duration
		transport   int
		httpFail    int
	)
	for _, s := range samples {
		if s.Failed() {
			// Err != nil 优先判为传输层失败：
			// 一个既有 Err 又有 500 的样本，根因更可能是连接断了
			// 而不是应用返回了错误码。
			if s.Err != nil {
				transport++
			} else {
				httpFail++
			}
			continue
		}
		okDurations = append(okDurations, s.Duration)
	}

	snap.SuccessCount = len(okDurations)
	snap.FailureCount = transport + httpFail
	snap.TransportFailures = transport
	snap.HTTPFailures = httpFail
	snap.ErrorRate = float64(snap.FailureCount) / float64(len(samples))

	if len(okDurations) == 0 {
		// 全部失败：分位数无意义，保持 0。
		//
		// 这里不设成 -1 或 9999 之类的哨兵值，因为会让 CEL 表达式
		// （如 latencyP99 < 600）产生误判。保持 0 并依赖
		// errorRate 来判定失败更清晰。
		return snap
	}

	sort.Slice(okDurations, func(i, j int) bool {
		return okDurations[i] < okDurations[j]
	})

	var sum time.Duration
	for _, d := range okDurations {
		sum += d
	}

	snap.LatencyP50 = msOf(percentile(okDurations, 0.50))
	snap.LatencyP90 = msOf(percentile(okDurations, 0.90))
	snap.LatencyP99 = msOf(percentile(okDurations, 0.99))
	snap.LatencyMax = msOf(okDurations[len(okDurations)-1])
	// 均值用整数 Duration 累加再除，避免浮点累加误差；
	// 只在最后一步转毫秒。
	snap.LatencyMean = msOf(time.Duration(int64(sum) / int64(len(okDurations))))

	return snap
}

// percentile 计算分位数，采用最近秩法（nearest-rank）。
//
// 定义：rank = ceil(p * N)，返回排序后第 rank 个元素（1-based）。
//
// 为什么不用线性插值：插值会造出实际不存在的延迟值。
// 在样本量只有几十个时，它会让 P99 看起来比真实情况平滑，
// 掩盖「最慢的那几个请求到底有多慢」——而这正是韧性测试要看的。
//
// ⚠️ 这里曾经写成 idx := int(N*p)，那是【错的】：
//
//	N=100, p=0.50 → int(50) = 50 → sorted[50] = 51ms（应为 50ms）
//	N=100, p=0.99 → int(99) = 99 → sorted[99] = 100ms（应为 99ms）
//
// 全部偏大一档。因为 int() 是截断，而 p*N 恰好是整数时，
// 「第 50 个」和「下标 50（即第 51 个）」差了一个。
// 用 ceil 才是最近秩的定义。
//
// 注意：W3 的 stats.sh 保留的正是那个 int(N*p) 的老口径，
// 见 Aggregate 注释里的「差异一」。本函数不从脚本对齐，
// 因为这里有一个明确正确的定义，没有兼容历史数据的必要。
func percentile(sorted []time.Duration, p float64) time.Duration {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[n-1]
	}

	idx := int(math.Ceil(p*float64(n))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return sorted[idx]
}

// msOf 把 Duration 转成毫秒浮点数。
//
// 用浮点而不是整数：P99 = 402.85ms 里的 0.85 有意义
// （它区分了 402 和 403），取整会损失精度，
// 而且与 W3 用 curl 采的浮点数据口径不一致。
func msOf(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}
