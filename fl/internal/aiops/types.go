// Package aiops 是 FaultLab 的 AI 异常运营闭环：
//
//	检测异常 → 自动截取证据 → 交给模型分析 → 选择受控修复工具 → 产出事件报告
//
// 设计边界（和 README 的 AIOps 章节对应）：
//
//  1. 检测与证据采集是平台自己的事。模型不持有 Kubernetes 客户端，
//     也不能通过 tool call 去“再查一下”；它只收到一份在告警时刻冻结的
//     Evidence。这样报告可复现、延迟可控，也不会出现模型自己把集群查挂。
//  2. 修复动作走白名单工具注册表，不是 shell，也不是任意 kubectl。
//     每个动作都有 namespace 白名单、目标归属校验和风险级别；自动执行
//     只允许 low risk，默认关闭，人工确认是主路径。
//  3. 报告落盘为 Markdown + JSON，dashboard 直接读；dashboard 进程挂了
//     不会影响 controller 正在跑的实验。
package aiops

import (
	"strings"
	"time"
)

// Severity 是告警/事件的严重度。critical 表示服务已经不可用或正在反复崩溃；
// warning 表示有异常但还有余量；info 用于降噪后的记录。
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityWarning  Severity = "warning"
	SeverityInfo     Severity = "info"
)

// ParseSeverity 宽容地接收模型返回的大小写/别名。
func ParseSeverity(s string) Severity {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "critical", "fatal", "high", "p0", "p1":
		return SeverityCritical
	case "warning", "warn", "medium", "p2":
		return SeverityWarning
	default:
		return SeverityInfo
	}
}

// Rank 用于取一组告警里的最高严重度。
func (s Severity) Rank() int {
	switch s {
	case SeverityCritical:
		return 3
	case SeverityWarning:
		return 2
	default:
		return 1
	}
}

// IncidentStatus 是事件的生命周期。它刻意比实验状态机简单：
// 事件是“运营对象”，不是需要严格幂等的控制器，允许人工忽略和重新分析。
type IncidentStatus string

const (
	StatusNew              IncidentStatus = "new"               // 刚创建，还没开始采集
	StatusCollecting       IncidentStatus = "collecting"        // 正在截取证据
	StatusAnalyzing        IncidentStatus = "analyzing"         // 正在调用模型（或规则引擎）
	StatusAwaitingApproval IncidentStatus = "awaiting_approval" // 有修复建议，等待人工确认
	StatusMonitoring       IncidentStatus = "monitoring"        // 报告已出，但没有可执行动作，持续观察
	StatusRemediating      IncidentStatus = "remediating"       // 正在执行修复
	StatusVerifying        IncidentStatus = "verifying"         // 修复已执行，等待恢复确认
	StatusResolved         IncidentStatus = "resolved"          // 异常已消失
	StatusIgnored          IncidentStatus = "ignored"           // 人工忽略（降噪）
	StatusFailed           IncidentStatus = "failed"            // 证据/分析失败，需人工处理
)

// IsOpen 表示这个事件还会占用 dedup key。resolved/ignored/failed 都允许
// 同一个 key 在冷却期后重新开新事件。
func (s IncidentStatus) IsOpen() bool {
	switch s {
	case StatusResolved, StatusIgnored, StatusFailed:
		return false
	default:
		return true
	}
}

// Target 是事件归属的资源。告警按 Deployment 聚合，所以 Pod 级异常
// 也会落成 Deployment target；没有控制器的裸 Pod 才用 Pod target。
type Target struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

func (t Target) String() string {
	if t.Namespace == "" {
		return t.Kind + "/" + t.Name
	}
	return t.Kind + "/" + t.Namespace + "/" + t.Name
}

