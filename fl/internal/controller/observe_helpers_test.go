package controller

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 本文件守 observe_helpers.go：连击确认窗口 + 三路决策。
//
// 这一组全是纯函数，不需要 fake client。之所以坚持让它们保持纯函数，
// 就是为了这些用例能跑得又稳又快 —— 「偶发抖动 vs 持续违反」这种判据
// 必须能被大量边界用例反复压。
//
// 采样本身（碰集群、发 HTTP）在 observe.go，由 envtest_observe_test.go 覆盖。

// TestParseSpecTimings 验证 duration / sampleInterval 的解析与默认值。
//
// 这里最关键的用例是【sampleInterval 缺失时必须有默认值】。
// CRD 里写了 +kubebuilder:default="2s"，但那只在 API Server
// 写入时生效；envtest、fake client、手工构造的对象都不会经过
// 那一步，拿到的是空字符串。如果代码不兜底，interval 就是 0，
// 于是连击窗口 = max(0, 6s) = 6s 还算正常，但 nextTick 会
// 变成「立刻再来」，采样频率失控。
func TestParseSpecTimings(t *testing.T) {
	tests := []struct {
		name         string
		duration     string
		sampleIntvl  string
		wantDuration time.Duration
		wantInterval time.Duration
		wantErr      bool
	}{
		{
			name:         "标准配置",
			duration:     "1m",
			sampleIntvl:  "2s",
			wantDuration: time.Minute,
			wantInterval: 2 * time.Second,
		},
		{
			name:         "sampleInterval 缺失时用默认 2s",
			duration:     "30s",
			sampleIntvl:  "",
			wantDuration: 30 * time.Second,
			wantInterval: defaultSampleInterval,
		},
		{
			name:         "毫秒级间隔（压测用）",
			duration:     "10s",
			sampleIntvl:  "500ms",
			wantDuration: 10 * time.Second,
			wantInterval: 500 * time.Millisecond,
		},
		{
			name:     "duration 为空应报错",
			duration: "",
			wantErr:  true,
		},
		{
			name:     "duration 格式非法应报错",
			duration: "abc",
			wantErr:  true,
		},
		{
			name:     "duration 为 0 应报错（否则实验瞬间结束）",
			duration: "0s",
			wantErr:  true,
		},
		{
			name:        "sampleInterval 格式非法应报错",
			duration:    "1m",
			sampleIntvl: "两秒",
			wantErr:     true,
		},
		{
			name:        "sampleInterval 为 0 应报错（否则采样失控）",
			duration:    "1m",
			sampleIntvl: "0s",
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := resiliencev1alpha1.ResilienceTestSpec{
				Duration:       tt.duration,
				SampleInterval: tt.sampleIntvl,
			}
			dur, interval, err := parseSpecTimings(spec)

			if tt.wantErr {
				if err == nil {
					t.Fatalf("应报错，实际得到 duration=%v interval=%v", dur, interval)
				}
				return
			}
			if err != nil {
				t.Fatalf("不应报错: %v", err)
			}
			if dur != tt.wantDuration {
				t.Errorf("duration = %v, want %v", dur, tt.wantDuration)
			}
			if interval != tt.wantInterval {
				t.Errorf("interval = %v, want %v", interval, tt.wantInterval)
			}
		})
	}
}

