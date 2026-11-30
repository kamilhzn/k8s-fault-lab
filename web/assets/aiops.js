// aiops.js —— AI 运维：事件列表、诊断、修复动作与报告。
//
// 和其他 views 一样：只接收 state，返回 HTML 字符串；请求/事件在 app.js。
// 所有来自集群/模型的字符串必须经过 esc() 再进 HTML —— 日志和事件是
// 不可信输入，模型输出也不能直接当 HTML。

import {
  esc, icon, fmtNum, fmtPct, fmtDateTime, fmtRelative, fmtDuration,
  parseDate,
} from "./ui.js";

const STATUS_META = {
  new: { label: "新建", tone: "slate" },
  collecting: { label: "采集中", tone: "sky" },
  analyzing: { label: "分析中", tone: "violet" },
  awaiting_approval: { label: "待确认", tone: "amber" },
  monitoring: { label: "观察中", tone: "sky" },
  remediating: { label: "修复中", tone: "violet" },
  verifying: { label: "验证中", tone: "amber" },
  resolved: { label: "已恢复", tone: "mint" },
  ignored: { label: "已忽略", tone: "slate" },
  failed: { label: "失败", tone: "red" },
};

const SEV_META = {
  critical: { label: "严重", tone: "red" },
  warning: { label: "警告", tone: "amber" },
  info: { label: "提示", tone: "slate" },
};

const RISK_META = {
  low: { label: "低风险", tone: "mint" },
  medium: { label: "中风险", tone: "amber" },
  high: { label: "高风险", tone: "red" },
};

const ACTION_META = {
  proposed: { label: "待确认", tone: "slate" },
  approved: { label: "已批准", tone: "sky" },
  running: { label: "执行中", tone: "violet" },
  succeeded: { label: "成功", tone: "mint" },
  failed: { label: "失败", tone: "red" },
  skipped: { label: "跳过", tone: "slate" },
};

function meta(map, key, fallback) {
  return map[key] || fallback || { label: key || "未知", tone: "slate" };
}

function badge(label, tone) {
  return '<span class="mini-badge mini-badge--' + tone + '">' + esc(label) + "</span>";
}

function sevBadge(s) {
  const m = meta(SEV_META, s, { label: s, tone: "slate" });
  return '<span class="sev sev--' + m.tone + '"><span class="sev-dot"></span>' + esc(m.label) + "</span>";
}

function statusBadge(s) {
  const m = meta(STATUS_META, s, { label: s, tone: "slate" });
  return '<span class="ai-status ai-status--' + m.tone + '">' + esc(m.label) + "</span>";
}

function riskBadge(r) {
  const m = meta(RISK_META, r, { label: r || "未知", tone: "slate" });
  return badge(m.label, m.tone);
}

function actionBadge(s) {
  const m = meta(ACTION_META, s, { label: s || "待确认", tone: "slate" });
  return badge(m.label, m.tone);
}

function incidentHref(inc) {
  return "#/aiops/" + encodeURIComponent(inc.id);
}

function targetText(t) {
  if (!t) return "—";
  return t.kind + "/" + (t.namespace ? t.namespace + "/" : "") + t.name;
}

function cardHead(eyebrow, title, metaHtml) {
  return '<header class="card-head"><div class="card-heading">' +
    (eyebrow ? '<span class="eyebrow">' + esc(eyebrow) + "</span>" : "") +
    "<h2>" + esc(title) + "</h2></div>" + (metaHtml || "") + "</header>";
}

function emptyState(title, hint, iconName) {
  return '<div class="empty-state">' + icon(iconName || "spark", 28) +
    "<strong>" + esc(title) + "</strong>" +
    (hint ? "<span>" + esc(hint) + "</span>" : "") + "</div>";
}

function statusCard(label, value, hint, iconName, tone) {
  return '<div class="aiops-stat aiops-stat--' + tone + '">' +
    '<span class="aiops-stat-icon">' + icon(iconName || "spark", 16) + "</span>" +
    '<div><span class="aiops-stat-label">' + esc(label) + "</span>" +
    '<strong class="aiops-stat-value">' + esc(value) + "</strong>" +
    '<span class="aiops-stat-hint">' + esc(hint) + "</span></div></div>";
}

