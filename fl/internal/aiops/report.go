package aiops

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// BuildReport 生成事件报告（Markdown）。报告是“可带走的交付物”：
// 证据、诊断、动作、验证、元数据都写在同一个文件里，下载后不依赖 dashboard。
func BuildReport(inc *Incident) string {
	if inc == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("# 事件报告 · " + inc.ID + "\n\n")
	b.WriteString("> " + inc.Summary + "\n\n")
	b.WriteString("| 字段 | 值 |\n|---|---|\n")
	b.WriteString("| 状态 | " + statusLabel(inc.Status) + " |\n")
	b.WriteString("| 严重度 | " + string(inc.Severity) + " |\n")
	b.WriteString("| 目标 | `" + inc.Target.String() + "` |\n")
	b.WriteString("| 创建时间 | " + inc.CreatedAt.UTC().Format(time.RFC3339) + " |\n")
	b.WriteString("| 最后更新 | " + inc.UpdatedAt.UTC().Format(time.RFC3339) + " |\n")
	if inc.ResolvedAt != nil {
		b.WriteString("| 恢复时间 | " + inc.ResolvedAt.UTC().Format(time.RFC3339) + " |\n")
	}
	if inc.AnalysisSource != "" {
		b.WriteString("| 分析来源 | " + sourceLabel(inc.AnalysisSource) + " |\n")
	}
	if inc.AnalysisError != "" {
		b.WriteString("| 模型错误 | " + inc.AnalysisError + " |\n")
	}
	b.WriteString("\n")

	b.WriteString("## 1. 摘要\n\n")
	writeParagraph(&b, inc.Summary)
	if inc.RootCause != "" {
		b.WriteString("\n**根因判断**：" + inc.RootCause + "\n")
	}
	if inc.Confidence > 0 {
		b.WriteString(fmt.Sprintf("\n**置信度**：%.0f%%\n", inc.Confidence*100))
	}
	b.WriteString("\n")

	b.WriteString("## 2. 影响与时间线\n\n")
	if inc.Diagnosis != nil && inc.Diagnosis.Impact != "" {
		writeParagraph(&b, inc.Diagnosis.Impact)
	} else {
		b.WriteString("影响面待补充。\n")
	}
	b.WriteString("\n| 时间 | 事件 |\n|---|---|\n")
	b.WriteString("| " + inc.FirstSeen.UTC().Format("15:04:05") + " | 首次检测到异常 |\n")
	for _, a := range inc.Alerts {
		b.WriteString("| " + a.FirstSeen.UTC().Format("15:04:05") + " | " + escapeMD(a.Reason) + " · " + escapeMD(a.Message) + " |\n")
	}
	b.WriteString("| " + inc.UpdatedAt.UTC().Format("15:04:05") + " | 报告更新：" + statusLabel(inc.Status) + " |\n")
	b.WriteString("\n")

	b.WriteString("## 3. 证据（系统自动截取）\n\n")
	b.WriteString("> 证据在告警时刻冻结；模型拿到的就是这份内容，不能再调用工具查询。\n\n")
	if inc.Evidence == nil {
		b.WriteString("没有采集到证据。\n\n")
	} else {
		renderEvidence(&b, inc.Evidence)
	}

	b.WriteString("## 4. 根因分析\n\n")
	if inc.Diagnosis == nil {
		b.WriteString("没有诊断结果。\n\n")
	} else {
		d := inc.Diagnosis
		writeParagraph(&b, d.RootCause)
		if len(d.EvidenceRefs) > 0 {
			b.WriteString("\n**引用证据**：\n")
			for _, ref := range d.EvidenceRefs {
				b.WriteString("- `" + escapeMD(ref) + "`\n")
			}
		}
		b.WriteString("\n")
	}

	b.WriteString("## 5. 处置\n\n")
	if len(inc.Actions) == 0 {
		b.WriteString("没有执行/建议的修复动作；按策略保持观察或交给人工处理。\n\n")
	} else {
		b.WriteString("| # | 工具 | 风险 | 状态 | 结果 |\n|---|---|---|---|---|\n")
		for _, a := range inc.Actions {
			b.WriteString(fmt.Sprintf("| %s | `%s` | %s | %s | %s |\n",
				a.ID, a.Tool, a.Risk, actionStatusLabel(a.Status), escapeMD(firstNonEmpty(a.Result, a.Error, a.Reason))))
		}
		b.WriteString("\n")
	}

	b.WriteString("## 6. 验证\n\n")
	writeParagraph(&b, firstNonEmpty(inc.Verification, diagnosisVerification(inc)))
	b.WriteString("\n")

	b.WriteString("## 7. 后续建议\n\n")
	if inc.Diagnosis == nil || len(inc.Diagnosis.FollowUps) == 0 {
		b.WriteString("- 结合事件与日志继续排查。\n")
	} else {
		for _, f := range inc.Diagnosis.FollowUps {
			b.WriteString("- " + escapeMD(f) + "\n")
		}
	}
	b.WriteString("\n")

	b.WriteString("## 8. 分析元数据\n\n")
	b.WriteString("- 报告生成器：FaultLab AIOps\n")
	if inc.Diagnosis != nil {
		b.WriteString("- 分析来源：" + sourceLabel(inc.Diagnosis.Source) + "\n")
		if inc.Diagnosis.Model != "" {
			b.WriteString("- 模型：" + inc.Diagnosis.Model + "\n")
		}
		if inc.Diagnosis.PromptVersion != "" {
			b.WriteString("- Prompt：" + inc.Diagnosis.PromptVersion + "\n")
		}
		if inc.Diagnosis.Usage.TotalTokens > 0 {
			b.WriteString(fmt.Sprintf("- Token：prompt=%d completion=%d total=%d\n",
				inc.Diagnosis.Usage.PromptTokens, inc.Diagnosis.Usage.CompletionTokens, inc.Diagnosis.Usage.TotalTokens))
		}
	}
	b.WriteString("- 证据采集：" + inc.CreatedAt.UTC().Format(time.RFC3339) + "（告警时刻）\n")
	b.WriteString("\n---\n\n")
	b.WriteString("本报告由 FaultLab 自动生成；修复动作均经过白名单与目标归属校验。\n")
	return b.String()
}

