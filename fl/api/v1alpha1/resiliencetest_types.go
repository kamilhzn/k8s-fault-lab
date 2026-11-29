// Package v1alpha1 定义 ResilienceTest CRD。
//
// 设计核心（面试要讲）：
//   - 这个 CRD 的第一等公民是「韧性假设」hypothesis，不是「故障」fault。
//     fault 只是用来验证假设的手段，hypothesis 才是用户要表达的东西。
//   - 这与 Chaos Mesh（NetworkChaos/PodChaos）的根本区别：
//     它们问「你要注入什么故障」，我们问「你承诺服务能扛住什么」。
//
// 为什么不叫 ChaosExperiment？
//
//	因为它的语义不是「做一次混沌实验」，而是「验证一条韧性承诺是否成立」。
//	名字影响 API 设计——叫 Experiment 会让人想加更多故障类型，
//	叫 ResilienceTest 会让人想加更多假设类型。后者才是这个项目的方向。
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupVersion 是 CRD 的 group/version。
//
// group 用 resilience.faultlab.io 而不是 chaos.faultlab.io：
// 强调「韧性验证」而非「混沌注入」，与上面的命名理由一致。
var (
	GroupVersion  = schema.GroupVersion{Group: "resilience.faultlab.io", Version: "v1alpha1"}
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)
	AddToScheme   = SchemeBuilder.AddToScheme
)

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion,
		&ResilienceTest{},
		&ResilienceTestList{},
	)
	metav1.AddToGroupVersion(scheme, GroupVersion)
	return nil
}

// Phase 是实验的阶段枚举。
//
// 用单一字符串而不是多个 bool，因为状态必须互斥：
// 多个 bool 会组合出 2^n 种状态，其中大部分是非法的
// （比如「已注入」和「已恢复」同时为 true）。
//
// +kubebuilder:validation:Enum=Pending;Baseline;Injecting;Observing;Recovering;Succeeded;Failed
type Phase string

const (
	// PhasePending 刚创建，还没开始。
	PhasePending Phase = "Pending"

	// PhaseBaseline 正在采集基线，并验证假设在「没有故障」时成立。
	//
	// 这一步很容易被忽略，但极其重要：
	// 如果服务本来就不满足假设，注入故障后失败，你无法区分
	// 「是故障导致的」还是「本来就不行」。
	// 所以基线不成立时应该直接 FAILED，且不注入任何故障。
	PhaseBaseline Phase = "Baseline"

	// PhaseInjecting 正在注入故障。
	PhaseInjecting Phase = "Injecting"

	// PhaseObserving 故障已生效，持续采样并比对假设。
	PhaseObserving Phase = "Observing"

	// PhaseRecovering 正在撤销故障。
	PhaseRecovering Phase = "Recovering"

	// PhaseSucceeded 全部通过。
	PhaseSucceeded Phase = "Succeeded"

	// PhaseFailed 假设被打破或执行出错。
	PhaseFailed Phase = "Failed"
)

// Verdict 是最终判定结果。
//
// 与 Phase 分开的原因：Phase 描述「进行到哪一步」（过程），
// Verdict 描述「结论是什么」（结果）。
// 只看 Phase 无法区分「Succeeded 但假设没通过」这种矛盾，
// 分开后语义清晰：Phase=Succeeded 且 Verdict=FAILED 表示
// 「实验正常跑完了，结论是假设不成立」——这是一种有价值的成功。
//
// +kubebuilder:validation:Enum=Pending;Passed;Failed;Inconclusive;Invalid
type Verdict string