// TestBreachWindow 钉死「连击确认窗口」的口径。
//
// 这个函数决定了「偶发抖动」会不会被误判成「持续违反」。
// 窗口太短 → 一个毛刺就中止，误报；窗口太长 → 真要中止时拖延太久，
// 故障多注入好几秒，可能把服务真的打挂。
func TestBreachWindow(t *testing.T) {
	tests := []struct {
		name     string
		interval time.Duration
		want     time.Duration
	}{
		// 2s * 3 = 6s，正好等于下限
		{name: "2s 间隔 → 6s", interval: 2 * time.Second, want: 6 * time.Second},
		// 500ms * 3 = 1.5s，低于下限，被抬到 6s
		// 理由：3 个采样周期太短，抖动很容易正好连成 3 次
		{name: "500ms 间隔 → 抬到下限 6s", interval: 500 * time.Millisecond, want: 6 * time.Second},
		// 10s * 3 = 30s，超过下限，用 30s
		// 理由：interval 大意味着单样本代表更长时间，窗口要跟着放大
		{name: "10s 间隔 → 30s", interval: 10 * time.Second, want: 30 * time.Second},
		{name: "1s 间隔 → 抬到下限 6s", interval: time.Second, want: 6 * time.Second},
		{name: "5s 间隔 → 15s", interval: 5 * time.Second, want: 15 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := breachWindow(tt.interval); got != tt.want {
				t.Errorf("breachWindow(%v) = %v, want %v", tt.interval, got, tt.want)
			}
		})
	}
}

// TestNextTick 验证「下一次观测该等多久」。
//
// 核心是必须扣掉本轮已花的时间。不减 spent 的话，
// 注入 200ms 延迟时单轮采样就要 2s，实际间隔会变成 4s，
// duration 内能跑的轮数只有设计意图的一半 —— 采样密度不够，
// 长尾分位数（P99）会严重失真。
func TestNextTick(t *testing.T) {
	tests := []struct {
		name     string
		spent    time.Duration
		interval time.Duration
		want     time.Duration
	}{
		{
			name:     "采样瞬间完成，几乎等满一整轮",
			spent:    0,
			interval: 2 * time.Second,
			want:     2 * time.Second,
		},
		{
			name:     "采样花了 800ms，剩下 1.2s",
			spent:    800 * time.Millisecond,
			interval: 2 * time.Second,
			want:     1200 * time.Millisecond,
		},
		{
			name:     "采样正好用完 interval，等到下限",
			spent:    2 * time.Second,
			interval: 2 * time.Second,
			want:     minTick,
		},
		{
			name:     "采样超过 interval（延迟注入的典型情况），等到下限",
			spent:    5 * time.Second,
			interval: 2 * time.Second,
			want:     minTick,
		},
		{
			name:     "采样远超间隔时不能返回负数",
			spent:    100 * time.Second,
			interval: time.Second,
			want:     minTick,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nextTick(tt.spent, tt.interval); got != tt.want {
				t.Errorf("nextTick(%v, %v) = %v, want %v",
					tt.spent, tt.interval, got, tt.want)
			}
		})
	}
}

