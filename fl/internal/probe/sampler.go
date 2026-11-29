// Package probe 实现韧性假设的采样与判定。
//
// 设计原则：这个包【不依赖 Kubernetes】。
//
//	它只接收一个 URL，返回测量结果。所有 K8s 相关的操作
//	（找 Pod、拿 IP）都在 controller 层完成，把结果传进来。
//
// 为什么这样分层？
//
//	因为「测延迟」和「查 Pod IP」是两件完全不同的事。
//	分开之后，probe 包可以用 httptest 完整测试，
//	不需要集群、不需要 envtest，毫秒级跑完。
package probe

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"time"
)

// Sample 是一次 HTTP 探针的结果。
//
// 字段设计说明：
//   - Err 只表示【传输层】失败（连不上、超时、连接被重置）
//   - StatusCode 表示【应用层】结果（200 / 500 / 503）
//
// 为什么分开？因为两者的诊断含义完全不同：
//   - Err != nil       → 网络问题或服务不可达
//   - StatusCode == 500 → 网络通，但应用出错了
type Sample struct {
	// 本次请求的总耗时（含读取 body）。
	Duration time.Duration

	// HTTP 状态码。Err != nil 时为 0。
	StatusCode int

	// 传输层错误。nil 表示请求完整走完了（不管状态码是多少）。
	Err error

	// 这次请求是否复用了已建立的 TCP 连接。
	Reused bool
}

// Failed 判断这次采样是否算失败。
//
// 判定标准：
//   - 传输层出错 → 失败
//   - 状态码 >= 400 → 失败（4xx/5xx 都是问题）
//   - 3xx 不算失败：client 默认会跟随重定向，走到这里说明重定向次数超限或没有 Location，那是配置问题不是故障
func (s Sample) Failed() bool {
	if s.Err != nil {
		return true
	}
	return s.StatusCode >= 400
}

// Sampler 是可复用的 HTTP 探针。
//
// 避免每次采样都新建 http.Client 会导致无法复用连接，测出的延迟包含 TCP 握手，且大量 TIME_WAIT 会拖垮客户端。
type Sampler struct {
	client *http.Client
	url    string
}

// NewSampler 创建一个探针。
//
// timeout 是单次请求的总超时，必须显式指定。
//
// rawURL 可以为空，之后用 SetURL 切换。
func NewSampler(rawURL string, timeout time.Duration) *Sampler {
	tr := &http.Transport{
		// ★ Proxy 设为 nil 而不是 http.ProxyFromEnvironment。
		//
		// 原因：我们要访问的是集群内 Pod IP（如 10.42.0.108），
		// 如果宿主环境设置了 HTTP_PROXY，请求会被转发到代理，直接失败或测出完全错误的延迟。
		// 这是个很隐蔽的坑——本地测没问题，换台机器就挂。
		Proxy: nil,

		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,

		// 连接池配置。
		// MaxIdleConnsPerHost 默认只有 2，高于 2 的并发会频繁建连。
		// 采样是单线程的，设 10 已经很宽裕。
		MaxIdleConns:        10,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,

		// DisableKeepAlives 保持 false：
		// 我们要复用连接，这样测出的延迟才稳定（不含握手）。
		// 如果想测「含握手」的延迟，应显式改这个值，而不是改采样逻辑。
		DisableKeepAlives: false,
	}

	return &Sampler{
		client: &http.Client{
			Transport: tr,
			// Timeout 是总的超时，包括连接 + 重定向 + 读 body。
			// 它比 Transport 里各个细分超时更可靠，因为它兜住所有阶段。
			Timeout: timeout,
			// 不跟随重定向：韧性测试关心的是「这个端点的响应」，
			// 跟随重定向会把耗时算到别的服务头上。
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		url: rawURL,
	}
}

// SetURL 切换采样目标。
//
// 注意：这不是并发安全的。采样本身是单线程的（一次一个请求），
// 所以不需要加锁。如果将来要并发采样，需要改成构造新 Sampler
// 或者加 mutex —— 现在不加锁是刻意的，避免为此引入无谓开销。
func (s *Sampler) SetURL(rawURL string) {
	s.url = rawURL
}

// Sample 执行一次探测。
//
// 任何情况下都返回 Sample（不返回 nil），
// 因为一次失败也是一条有效数据——错误率就是要统计它。
func (s *Sampler) Sample(ctx context.Context) Sample {
	// 用 httptrace 判断这次是否复用了连接。
	//
	// 不用这个的话，你无法知道延迟数据里有没有混入握手时间，
	// 排查分布异常时会多绕很多弯路。
	var reused bool
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			reused = info.Reused
		},
	}

	req, err := http.NewRequestWithContext(
		httptrace.WithClientTrace(ctx, trace),
		http.MethodGet,
		s.url,
		nil,
	)
	if err != nil {
		return Sample{Err: fmt.Errorf("构造请求失败: %w", err)}
	}

	start := time.Now()
	resp, err := s.client.Do(req)
	if err != nil {
		// 连接失败/超时。Duration 仍需记录：
		// 超时样本的耗时 = 超时值，这对分析「有多少请求撞到上限」有用。
		return Sample{
			Duration: time.Since(start),
			Err:      err,
			Reused:   reused,
		}
	}
	defer resp.Body.Close()

	// ★ 必须把 body 读干净再 Close。
	//
	// 只调 Close 不读 body，Go 会认为连接状态不干净，
	// 直接把这条 TCP 连接丢弃，下次请求重新建连。
	// 结果是：你以为在复用，实际每次都握手。
	//
	// 用 io.Copy 到 io.Discard 而不是 io.ReadAll：
	// 前者不会把 body 攒进内存，大响应也不会 OOM。
	_, cerr := io.Copy(io.Discard, resp.Body)
	dur := time.Since(start)

	if cerr != nil {
		// body 读到一半断了（比如链路抖动导致连接重置）。
		// 这时状态码已经拿到了，但响应不完整，仍算失败。
		return Sample{
			Duration:   dur,
			StatusCode: resp.StatusCode,
			Err:        fmt.Errorf("读取响应体失败: %w", cerr),
			Reused:     reused,
		}
	}

	return Sample{
		Duration:   dur,
		StatusCode: resp.StatusCode,
		Reused:     reused,
	}
}