function confidenceBar(value) {
  const pct = Math.max(0, Math.min(100, Math.round((Number(value) || 0) * 100)));
  return '<div class="confidence"><div class="confidence-track"><i style="width:' + pct + '%"></i></div>' +
    '<span class="mono">' + pct + "%</span></div>";
}

function countOf(incidents, status) {
  return incidents.filter(function (i) { return i.status === status; }).length;
}

// ---------- 列表页 ----------

export function renderAIOps(state) {
  const data = state.aiops || {};
  const status = data.status || {};
  const incidents = (data.incidents || []).slice().sort(function (a, b) {
    return (parseDate(b.createdAt) || new Date(0)) - (parseDate(a.createdAt) || new Date(0));
  });
  const demo = status.mode === "demo" || data.demo === true;
  const enabled = status.enabled !== false;
  const writable = state.source === "live" && enabled && !demo;
  const interval = status.intervalSeconds || 20;
  const open = incidents.filter(function (i) { return i.status !== "resolved" && i.status !== "ignored" && i.status !== "failed"; }).length;
  const awaiting = countOf(incidents, "awaiting_approval");
  const resolved = countOf(incidents, "resolved");
  const analysis = incidents.filter(function (i) { return i.analysisSource; }).length;

  const banners = [];
  if (!enabled) {
    banners.push('<div class="banner banner--warn">' + icon("alert", 17) +
      '<div class="banner-text"><strong>AIOps 未启用</strong><span>用 -aiops=true 启动 dashboard，并配置 namespace 白名单。</span></div></div>');
  }
  if (status.lastError) {
    banners.push('<div class="banner banner--warn">' + icon("alert", 17) +
      '<div class="banner-text"><strong>最近一次扫描失败</strong><span>' + esc(status.lastError) + "</span></div></div>");
  }

  const head = '<div class="page-head">' +
    '<div><p class="eyebrow">AI OPS</p><h2 class="page-title">AI 运维</h2>' +
    '<p class="page-sub">告警发生时自动冻结证据，交给模型分析；修复只走白名单工具，最后生成可下载的事件报告。' +
      (demo ? " 当前展示内置事件样例。" : "") + "</p></div>" +
    '<div class="page-head-actions">' +
    '<span class="health-pill health-pill--' + (enabled ? "mint" : "amber") + '"><span class="live-dot"></span>' +
    (enabled ? (demo ? "演示数据" : "检测运行中") : "未启用") + "</span>" +
    (writable ? '<button type="button" class="btn btn--primary" data-action="aiops-scan">' + icon("scan", 14) + " 立即巡检</button>" : "") +
    "</div></div>";

  const provider = status.provider === "openai-compatible" ? (status.model || "LLM") : "规则引擎";
  const sourceHint = status.hasApiKey ? "OpenAI-compatible" : "未配置 API Key";
  const stats = '<div class="aiops-status-grid">' +
    statusCard("分析引擎", provider, sourceHint, "spark", status.provider === "openai-compatible" ? "violet" : "slate") +
    statusCard("自动修复", status.autoRemediate ? "开启" : "人工确认", status.autoRemediate ? "仅 low risk 自动执行" : "动作需在详情页批准", "wrench", status.autoRemediate ? "amber" : "mint") +
    statusCard("扫描节奏", interval + "s", status.lastScanAt ? "上次 " + fmtRelative(status.lastScanAt) : "等待首轮", "scan", "sky") +
    statusCard("事件", String(incidents.length), open + " 进行中 · " + awaiting + " 待确认 · " + resolved + " 已恢复", "report", awaiting > 0 ? "amber" : "mint") +
    "</div>";

  const flow = '<section class="card aiops-flow-card">' +
    cardHead("CLOSED LOOP", "从告警到报告", '<span class="card-meta mono">evidence frozen → model → policy → report</span>') +
    '<div class="aiops-flow">' +
    flowStep("scan", "检测", open + " 个进行中", "Detector") +
    flowStep("report", "取证", incidents.length + " 份证据包", "K8s API") +
    flowStep("spark", "分析", analysis + " 次诊断", provider) +
    flowStep("wrench", "处置", awaiting + " 个待确认", "白名单工具") +
    flowStep("report", "报告", resolved + " 个已闭环", "Markdown") +
    "</div></section>";

  let rows = "";
  for (const inc of incidents) {
    const pending = inc.pendingActions || 0;
    rows += '<tr class="ai-row" data-href="' + incidentHref(inc) + '">' +
      '<td class="cell-sev">' + sevBadge(inc.severity) + "</td>" +
      '<td class="cell-main"><a class="row-link" href="' + incidentHref(inc) + '">' + esc(inc.summary || inc.key) + "</a>" +
        '<span class="cell-sub mono">' + esc(inc.id) + " · " + esc(inc.analysisSource === "llm" ? "LLM" : inc.analysisSource === "rules" ? "规则" : "—") + "</span></td>" +
      '<td class="cell-target"><span class="mono">' + esc(targetText(inc.target)) + "</span>" +
        '<span class="cell-sub">' + esc(inc.rootCause || "") + "</span></td>" +
      "<td>" + statusBadge(inc.status) + (pending > 0 ? '<span class="ai-pending">' + pending + " 个动作</span>" : "") + "</td>" +
      "<td>" + confidenceBar(inc.confidence) + "</td>" +
      '<td class="mono cell-time">' + esc(fmtRelative(inc.createdAt)) + "</td></tr>";
  }
  const table = '<section class="card card--flush">' +
    '<div class="toolbar"><div class="chips" role="group" aria-label="事件状态">' +
    '<span class="chip is-active">全部<span>' + incidents.length + '</span></span>' +
    '<span class="chip">待确认<span>' + awaiting + '</span></span>' +
    '<span class="chip">已恢复<span>' + resolved + '</span></span>' +
    "</div>" +
    '<span class="result-count">' + open + " 个进行中 · 证据自动截取</span></div>" +
    '<div class="table-scroll"><table class="data-table ai-table"><thead><tr>' +
    "<th>严重度</th><th>事件</th><th>目标 / 根因</th><th>状态</th><th>置信度</th><th>时间</th>" +
    "</tr></thead><tbody>" + rows + "</tbody></table></div>" +
    (incidents.length === 0 ? emptyState("还没有事件", "detector 会按扫描间隔自动检测；也可以点「立即巡检」。", "scan") : "") +
    "</section>";

  const policy = '<section class="card aiops-policy">' +
    cardHead("GUARDRAILS", "边界与安全", '<span class="card-meta">不是让模型直接操作集群</span>') +
    '<div class="aiops-policy-grid">' +
    policyItem("证据由系统截取", "模型只收到告警时刻冻结的 Evidence；没有 Kubernetes 客户端，不能自行调用工具补查。") +
    policyItem("动作白名单", "restart / delete pod / rollback / scale / stop experiment / noop；不接受 shell 或任意 kubectl。") +
    policyItem("目标归属校验", "动作的 namespace/name 必须在事件目标或证据里出现，防止模型幻觉到别的服务。") +
    policyItem("默认人工确认", "只有 low risk 且显式开启 -ai-auto-remediate 才自动执行；回滚/扩缩容永远需要人工。") +
    "</div></section>";

  return head + banners.join("") + stats + flow + table + policy;
}

