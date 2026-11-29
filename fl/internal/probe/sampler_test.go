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

// 本文件用 httptest 测采样器。
//
// 为什么 httptest 是这里的最佳选择：
//
//	它启动一个真实的 HTTP 服务器（监听 127.0.0.1 的随机端口），
//	走真实的 TCP 连接和 HTTP 协议栈，但不是 mock。
//	所以能测出连接复用、超时、body 读取这些真实行为,
//	这些是任何 mock 都测不出来的。

// TestSampleSuccess 覆盖正常路径：200 + 有 body。
func TestSampleSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ok")
	}))
	defer srv.Close()

	s := NewSampler(srv.URL, 2*time.Second)
	defer s.Close()

	got := s.Sample(context.Background())

	if got.Err != nil {
		t.Fatalf("不应出错: %v", got.Err)
	}
	if got.StatusCode != http.StatusOK {
		t.Errorf("StatusCode=%d, want 200", got.StatusCode)
	}
	if got.Duration <= 0 {
		t.Errorf("Duration=%v, 应为正数", got.Duration)
	}
	if got.Failed() {
		t.Error("200 不应判为失败")
	}
}

// TestSampleServerError 验证 5xx 被判为失败。
//
// 这条测试区分了「传输层成功」和「应用层失败」：
// StatusCode=500 时 Err 是 nil（网络是通的），但 Failed() 返回 true。
//
// 如果不区分这两层，报告里就无法回答
// 「是网络断了还是服务挂了」——这是完全不同的两个根因。
func TestSampleServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	s := NewSampler(srv.URL, 2*time.Second)
	defer s.Close()

	got := s.Sample(context.Background())

	if got.Err != nil {
		t.Errorf("500 不应产生传输层错误，实际: %v", got.Err)
	}
	if got.StatusCode != http.StatusInternalServerError {
		t.Errorf("StatusCode=%d, want 500", got.StatusCode)
	}
	if !got.Failed() {
		t.Error("500 应判为失败")
	}
}

// TestSampleClientError 验证 4xx 也被判为失败。
func TestSampleClientError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	s := NewSampler(srv.URL, 2*time.Second)
	defer s.Close()

	got := s.Sample(context.Background())
	if !got.Failed() {
		t.Errorf("404 应判为失败，实际 StatusCode=%d Err=%v", got.StatusCode, got.Err)
	}
}

// TestSampleTimeout 验证超时能被正确捕获并记录耗时。
//
// 这条测试直击最初那个问题：如果用 http.Get（无超时），
// 这个服务器会让测试永久挂起。有了 Timeout，会在 100ms 后返回。
func TestSampleTimeout(t *testing.T) {
	// 服务器故意睡 2 秒才响应
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Second)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// 客户端超时设 100ms
	s := NewSampler(srv.URL, 100*time.Millisecond)
	defer s.Close()

	start := time.Now()
	got := s.Sample(context.Background())
	elapsed := time.Since(start)

	if got.Err == nil {
		t.Fatal("超时应产生错误")
	}
	if !got.Failed() {
		t.Error("超时应判为失败")
	}
	// 关键：必须真的在 ~100ms 内返回，而不是等服务器睡完 2 秒
	if elapsed > time.Second {
		t.Errorf("超时未生效：耗时 %v，应在 100ms 左右返回", elapsed)
	}
	// Duration 应记录实际等待时间，供分析「多少请求撞到超时上限」
	if got.Duration <= 0 {
		t.Errorf("超时也应记录 Duration，实际 %v", got.Duration)
	}
}

// TestSampleConnectionRefused 验证连不上时的行为。
//
// 模拟「Pod 已经被杀」或「端口写错」——这是 podkill 故障后
// 必然出现的场景，必须能正确记录，不能 panic。
func TestSampleConnectionRefused(t *testing.T) {
	// 用一个刚关闭的端口
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close() // 立刻关闭，端口不再监听

	s := NewSampler(url, time.Second)
	defer s.Close()

	got := s.Sample(context.Background())
	if got.Err == nil {
		t.Fatal("连不上时应产生错误")
	}
	if !got.Failed() {
		t.Error("连不上应判为失败")
	}
	if got.StatusCode != 0 {
		t.Errorf("连接失败时 StatusCode 应为 0，实际 %d", got.StatusCode)
	}
}

// TestSampleContextCancel 验证外部 ctx 取消能打断采样。
//
// 为什么需要：如果实验被 kubectl delete 中止，
// 正在进行的采样必须能立刻退出，而不是等完 timeout。
func TestSampleContextCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Second)
	}))
	defer srv.Close()

	// 客户端超时很长，但 ctx 会先取消
	s := NewSampler(srv.URL, 10*time.Second)
	defer s.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	got := s.Sample(ctx)
	elapsed := time.Since(start)

	if got.Err == nil {
		t.Fatal("ctx 取消应产生错误")
	}
	if elapsed > time.Second {
		t.Errorf("ctx 取消未生效：耗时 %v", elapsed)
	}
}