// Close 释放连接池里的空闲连接。
//
// 实验结束后必须调用，否则空闲连接会一直占着文件描述符，
// 长跑的场景（每分钟一个实验）累积起来会耗尽 ulimit。
func (s *Sampler) Close() {
	if tr, ok := s.client.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}

// Round 对 targets 轮流采样 n 次，返回这一轮的样本。
//
// 这是「按间隔打目标」这件事的唯一定义点。之前它散在 controller 里
// 写了两遍（stepBaseline 一个 20 次 + 50ms 的循环，sampleRound 一个
// 5 次的循环），两处的目标轮换规则、空集合处理、样本收集方式各写一次。
// 抽到这里之后：
//
//   - controller 只负责「找到哪些 URL」和「拿样本去做判定」
//   - 本函数负责「怎么打」—— 轮换、节奏、异常兜底
//
// 参数：
//
//	targets 非空；调用方必须自己处理「目标集合为空」的情况
//	        （那是业务状态，不是采样错误，见 sampleRound 的注释）
//	n       本轮采样次数
//	gap     两次样本之间的最小间隔。0 表示不等待（一轮内连续打）
//
// 为什么用 gap 而不是固定 sleep：stepBaseline 需要 50ms 的间隔让
// 样本在时间上分散（否则 20 个样本挤在几毫秒内，测的其实是同一个
// 瞬间）；而 stepObserve 的一轮 5 个样本应该尽快打完，把时间留给
// 下一轮的等待，否则单轮耗时会把采样周期撑长。
//
// 失败也是数据：连不上、超时都会作为 Sample 返回（Err 非空），
// 由 Aggregate 统计成 ErrorRate，而不是在这里中断。
func (s *Sampler) Round(ctx context.Context, targets []string, n int, gap time.Duration) []Sample {
	if len(targets) == 0 || n <= 0 {
		return nil
	}

	samples := make([]Sample, 0, n)
	for i := 0; i < n; i++ {
		// 轮换目标，避免所有样本都打在同一个副本上。
		// 多副本场景下只测一个 Pod，会把「个别副本劣化」
		// 误判成「整个服务劣化」。
		s.SetURL(targets[i%len(targets)])
		samples = append(samples, s.Sample(ctx))

		if gap <= 0 || i == n-1 {
			continue
		}
		select {
		case <-ctx.Done():
			// 被取消时把已有的样本交回去。
			// 丢掉它们等于把「已经花掉的测量」白白扔掉，
			// 而调用方通常正需要这批数据来判 Inconclusive。
			return samples
		case <-time.After(gap):
		}
	}
	return samples
}