func renderEvidence(b *strings.Builder, ev *Evidence) {
	if ev.Cluster.Nodes > 0 {
		b.WriteString(fmt.Sprintf("### 3.1 集群\n\n- context：`%s`\n- 版本：%s\n- 节点：%d Ready / %d\n\n",
			firstNonEmpty(ev.Cluster.Context, "unknown"), firstNonEmpty(ev.Cluster.Version, "unknown"),
			ev.Cluster.NodesReady, ev.Cluster.Nodes))
	}
	if ev.Workload != nil {
		w := ev.Workload
		b.WriteString("### 3.2 工作负载\n\n")
		b.WriteString(fmt.Sprintf("- `%s/%s`：Ready %d / Desired %d，Available %d，历史版本 %d\n",
			w.Namespace, w.Name, w.Ready, w.Desired, w.Available, w.Revisions))
		if w.Image != "" {
			b.WriteString("- 镜像：`" + w.Image + "`\n")
		}
		for _, c := range w.Conditions {
			b.WriteString("- Condition：" + escapeMD(c) + "\n")
		}
		b.WriteString("\n")
	}
	if len(ev.Pods) > 0 {
		b.WriteString("### 3.3 Pod\n\n")
		b.WriteString("| Pod | Phase | Ready | Restarts | 容器状态 |\n|---|---|---|---|---|\n")
		for _, p := range ev.Pods {
			var cs []string
			for _, c := range p.Containers {
				cs = append(cs, c.Name+":"+c.State+"/"+firstNonEmpty(c.Reason, "ok"))
			}
			b.WriteString(fmt.Sprintf("| `%s` | %s | %t | %d | %s |\n", p.Name, p.Phase, p.Ready, p.Restarts, escapeMD(strings.Join(cs, "; "))))
		}
		b.WriteString("\n")
	}
	if len(ev.Events) > 0 {
		b.WriteString("### 3.4 Event\n\n")
		b.WriteString("| 时间 | 类型 | 对象 | 次数 | 消息 |\n|---|---|---|---|---|\n")
		for i, e := range ev.Events {
			if i >= 15 {
				break
			}
			b.WriteString(fmt.Sprintf("| %s | %s | `%s` | %d | %s |\n",
				e.Time.UTC().Format("15:04:05"), e.Type, e.Object, e.Count, escapeMD(e.Message)))
		}
		b.WriteString("\n")
	}
	if len(ev.Logs) > 0 {
		b.WriteString("### 3.5 容器日志（尾部截断）\n\n")
		for _, l := range ev.Logs {
			label := l.Pod + "/" + l.Container
			if l.Previous {
				label += "（previous）"
			}
			b.WriteString("**" + label + "**\n\n")
			if l.Error != "" {
				b.WriteString("```text\n" + l.Error + "\n```\n\n")
				continue
			}
			b.WriteString("```text\n" + strings.ReplaceAll(l.Text, "```", "'''") + "\n```\n\n")
		}
	}
	if len(ev.Experiments) > 0 {
		b.WriteString("### 3.6 关联实验\n\n")
		for _, e := range ev.Experiments {
			b.WriteString(fmt.Sprintf("- `%s/%s`：phase=%s verdict=%s fault=%s\n",
				e.Namespace, e.Name, e.Phase, firstNonEmpty(e.Verdict, "-"), firstNonEmpty(e.Fault, "-")))
			if e.BreachSince != nil {
				b.WriteString("  - BreachSince：" + e.BreachSince.UTC().Format(time.RFC3339) + "\n")
			}
		}
		b.WriteString("\n")
	}
	if len(ev.Notes) > 0 {
		b.WriteString("### 3.7 采集说明\n\n")
		for _, n := range ev.Notes {
			b.WriteString("- " + escapeMD(n) + "\n")
		}
		b.WriteString("\n")
	}
}

