package controller

import (
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/types"
)

// TestSamplerCacheReturnsSameInstance 验证同一个 CR 拿到同一个 Sampler。
//
// 这是数据可信度的前提：如果同一 CR 的两轮观测拿到不同 Sampler，
// 每轮都要重新 TCP 握手，注入 200ms 延迟时首个样本会多出
// 约 400ms（双向各一个 RTT）。一轮才 5 个样本，1 个被污染，
// P99 就失真了；而且基线是在单个 Reconcile 内跑完的（复用连接），
// 两边口径不同 → 基线数据和故障期数据不可比。
func TestSamplerCacheReturnsSameInstance(t *testing.T) {
	var c samplerCache
	nn := types.NamespacedName{Namespace: "faultlab", Name: "rt-a"}

	s1 := c.get(nn)
	s2 := c.get(nn)

	if s1 == nil {
		t.Fatal("get 不应返回 nil")
	}
	if s1 != s2 {
		t.Error("同一 CR 应复用同一个 Sampler，实际拿到两个不同实例")
	}
}

// TestSamplerCacheIsolatesResources 验证不同 CR 得到不同 Sampler。
//
// 不能共用：采样目标 URL 是 Sampler 的字段（SetURL），
// 两个 CR 指向不同的 selector / namespace，共用一个 Sampler
// 会互相覆盖 URL，导致 A 实验把请求打到 B 的目标上。
func TestSamplerCacheIsolatesResources(t *testing.T) {
	var c samplerCache
	a := types.NamespacedName{Namespace: "faultlab", Name: "rt-a"}
	b := types.NamespacedName{Namespace: "faultlab", Name: "rt-b"}

	sa := c.get(a)
	sb := c.get(b)

	if sa == sb {
		t.Error("不同 CR 不应共用一个 Sampler（会互相覆盖采样目标 URL）")
	}
}

// TestSamplerCacheRelease 验证释放后重新 get 会建新的。
//
// 为什么这个行为重要：进入终态后连接池被释放，
// 如果之后对象又被重新调和（比如用户改了 spec 触发重跑），
// 必须能拿到一个可用的新 Sampler，而不是一个已关闭的。
// 否则重跑会立刻失败，而错误信息是「连接被关闭」，
// 完全看不出是 Sampler 生命周期管理的问题。
func TestSamplerCacheRelease(t *testing.T) {
	var c samplerCache
	nn := types.NamespacedName{Namespace: "faultlab", Name: "rt-a"}

	s1 := c.get(nn)
	c.release(nn)
	s2 := c.get(nn)

	if s1 == s2 {
		t.Error("释放后重新 get 应得到新实例")
	}
	if s2 == nil {
		t.Fatal("释放后 get 仍应返回可用的 Sampler")
	}
}

// TestSamplerCacheReleaseMissing 验证释放不存在的 key 不 panic。
//
// 正常路径里这会发生：对象在实验进行中被删掉，
// Reconcile 早期就 IsNotFound，会调用 release，
// 但那个 CR 可能从没被 get 过（比如创建后立刻删除）。
func TestSamplerCacheReleaseMissing(t *testing.T) {
	var c samplerCache
	nn := types.NamespacedName{Namespace: "faultlab", Name: "never-existed"}

	// 不 panic 即为通过
	c.release(nn)
	c.release(nn) // 重复释放也应安全
}

// TestSamplerCacheReleaseAll 验证批量清理。
func TestSamplerCacheReleaseAll(t *testing.T) {
	var c samplerCache
	for _, name := range []string{"a", "b", "c"} {
		c.get(types.NamespacedName{Namespace: "faultlab", Name: name})
	}

	c.releaseAll()

	if len(c.items) != 0 {
		t.Errorf("releaseAll 后 items 应为空，实际 %d 项", len(c.items))
	}
	// 清理后仍可继续使用（懒初始化）
	if s := c.get(types.NamespacedName{Namespace: "faultlab", Name: "d"}); s == nil {
		t.Error("releaseAll 后应仍能创建新 Sampler")
	}
}

// TestSamplerCacheConcurrent 验证并发 get/release 不出数据竞争。
//
// 这个用例配合 `go test -race` 使用才有意义。
//
// 为什么会有并发：Reconcile 对同一个 key 是串行的（workqueue 保证），
// 但不同 key 会并行，而它们共享这一个 map。
// 如果忘了加锁，表现是偶发的 map 并发写 panic ——
// 这种 panic 在生产里出现频率低、难复现，但一旦发生整个
// controller 进程就挂了，所有实验中断。
func TestSamplerCacheConcurrent(t *testing.T) {
	var c samplerCache
	var wg sync.WaitGroup

	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			nn := types.NamespacedName{
				Namespace: "faultlab",
				Name:      string(rune('a' + i%5)), // 故意制造 key 冲突
			}
			for j := 0; j < 50; j++ {
				s := c.get(nn)
				if s == nil {
					t.Error("get 返回 nil")
					return
				}
				if j%10 == 0 {
					c.release(nn)
				}
			}
		}(i)
	}

	wg.Wait()
	c.releaseAll()
}
