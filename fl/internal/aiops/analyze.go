package aiops

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// PromptVersion 会写进报告元数据：模型/prompt 换版本后，历史报告仍可追溯。
const PromptVersion = "faultlab-aiops-v1"

// LLMConfig 是 OpenAI-compatible 接口的配置。
// DeepSeek / OpenAI / vLLM / Ollama 都走同一套 /chat/completions。
type LLMConfig struct {
	BaseURL     string
	APIKey      string
	Model       string
	Timeout     time.Duration
	MaxTokens   int
	Temperature float64
}

func (c LLMConfig) Enabled() bool {
	return strings.TrimSpace(c.BaseURL) != "" && strings.TrimSpace(c.APIKey) != "" && strings.TrimSpace(c.Model) != ""
}

func (c LLMConfig) withDefaults() LLMConfig {
	c.BaseURL = strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	c.Model = strings.TrimSpace(c.Model)
	c.APIKey = strings.TrimSpace(c.APIKey)
	if c.Timeout <= 0 {
		c.Timeout = 60 * time.Second
	}
	if c.MaxTokens <= 0 {
		// 证据包本身约 3k tokens，诊断 JSON（含根因和动作）已实测到 1.1k+。
		// 1200 会在镜像故障这类长根因上截断 JSON；上限不是实际消耗，给足余量。
		c.MaxTokens = 3000
	}
	if c.Temperature <= 0 {
		c.Temperature = 0.1
	}
	return c
}

// LLMAnalyzer 只做一件事：把冻结证据 + 动作目录拼成 prompt，调用模型，
// 解析结构化 JSON。它不持有 Kubernetes client，也不提供 tool call。
type LLMAnalyzer struct {
	cfg    LLMConfig
	client *http.Client
}

func NewLLMAnalyzer(cfg LLMConfig) *LLMAnalyzer {
	cfg = cfg.withDefaults()
	return &LLMAnalyzer{cfg: cfg, client: &http.Client{Timeout: cfg.Timeout}}
}

func (a *LLMAnalyzer) Name() string { return "llm:" + a.cfg.Model }