function flowStep(iconName, label, value, hint) {
  return '<div class="flow-step"><span class="flow-icon">' + icon(iconName, 17) + "</span>" +
    '<div><strong>' + esc(label) + "</strong><span>" + esc(value) + "</span>" +
    '<small class="mono">' + esc(hint) + "</small></div></div>";
}

function policyItem(title, text) {
  return '<div class="policy-item"><span class="policy-check">' + icon("check", 13) + "</span><div>" +
    "<strong>" + esc(title) + "</strong><p>" + esc(text) + "</p></div></div>";
}

// ---------- 详情页 ----------

export function renderIncidentDetail(state, id) {
  const data = state.aiops || {};
  const status = data.status || {};
  const inc = (state.aiopsDetail && state.aiopsDetail.id === id) ? state.aiopsDetail :
    (data.incidents || []).find(function (x) { return x.id === id; });
  if (!inc) {
    return '<div class="not-found">' + icon("search", 32) +
      "<h2>找不到这个事件</h2><p>它可能已被清理，或者链接里的 ID 不对。</p>" +
      '<a class="btn" href="#/aiops">' + icon("back", 15) + " 返回 AI 运维</a></div>";
  }
  const demo = status.mode === "demo" || data.demo === true;
  const canWrite = state.source === "live" && status.enabled !== false && !demo;
  const pending = (inc.actions || []).filter(function (a) {
    return !a.status || a.status === "proposed" || a.status === "approved";
  });
  const full = Boolean(inc.evidence || inc.report || inc.diagnosis);

  const head = '<a class="back-link" href="#/aiops">' + icon("back", 15) + " 所有事件</a>" +
    '<header class="detail-head ai-detail-head">' +
      '<div class="detail-title"><p class="detail-crumb mono">' + esc(inc.id) + "</p>" +
        "<h2>" + esc(inc.summary || inc.key) + "</h2>" +
        '<div class="badge-row">' + sevBadge(inc.severity) + statusBadge(inc.status) +
          '<span class="target-chip mono">' + esc(targetText(inc.target)) + "</span>" +
          '<span class="muted-meta">' + icon("clock", 14) + esc(fmtRelative(inc.createdAt)) +
          " · 更新 " + esc(fmtRelative(inc.updatedAt)) + "</span></div></div>" +
      '<div class="detail-actions">' +
        (canWrite ? '<button type="button" class="btn btn--ghost btn--sm" data-action="incident-reanalyze" data-id="' + esc(inc.id) + '">' + icon("refresh", 14) + " 重新分析</button>" : "") +
        (canWrite ? '<button type="button" class="btn btn--danger btn--sm" data-action="incident-ignore" data-id="' + esc(inc.id) + '">' + icon("x", 14) + " 忽略</button>" : "") +
        (canWrite ? '<a class="btn btn--ghost btn--sm" href="./api/v1/incidents/' + encodeURIComponent(inc.id) + '/report" download>' + icon("report", 14) + " 下载报告</a>" : "") +
      "</div></header>";

  if (!full) {
    return head + '<div class="ai-loading">' + icon("scan", 24) + "<strong>正在加载证据与报告…</strong>" +
      "<span>列表接口只返回摘要，详情按需拉取，避免每 10s 轮询搬运日志。</span></div>";
  }

  const summaryCard = '<section class="card ai-summary-card">' +
    cardHead("INCIDENT", "事件摘要", '<span class="card-meta">' + esc(inc.analysisSource === "llm" ? "模型分析" : inc.analysisSource === "rules" ? "规则分析" : "待分析") + "</span>") +
    '<p class="ai-summary-text">' + esc(inc.summary || "—") + "</p>" +
    '<div class="ai-facts">' +
      fact("根因判断", inc.rootCause || "—") +
      fact("置信度", confidenceBar(inc.confidence)) +
      fact("严重度", sevBadge(inc.severity)) +
      fact("目标", '<span class="mono">' + esc(targetText(inc.target)) + "</span>") +
    "</div>" +
    (inc.analysisError ? '<p class="ai-error">' + icon("alert", 14) + " " + esc(inc.analysisError) + "</p>" : "") +
    (inc.verification ? '<p class="ai-verify">' + icon("check", 14) + " " + esc(inc.verification) + "</p>" : "") +
    "</section>";

  const diagnosis = inc.diagnosis ? '<section class="card">' +
    cardHead("DIAGNOSIS", "根因与影响", '<span class="card-meta">' + esc(inc.diagnosis.model || (inc.analysisSource === "rules" ? "规则引擎" : "模型")) + "</span>") +
    '<div class="ai-prose"><h3>根因</h3><p>' + esc(inc.diagnosis.rootCause || "—") + "</p>" +
    "<h3>影响</h3><p>" + esc(inc.diagnosis.impact || "—") + "</p></div>" +
    ((inc.diagnosis.evidenceRefs || []).length ? '<div class="ai-refs"><span>引用证据</span>' +
      inc.diagnosis.evidenceRefs.map(function (r) { return '<code>' + esc(r) + "</code>"; }).join("") + "</div>" : "") +
    ((inc.diagnosis.followUps || []).length ? '<div class="ai-followups"><h3>后续建议</h3><ul>' +
      inc.diagnosis.followUps.map(function (f) { return "<li>" + esc(f) + "</li>"; }).join("") + "</ul></div>" : "") +
    "</section>" : "";

  const actions = '<section class="card ai-actions-card">' +
    cardHead("PLAYBOOK", "修复计划", '<span class="card-meta">' + (pending.length ? pending.length + " 个待确认" : "无待执行动作") + "</span>") +
    (inc.actions && inc.actions.length ? '<div class="ai-actions">' + inc.actions.map(function (a, index) {
      const m = meta(ACTION_META, a.status, ACTION_META.proposed);
      const checked = pending.some(function (p) { return p.id === a.id; }) && canWrite;
      return '<div class="ai-action' + (a.status === "failed" ? " is-failed" : "") + '">' +
        '<div class="ai-action-check">' +
        (checked ? '<input type="checkbox" data-action-id="' + esc(a.id) + '" checked aria-label="选择动作 ' + esc(a.id) + '">' : '<span class="mono">' + esc(a.id) + "</span>") +
        "</div>" +
        '<div class="ai-action-body"><div class="ai-action-top"><strong>' + esc(a.tool) + "</strong>" +
        riskBadge(a.risk) + actionBadge(a.status) + "</div>" +
        '<p class="ai-action-reason">' + esc(a.reason || "—") + "</p>" +
        '<code class="ai-action-args">' + esc(JSON.stringify(a.args || {})) + "</code>" +
        (a.result ? '<p class="ai-action-result">' + icon("check", 13) + " " + esc(a.result) + "</p>" : "") +
        (a.error ? '<p class="ai-action-result ai-action-result--error">' + icon("x", 13) + " " + esc(a.error) + "</p>" : "") +
        "</div></div>";
    }).join("") + "</div>" : emptyState("没有建议动作", "模型判断当前没有安全的自动修复动作；按后续建议人工处理。", "wrench")) +
    (canWrite && pending.length ? '<div class="ai-action-bar">' +
      '<button type="button" class="btn btn--primary" data-action="incident-approve" data-id="' + esc(inc.id) + '">' + icon("wrench", 14) + " 执行选中修复</button>" +
      '<span class="form-hint">动作会再次经过 namespace 白名单与目标归属校验；回滚/扩缩容需要你在这里明确批准。</span></div>' : "") +
    "</section>";

  const report = '<section class="card ai-report-card">' +
    cardHead("REPORT", "事件报告", '<span class="card-meta mono">' + esc(inc.id) + ".md</span>") +
    (inc.report ? '<div class="report-md">' + renderMarkdown(stripReportTitle(inc.report)) + "</div>" : emptyState("报告还没生成", "分析完成后会自动生成 Markdown 报告。", "report")) +
    "</section>";

  const alerts = '<section class="card">' +
    cardHead("ALERTS", "检测到的告警", '<span class="card-meta">' + (inc.alerts || []).length + " 条</span>") +
    ((inc.alerts || []).length ? '<ul class="ai-alert-list">' + inc.alerts.map(function (a) {
      return '<li><span class="ai-alert-sev">' + sevBadge(a.severity) + "</span><div><strong>" + esc(a.reason) + "</strong>" +
        '<p>' + esc(a.message) + "</p>" +
        '<span class="mono">' + esc(a.pod || "") + " · 连续 " + esc(a.count) + " 次</span></div></li>";
    }).join("") + "</ul>" : emptyState("没有告警", "", "alert")) +
    "</section>";

  const ev = inc.evidence || {};
  const workload = ev.workload ? '<section class="card">' +
    cardHead("WORKLOAD", "工作负载", '<span class="card-meta">' + esc(ev.workload.kind || "") + "</span>") +
    '<dl class="kv-list ai-kv">' +
    kv("目标", '<span class="mono">' + esc(ev.workload.namespace + "/" + ev.workload.name) + "</span>") +
    kv("副本", esc(ev.workload.ready) + " / " + esc(ev.workload.desired) + " Ready · " + esc(ev.workload.available) + " Available") +
    kv("历史版本", esc(ev.workload.revisions || 0)) +
    kv("镜像", '<span class="mono">' + esc(ev.workload.image || "—") + "</span>") +
    ((ev.workload.conditions || []).length ? kv("条件", esc(ev.workload.conditions.join(" · "))) : "") +
    "</dl></section>" : "";

  const pods = (ev.pods || []).length ? '<section class="card">' +
    cardHead("PODS", "相关 Pod", '<span class="card-meta">' + ev.pods.length + " 个</span>") +
    '<div class="table-scroll"><table class="mini-table"><thead><tr><th>Pod</th><th>阶段</th><th>就绪</th><th>重启</th></tr></thead><tbody>' +
    ev.pods.map(function (p) {
      return '<tr><td class="mono">' + esc(p.name) + "</td><td>" + esc(p.phase) + "</td>" +
        '<td class="' + (p.ready ? "tone-mint" : "tone-amber") + '">' + (p.ready ? "Ready" : "NotReady") + "</td>" +
        '<td class="mono">' + esc(p.restarts) + "</td></tr>";
    }).join("") + "</tbody></table></div></section>" : "";

  const events = (ev.events || []).length ? '<section class="card">' +
    cardHead("EVENTS", "相关事件", '<span class="card-meta">最近 ' + Math.min(12, ev.events.length) + " 条</span>") +
    '<ul class="timeline timeline--wide">' + ev.events.slice(0, 12).map(function (e) {
      return '<li class="tl-item' + (e.type === "Warning" ? " tl-item--warning" : "") + '"><span class="tl-dot"></span>' +
        '<div class="tl-body"><div class="tl-top"><span class="tl-reason">' + esc(e.reason) + "</span>" +
        '<span class="tl-time">' + esc(fmtDateTime(e.time)) + "</span></div>" +
        '<p class="tl-msg">' + esc(e.message) + "</p>" +
        '<div class="tl-meta"><span class="mono">' + esc(e.object) + "</span>" +
        (e.count > 1 ? '<span class="tl-count">×' + esc(e.count) + "</span>" : "") + "</div></div></li>";
    }).join("") + "</ul></section>" : "";

  const logs = (ev.logs || []).length ? '<section class="card">' +
    cardHead("LOGS", "容器日志", '<span class="card-meta">尾部截断</span>') +
    ev.logs.map(function (l) {
      return '<details class="ai-log"><summary><span class="mono">' + esc(l.pod) + " / " + esc(l.container) +
        (l.previous ? "（previous）" : "") + "</span><span>" + (l.error ? "读取失败" : "展开") + "</span></summary>" +
        (l.error ? '<p class="ai-error">' + esc(l.error) + "</p>" : "<pre>" + esc(l.text) + "</pre>") + "</details>";
    }).join("") + "</section>" : "";

  const experiments = (ev.experiments || []).length ? '<section class="card">' +
    cardHead("EXPERIMENTS", "关联实验", '<span class="card-meta">' + ev.experiments.length + " 个</span>") +
    '<ul class="ai-exp-list">' + ev.experiments.map(function (e) {
      return '<li><a class="row-link" href="#/experiments/' + encodeURIComponent(e.namespace) + "/" + encodeURIComponent(e.name) + '">' + esc(e.name) + "</a>" +
        '<span class="cell-sub">' + esc(e.phase || "—") + " · " + esc(e.verdict || "—") + " · " + esc(e.fault || "—") + "</span>" +
        (e.breachSince ? '<span class="ai-breach">BreachSince ' + esc(fmtDateTime(e.breachSince)) + "</span>" : "") +
        "</li>";
    }).join("") + "</ul></section>" : "";

  const notes = (ev.notes || []).length ? '<p class="ai-notes">' + ev.notes.map(function (n) { return esc(n); }).join(" · ") + "</p>" : "";

  return head +
    '<div class="detail-layout ai-detail-layout">' +
      '<div class="detail-main">' + summaryCard + diagnosis + actions + report +
        '<div class="grid grid--5-7">' + alerts + experiments + "</div>" +
        events + logs +
      "</div>" +
      '<aside class="detail-side">' + workload + pods + notes + "</aside>" +
    "</div>";
}