// Alert 是一次检测到的异常。Count 是连续扫描命中的次数，
// 不是 Kubernetes Event 的 count —— 两者别混。
type Alert struct {
	Key        string    `json:"key"`
	TargetKind string    `json:"targetKind"`
	Namespace  string    `json:"namespace,omitempty"`
	TargetName string    `json:"targetName"`
	Pod        string    `json:"pod,omitempty"`
	Reason     string    `json:"reason"`
	Message    string    `json:"message"`
	Severity   Severity  `json:"severity"`
	Count      int       `json:"count"`
	FirstSeen  time.Time `json:"firstSeen"`
	LastSeen   time.Time `json:"lastSeen"`
}

// ContainerEvidence 是容器级状态，CrashLoopBackOff 的第一现场。
type ContainerEvidence struct {
	Name     string `json:"name"`
	Image    string `json:"image,omitempty"`
	State    string `json:"state"`
	Reason   string `json:"reason,omitempty"`
	Ready    bool   `json:"ready"`
	Restarts int32  `json:"restarts"`
}

// PodEvidence 是被影响 Pod 的快照。
type PodEvidence struct {
	Name       string              `json:"name"`
	Namespace  string              `json:"namespace"`
	Node       string              `json:"node,omitempty"`
	Phase      string              `json:"phase"`
	Ready      bool                `json:"ready"`
	Restarts   int32               `json:"restarts"`
	AgeSeconds int64               `json:"ageSeconds"`
	Labels     map[string]string   `json:"labels,omitempty"`
	Containers []ContainerEvidence `json:"containers,omitempty"`
}

// WorkloadEvidence 是目标 Deployment 的期望/实际对比。
type WorkloadEvidence struct {
	Kind       string   `json:"kind"`
	Namespace  string   `json:"namespace"`
	Name       string   `json:"name"`
	Desired    int32    `json:"desired"`
	Ready      int32    `json:"ready"`
	Available  int32    `json:"available"`
	Image      string   `json:"image,omitempty"`
	Selector   string   `json:"selector,omitempty"`
	Revision   string   `json:"revision,omitempty"`
	Revisions  int      `json:"revisions"`
	Conditions []string `json:"conditions,omitempty"`
}

// EventEvidence 是截取到的 Kubernetes Event。
type EventEvidence struct {
	Time    time.Time `json:"time"`
	Type    string    `json:"type"`
	Reason  string    `json:"reason"`
	Object  string    `json:"object"`
	Message string    `json:"message"`
	Count   int32     `json:"count"`
}

// LogEvidence 是容器日志尾部，可能包含业务数据；发送给模型前会截断。
type LogEvidence struct {
	Pod       string `json:"pod"`
	Container string `json:"container"`
	Previous  bool   `json:"previous"`
	Text      string `json:"text,omitempty"`
	Error     string `json:"error,omitempty"`
}

// MetricEvidence 是关联实验的观测值，让模型能区分“故障注入”与“真实故障”。
type MetricEvidence struct {
	ErrorRate  float64 `json:"errorRate"`
	LatencyP50 float64 `json:"latencyP50"`
	LatencyP90 float64 `json:"latencyP90"`
	LatencyP99 float64 `json:"latencyP99"`
	LatencyMax float64 `json:"latencyMax"`
	Samples    int     `json:"samples"`
	Success    int     `json:"success"`
	Failure    int     `json:"failure"`
}

// ExperimentEvidence 是与事件相关的 ResilienceTest 摘要。
type ExperimentEvidence struct {
	Name        string          `json:"name"`
	Namespace   string          `json:"namespace"`
	Phase       string          `json:"phase"`
	Verdict     string          `json:"verdict,omitempty"`
	Target      string          `json:"target,omitempty"`
	Fault       string          `json:"fault,omitempty"`
	Duration    string          `json:"duration,omitempty"`
	Message     string          `json:"message,omitempty"`
	BreachSince *time.Time      `json:"breachSince,omitempty"`
	StartedAt   *time.Time      `json:"startedAt,omitempty"`
	CompletedAt *time.Time      `json:"completedAt,omitempty"`
	Baseline    *MetricEvidence `json:"baseline,omitempty"`
	DuringFault *MetricEvidence `json:"duringFault,omitempty"`
}