// Analyze 返回结构化诊断。HTTP/解析错误会由 engine 回退到规则引擎，
// 并把错误写进 Incident.AnalysisError，绝不静默。
func (a *LLMAnalyzer) Analyze(ctx context.Context, inc *Incident) (*Diagnosis, error) {
	userPrompt, err := buildUserPrompt(inc)
	if err != nil {
		return nil, err
	}
	req := chatRequest{
		Model: a.cfg.Model,
		Messages: []chatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
		Temperature:    a.cfg.Temperature,
		MaxTokens:      a.cfg.MaxTokens,
		ResponseFormat: &responseFormat{Type: "json_object"},
	}
	raw, usage, err := a.chat(ctx, req)
	if err != nil {
		// 一些自建/本地 OpenAI-compatible 服务不认 response_format；
		// 只在这一个字段上失败时去掉它重试一次。
		if strings.Contains(err.Error(), "response_format") {
			req.ResponseFormat = nil
			raw, usage, err = a.chat(ctx, req)
		}
		if err != nil {
			return nil, err
		}
	}

	diag, err := parseDiagnosis(raw)
	if err != nil {
		return nil, fmt.Errorf("%w；模型原始输出=%q", err, shorten(raw, 300))
	}
	diag.Source = "llm"
	diag.Model = a.cfg.Model
	diag.Usage = usage
	diag.PromptVersion = PromptVersion
	return diag, nil
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type responseFormat struct {
	Type string `json:"type"`
}

type chatRequest struct {
	Model          string          `json:"model"`
	Messages       []chatMessage   `json:"messages"`
	Temperature    float64         `json:"temperature"`
	MaxTokens      int             `json:"max_tokens,omitempty"`
	ResponseFormat *responseFormat `json:"response_format,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (a *LLMAnalyzer) chat(ctx context.Context, req chatRequest) (string, TokenUsage, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return "", TokenUsage{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, chatURL(a.cfg.BaseURL), bytes.NewReader(body))
	if err != nil {
		return "", TokenUsage{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+a.cfg.APIKey)

	resp, err := a.client.Do(httpReq)
	if err != nil {
		return "", TokenUsage{}, fmt.Errorf("调用模型失败: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", TokenUsage{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", TokenUsage{}, fmt.Errorf("模型返回 HTTP %d: %s", resp.StatusCode, shorten(string(raw), 400))
	}
	var out chatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", TokenUsage{}, fmt.Errorf("模型响应不是 JSON: %w", err)
	}
	if out.Error != nil && out.Error.Message != "" {
		return "", TokenUsage{}, fmt.Errorf("模型错误: %s", out.Error.Message)
	}
	if len(out.Choices) == 0 {
		return "", TokenUsage{}, fmt.Errorf("模型没有返回 choices")
	}
	if out.Choices[0].FinishReason == "length" {
		return "", TokenUsage{
			PromptTokens:     out.Usage.PromptTokens,
			CompletionTokens: out.Usage.CompletionTokens,
			TotalTokens:      out.Usage.TotalTokens,
		}, fmt.Errorf("模型输出达到 max_tokens 上限（finish_reason=length）")
	}
	return out.Choices[0].Message.Content, TokenUsage{
		PromptTokens:     out.Usage.PromptTokens,
		CompletionTokens: out.Usage.CompletionTokens,
		TotalTokens:      out.Usage.TotalTokens,
	}, nil
}

func chatURL(base string) string {
	b := strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasSuffix(b, "/chat/completions") {
		return b
	}
	if strings.HasSuffix(b, "/v1") {
		return b + "/chat/completions"
	}
	return b + "/v1/chat/completions"
}

type rawDiagnosis struct {
	Summary      string      `json:"summary"`
	RootCause    string      `json:"rootCause"`
	Impact       string      `json:"impact"`
	Severity     string      `json:"severity"`
	Confidence   float64     `json:"confidence"`
	EvidenceRefs []string    `json:"evidenceRefs"`
	Actions      []rawAction `json:"actions"`
	Verification string      `json:"verification"`
	FollowUps    []string    `json:"followUps"`
}

type rawAction struct {
	Tool   string         `json:"tool"`
	Args   map[string]any `json:"args"`
	Reason string         `json:"reason"`
	Risk   string         `json:"risk"`
}

func parseDiagnosis(content string) (*Diagnosis, error) {
	payload := extractJSON(content)
	if payload == "" {
		return nil, fmt.Errorf("模型输出里没有 JSON 对象")
	}
	var raw rawDiagnosis
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		return nil, fmt.Errorf("解析模型 JSON 失败: %w", err)
	}
	if strings.TrimSpace(raw.Summary) == "" {
		return nil, fmt.Errorf("模型输出缺少 summary")
	}
	if strings.TrimSpace(raw.RootCause) == "" {
		return nil, fmt.Errorf("模型输出缺少 rootCause")
	}
	conf := raw.Confidence
	if conf < 0 {
		conf = 0
	}
	if conf > 1 {
		conf = 1
	}
	diag := &Diagnosis{
		Summary:       strings.TrimSpace(raw.Summary),
		RootCause:     strings.TrimSpace(raw.RootCause),
		Impact:        strings.TrimSpace(raw.Impact),
		Severity:      ParseSeverity(raw.Severity),
		Confidence:    conf,
		EvidenceRefs:  cleanList(raw.EvidenceRefs, 12),
		Verification:  strings.TrimSpace(raw.Verification),
		FollowUps:     cleanList(raw.FollowUps, 8),
		PromptVersion: PromptVersion,
	}
	for _, ra := range raw.Actions {
		if len(diag.Actions) >= 3 {
			break
		}
		if spec, ok := lookupAction(ra.Tool); ok {
			risk := strings.ToLower(strings.TrimSpace(ra.Risk))
			if risk != "low" && risk != "medium" && risk != "high" {
				risk = spec.Risk
			}
			diag.Actions = append(diag.Actions, ProposedAction{
				Tool:   spec.Tool,
				Args:   normalizeArgs(ra.Args),
				Reason: strings.TrimSpace(ra.Reason),
				Risk:   risk,
				Status: "proposed",
			})
		}
	}
	return diag, nil
}

func extractJSON(content string) string {
	s := strings.TrimSpace(content)
	if strings.HasPrefix(s, "```") {
		if i := strings.Index(s, "\n"); i >= 0 {
			s = s[i+1:]
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	}
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start < 0 || end <= start {
		return ""
	}
	return s[start : end+1]
}

func cleanList(in []string, max int) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s != "" {
			out = append(out, s)
		}
		if len(out) >= max {
			break
		}
	}
	return out
}

func normalizeArgs(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		switch t := v.(type) {
		case string:
			out[k] = strings.TrimSpace(t)
		case float64:
			out[k] = t
		case bool:
			out[k] = t
		default:
			b, _ := json.Marshal(t)
			out[k] = string(b)
		}
	}
	return out
}

