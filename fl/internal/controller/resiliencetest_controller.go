// Package controller 实现 ResilienceTest 的调和循环。
//
// 状态机主线（按 phase 顺序）：
//
//	Reconcile        三段式入口（取对象 / 删除处理 / 正常收敛）
//	reconcileNormal  状态机分派 + spec 变更重置
//	stepBaseline     基线采样，并在「无故障」前提下验证假设
//	stepInject       按故障类型注入（netem / podkill）
//	stepObserve      故障期周期采样 + 连击确认 + 到期中止
//	stepRecover      撤销故障并给出最终判定
//
// 贯穿全文的一条约束（读懂它才能读懂每个 return）：
//
//	装了 reconcileFilter（GenerationChangedPredicate）之后，
//	「写 status」不再触发下一轮 Reconcile。所以
//	  ① 每一次状态转移都必须显式 requeue；
//	  ② 进入终态后必须返回零值 Result。
//	返回错的 Result 不会报错，只会让状态机静默停住。
//
// # 文件分工
//
// 一个文件一件事。找代码先看这张表：
//
//	resiliencetest_controller.go  Reconcile 骨架 / Reconciler 类型 / 常量
//	baseline.go                  stepBaseline
//	inject.go                    stepInject / injectNetem / injectPodKill
//	observe.go                   stepObserve
//	recover.go                   stepRecover / finishExperiment / 判定推导
//	status.go                    mark* 状态写入 + setCondition / event
//	validate.go                  CR 合法性校验（含故障类型白名单）
//	faultops.go                  与 inject 包的边界（doRecover / netem / recover）
//	podfacts.go                  从 Pod 对象读事实（URL / Ready 计数）
//	runtime.go                   manager 注册 / 事件过滤 / requeue 语义
//	observe_helpers.go           stepObserve 用到的纯函数（可脱离 K8s 测试）
//	sampler_cache.go             跨 Reconcile 复用的 HTTP 探针缓存
//
// 测试文件与它们一一对应（*_test.go），envtest 用例另有 envtest_ 前缀。
package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
	"faultlab/fl/internal/inject"
)

const (
	// finalizerName 必须包含所属 group，避免与其他 controller 冲突。
	finalizerName = "resilience.faultlab.io/finalizer"

	// ControllerName 用于 Event 的 source 字段。
	// 导出是因为 cmd/manager 需要用它创建 Recorder。
	ControllerName = "resiliencetest-controller"

	// ConditionInjected 表示「故障当前是否生效」。
	//
	//	True  故障已注入（Observing 期间）
	//	False 未注入 / 已撤销
	//
	// 存在的意义：外部工具（脚本、kubectl wait）需要一个不依赖
	// 中文 Message 的机器可读信号，来判断「现在能不能开始压测
	// 我的服务」。只看 Phase 不够——Phase=Observing 时还得再
	// 判断故障类型到底注入成功了没有。
	ConditionInjected = "Injected"

	// ConditionCompleted 表示「实验已结束，结论已给出」。
	ConditionCompleted = "Completed"
)

// ResilienceTestReconciler 同时持有两套 client。
//
//	Client    controller-runtime 的，用于 CR 自身的读写
//	Clientset client-go 的，用于调用已有的 inject/collect 包
//
// 为什么不全用 Client？
//
//	internal/inject 包（118 个测试用例）接收的是 kubernetes.Interface，
//	而 controller-runtime 的 client.Client 是另一套接口，两者不能互换。
//	为了「架构纯洁」去重写已经充分测试的代码，风险大于收益。
//	这是一个有意识的取舍：降低改造风险优先于架构一致性。
type ResilienceTestReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	Clientset kubernetes.Interface
	Recorder  record.EventRecorder
	Config    *rest.Config

	// Samplers 按 CR 缓存 HTTP 探针，跨 Reconcile 复用 TCP 连接。
	//
	// 不能省。详见 sampler_cache.go 的注释：观测阶段每轮都是独立的
	// Reconcile 调用，不缓存就意味着每轮重新握手，故障期数据
	// 会被系统性抬高，和基线不可比。
	//
	// 零值可用（map 在 get 里懒初始化），所以测试里不需要显式构造。
	Samplers samplerCache

	// RecoverFn 是撤销动作的缝合点（seam）。
	//
	// 为什么需要它：doRecover 末尾要调 inject.Recover，而后者会
	// 建 SPDY executor 真的 exec 进 Pod 的 netchaos 容器。envtest
	// 里没有真实容器运行时 —— kube-apiserver 起来了，但没有 kubelet、
	// 没有 Pod 在跑，exec 必然失败。
	//
	// 如果不留这个口子，所有涉及清理的 envtest 场景都会卡在
	// 「exec 失败」上，而失败原因和被测逻辑毫无关系。
	//
	// nil 表示用真实实现（生产走这条）。测试里替换成桩，
	// 就能断言「清理被调用了几次、传了什么参数」。
	//
	// 注意它【只】替换「真的去 exec」这一步，doRecover 里的
	// 分支判断（podkill 短路、isNoPodsErr 兜底）仍然走真实代码 ——
	// 否则测的就不是 doRecover 了。
	RecoverFn func(ctx context.Context, cs kubernetes.Interface, cfg *rest.Config,
		o inject.NetemOption) (*inject.NetemResult, error)

	NetemFn func(ctx context.Context, cs kubernetes.Interface, cfg *rest.Config,
		o inject.NetemOption) (*inject.NetemResult, error)
}