const (
	VerdictPending Verdict = "Pending"
	VerdictPassed  Verdict = "Passed"
	VerdictFailed  Verdict = "Failed"
	// VerdictInconclusive 表示数据不足无法判定
	// （比如目标 Pod 在实验期间消失，采样点太少）。
	// 这不是「通过」也不是「失败」，必须单列——否则运维会误判。
	VerdictInconclusive Verdict = "Inconclusive"

	// VerdictInvalid 表示【实验根本没跑起来】，原因是 CR 本身写错了
	// （假设表达式编译失败、fault.type 未知、hypothesis 为空……）。
	//
	// 为什么必须和 VerdictFailed 分开：
	//
	//	Failed    = 实验跑完了，结论是「你的服务没扛住」
	//	Invalid   = 实验一行都没执行，问题是「你的 YAML 写错了」
	//
	// 混成 Failed 的后果：用户看到「服务未扛住本次故障」，
	// 于是去查服务、查配置、查网络 —— 而真正该做的是改一行表达式。
	// 这类误诊的成本极高，因为错误结论看起来完全合理。
	//
	// 与 Inconclusive 的区别：Inconclusive 是「跑了但没数据」，
	// Invalid 是「压根没跑」。
	VerdictInvalid Verdict = "Invalid"
)

// FaultType 支持的故障类型。
//
// +kubebuilder:validation:Enum=netem;podkill
type FaultType string

const (
	FaultNetem   FaultType = "netem"
	FaultPodKill FaultType = "podkill"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=rt,categories=resilience
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Verdict",type=string,JSONPath=`.status.verdict`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
//
// ResilienceTest 声明「我的服务能扛住某种故障」这一承诺，
// 控制器负责验证它是否成立。
type ResilienceTest struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ResilienceTestSpec   `json:"spec,omitempty"`
	Status ResilienceTestStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ResilienceTestList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ResilienceTest `json:"items"`
}

// ResilienceTestSpec 是用户声明的期望。
type ResilienceTestSpec struct {
	// Target 指定被验证的工作负载。
	Target TargetSpec `json:"target"`

	// Hypothesis 是一组必须同时成立的断言。
	//
	// 这是本 CRD 的核心。每条假设是一个 CEL 表达式，
	// 可用的变量由 probe 包提供：
	//   errorRate     float64  错误率 0-1
	//   latencyP50    float64  延迟中位数（毫秒）
	//   latencyP99    float64  延迟 P99（毫秒）
	//   latencyMax    float64  最大延迟（毫秒）
	//   sampleCount   int      采样点数
	//   readyReplicas int      就绪副本数
	//
	// 例：errorRate < 0.01 && latencyP99 < 600
	//
	// 为什么用 CEL 而不是自定义字符串解析？
	//   1. CEL 是 K8s 官方推荐的表达式语言（ValidatingAdmissionPolicy 在用）
	//   2. 语法错误可以在 apply 阶段就被拦截，不用等到运行时
	//   3. 不用自己写解析器——自己写必然有边界 bug
	//
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=10
	Hypothesis []HypothesisRule `json:"hypothesis"`

	// Fault 指定用什么故障来验证假设。
	Fault FaultSpec `json:"fault"`

	// Duration 是故障持续时间，到时间后自动恢复。
	//
	// 必须显式指定（不设默认值）：故障注入是有破坏性的，
	// 「用户没说要持续多久」不能等于「那就持续到永远」。
	//
	// +kubebuilder:validation:Pattern=`^[0-9]+(s|m)$`
	// +kubebuilder:validation:MinLength=2
	Duration string `json:"duration"`

	// SampleInterval 是观测采样间隔，默认 2s。
	//
	// 太大会漏掉瞬时抖动，太小会给目标服务带来额外压力。
	// 2s 对多数服务是合理值。
	//
	// +kubebuilder:validation:Pattern=`^[0-9]+(ms|s)$`
	// +kubebuilder:default="2s"
	// +optional
	SampleInterval string `json:"sampleInterval,omitempty"`

	// Endpoint 是目标服务的采样 URL path，默认 /healthz。
	//
	// 为什么让用户指定而不是写死健康检查：
	//   健康检查通常很快，测不出延迟问题。
	//   用户可能想打真实业务接口（如 /api/query）才有意义。
	//
	// +kubebuilder:default="/healthz"
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// Port 是采样目标端口，默认 8080。
	//
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=8080
	// +optional
	Port int32 `json:"port,omitempty"`
}

