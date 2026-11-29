package controller

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	urlpkg "net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
	"faultlab/fl/internal/inject"
)

// 本文件是 envtest 用例的【公共脚手架】。
//
// 分工：suite_test.go 管环境启停，这里管「怎么造出被测场景」。
// 每个用例都应该只剩下真正的断言 —— 如果某个用例里出现超过 20 行
// 的构造代码，说明它该往这里搬。
//
// ────────────────────────────────────────────────────────────
// 写 envtest 用例的四个固定步骤（所有场景都是这个骨架）
// ────────────────────────────────────────────────────────────
//
//	① newNamespace        —— envtest 全包共享一个 API Server，必须隔离
//	② envK8sClient.Create —— 真实 API Server，会做校验
//	③ newEnvReconciler + Reconcile —— 和 fake client 版用法一样
//	④ 用 envK8sClient.Get 读回 —— 断言【真实存储里】的状态
//
// 三条容易踩的坑：
//
//	· 不要真的等 duration，用「把 StartedAt 设成过去」快进
//	· 不要断言内存里的对象，status 是子资源，必须读回
//	· 断言「没注入」要用 StartedAt == nil，不能用「清理没被调用」
//	  （markFailed 会无条件 doRecover 做 best-effort 清理）

// ────────────────────────────────────────────────────────────
// ① 命名空间隔离
// ────────────────────────────────────────────────────────────

// newNamespace 造一个独立命名空间，并在用例结束时删除。
//
// 为什么每个用例必须独立：同一个包里所有 envtest 用例共用一个
// API Server。不隔离的话，「Pod 计数」「List 结果」这类断言会被
// 别的用例留下的对象污染，而且失败时会指向完全无关的用例。
func newNamespace(t *testing.T, ctx context.Context) *corev1.Namespace {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "rt-test-"}}
	if err := envK8sClient.Create(ctx, ns); err != nil {
		t.Fatalf("创建 namespace: %v", err)
	}
	t.Cleanup(func() { _ = envK8sClient.Delete(context.Background(), ns) })
	return ns
}

// ────────────────────────────────────────────────────────────
// ② 被测对象：真 HTTP 服务 + 假 Pod
// ────────────────────────────────────────────────────────────

// newTestTarget 起一个固定返回 statusCode 的 HTTP 服务，返回其端口。
//
// 必须用 httptest 起【真】服务而不是假装：「采样」这件事本身就是
// 对真实 HTTP 端点发请求。如果连服务都是假的，测的就不是采样逻辑了。
func newTestTarget(t *testing.T, statusCode int) (*httptest.Server, int32) {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(statusCode)
		if statusCode == http.StatusOK {
			_, _ = w.Write([]byte("ok"))
		}
	}))
	t.Cleanup(srv.Close)

	u, err := urlpkg.Parse(srv.URL)
	if err != nil {
		t.Fatalf("解析 srv.URL: %v", err)
	}
	_, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("拆分 host:port: %v", err)
	}
	pn, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("解析端口 %q: %v", portStr, err)
	}
	return srv, int32(pn)
}

// newFakeProbePod 造一个「看起来真实」的 Pod，PodIP 指向 127.0.0.1。
//
// 两个必须注意的点：
//
//  1. Labels 必须匹配 CR 的 selector，否则 List 到 0 个 Pod，
//     stepBaseline 会走 markInconclusive（"没有匹配 selector 的 Pod"），
//     那测的就不是「采样后假设不成立」了。
//
//  2. envtest 里 Create 时带的 status 会被 API Server 丢弃
//     （Pod 的 status 由 kubelet 写），所以必须建完再 Status().Update。
//     好在这条路是允许的 —— 已实测。
func newFakeProbePod(t *testing.T, ctx context.Context, ns string) *corev1.Pod {
	t.Helper()
	return newFakeProbePodNamed(t, ctx, ns, "probe-0")
}