// TestBreachExpired 验证连击超时判定。
//
// 这里要特别覆盖 nil 的情况：StartedAt / BreachSince 都是
// 指针字段，从 JSON 反序列化后可能是 nil。如果实现里漏判 nil，
// 就是空指针 panic —— 而这个 panic 发生在 controller 里，
// 表现是「实验卡住 + 日志里一堆 runtime error」，很难定位。
func TestBreachExpired(t *testing.T) {
	base := metav1.NewTime(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	window := 6 * time.Second

	tests := []struct {
		name  string
		since *metav1.Time
		now   metav1.Time
		want  bool
	}{
		{
			name:  "从未违反过（nil）不算超时",
			since: nil,
			now:   metav1.NewTime(base.Add(time.Hour)),
			want:  false,
		},
		{
			name:  "刚违反 1s，窗口未到",
			since: &base,
			now:   metav1.NewTime(base.Add(time.Second)),
			want:  false,
		},
		{
			name:  "违反 5.9s，仍差一点",
			since: &base,
			now:   metav1.NewTime(base.Add(5900 * time.Millisecond)),
			want:  false,
		},
		{
			name:  "正好到窗口边界（>= 即算超时）",
			since: &base,
			now:   metav1.NewTime(base.Add(6 * time.Second)),
			want:  true,
		},
		{
			name:  "远超窗口",
			since: &base,
			now:   metav1.NewTime(base.Add(time.Minute)),
			want:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := breachExpired(tt.since, tt.now, window); got != tt.want {
				t.Errorf("breachExpired() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestDurationElapsed 验证到期判定。
func TestDurationElapsed(t *testing.T) {
	start := metav1.NewTime(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	duration := time.Minute

	tests := []struct {
		name      string
		startedAt *metav1.Time
		now       metav1.Time
		want      bool
	}{
		{
			name:      "StartedAt 为 nil 时不算到期（防止误判提前恢复）",
			startedAt: nil,
			now:       metav1.NewTime(start.Add(time.Hour)),
			want:      false,
		},
		{
			name:      "刚过 30s，未到期",
			startedAt: &start,
			now:       metav1.NewTime(start.Add(30 * time.Second)),
			want:      false,
		},
		{
			name:      "正好 1m，到期",
			startedAt: &start,
			now:       metav1.NewTime(start.Add(time.Minute)),
			want:      true,
		},
		{
			name:      "超过 1m，到期",
			startedAt: &start,
			now:       metav1.NewTime(start.Add(2 * time.Minute)),
			want:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := durationElapsed(tt.startedAt, tt.now, duration); got != tt.want {
				t.Errorf("durationElapsed() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestBreachLifecycle 验证连击状态机的完整生命周期。
//
// 这个用例是「偶发抖动 vs 持续违反」这个核心设计的回归测试。
// 它模拟一串采样结果，断言最终是否中止，以及 BreachSince 的走向。
//
// 场景 1（单次抖动）：违反一次，然后恢复 → 不中止，BreachSince 被清零。
// 场景 2（持续违反）：连续违反跨过窗口 → 中止。
// 场景 3（间隔性抖动）：违反→恢复→违反，两段都短 → 不中止。
//
//	这正是「清零」要解决的：如果不清零，
//	累计两次违反就会误判成持续违反。
func TestBreachLifecycle(t *testing.T) {
	window := 6 * time.Second
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	type step struct {
		at     time.Duration // 相对 t0
		passed bool          // 本轮假设是否全部成立
	}

	tests := []struct {
		name           string
		steps          []step
		wantAbort      bool
		wantBreachLeft bool // 结束时 BreachSince 是否仍非 nil
	}{
		{
			name: "场景1：单次抖动不中止",
			steps: []step{
				{at: 0, passed: true},
				{at: 2 * time.Second, passed: false}, // 抖动
				{at: 4 * time.Second, passed: true},  // 恢复
				{at: 6 * time.Second, passed: true},
			},
			wantAbort:      false,
			wantBreachLeft: false,
		},
		{
			name: "场景2：持续违反超窗，中止",
			steps: []step{
				{at: 0, passed: false}, // 记录起点
				{at: 2 * time.Second, passed: false},
				{at: 4 * time.Second, passed: false},
				{at: 6 * time.Second, passed: false}, // 到窗口，中止
			},
			wantAbort:      true,
			wantBreachLeft: false, // advanceToRecovering 会清空
		},
		{
			name: "场景3：间隔性抖动，两段都短，不中止",
			steps: []step{
				{at: 0, passed: false},               // 第一段违反开始
				{at: 2 * time.Second, passed: true},  // 恢复 → 清零
				{at: 4 * time.Second, passed: false}, // 第二段违反开始（重新计时）
				{at: 6 * time.Second, passed: true},  // 又恢复 → 清零
			},
			wantAbort:      false,
			wantBreachLeft: false,
		},
		{
			name: "场景4：窗口内恢复一次，重新计时后仍持续违反则中止",
			steps: []step{
				{at: 0, passed: false},
				{at: 2 * time.Second, passed: true},  // 清零
				{at: 4 * time.Second, passed: false}, // 重新计时
				{at: 6 * time.Second, passed: false},
				{at: 8 * time.Second, passed: false},
				{at: 10 * time.Second, passed: false}, // 距 4s 已 6s → 中止
			},
			wantAbort:      true,
			wantBreachLeft: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt := &resiliencev1alpha1.ResilienceTest{}
			aborted := false

			for _, s := range tt.steps {
				now := metav1.NewTime(t0.Add(s.at))

				if !s.passed {
					if rt.Status.BreachSince == nil {
						// 首次违反：只记起点，不中止
						markBreach(rt, now)
						continue
					}
					if breachExpired(rt.Status.BreachSince, now, window) {
						aborted = true
						rt.Status.BreachSince = nil // 模拟 advanceToRecovering
						break
					}
					continue
				}

				// 本轮通过 → 清零
				clearBreach(rt)
			}

			if aborted != tt.wantAbort {
				t.Errorf("abort = %v, want %v", aborted, tt.wantAbort)
			}
			hasBreach := rt.Status.BreachSince != nil
			if hasBreach != tt.wantBreachLeft {
				t.Errorf("BreachSince 非 nil = %v, want %v", hasBreach, tt.wantBreachLeft)
			}
		})
	}
}

// TestDecideObservePriority 钉死「中止优先于到期」。
//
// 最后几秒持续违反时，两种条件同时成立。如果实现先判到期，
// 一个正在挂掉的服务会被静默判成「正常结束」——结论完全相反。
func TestDecideObservePriority(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	interval := 2 * time.Second
	duration := 10 * time.Second
	window := breachWindow(interval) // 6s

	tests := []struct {
		name    string
		rt      *resiliencev1alpha1.ResilienceTest
		allPass bool
		offset  time.Duration
		want    observeAction
	}{
		{
			name:    "全部通过且未到期 → 继续",
			rt:      &resiliencev1alpha1.ResilienceTest{},
			allPass: true,
			offset:  2 * time.Second,
			want:    observeContinue,
		},
		{
			name:    "全部通过且到期 → 到期收尾",
			rt:      &resiliencev1alpha1.ResilienceTest{},
			allPass: true,
			offset:  duration,
			want:    observeExpired,
		},
		{
			name:    "首次违反 → 只记起点，继续",
			rt:      &resiliencev1alpha1.ResilienceTest{},
			allPass: false,
			offset:  2 * time.Second,
			want:    observeContinue,
		},
		{
			name: "违反但未超窗 → 继续",
			rt: &resiliencev1alpha1.ResilienceTest{
				Status: resiliencev1alpha1.ResilienceTestStatus{
					BreachSince: ptrTime(start),
				},
			},
			allPass: false,
			offset:  3 * time.Second,
			want:    observeContinue,
		},
		{
			name: "违反超窗 → 中止",
			rt: &resiliencev1alpha1.ResilienceTest{
				Status: resiliencev1alpha1.ResilienceTestStatus{
					BreachSince: ptrTime(start),
				},
			},
			allPass: false,
			offset:  window,
			want:    observeAbort,
		},
		{
			name: "违反超窗【且】已到期 → 仍必须中止（结论优先）",
			rt: &resiliencev1alpha1.ResilienceTest{
				Status: resiliencev1alpha1.ResilienceTestStatus{
					BreachSince: ptrTime(start),
				},
			},
			allPass: false,
			offset:  duration,
			want:    observeAbort,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.rt.Status.StartedAt = ptrTime(start)
			now := metav1.NewTime(start.Add(tt.offset))
			if got := decideObserve(tt.rt, tt.allPass, now, interval, duration); got != tt.want {
				t.Errorf("decideObserve() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestDecideObserveResetsBreachOnPass 验证通过时清零连击起点。
func TestDecideObserveResetsBreachOnPass(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	rt := &resiliencev1alpha1.ResilienceTest{
		Status: resiliencev1alpha1.ResilienceTestStatus{
			StartedAt:   ptrTime(start),
			BreachSince: ptrTime(start),
		},
	}
	now := metav1.NewTime(start.Add(2 * time.Second))
	if got := decideObserve(rt, true, now, 2*time.Second, time.Minute); got != observeContinue {
		t.Fatalf("decideObserve = %v, want continue", got)
	}
	if rt.Status.BreachSince != nil {
		t.Error("假设恢复后必须清零 BreachSince —— 否则这是「累计违反」而不是「持续违反」")
	}
}