// TargetSpec 指定被验证的对象。
type TargetSpec struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace"`

	// Selector 是标签选择器，如 app=probe。
	//
	// 必填且不能为空：空选择器会匹配整个命名空间的所有 Pod，
	// 对故障注入工具来说是灾难性的默认行为。
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Selector string `json:"selector"`
}

// HypothesisRule 是一组「名称 + 表达式」。
//
// 为什么要 name？
//
//	判定失败时需要告诉用户「哪条假设没通过」。
//	只给表达式的话，输出会是一堆 `errorRate < 0.01` 字符串，
//	用户得自己找是哪条。
type HypothesisRule struct {
	// Name 是人类可读的假设名，出现在 status 和 Event 里。
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// Expression 是 CEL 表达式，求值结果必须是 bool。
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Expression string `json:"expression"`
}

// FaultSpec 描述用哪种故障验证假设。
type FaultSpec struct {
	Type FaultType `json:"type"`

	// ---- netem 参数 ----

	// +kubebuilder:validation:Pattern=`^[0-9]+ms$`
	// +optional
	Delay string `json:"delay,omitempty"`

	// +kubebuilder:validation:Pattern=`^[0-9]+ms$`
	// +optional
	Jitter string `json:"jitter,omitempty"`

	// Loss 是丢包率百分比 0-100。
	//
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	Loss float64 `json:"loss,omitempty"`

	// ---- podkill 参数 ----

	// GracePeriod 是 podkill 的宽限期秒数，默认 30。
	//
	// 默认 30 而不是 0：0 表示立即强杀，是比用户预期激进得多的行为。
	// 「用户没写」不能等于「用最激进的方式」。
	//
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=30
	// +optional
	GracePeriod int64 `json:"gracePeriod,omitempty"`
}