const systemPrompt = `你是 FaultLab 的 SRE 事件分析器。

你收到的是一份在告警发生瞬间由平台自动截取的、已经冻结的证据包。你不能调用任何工具，不能要求平台再查一次，也不能假设证据之外还有数据。你只能基于证据包回答。

你的任务：
1. 判断最可能的根因（rootCause），区分“计划内故障实验造成的预期异常”和“真实故障”。
2. 给出影响面（impact）、严重度（severity）和置信度（confidence，0-1）。
3. 从给定的修复工具目录中选择最多 3 个动作；如果没有安全动作，actions 返回空数组。
4. 给出验证方式（verification）和后续建议（followUps）。

硬性规则：
- 只能操作证据里出现过的 namespace/name；不得编造资源名。
- 不得返回 shell、kubectl、exec、delete namespace、修改 RBAC 等目录之外的动作。
- 证据不足时降低 confidence 并减少动作，不要为了“显得有用”而编造。
- 只输出一个 JSON 对象，不要 Markdown、不要解释、不要代码围栏。

JSON 结构：
{
  "summary": "一句话结论，中文",
  "rootCause": "根因分析，引用具体告警/日志/事件",
  "impact": "影响面",
  "severity": "critical|warning|info",
  "confidence": 0.0,
  "evidenceRefs": ["alert:...", "log:pod/container"],
  "actions": [
    {"tool": "工具名", "args": {"namespace":"...","name":"..."}, "reason": "为什么", "risk": "low|medium|high"}
  ],
  "verification": "执行后如何确认恢复",
  "followUps": ["后续建议"]
}`