// newFakeProbePodNamed 同 newFakeProbePod，但可以指定名字。
//
// 需要多副本的用例（podkill 要验证「全删」）用它；
// 单副本用例用 newFakeProbePod 更省事。
func newFakeProbePodNamed(t *testing.T, ctx context.Context, ns, name string) *corev1.Pod {
	t.Helper()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			Labels:    map[string]string{"app": "probe"},
		},
		Spec: corev1.PodSpec{
			// ★ 容器名故意叫 "app"，不是 inject 包里期望的 "probe"。
			//
			//   inject.Netem 建临时容器时写死了 TargetContainerName: "probe"，
			//   而 envtest 里没有 kubelet —— 临时容器永远不会 Running。
			//   若名字对得上，UpdateEphemeralContainers 会成功，然后
			//   waitEphemeralRunning 会白白等满 90s 才失败。
			//
			//   名字对不上则【立即】在 API 校验阶段失败（几百毫秒），
			//   且失败发生在「创建临时容器」这一步 —— 这正是
			//   TestEnvtestInjectFailureMustNotEnterObserving 需要的位置：
			//   Targets 只在真正成功后才追加，所以这种情况下 Targets 必为空。
			//
			//   需要「注入成功」的用例都走 NetemFn 桩，不受这个命名影响。
			Containers: []corev1.Container{{Name: "app", Image: "nginx:alpine"}},
		},
	}
	if err := envK8sClient.Create(ctx, pod); err != nil {
		t.Fatalf("创建 Pod: %v", err)
	}

	// 单独一次 Status 写入：envtest 没有 kubelet，Pod 永远 Pending、没有 IP。
	// 而 podURLs 拼出来的地址必须可解析，采样才有意义。
	pod.Status.Phase = corev1.PodRunning
	pod.Status.PodIP = "127.0.0.1"
	pod.Status.PodIPs = []corev1.PodIP{{IP: "127.0.0.1"}}
	pod.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodReady, Status: corev1.ConditionTrue},
	}
	if err := envK8sClient.Status().Update(ctx, pod); err != nil {
		t.Fatalf("回填 Pod status: %v", err)
	}
	return pod
}

// ────────────────────────────────────────────────────────────
// ③ 被测对象：CR 的构造与 status 预置
// ────────────────────────────────────────────────────────────

// newEnvRT 构造一个指向测试目标的 CR（未提交到 API Server）。
func newEnvRT(ns, name string, port int32,
	hypothesis []resiliencev1alpha1.HypothesisRule) *resiliencev1alpha1.ResilienceTest {

	return &resiliencev1alpha1.ResilienceTest{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: resiliencev1alpha1.ResilienceTestSpec{
			Target: resiliencev1alpha1.TargetSpec{
				Namespace: ns,
				Selector:  "app=probe",
			},
			Hypothesis: hypothesis,
			Fault:      resiliencev1alpha1.FaultSpec{Type: resiliencev1alpha1.FaultNetem, Delay: "200ms"},
			Duration:   "1m",
			Port:       port, // ← 指向测试服务，不能用写死的 8080
			Endpoint:   "/healthz",
		},
	}
}

// createEnvRT 把 CR 提交到真实 API Server（会走 CRD 校验 + 默认值填充）。
func createEnvRT(t *testing.T, ctx context.Context, rt *resiliencev1alpha1.ResilienceTest) {
	t.Helper()
	if err := envK8sClient.Create(ctx, rt); err != nil {
		t.Fatalf("创建 CR: %v", err)
	}
}

// pushStatus 把预置的 status 写进真实 API Server，并回填 generation。
//
// ★ 必须用 Status().Update：真实 API Server 下 status 是子资源，
// 直接 Update 的 status 部分会被静默丢弃 —— 而测试会因此
// 「看起来什么都没发生」，极难排查。
//
// ★ ObservedGeneration 默认取当前 generation。忘了这一步的后果是
// reconcileNormal 认为「用户改了 spec」而把状态重置回 Pending，
// 于是用例测的完全不是它想测的阶段。
func pushStatus(t *testing.T, ctx context.Context,
	rt *resiliencev1alpha1.ResilienceTest,
	st resiliencev1alpha1.ResilienceTestStatus) {

	t.Helper()
	if st.ObservedGeneration == 0 {
		st.ObservedGeneration = rt.Generation
	}
	rt.Status = st
	if err := envK8sClient.Status().Update(ctx, rt); err != nil {
		t.Fatalf("写 status: %v", err)
	}
}