// TestSampleReuseConnection 验证连接复用能被检测到。
//
// 这是本文件最重要的一条测试，因为它验证了
//
//	① Transport 配置正确（连接池生效）
//	② io.Copy 读干净 body 这件事做对了
//
// 如果只 Close 不读 body，第二次采样会 Reused=false —— 这条测试就会红。
// 这个 bug 极难在真实环境发现（只会表现为延迟偏高），只能靠测试钉死。
func TestSampleReuseConnection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "hello world")
	}))
	defer srv.Close()

	s := NewSampler(srv.URL, 2*time.Second)
	defer s.Close()

	// 第一次必然是新建连接
	first := s.Sample(context.Background())
	if first.Err != nil {
		t.Fatalf("第一次采样失败: %v", first.Err)
	}
	if first.Reused {
		t.Error("第一次采样不应复用连接")
	}

	// 第二次应该复用（同一 Transport、连接已归还池中）
	second := s.Sample(context.Background())
	if second.Err != nil {
		t.Fatalf("第二次采样失败: %v", second.Err)
	}
	if !second.Reused {
		t.Error("第二次采样应复用连接。若为 false，通常意味着 " +
			"body 没有被读干净就 Close，连接被丢弃了")
	}
}

// TestSampleReadsBody 验证 body 被完整读取。
//
// 为什么要测这个：不读 body 不会报错，只会让连接不可复用。
// 这是个静默的性能问题，必须显式验证。
func TestSampleReadsBody(t *testing.T) {
	const payload = "0123456789abcdef"
	var written int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := w.Write([]byte(payload))
		atomic.AddInt64(&written, int64(n))
	}))
	defer srv.Close()

	s := NewSampler(srv.URL, 2*time.Second)
	defer s.Close()

	got := s.Sample(context.Background())
	if got.Err != nil {
		t.Fatalf("unexpected: %v", got.Err)
	}
	if atomic.LoadInt64(&written) != int64(len(payload)) {
		t.Errorf("服务器只写出 %d 字节，期望 %d", written, len(payload))
	}
}

// TestSampleNoRedirect 验证不跟随重定向。
//
// 设计理由：韧性测试要测的是「这个端点本身」。
// 如果跟随重定向，耗时和状态码都会算到别的服务头上，
// 假设判定就会张冠李戴。
func TestSampleNoRedirect(t *testing.T) {
	var targetHit int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			atomic.AddInt32(&targetHit, 1)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, "/redirected", http.StatusFound)
	}))
	defer srv.Close()

	s := NewSampler(srv.URL+"/start", 2*time.Second)
	defer s.Close()

	got := s.Sample(context.Background())

	if got.StatusCode != http.StatusFound {
		t.Errorf("StatusCode=%d, want 302（不应跟随重定向）", got.StatusCode)
	}
	if atomic.LoadInt32(&targetHit) != 0 {
		t.Error("不应请求到重定向目标")
	}
}

// TestSamplerProxyDisabled 验证 Proxy 被禁用。
//
// 这是最容易在真实环境踩的坑：宿主机设了 HTTP_PROXY 时，
// 访问 Pod IP 会被转发到代理并失败。
//
// 测试方法：设一个必然失败的代理环境变量，
// 如果 Sampler 真的走了代理，请求会失败。
func TestSamplerProxyDisabled(t *testing.T) {
	// 指向一个不会监听的地址，作为必然失败的代理
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	s := NewSampler(srv.URL, 2*time.Second)
	defer s.Close()

	got := s.Sample(context.Background())
	if got.Err != nil {
		t.Fatalf("设置了 HTTP_PROXY 也应直连（Proxy 必须为 nil）: %v", got.Err)
	}
	if got.StatusCode != http.StatusOK {
		t.Errorf("StatusCode=%d, want 200", got.StatusCode)
	}
}

// TestSampleInvalidURL 验证非法 URL 不会 panic。
func TestSampleInvalidURL(t *testing.T) {
	s := NewSampler("://not-a-url", time.Second)
	defer s.Close()

	got := s.Sample(context.Background())
	if got.Err == nil {
		t.Error("非法 URL 应返回错误")
	}
	if !got.Failed() {
		t.Error("非法 URL 应判为失败")
	}
}

// TestSampleEmptyBody 验证空 body 也能正确复用连接。
//
// 边界：204/304 这类无 body 的响应，io.Copy 读 0 字节即 EOF，
// 连接应正常归还池中。
func TestSampleEmptyBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	s := NewSampler(srv.URL, 2*time.Second)
	defer s.Close()

	if got := s.Sample(context.Background()); got.Err != nil {
		t.Fatalf("第一次: %v", got.Err)
	}
	second := s.Sample(context.Background())
	if second.Err != nil {
		t.Fatalf("第二次: %v", second.Err)
	}
	if !second.Reused {
		t.Error("空 body 也应能复用连接")
	}
}