func buildUserPrompt(inc *Incident) (string, error) {
	payload := map[string]any{
		"now":      time.Now().UTC().Format(time.RFC3339),
		"target":   inc.Target,
		"alerts":   inc.Alerts,
		"evidence": inc.Evidence,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	catalog, err := json.Marshal(ActionCatalog())
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("事件目标：")
	b.WriteString(inc.Target.String())
	b.WriteString("\n\n证据包（JSON）：\n")
	b.Write(body)
	b.WriteString("\n\n可用修复工具目录（只能从这里选）：\n")
	b.Write(catalog)
	b.WriteString("\n\n提醒：证据已冻结；修复动作会由平台做 namespace 白名单和目标归属校验。")
	return b.String(), nil
}

// FallbackDiagnosis 是无模型/模型失败时的确定性分析。
// 它不是“假装 AI”：报告和 UI 会明确标注 source=rules。
func FallbackDiagnosis(inc *Incident) *Diagnosis {
	sev := SeverityInfo
	reasons := make([]string, 0, len(inc.Alerts))
	for _, a := range inc.Alerts {
		if a.Severity.Rank() > sev.Rank() {
			sev = a.Severity
		}
		reasons = append(reasons, a.Reason)
	}
	has := func(reason string) bool {
		for _, r := range reasons {
			if r == reason {
				return true
			}
		}
		return false
	}

	d := &Diagnosis{
		Severity:     sev,
		Confidence:   0.62,
		Source:       "rules",
		Verification: "观察 Pod Ready、Deployment availableReplicas 与告警是否消失",
		FollowUps: []string{
			"核对证据中的 Pod 事件与容器日志，确认根因不是配置变更或依赖故障",
		},
	}
	var actions []ProposedAction

	switch {
	case has("HypothesisBreach"):
		d.Summary = "故障实验已确认违反假设，目标服务在注入期间不满足承诺。"
		d.RootCause = "ResilienceTest 的 BreachSince 已置位，说明观测窗口内持续违反假设；当前故障仍在注入。"
		d.Impact = "目标工作负载在实验期间可能持续返回错误或高延迟。"
		ns, name := inc.Target.Namespace, inc.Target.Name
		if inc.Evidence != nil {
			for _, e := range inc.Evidence.Experiments {
				if e.Name == inc.Target.Name && e.Namespace == inc.Target.Namespace {
					ns, name = e.Namespace, e.Name
					break
				}
			}
		}
		actions = append(actions, newAction("stop_resilience_test", map[string]any{"namespace": ns, "name": name},
			"停止实验，让 controller 的 finalizer 撤销故障注入", "low"))
	case has("CrashLoopBackOff") || has("ContainerError") || has("OOMKilled") || has("HighRestartCount") || has("DeploymentUnavailable") || has("ReplicasNotReady") || has("RolloutStalled"):
		d.Summary = "目标工作负载处于不健康状态，容器反复退出或副本不可用。"
		d.RootCause = "从 Pod 状态/日志看，容器未能稳定启动或持续被重启；常见原因是启动配置错误、依赖不可用、镜像/资源限制不匹配。"
		d.Impact = "Deployment 可用副本下降，可能影响服务可用性。"
		if inc.Evidence != nil && inc.Evidence.Workload != nil {
			w := inc.Evidence.Workload
			d.Summary = fmt.Sprintf("%s/%s 可用副本 %d/%d，检测到 %s。",
				w.Namespace, w.Name, w.Ready, w.Desired, primaryAlertReason(inc))
			d.Impact = fmt.Sprintf("Deployment 可用副本 %d/%d，当前可用 %d。", w.Ready, w.Desired, w.Available)
			if len(inc.Alerts) > 0 {
				d.RootCause = "告警：" + strings.TrimSpace(inc.Alerts[0].Message) + "。"
			}
			if line := lastLogSnippet(inc.Evidence); line != "" {
				d.RootCause += "容器日志尾部：" + line
			}
			if w.Revisions > 1 {
				actions = append(actions, newAction("rollback_deployment", map[string]any{"namespace": w.Namespace, "name": w.Name},
					"工作负载有历史版本，回滚到上一个 ReplicaSet 模板通常比反复重启更有效", "medium"))
			} else {
				actions = append(actions, newAction("restart_deployment", map[string]any{"namespace": w.Namespace, "name": w.Name},
					"没有可回滚版本时，先滚动重启以排除瞬时故障", "low"))
			}
		} else {
			actions = append(actions, newAction("restart_deployment", map[string]any{"namespace": inc.Target.Namespace, "name": inc.Target.Name},
				"目标疑似 Deployment，先滚动重启", "low"))
		}
	case has("ImagePullBackOff") || has("ErrImagePull"):
		d.Summary = "容器镜像无法拉取，Pod 无法启动。"
		d.RootCause = "kubelet 拉取镜像失败；常见原因是镜像名/标签错误、私有仓库凭据缺失或仓库不可达。"
		d.Impact = "目标副本无法启动，服务容量下降。"
		d.FollowUps = append(d.FollowUps, "检查 image、imagePullSecrets 与仓库网络连通性；不要用重启掩盖镜像问题")
	case has("CreateContainerConfigError") || has("RunContainerError"):
		d.Summary = "容器配置错误，kubelet 无法创建/启动容器。"
		d.RootCause = "容器配置引用了不存在的 ConfigMap/Secret，或命令/参数不合法。"
		d.Impact = "目标副本无法启动。"
		d.FollowUps = append(d.FollowUps, "检查 ConfigMap/Secret 引用与容器 command/args；修复配置后再滚动重启")
	case has("NodeNotReady") || has("NodePressure"):
		d.Summary = "节点不可用或处于资源压力状态。"
		d.RootCause = "Node Ready 条件异常或存在 Memory/Disk/PID pressure；这不是单个工作负载能自动修复的问题。"
		d.Impact = "节点上的 Pod 可能被驱逐或无法调度。"
		d.FollowUps = append(d.FollowUps, "先检查节点 kubelet/容器运行时与磁盘/内存，再决定是否迁移工作负载")
	case has("Pending") || has("ContainerCreating") || has("NotReady"):
		d.Summary = "Pod 未能进入 Ready 状态，服务容量可能不足。"
		d.RootCause = "调度失败、容器创建缓慢或 Readiness 探针失败；需要结合事件与日志确认。"
		d.Impact = "Deployment 可用副本可能低于期望。"
		if inc.Evidence != nil && inc.Evidence.Workload != nil {
			w := inc.Evidence.Workload
			actions = append(actions, newAction("restart_deployment", map[string]any{"namespace": w.Namespace, "name": w.Name},
				"先滚动重启，排除临时调度/探针抖动", "low"))
		}
	default:
		d.Summary = "检测到目标异常，但证据不足以给出确定性根因。"
		d.RootCause = "告警原因未匹配到已知规则，需要人工结合事件与日志判断。"
		d.Confidence = 0.4
	}
	for i := range actions {
		actions[i].ID = fmt.Sprintf("a%d", i+1)
	}
	d.Actions = actions
	return d
}

func primaryAlertReason(inc *Incident) string {
	if inc != nil && len(inc.Alerts) > 0 {
		return inc.Alerts[0].Reason
	}
	return "异常"
}

func lastLogSnippet(ev *Evidence) string {
	if ev == nil {
		return ""
	}
	// 优先 current 日志；previous 只是 kubelet 取不到旧容器日志时的兜底。
	for _, previous := range []bool{false, true} {
		for i := len(ev.Logs) - 1; i >= 0; i-- {
			l := ev.Logs[i]
			if l.Error != "" || l.Previous != previous {
				continue
			}
			lines := strings.Split(strings.TrimSpace(l.Text), "\n")
			for j := len(lines) - 1; j >= 0; j-- {
				line := strings.TrimSpace(lines[j])
				if line == "" || strings.Contains(line, "unable to retrieve container logs") {
					continue
				}
				return shorten(line, 180) + "（" + l.Pod + "/" + l.Container + "）"
			}
		}
	}
	return ""
}

func newAction(tool string, args map[string]any, reason, risk string) ProposedAction {
	if spec, ok := lookupAction(tool); ok {
		if risk == "" {
			risk = spec.Risk
		}
	}
	return ProposedAction{Tool: tool, Args: args, Reason: reason, Risk: risk, Status: "proposed"}
}