// getEnvRT 读回对象 —— 所有断言都必须建立在它之上。
func getEnvRT(t *testing.T, ctx context.Context,
	key types.NamespacedName) *resiliencev1alpha1.ResilienceTest {

	t.Helper()
	var got resiliencev1alpha1.ResilienceTest
	if err := envK8sClient.Get(ctx, key, &got); err != nil {
		t.Fatalf("读回: %v", err)
	}
	return &got
}

// ────────────────────────────────────────────────────────────
// ④ 桩与驱动器
// ────────────────────────────────────────────────────────────

// envRecoverStub 是 NetemFn / RecoverFn 两个缝合点的桩。
//
// 为什么必须替换：envtest 起了真 kube-apiserver，但【没有 kubelet】——
// 集群里的 Pod 永远停留在 Pending，没有任何容器在跑。
// 真的调 inject.Netem / inject.Recover 会去创建临时容器并 exec，
// 必然失败，而那个失败与被测逻辑毫无关系。
//
// 桩只替换「真的去 exec」这一步。doRecover / injectNetem 里的
// 分支判断（podkill 短路、isNoPodsErr 兜底、len(Targets)==0）
// 仍然走真实代码 —— 否则测的就不是它们了。
//
// 为什么合成一个类型：两条路径的参数类型完全一样（都是 NetemOption），
// 分开写会是两份几乎相同的代码。但【记录要分开】——「注入了几次」
// 和「清理了几次」是两个独立的事实，混在一个 slice 里就分不清了。
type envRecoverStub struct {
	// recoverCalls 记录【撤销】动作被调用的次数和参数
	recoverCalls []inject.NetemOption

	// netemCalls 记录【注入】动作被调用的次数和参数
	netemCalls []inject.NetemOption

	// recoverErr / netemErr 让测试能模拟「动作失败」
	recoverErr error
	netemErr   error

	// injectResult 是 NetemFn 的返回值，nil 表示用默认（假装成功 1 个 Pod）
	injectResult *inject.NetemResult
}

// fn 是 RecoverFn 的实现：只记录，不真的 exec。
func (s *envRecoverStub) fn(ctx context.Context, cs kubernetes.Interface,
	cfg *rest.Config, o inject.NetemOption) (*inject.NetemResult, error) {

	s.recoverCalls = append(s.recoverCalls, o)
	if s.recoverErr != nil {
		return nil, s.recoverErr
	}
	return &inject.NetemResult{Targets: []string{"stub"}, Fail: nil}, nil
}

// netemFn 是 NetemFn 的实现：只记录，不真的 exec。
//
// 默认返回「假装注入了 1 个 Pod 成功」——因为绝大多数用例关心的是
// 「注入这个动作发生了几次」，而不是注入本身的细节。
func (s *envRecoverStub) netemFn(ctx context.Context, cs kubernetes.Interface,
	cfg *rest.Config, o inject.NetemOption) (*inject.NetemResult, error) {

	s.netemCalls = append(s.netemCalls, o)
	if s.netemErr != nil {
		return nil, s.netemErr
	}
	if s.injectResult != nil {
		return s.injectResult, nil
	}
	return &inject.NetemResult{Targets: []string{"stub-pod"}, Fail: nil}, nil
}

// newEnvReconciler 基于真实 API Server 构造 Reconciler。
//
// 与 newTestReconciler（fake client 版）的区别：
//   - Client 连真 apiserver：generation / deletionTimestamp / status 子资源
//     全部是真实行为
//   - NetemFn / RecoverFn 被替换成桩
//
// stub 传 nil 表示【要真实实现】。这是有意保留的能力：
// 「注入全失败不能进 Observing」这条用例就靠真实现必然失败来构造场景。
func newEnvReconciler(t *testing.T, stub *envRecoverStub) *ResilienceTestReconciler {
	t.Helper()
	requireEnvtest(t)

	cs, err := kubernetes.NewForConfig(envCfg)
	if err != nil {
		t.Fatalf("建 clientset: %v", err)
	}

	r := &ResilienceTestReconciler{
		Client:    envK8sClient,
		Scheme:    envK8sClient.Scheme(),
		Clientset: cs,
		Config:    envCfg,
	}
	if stub != nil {
		r.RecoverFn = stub.fn
		r.NetemFn = stub.netemFn
	}
	return r
}