// Reconcile 是控制循环入口。
//
// 它的结构是固定的三段式，几乎所有 Operator 都长这样：
//
//	① 取对象（不存在就返回）
//	② 处理删除（finalizer）
//	③ 正常收敛（状态机）
//
// 记住这个骨架，比记住任何具体实现都有用。
func (r *ResilienceTestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// ===== ① 取对象 =====

	var rt resiliencev1alpha1.ResilienceTest
	if err := r.Get(ctx, req.NamespacedName, &rt); err != nil {
		// 对象不存在是正常终态，不是错误。
		// 如果这里返回 err，controller 会无限重试一个永远不存在的对象。
		//
		// 顺手释放该对象的 Sampler：对象都没了，连接池再留着
		// 就是纯泄漏（每个 CR 一条空闲 TCP + 若干 fd）。
		if apierrors.IsNotFound(err) {
			r.Samplers.release(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// ===== ② 处理删除 =====

	if !rt.ObjectMeta.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, &rt)
	}

	// 确保 finalizer 存在——必须在创建任何外部资源之前。
	//
	// 为什么顺序不能反：
	//   如果先注入故障、后加 finalizer，中间进程崩溃，
	//   故障就注入出去了但没人负责清理，tc 规则永久残留。
	//   finalizer 先落盘，才能保证「有资源必有清理责任」。
	if controllerutil.AddFinalizer(&rt, finalizerName) {
		if err := r.Update(ctx, &rt); err != nil {
			return ctrl.Result{}, err
		}
		// 必须 return，不能继续往下走。
		//
		// 原因有两个：
		//   1. Update 之后 rt.ResourceVersion 已经变了，
		//      继续用旧对象写 status 会返回 Conflict
		//   2. 这一轮的 Update 会触发下一轮 Reconcile，状态就续上了
		//
		// 但第 2 点有个前提：不能装 GenerationChangedPredicate。
		// 我们装了（见 SetupWithManager），而加 finalizer 只改 metadata、
		// 不改 spec，所以 generation 不变 → 这个 update 事件会被过滤掉，
		// 不会有下一轮。因此这里必须【显式】要求重跑。
		//
		// 这是加 predicate 后最容易踩的坑：原来靠「写 status 顺带触发
		// 下一轮」续命的地方，全都静默停住了，而且没有任何报错。
		return requeueNow()
	}

	// ===== ③ 正常收敛 =====

	return r.reconcileNormal(ctx, &rt)
}

// handleDeletion 处理对象正在被删除的情况。
//
// finalizer 的语义是「删除被暂停，等我清理完」。
// 如果这里不移除 finalizer，对象会永远卡在 Terminating。
func (r *ResilienceTestReconciler) handleDeletion(ctx context.Context, rt *resiliencev1alpha1.ResilienceTest) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(rt, finalizerName) {
		// 没有我的 finalizer，说明不是我该管的（可能是别的 controller 还没清完）
		return ctrl.Result{}, nil
	}

	logger.Info("开始清理故障注入", "injectedPods", rt.Status.InjectedPods)

	// 清理必须幂等：可能被调用多次
	if err := r.doRecover(ctx, rt); err != nil {
		// 关键：清理失败时绝不能移除 finalizer。
		// 正确做法是返回 error，让 K8s 退避重试，直到清理成功。
		return ctrl.Result{}, fmt.Errorf("清理故障失败（finalizer 保持，稍后重试）: %w", err)
	}

	controllerutil.RemoveFinalizer(rt, finalizerName)
	if err := r.Update(ctx, rt); err != nil {
		return ctrl.Result{}, err
	}

	// 对象即将真正消失，释放它的探针。
	// 放在 Update 之后：万一 Update 失败要重试，Sampler 还得留着复用。
	r.Samplers.release(client.ObjectKeyFromObject(rt))

	logger.Info("清理完成，finalizer 已移除")
	return ctrl.Result{}, nil
}

