package controller

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
)

// 本文件只做一件事：【起停 envtest 环境】。
//
// 具体用例的脚手架（造 namespace / Pod / CR、桩、runToTerminal）
// 都在 envtest_helpers_test.go，别再往这里塞 —— 环境生命周期和
// 用例构造是两件不同的事，混在一起时最典型的后果是：
// 想改一个断言，却要先读懂 TestMain。
//
// ────────────────────────────────────────────────────────────
// 为什么需要 envtest（先读这段，否则会以为 fake client 够用）
// ────────────────────────────────────────────────────────────
//
// 阶段 2/3 的全部测试都用 controller-runtime 的 fake client。它跑得快、
// 不需要任何外部二进制，但它【不是 API Server】，有两个致命盲区。
// 我实测过本项目里 fake client 的行为：
//
//	创建后              generation = 0
//	改 spec 后          generation = 0     ← 真 API Server 这里会 +1
//	改 metadata 后      generation = 0
//	SetDeletionTimestamp → error: metadata.deletionTimestamp field is immutable
//
// 这两条结果直接击穿了本项目的两个核心机制：
//
//	① GenerationChangedPredicate 的判据就是「generation 变没变」。
//	   fake client 下它恒为 0，所以 predicate_test.go 里那些
//	   Generation: 1 / Generation: 2 是【手工塞进去的数字】——
//	   它验证了「如果变了，函数返回 true 吗」，
//	   但没验证「API Server 到底会不会让它变」。
//
//	② finalizer 完全依赖 deletionTimestamp，而 fake client 连设置都拒绝。
//	   也就是说「删除 CR 时能不能正确清理」这条路径，
//	   【从来没有被真正验证过】—— 尽管代码注释里反复强调它「不修就会死」。
//
// ────────────────────────────────────────────────────────────
// 怎么跑
// ────────────────────────────────────────────────────────────
//
//	# 1) 装工具（一次）
//	go install sigs.k8s.io/controller-runtime/tools/setup-envtest@latest
//
//	# 2) 下载对应 k8s 版本的二进制（本项目 go.mod 是 v0.31.0 → 1.31.x）
//	eval $(setup-envtest use 1.31.x -p env)
//
//	# 3) 跑
//	go test ./internal/controller/ -run TestEnvtest -v
//
// 没装二进制时本文件会【跳过】，不影响 go test ./... 全绿 ——
// 这样 envtest 保持为「可选依赖」，CI 上不装也能跑单测。
//
// 目标平台是 Linux（虚拟机）。envtest 在那边是一等公民：
// testEnv.Stop() 会正常 kill etcd / kube-apiserver，不会有残留进程。

var (
	// testEnv 是 envtest 的控制句柄，TestMain 里启停。
	testEnv *envtest.Environment

	// envK8sClient 是连到真实 API Server 的 client。
	envK8sClient client.Client

	// envCfg 是 *rest.Config，Reconciler 需要它（inject 包要建 SPDY executor）。
	envCfg *rest.Config

	// envtestAvailable 表示环境是否可用。false 时所有 envtest 用例跳过。
	envtestAvailable bool
)

// TestMain 启动 / 停止整个包的测试环境。
//
// 一个包只能有一个 TestMain —— 这也是为什么 envtest 用例必须和
// fake client 用例放在同一个包里的原因（它们都在 controller 包）。
func TestMain(m *testing.M) {
	os.Exit(runWithEnvtest(m))
}

func runWithEnvtest(m *testing.M) int {
	// 没配 KUBEBUILDER_ASSETS 就直接跳过，保持 go test ./... 可用。
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		fmt.Println("[envtest] 未设置 KUBEBUILDER_ASSETS，跳过 envtest 用例。")
		fmt.Println("           运行: eval $(setup-envtest use 1.31.x -p env)")
		return m.Run()
	}

	testEnv = &envtest.Environment{
		// CRDDirectoryPaths 让 envtest 把 CRD【真的装进】API Server。
		// 这一步顺带验证了 config/crd 的 schema 本身是合法的 ——
		// 如果 yaml 写错了，这里会直接启动失败。
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd")},
		ErrorIfCRDPathMissing: true,
	}

	cfg, err := testEnv.Start()
	if err != nil {
		fmt.Printf("[envtest] 启动失败: %v\n", err)
		return 1
	}
	envCfg = cfg
	envtestAvailable = true

	// 注意：这里【必须】在 os.Exit 之前 Stop，不能靠 defer ——
	// os.Exit 不执行 defer，进程会挂着 etcd/kube-apiserver 不放。
	code := func() int {
		scheme := runtime.NewScheme()
		if err := clientgoscheme.AddToScheme(scheme); err != nil {
			fmt.Printf("[envtest] clientgo scheme: %v\n", err)
			return 1
		}
		if err := resiliencev1alpha1.AddToScheme(scheme); err != nil {
			fmt.Printf("[envtest] resilience scheme: %v\n", err)
			return 1
		}

		c, err := client.New(cfg, client.Options{Scheme: scheme})
		if err != nil {
			fmt.Printf("[envtest] 建 client: %v\n", err)
			return 1
		}
		envK8sClient = c

		return m.Run()
	}()

	// 停止失败不算测试失败 —— 用例结果已经拿到了。
	// 但必须显式报出来：残留的 etcd / kube-apiserver 会一直占着端口和内存，
	// 下一次跑测试时会因为端口被占而启动失败，而那个报错跟这里毫无关系。
	if err := testEnv.Stop(); err != nil {
		fmt.Printf("[envtest] 停止失败（可能有残留进程）: %v\n", err)
	}
	return code
}

// requireEnvtest 在环境不可用时跳过当前用例。
//
// 为什么用 Skip 而不是 Fatal：envtest 二进制是可选依赖。
// 没有它时应该明确说「跳过了 N 个用例」，而不是让整个包红掉 ——
// 那会让人以为代码坏了。
func requireEnvtest(t *testing.T) {
	t.Helper()
	if !envtestAvailable {
		t.Skip("envtest 不可用（未设置 KUBEBUILDER_ASSETS），跳过")
	}
}