// ResilienceTestStatus 是控制器写入的观测结果。
//
// status 是这个项目的「产品」——用户看的就是它。
// 所以字段设计要回答：发生了什么、结论是什么、证据是什么。
type ResilienceTestStatus struct {
	// +optional
	Phase Phase `json:"phase,omitempty"`

	// +optional
	Verdict Verdict `json:"verdict,omitempty"`

	// ObservedGeneration 记录本次状态对应的 spec 版本。
	//
	// 这是 K8s 控制器的标准做法：用户改了 spec 后 generation 会递增，
	// 控制器发现 status.observedGeneration < metadata.generation
	// 就知道「有未处理的新配置」，应该重新跑一遍。
	//
	// 没有这个字段，用户改了假设但实验不重跑，就会看到过期结果。
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Baseline 是注入前的基线数据。
	// +optional
	Baseline *MetricsSnapshot `json:"baseline,omitempty"`

	// DuringFault 是故障期间的最后一次快照（或最差快照）。
	// +optional
	DuringFault *MetricsSnapshot `json:"duringFault,omitempty"`

	// HypothesisResults 是每条假设的逐项结果。
	// +optional
	HypothesisResults []HypothesisResult `json:"hypothesisResults,omitempty"`

	// InjectedPods 记录实际被注入的 Pod 名。
	// finalizer 清理时要用它。
	// +optional
	InjectedPods []string `json:"injectedPods,omitempty"`

	// BreachSince 记录「假设首次被违反」的时刻，用于区分
	// 偶发抖动和持续违反。
	//
	// 为什么不直接用计数器：
	//
	//	计数器活在内存里，controller 重启就清零，中止会被推迟一个窗口；
	//	而时间戳存在 status 里，重启后还能接着算。
	//
	// 语义：
	//
	//	nil            → 假设当前成立（或尚未违反过）
	//	非 nil 且很新  → 刚发现违反，还在确认窗口内
	//	非 nil 且很旧  → 持续违反，超窗即中止
	//
	// 假设重新成立时【必须清零】。这是「持续违反」和「累计违反」
	// 的分界线：不清零的话，一小时里偶发三次抖动就会被判成不达标。
	// +optional
	BreachSince *metav1.Time `json:"breachSince,omitempty"`

	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`

	// Message 是给用户看的结论说明。
	// +optional
	Message string `json:"message,omitempty"`

	// Conditions 是标准的 K8s 状态条件，方便其他工具消费。
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// MetricsSnapshot 是某一时刻的观测聚合结果。
//
// 存储聚合值而不是原始样本：status 是 etcd 里的数据，
// 存几千个采样点会让对象膨胀到几百 KB，拖慢 API Server。
type MetricsSnapshot struct {
	// +optional
	ErrorRate float64 `json:"errorRate"`

	// +optional
	LatencyP50 float64 `json:"latencyP50"`

	// LatencyP90 是第 90 百分位延迟（毫秒）。
	//
	// 为什么 P90 值得单独存：P99 只有 1% 的样本，样本量 < 100 时
	// 它实际上就是「最大值」，波动极大；P90 在同样样本量下稳定得多。
	// W3 的 stats.sh 一直输出 P90，Go 侧漏了它，导致两边口径对不上。
	// +optional
	LatencyP90 float64 `json:"latencyP90"`

	// +optional
	LatencyP99 float64 `json:"latencyP99"`

	// +optional
	LatencyMax float64 `json:"latencyMax"`

	// LatencyMean 是成功样本的平均值（毫秒）。
	//
	// 均值和分位数回答的是不同问题：均值对长尾敏感（一个 2.7s 的样本
	// 能把均值从 0.8 拉到 1.5），而 P50 不受影响。两个一起看，
	// 才能区分「整体变慢」和「只有少数请求变慢」。
	// +optional
	LatencyMean float64 `json:"latencyMean"`

	// +optional
	SampleCount int `json:"sampleCount"`

	// SuccessCount / FailureCount 把 SampleCount 拆开。
	//
	// 只有 ErrorRate 不够：0.01 可能是「100 个里 1 个失败」，
	// 也可能是「5 个里 0.05 个」——后者根本不存在，说明数据有问题。
	// 分开存之后，用户能一眼看出「这个错误率的分母是多少」。
	// +optional
	SuccessCount int `json:"successCount"`

	// +optional
	FailureCount int `json:"failureCount"`

	// TransportFailures 是传输层失败数（连不上、超时、连接重置）。
	//
	// 和 FailureCount 分开统计，因为两者的诊断含义完全不同：
	//
	//	TransportFailures > 0 → 网络或服务不可达（可能是我们要注入的故障）
	//	HTTPFailures > 0      → 网络通，但应用返回了 4xx/5xx
	//
	// 混在一起统计，看报告的人无法区分「服务挂了」和「服务在报错」。
	// +optional
	TransportFailures int `json:"transportFailures"`

	// HTTPFailures 是应用层失败数（状态码 >= 400）。
	// +optional
	HTTPFailures int `json:"httpFailures"`

	// +optional
	ReadyReplicas int32 `json:"readyReplicas"`

	// +optional
	At *metav1.Time `json:"at,omitempty"`
}

// HypothesisResult 是单条假设的判定结果。
type HypothesisResult struct {
	Name string `json:"name"`

	Expression string `json:"expression"`

	// Passed 是否通过。
	Passed bool `json:"passed"`

	// Actual 是求值时各变量的实际值，便于用户理解为什么失败。
	// 只存被表达式用到的变量可以省空间，但全存更利于排查。
	// +optional
	Actual map[string]string `json:"actual,omitempty"`

	// Message 解释失败原因（如「变量 errorRate 不存在」）。
	// +optional
	Message string `json:"message,omitempty"`
}