// ClusterEvidence 是分析时的集群上下文。
type ClusterEvidence struct {
	Context    string `json:"context,omitempty"`
	Version    string `json:"version,omitempty"`
	Nodes      int    `json:"nodes"`
	NodesReady int    `json:"nodesReady"`
}

// Evidence 是“告警时刻冻结”的证据包。模型只能读它，不能再查集群。
type Evidence struct {
	CollectedAt time.Time            `json:"collectedAt"`
	Cluster     ClusterEvidence      `json:"cluster"`
	Workload    *WorkloadEvidence    `json:"workload,omitempty"`
	Pods        []PodEvidence        `json:"pods,omitempty"`
	Events      []EventEvidence      `json:"events,omitempty"`
	Logs        []LogEvidence        `json:"logs,omitempty"`
	Experiments []ExperimentEvidence `json:"experiments,omitempty"`
	Notes       []string             `json:"notes,omitempty"`
}

// TokenUsage 记录模型消耗，报告里要能审计成本。
type TokenUsage struct {
	PromptTokens     int `json:"promptTokens,omitempty"`
	CompletionTokens int `json:"completionTokens,omitempty"`
	TotalTokens      int `json:"totalTokens,omitempty"`
}

// ProposedAction 是模型建议（或规则引擎建议）的一个修复动作。
// 它先是一个“提案”，经策略校验后才进入 running。
type ProposedAction struct {
	ID         string         `json:"id"`
	Tool       string         `json:"tool"`
	Args       map[string]any `json:"args,omitempty"`
	Reason     string         `json:"reason,omitempty"`
	Risk       string         `json:"risk,omitempty"`
	Status     string         `json:"status"` // proposed / approved / running / succeeded / failed / skipped
	Result     string         `json:"result,omitempty"`
	Error      string         `json:"error,omitempty"`
	StartedAt  *time.Time     `json:"startedAt,omitempty"`
	FinishedAt *time.Time     `json:"finishedAt,omitempty"`
}

// Diagnosis 是模型/规则引擎的结构化输出。
type Diagnosis struct {
	Summary       string           `json:"summary"`
	RootCause     string           `json:"rootCause"`
	Impact        string           `json:"impact,omitempty"`
	Severity      Severity         `json:"severity"`
	Confidence    float64          `json:"confidence"`
	EvidenceRefs  []string         `json:"evidenceRefs,omitempty"`
	Actions       []ProposedAction `json:"actions,omitempty"`
	Verification  string           `json:"verification,omitempty"`
	FollowUps     []string         `json:"followUps,omitempty"`
	Source        string           `json:"source"` // llm | rules
	Model         string           `json:"model,omitempty"`
	Usage         TokenUsage       `json:"usage,omitempty"`
	PromptVersion string           `json:"promptVersion,omitempty"`
}

// Incident 是持久化的运营对象，包含证据、诊断、动作和最终报告。
type Incident struct {
	ID             string           `json:"id"`
	Key            string           `json:"key"`
	Status         IncidentStatus   `json:"status"`
	Severity       Severity         `json:"severity"`
	Target         Target           `json:"target"`
	Alerts         []Alert          `json:"alerts"`
	Evidence       *Evidence        `json:"evidence,omitempty"`
	Diagnosis      *Diagnosis       `json:"diagnosis,omitempty"`
	Actions        []ProposedAction `json:"actions,omitempty"`
	Report         string           `json:"report,omitempty"`
	Summary        string           `json:"summary,omitempty"`
	RootCause      string           `json:"rootCause,omitempty"`
	Confidence     float64          `json:"confidence,omitempty"`
	AnalysisSource string           `json:"analysisSource,omitempty"`
	AnalysisError  string           `json:"analysisError,omitempty"`
	Verification   string           `json:"verification,omitempty"`
	CreatedAt      time.Time        `json:"createdAt"`
	UpdatedAt      time.Time        `json:"updatedAt"`
	FirstSeen      time.Time        `json:"firstSeen"`
	LastSeen       time.Time        `json:"lastSeen"`
	// MissedScans 是连续未命中次数。一次 Detector 抖动不应把仍在故障中的
	// 事件判成 resolved，所以至少连续 3 次未命中才关闭。
	MissedScans   int        `json:"missedScans,omitempty"`
	ResolvedAt    *time.Time `json:"resolvedAt,omitempty"`
	IgnoredReason string     `json:"ignoredReason,omitempty"`
}