function stripReportTitle(markdown) {
  return String(markdown || "").replace(/^# .*(\r?\n)+/, "");
}

function fact(label, valueHtml) {
  return '<div class="ai-fact"><span>' + esc(label) + "</span><div>" + valueHtml + "</div></div>";
}

function kv(label, valueHtml) {
  return '<div class="kv"><dt>' + esc(label) + "</dt><dd>" + valueHtml + "</dd></div>";
}

// ---------- 安全 Markdown：先转义，再只生成白名单标签 ----------

function inlineMD(text) {
  let out = esc(text);
  out = out.replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>");
  const tick = String.fromCharCode(96);
  out = out.replace(new RegExp(tick + "([^" + tick + "]+)" + tick, "g"), "<code>$1</code>");
  return out;
}

export function renderMarkdown(markdown) {
  const text = String(markdown || "").replace(/\r\n/g, "\n");
  const lines = text.split("\n");
  const tick = String.fromCharCode(96);
  const fence = tick + tick + tick;
  let html = "";
  let inCode = false;
  let code = [];
  let list = [];
  let table = [];

  function flushList() {
    if (!list.length) return;
    html += "<ul>" + list.map(function (x) { return "<li>" + inlineMD(x) + "</li>"; }).join("") + "</ul>";
    list = [];
  }
  function flushTable() {
    if (!table.length) return;
    const rows = table.filter(function (r) { return !/^\|?[\s:|-]+\|?$/.test(r); });
    if (rows.length) {
      const cells = function (row) {
        return row.replace(/^\|/, "").replace(/\|$/, "").split("|").map(function (c) { return c.trim(); });
      };
      html += '<div class="table-scroll"><table class="report-table"><thead><tr>' +
        cells(rows[0]).map(function (c) { return "<th>" + inlineMD(c) + "</th>"; }).join("") +
        "</tr></thead><tbody>" +
        rows.slice(1).map(function (r) {
          return "<tr>" + cells(r).map(function (c) { return "<td>" + inlineMD(c) + "</td>"; }).join("") + "</tr>";
        }).join("") + "</tbody></table></div>";
    }
    table = [];
  }
  function flushAll() { flushList(); flushTable(); }

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    if (line.indexOf(fence) === 0) {
      if (inCode) {
        html += "<pre><code>" + esc(code.join("\n")) + "</code></pre>";
        code = [];
        inCode = false;
      } else {
        flushAll();
        inCode = true;
      }
      continue;
    }
    if (inCode) { code.push(line); continue; }
    if (/^\|/.test(line)) { flushList(); table.push(line); continue; }
    flushTable();
    if (!line.trim()) { flushList(); continue; }
    if (/^#{1,3} /.test(line)) {
      flushList();
      const level = line.match(/^#+/)[0].length;
      html += "<h" + level + ">" + inlineMD(line.replace(/^#+\s*/, "")) + "</h" + level + ">";
      continue;
    }
    if (/^> /.test(line)) {
      flushList();
      html += "<blockquote>" + inlineMD(line.replace(/^> /, "")) + "</blockquote>";
      continue;
    }
    if (/^[-*] /.test(line)) { list.push(line.replace(/^[-*] /, "")); continue; }
    if (/^---+$/.test(line.trim())) { flushAll(); html += "<hr>"; continue; }
    flushList();
    html += "<p>" + inlineMD(line) + "</p>";
  }
  flushAll();
  if (inCode) html += "<pre><code>" + esc(code.join("\n")) + "</code></pre>";
  return html;
}
