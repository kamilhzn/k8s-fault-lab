// Command manager 是 ResilienceTest Operator 的入口。
//
// 它与 cmd/fl 并存，职责不同：
//
//	cmd/fl       命令行工具，用于「即时调试」（注入→立刻看效果）
//	cmd/manager  常驻控制器，用于「声明式验证」（apply CR→自动跑完）
//
// 为什么保留 CLI 而不是全部改成 CR？
//
//	因为两者面向的场景不同：调试时你想立刻看到 tc 规则有没有生效，
//	等 controller 走完一遍状态机太慢。而验收时你需要可追溯的记录，
//	CLI 的终端输出做不到这一点。
//	这不是冗余，是两种交互模式各有其位。
package main

import (
	"flag"
	"os"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
	"faultlab/fl/internal/controller"
)

var scheme = runtime.NewScheme()

func init() {
	// 内置类型（Pod/Event 等），供 collect 包使用
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	// 自定义类型
	utilruntime.Must(resiliencev1alpha1.AddToScheme(scheme))
}

func main() {
	var (
		metricsAddr          string
		probeAddr            string
		enableLeaderElection bool
	)

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "metrics 监听地址，0 表示关闭")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "健康检查监听地址")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"启用 leader 选举。多副本部署时必须开启，否则多个实例会同时调和同一对象")

	opts := zap.Options{Development: true}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	setupLog := ctrl.Log.WithName("setup")

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "resiliencetest.resilience.faultlab.io",
	})
	if err != nil {
		setupLog.Error(err, "创建 manager 失败")
		os.Exit(1)
	}

	// ★ 关键：现有的 inject/collect 包需要 kubernetes.Interface，
	//   而 mgr.GetClient() 返回的是 client.Client —— 两者是不同的接口，
	//   不能互换。所以要从同一份 rest.Config 另建一个 clientset。
	//
	//   这个细节很容易踩坑：直接传 mgr.GetClient() 编译不过，
	//   而且报错信息不会告诉你「应该另建一个」。
	cfg := mgr.GetConfig()
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		setupLog.Error(err, "创建 clientset 失败")
		os.Exit(1)
	}

	// 先构造出 Reconciler，因为下面注册退出清理也要用它的 Samplers。
	r := &controller.ResilienceTestReconciler{
		Client:    mgr.GetClient(),
		Scheme:    mgr.GetScheme(),
		Clientset: clientset,
		Recorder:  mgr.GetEventRecorderFor(controller.ControllerName),
		// ★ inject 包 exec 进容器需要原始 rest.Config，不能传 Client。
		//   和上面 clientset 用的是同一份 cfg，保证连的是同一个集群。
		Config: cfg,
	}

	if err := r.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "注册 controller 失败")
		os.Exit(1)
	}

	// 进程退出时关闭所有 HTTP 探针的空闲连接。
	//
	// 注册成 manager.Runnable 而不是用 defer：mgr.Start 阻塞到
	// 收到 SIGTERM 才返回，defer 也能跑；但 Runnable 能保证
	// 在 manager 停止【其他组件之前】按顺序执行，语义更准。
	if err := mgr.Add(manager.RunnableFunc(r.Samplers.SamplerCleanupRunnable())); err != nil {
		setupLog.Error(err, "注册 Sampler 清理失败")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "添加健康检查失败")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "添加就绪检查失败")
		os.Exit(1)
	}

	setupLog.Info("启动 manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "manager 异常退出")
		os.Exit(1)
	}
}
