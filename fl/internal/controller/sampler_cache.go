package controller

import (
	"context"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"faultlab/fl/internal/probe"
)

// samplerCache 按 CR 维度缓存 HTTP 探针，保证连接在多次 Reconcile 之间复用。
//
// 【为什么必须缓存】——这是本项目数据可信度的关键，不是性能优化。
//
// 观测阶段的每一轮都是一次独立的 Reconcile 调用。如果不缓存，
// 每轮都 NewSampler + Close，意味着每轮的第一个样本要重新做
// TCP 三次握手。而 netem 延迟注入在【双向】都生效，握手要多花
// 两个 RTT：
//
//	注入 200ms 延迟时，新建连接的样本 ≈ 正常值 + 400ms
//
// 一轮采 5 个样本，其中 1 个被这样污染，P99 直接失真。
// 更糟的是基线阶段（单个 Reconcile 内跑完）复用了连接，
// 而观测阶段不复用 —— 两边口径不同，基线数据和故障期数据
// 【根本不可比】，实验结论从根上就是错的。
//
// 【为什么不放在 Reconciler 的普通字段里】
//
//	Reconcile 的并发模型是：同一个 key 同时只有一个 worker 处理，
//	但不同 key 会并行。所以每个 CR 各持一个 Sampler 是安全的，
//	但承载它们的 map 会被多个 worker 并发读写，必须加锁。
type samplerCache struct {
	mu    sync.Mutex
	items map[types.NamespacedName]*probe.Sampler
}

// samplerTimeout 是单次采样的总超时。
//
// 为什么是 3s：示例 02 里丢包 30% 的 P99 实测会到 2.2s（重传导致），
// 超时设得比这个大，才能把「慢但有响应」和「彻底没响应」区分开。
// 设成 1s 的话，正常的重传长尾会被误记成失败，errorRate 虚高。
const samplerTimeout = 3 * time.Second

// get 返回该 CR 专属的 Sampler，没有就创建。
//
// 注意返回的 *probe.Sampler 会给调用方直接 SetURL，
// 这依赖「同一个 key 不会并发 Reconcile」这个前提——
// 那是 controller-runtime workqueue 提供的保证，不是我们自己加的锁。
func (c *samplerCache) get(nn types.NamespacedName) *probe.Sampler {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.items == nil {
		c.items = make(map[types.NamespacedName]*probe.Sampler)
	}
	if s, ok := c.items[nn]; ok {
		return s
	}
	s := probe.NewSampler("", samplerTimeout)
	c.items[nn] = s
	return s
}

// release 关闭并移除该 CR 的 Sampler。
//
// 何时调用：进入终态、被删除、对象已不存在。
// 不调会怎样：空闲连接一直占着文件描述符。长跑场景
// （每分钟建一个 CR 做实验）累积起来会撞 ulimit，
// 表现为后续所有实验都「连不上」——这种故障极难定位，
// 因为它看起来像网络问题。
//
// 重复调用是安全的（close 空闲连接是幂等的）。
func (c *samplerCache) release(nn types.NamespacedName) {
	c.mu.Lock()
	s, ok := c.items[nn]
	delete(c.items, nn)
	c.mu.Unlock()

	// 在锁外 Close：CloseIdleConnections 会走 Transport 的锁，
	// 持着 cache 的锁做网络层操作是不必要的嵌套。
	if ok && s != nil {
		s.Close()
	}
}

// releaseAll 关闭全部 Sampler，供 manager 退出时清理。
//
// 由 cmd/manager/main.go 注册为一个 manager.Runnable 来调用。
// 不把这个方法挂在 Reconciler 上做成 Start(ctx)，是因为
// Reconciler 已经通过 SetupWithManager 注册成 Reconciler 了，
// 再让它同时实现 Runnable 会让「一个对象干两件事」，
// 读代码的人得先想清楚 builder 到底注册了哪个接口。
func (c *samplerCache) releaseAll() {
	c.mu.Lock()
	items := c.items
	c.items = nil
	c.mu.Unlock()

	for nn, s := range items {
		if s != nil {
			s.Close()
		}
		pkgLog.V(1).Info("已释放 Sampler", "resource", nn.String())
	}
}

// SamplerCleanupRunnable 返回一个 manager.Runnable，在进程退出时清理全部连接。
//
// 为什么需要显式清理：进程正常退出时 OS 会回收所有 fd，看起来「不用管」。
// 但有两类场景值得做：
//
//  1. manager 优雅停止（滚动更新、重启）时，留着的空闲连接
//     会让 API Server 侧短暂认为会话还活着，占用连接数配额；
//
//  2. 更重要的是【可观测性】：有了这行日志，配合 release 的
//     各个调用点，能直接从日志核对「get 次数 == release 次数」。
//     排查 fd 耗尽问题时这是最省力的手段 —— 否则你只能靠
//     lsof 数连接，还得在复现窗口里抓。
func (c *samplerCache) SamplerCleanupRunnable() func(context.Context) error {
	return func(ctx context.Context) error {
		<-ctx.Done()
		c.releaseAll()
		return nil
	}
}

// pkgLog 用于不需要 ctx 的日志点（如 releaseAll）。
var pkgLog = log.Log.WithName("sampler-cache")