// runToTerminal 反复调 Reconcile 直到返回零值 Result，返回最终对象。
//
// 为什么循环而不是调固定次数：
//
//	stepBaseline 第一次进来只写 Phase=Baseline 就 requeue，
//	第二次才真的采样。写死次数会在阶段增减时失效。
//
// 为什么必须有上界：
//
//	如果状态机有 bug 卡在非终态（比如一直 requeue），
//	死循环会让测试挂住而不是失败 —— 挂住比失败难排查得多。
func runToTerminal(t *testing.T, r *ResilienceTestReconciler,
	key types.NamespacedName) *resiliencev1alpha1.ResilienceTest {

	t.Helper()

	const maxRounds = 10
	req := ctrl.Request{NamespacedName: key}

	for rounds := 1; ; rounds++ {
		res, err := r.Reconcile(context.Background(), req)
		if err != nil {
			t.Fatalf("第 %d 轮 Reconcile 返回错误: %v", rounds, err)
		}
		if res.IsZero() {
			t.Logf("共 %d 轮 Reconcile 到达终态", rounds)
			break
		}
		if rounds >= maxRounds {
			t.Fatalf("%d 轮后仍未到终态，状态机可能卡住了", maxRounds)
		}
	}

	return getEnvRT(t, context.Background(), key)
}

// reconcileN 连调 n 轮，返回最后一轮的 Result。
//
// 用于「状态机应该在某个中间阶段停住」的用例 —— 那种情况
// runToTerminal 会一路跑到 maxRounds 才失败，报错信息反而更模糊。
func reconcileN(t *testing.T, r *ResilienceTestReconciler,
	key types.NamespacedName, n int) ctrl.Result {

	t.Helper()
	req := ctrl.Request{NamespacedName: key}
	var last ctrl.Result
	for i := 0; i < n; i++ {
		res, err := r.Reconcile(context.Background(), req)
		if err != nil {
			t.Fatalf("第 %d 轮 Reconcile 返回错误: %v", i+1, err)
		}
		last = res
	}
	return last
}

// waitGone 轮询直到对象真的消失（finalizer 摘掉后 API Server 会删它）。
//
// 为什么需要轮询：finalizer 移除是一次 Update，真正的删除由
// API Server 异步完成。fake client 完全不做这件事 —— 这也是
// 「删除路径必须用 envtest」的原因之一。
func waitGone(t *testing.T, ctx context.Context, key types.NamespacedName) {
	t.Helper()

	const (
		timeout = 5 * time.Second
		step    = 50 * time.Millisecond
	)
	deadline := time.Now().Add(timeout)
	for {
		var obj resiliencev1alpha1.ResilienceTest
		err := envK8sClient.Get(ctx, key, &obj)
		if apierrors.IsNotFound(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("finalizer 摘掉了但对象仍然存在（%v 后）。\n"+
				"finalizers=%v deletionTimestamp=%v",
				timeout, obj.Finalizers, obj.DeletionTimestamp)
		}
		time.Sleep(step)
	}
}

// ────────────────────────────────────────────────────────────
// ⑤ 故障注入器：让 Status().Update 失败一次
// ────────────────────────────────────────────────────────────

// failStatusClient 包一层 client，让前 N 次 status 写入返回 Conflict。
//
// 用途：验证「注入成功 → 写 status 失败 → 重试」这条路径。
// 它是本项目「netem 天然幂等，不需要守卫」这个论断的唯一证据链 ——
// 因为只有让 status 写入失败，才会出现「故障已生效但状态机不知道」
// 的真实窗口，下一轮才会重跑 stepInject。
//
// 为什么必须包 client 而不是打桩 advanceToObserving：
//
//	打桩等于把被测代码换掉，测出来的是桩的行为。
//	这里只让【一次 API 调用】失败，其余全部走真实路径 ——
//	包括真实的重试、真实的重复注入。这才是我们想钉住的事实。
type failStatusClient struct {
	client.Client

	mu        sync.Mutex
	failsLeft int
	calls     int
}