// PendingActions 返回还没执行的动作，前端据此决定是否显示“执行修复”。
func (i *Incident) PendingActions() []ProposedAction {
	out := make([]ProposedAction, 0, len(i.Actions))
	for _, a := range i.Actions {
		if a.Status == "" || a.Status == "proposed" || a.Status == "approved" {
			out = append(out, a)
		}
	}
	return out
}

// IncidentSummary 是列表页的轻量投影，不携带日志和报告正文。
type IncidentSummary struct {
	ID             string         `json:"id"`
	Key            string         `json:"key"`
	Status         IncidentStatus `json:"status"`
	Severity       Severity       `json:"severity"`
	Target         Target         `json:"target"`
	Summary        string         `json:"summary,omitempty"`
	RootCause      string         `json:"rootCause,omitempty"`
	Confidence     float64        `json:"confidence,omitempty"`
	AnalysisSource string         `json:"analysisSource,omitempty"`
	AlertCount     int            `json:"alertCount"`
	ActionCount    int            `json:"actionCount"`
	PendingActions int            `json:"pendingActions"`
	CreatedAt      time.Time      `json:"createdAt"`
	UpdatedAt      time.Time      `json:"updatedAt"`
	ResolvedAt     *time.Time     `json:"resolvedAt,omitempty"`
}

// Counts 是状态栏的聚合。
type Counts struct {
	Total    int `json:"total"`
	Open     int `json:"open"`
	Awaiting int `json:"awaiting"`
	Resolved int `json:"resolved"`
	Ignored  int `json:"ignored"`
	Failed   int `json:"failed"`
}

// Status 是 GET /api/v1/aiops 的运营状态。
type Status struct {
	Enabled        bool       `json:"enabled"`
	Mode           string     `json:"mode"` // live | demo
	Provider       string     `json:"provider,omitempty"`
	Model          string     `json:"model,omitempty"`
	BaseURL        string     `json:"baseURL,omitempty"`
	HasAPIKey      bool       `json:"hasApiKey"`
	AutoRemediate  bool       `json:"autoRemediate"`
	Namespaces     []string   `json:"namespaces"`
	IntervalSecond int        `json:"intervalSeconds"`
	DataDir        string     `json:"dataDir,omitempty"`
	StartedAt      *time.Time `json:"startedAt,omitempty"`
	LastScanAt     *time.Time `json:"lastScanAt,omitempty"`
	Scanning       bool       `json:"scanning"`
	LastError      string     `json:"lastError,omitempty"`
	Counts         Counts     `json:"counts"`
}

// ActionSpec 是修复工具目录，会原样进入 prompt，让模型只能在白名单里选。
type ActionSpec struct {
	Tool        string      `json:"tool"`
	Title       string      `json:"title"`
	Description string      `json:"description"`
	Risk        string      `json:"risk"`
	AutoAllowed bool        `json:"autoAllowed"`
	Params      []ParamSpec `json:"params,omitempty"`
}

// ParamSpec 描述动作参数，帮助模型生成合法 args。
type ParamSpec struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Required    bool   `json:"required"`
	Description string `json:"description,omitempty"`
}