// reconcileNormal 是状态机的主体。
//
// 用 switch 而不是 if-else 链：状态互斥，switch 能表达这个语义，
// 而且漏掉某个状态时 default 分支能兜住。
func (r *ResilienceTestReconciler) reconcileNormal(ctx context.Context, rt *resiliencev1alpha1.ResilienceTest) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// 检测 spec 是否变化过。
	//
	// 用户改了 hypothesis 或 fault 后，metadata.generation 会递增。
	// 如果 status.observedGeneration 落后，说明 status 描述的是旧配置，
	// 应该重新跑一遍。没有这个检查，用户改了假设却看到旧结果。
	if isTerminal(rt.Status.Phase) && rt.Status.ObservedGeneration != rt.Generation {
		logger.Info("spec 已变更，重置状态重新开始",
			"observed", rt.Status.ObservedGeneration,
			"current", rt.Generation,
			"previousPhase", rt.Status.Phase,
			"previousVerdict", rt.Status.Verdict)
		// 整体替换重置
		rt.Status = resiliencev1alpha1.ResilienceTestStatus{
			Phase:              resiliencev1alpha1.PhasePending,
			Verdict:            resiliencev1alpha1.VerdictPending,
			ObservedGeneration: rt.Generation,
			Message:            "spec 已变更，重新开始验证",
		}
		if err := r.Status().Update(ctx, rt); err != nil {
			return ctrl.Result{}, err
		}
		r.event(rt, corev1.EventTypeNormal, "Restarted", rt.Status.Message)
		return requeueNow()
	}
	// 记住「本轮服务的是哪一版 spec」。
	//
	// 必须放在上面的重置判断之后，否则重置永远不触发
	//
	// 非终态也会走到这里：实验进行中用户改了 spec。语义是
	// 「新 spec 从这一轮起生效」，而不是把已注入的故障扔掉重来 ——
	// 后者会让 tc 规则和 status.InjectedPods 失去对应关系，
	// 而且 stepRecover 会按【新】的 fault.type 去撤销【旧】的故障。
	if rt.Status.ObservedGeneration != rt.Generation {
		logger.Info("采纳新的 spec 版本",
			"observed", rt.Status.ObservedGeneration, "current", rt.Generation)
		rt.Status.ObservedGeneration = rt.Generation
	}

	switch rt.Status.Phase {
	case "", resiliencev1alpha1.PhasePending:
		return r.stepBaseline(ctx, rt)

	case resiliencev1alpha1.PhaseBaseline:
		return r.stepBaseline(ctx, rt)

	case resiliencev1alpha1.PhaseInjecting:
		return r.stepInject(ctx, rt)

	case resiliencev1alpha1.PhaseObserving:
		return r.stepObserve(ctx, rt)

	case resiliencev1alpha1.PhaseRecovering:
		return r.stepRecover(ctx, rt)

	case resiliencev1alpha1.PhaseSucceeded, resiliencev1alpha1.PhaseFailed:
		// 终态：什么都不做，也不再 requeue。但要释放 Sampler
		r.Samplers.release(client.ObjectKeyFromObject(rt))
		return ctrl.Result{}, nil

	default:
		// 未知状态必须显式处理，不能静默忽略——否则用户看到状态不对
		// 但没有任何人告诉他发生了什么。
		return r.markFailed(ctx, rt, fmt.Sprintf("未知阶段 %q，无法继续", rt.Status.Phase))
	}
}