func writeParagraph(b *strings.Builder, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		b.WriteString("—\n")
		return
	}
	b.WriteString(text)
	if !strings.HasSuffix(text, "\n") {
		b.WriteString("\n")
	}
}

func statusLabel(s IncidentStatus) string {
	switch s {
	case StatusNew:
		return "新建"
	case StatusCollecting:
		return "采集中"
	case StatusAnalyzing:
		return "分析中"
	case StatusAwaitingApproval:
		return "等待人工确认"
	case StatusMonitoring:
		return "观察中"
	case StatusRemediating:
		return "修复中"
	case StatusVerifying:
		return "验证中"
	case StatusResolved:
		return "已恢复"
	case StatusIgnored:
		return "已忽略"
	case StatusFailed:
		return "失败"
	default:
		return string(s)
	}
}

func sourceLabel(s string) string {
	if s == "llm" {
		return "大模型（OpenAI-compatible）"
	}
	if s == "rules" {
		return "规则引擎（未配置模型或模型不可用）"
	}
	return s
}

func actionStatusLabel(s string) string {
	switch s {
	case "proposed":
		return "待确认"
	case "approved":
		return "已批准"
	case "running":
		return "执行中"
	case "succeeded":
		return "成功"
	case "failed":
		return "失败"
	case "skipped":
		return "跳过"
	default:
		return firstNonEmpty(s, "待确认")
	}
}

func diagnosisVerification(inc *Incident) string {
	if inc.Diagnosis != nil && inc.Diagnosis.Verification != "" {
		return inc.Diagnosis.Verification
	}
	return "观察告警是否消失，目标 Pod Ready 与 Deployment availableReplicas 是否恢复。"
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func escapeMD(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "|", "\\|"), "\n", " ")
}

// 让 report 的排序稳定，测试不依赖 map 遍历。
func sortedAlertKeys(inc *Incident) []string {
	keys := make([]string, 0, len(inc.Alerts))
	for _, a := range inc.Alerts {
		keys = append(keys, a.Key)
	}
	sort.Strings(keys)
	return keys
}