// newFailStatusClient 返回一个「前 n 次 status 写入失败」的客户端。
func newFailStatusClient(c client.Client, n int) *failStatusClient {
	return &failStatusClient{Client: c, failsLeft: n}
}

// StatusCalls 返回 status 写入被尝试的总次数（含失败的那几次）。
func (c *failStatusClient) StatusCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *failStatusClient) Status() client.SubResourceWriter {
	return &failStatusWriter{SubResourceWriter: c.Client.Status(), parent: c}
}

type failStatusWriter struct {
	client.SubResourceWriter
	parent *failStatusClient
}

func (w *failStatusWriter) Update(ctx context.Context, obj client.Object,
	opts ...client.SubResourceUpdateOption) error {

	w.parent.mu.Lock()
	w.parent.calls++
	fail := false
	if w.parent.failsLeft > 0 {
		w.parent.failsLeft--
		fail = true
	}
	w.parent.mu.Unlock()

	// 绝不能在持锁期间做 IO：client 内部可能会回调到别的地方。
	if fail {
		return apierrors.NewConflict(
			schema.GroupResource{
				Group:    resiliencev1alpha1.GroupVersion.Group,
				Resource: "resiliencetests",
			},
			obj.GetName(),
			errors.New("测试注入的 ResourceVersion 冲突"),
		)
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

// newEnvReconcilerWithClient 用指定的 client 构造 Reconciler。
//
// 和 newEnvReconciler 的区别只有 Client 这一个字段，
// 但用途完全不同：这里要的是「真实 API Server + 受控的写入失败」。
func newEnvReconcilerWithClient(t *testing.T, c client.Client,
	stub *envRecoverStub) *ResilienceTestReconciler {

	t.Helper()
	requireEnvtest(t)

	cs, err := kubernetes.NewForConfig(envCfg)
	if err != nil {
		t.Fatalf("建 clientset: %v", err)
	}
	r := &ResilienceTestReconciler{
		Client:    c,
		Scheme:    c.Scheme(),
		Clientset: cs,
		Config:    envCfg,
	}
	if stub != nil {
		r.RecoverFn = stub.fn
		r.NetemFn = stub.netemFn
	}
	return r
}

// secondsAgo 返回 n 秒之前的时间点，用于「快进 duration / breach 窗口」。
//
// 这是本项目 envtest 测试的标准手法之一：
//
//	状态机会用 now - StartedAt >= duration 判到期。与其真的等
//	duration（一个用例要跑一分钟），不如把 StartedAt 挪到过去。
//
// 注意只挪 StartedAt，不要动 duration —— 改 duration 会同时改变
// breachWindow 等由 interval 推出的值，测的就不是原场景了。
//
// ★ 参数为什么是 int 秒而不是 time.Duration：
//
//	写成 time.Duration 时，调用方传一个裸数字 pastTime(2*60) 会被
//	当成【2*60 纳秒】而不是秒 —— 编译通过、测试也不报错，
//	只是「快进」变成了「快进 120 纳秒」，状态机于是永远不到期。
//	这个坑我真的踩过：现象是「10 轮后仍未到终态」，而根因
//	和状态机毫无关系。用 int 秒让这个错误在类型层面不可能发生。
func secondsAgo(n int) metav1.Time {
	return metav1.NewTime(time.Now().Add(-time.Duration(n) * time.Second))
}

// findCondition 按类型查 condition，找不到返回 nil。
//
// 为什么不直接用 apimeta.FindStatusCondition：这里是测试里最常用的
// 断言入口，包一层可以统一报错口径，也避免测试文件各自 import apimeta。
func findCondition(conds []metav1.Condition, t string) *metav1.Condition {
	for i := range conds {
		if conds[i].Type == t {
			return &conds[i]
		}
	}
	return nil
}

// containsStr 是 strings.Contains 的测试内简写。
//
// 存在的理由：断言失败时需要带上完整 Message 才能排查，
// 直接写 strings.Contains(msg, x) 会让断言行很长且重复。
func containsStr(s, sub string) bool { return strings.Contains(s, sub) }
