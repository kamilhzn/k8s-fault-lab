// views.js —— 四个页面 + 实验详情。
//
// 约定：
//   - 每个 render* 返回完整 HTML 字符串，由 app.js 一次性写入 #view；
//   - 所有数据都经过 esc()，不要直接插集群里的字符串；
//   - 页面不自己发请求、不自己改 state，保持「输入 state → 输出 HTML」。

import {
  esc, icon, fmtNum, fmtLatency, fmtPct, fmtRatio, fmtDuration,
  parseDuration, parseDate, fmtDateTime, fmtClock, fmtRelative,
  phaseMeta, verdictMeta, verdictBadge, phaseBadge, isActive,
  faultText, faultIcon, pipeline, varsIn, formatActual,
  buildCommitments, commitmentStats, commitmentLabel, donut,
  expHref, elapsedText,
} from "./ui.js";

// ---------- 通用 ----------

function scoped(snapshot, ns) {
  if (!snapshot) return null;
  if (!ns || ns === "all") return snapshot;
  const pick = (items) => (items || []).filter((x) => x.namespace === ns);
  const pods = pick(snapshot.pods);
  const deployments = pick(snapshot.deployments);
  const namespaces = (snapshot.namespaces || []).filter((n) => n.name === ns);
  // 只过滤列表、不动 summary，会出现「显示 3 个 Pod，KPI 写 6/6」的矛盾。
  // 这里把与命名空间相关的计数一起重算；节点数是集群级的，保持不变。
  const summary = {
    ...snapshot.summary,
    pods: pods.length,
    podsRunning: pods.filter((p) => p.phase === "Running").length,
    podsPending: pods.filter((p) => p.phase === "Pending").length,
    podsFailed: pods.filter((p) => p.phase === "Failed").length,
    namespaces: namespaces.length,
    deployments: deployments.length,
  };
  return {
    ...snapshot,
    experiments: pick(snapshot.experiments),
    pods,
    deployments,
    events: pick(snapshot.events),
    namespaces,
    summary,
  };
}

function searchText(parts) {
  return parts.filter(Boolean).join(" ").toLowerCase();
}

function cardHead(eyebrow, title, meta, link) {
  return '<header class="card-head"><div class="card-heading">' +
    (eyebrow ? '<span class="eyebrow">' + esc(eyebrow) + "</span>" : "") +
    "<h2>" + esc(title) + "</h2></div>" +
    (meta || "") +
    (link || "") + "</header>";
}

function emptyState(title, hint, iconName) {
  return '<div class="empty-state">' + icon(iconName || "layers", 28) +
    "<strong>" + esc(title) + "</strong>" +
    (hint ? "<span>" + esc(hint) + "</span>" : "") + "</div>";
}

function verdictCounts(experiments) {
  const counts = { total: experiments.length, running: 0, passed: 0, failed: 0, inconclusive: 0, invalid: 0, pending: 0 };
  for (const e of experiments) {
    if (isActive(e)) { counts.running++; continue; }
    const v = (e.status && e.status.verdict) || "";
    if (v === "Passed") counts.passed++;
    else if (v === "Failed") counts.failed++;
    else if (v === "Inconclusive") counts.inconclusive++;
    else if (v === "Invalid") counts.invalid++;
    else counts.pending++;
  }
  return counts;
}

function expStatusKey(exp) {
  if (isActive(exp)) return "running";
  const v = (exp.status && exp.status.verdict) || "";
  if (v === "Passed") return "passed";
  if (v === "Failed") return "failed";
  if (v === "Inconclusive") return "inconclusive";
  if (v === "Invalid") return "invalid";
  return "pending";
}

function hypothesisProgress(exp) {
  const results = (exp.status && exp.status.hypothesisResults) || [];
  const specs = (exp.spec && exp.spec.hypothesis) || [];
  const total = Math.max(results.length, specs.length);
  const passed = results.filter((r) => r.passed).length;
  return { passed, total, failed: results.length - passed, hasResults: results.length > 0 };
}

function activeExperiments(experiments) {
  return experiments.filter(isActive).sort((a, b) => {
    const ta = parseDate(a.createdAt) || new Date(0);
    const tb = parseDate(b.createdAt) || new Date(0);
    return tb - ta;
  });
}

function sortedByCreated(experiments) {
  return experiments.slice().sort((a, b) => {
    const ta = parseDate(a.createdAt) || new Date(0);
    const tb = parseDate(b.createdAt) || new Date(0);
    return tb - ta;
  });
}

function toneForDeployment(d) {
  const desired = Number(d.desired) || 0;
  const ready = Number(d.ready) || 0;
  if (desired === 0) return "neutral";
  if (ready >= desired) return "mint";
  if (ready === 0) return "red";
  return "amber";
}

function deploymentBadge(d) {
  const tone = toneForDeployment(d);
  const text = tone === "mint" ? "同步" : tone === "red" ? "不可用" : tone === "amber" ? "漂移" : "已缩容";
  return '<span class="mini-badge mini-badge--' + tone + '">' + esc(text) + "</span>";
}

function deploymentBar(d) {
  const desired = Number(d.desired) || 0;
  const ready = Number(d.ready) || 0;
  const pct = desired > 0 ? Math.min(100, (ready / desired) * 100) : 0;
  return '<div class="bar bar--' + toneForDeployment(d) + '"><i style="width:' + pct.toFixed(1) + '%"></i></div>' +
    '<span class="bar-label">' + ready + " / " + desired + "</span>";
}

// ---------- 总览 ----------

export function renderOverview(state) {
  const s = scoped(state.snapshot, state.ns);
  if (!s) return emptyState("没有数据", "等待快照加载", "layers");

  const experiments = sortedByCreated(s.experiments || []);
  const active = activeExperiments(experiments);
  const counts = verdictCounts(experiments);
  const commitments = buildCommitments(s);
  const cstats = commitmentStats(commitments);
  const tested = cstats.fulfilled + cstats.violated;
  const passRate = tested > 0 ? Math.round((cstats.fulfilled / tested) * 100) : 0;
  const current = active[0] || experiments[0] || null;
  const writable = state.source === "live";

  const nodesDown = Math.max(0, s.summary.nodes - s.summary.nodesReady);
  const podsNotReady = Math.max(0, s.summary.pods - s.summary.podsReady);
  const needsAttention = counts.invalid + counts.inconclusive;
  const healthy = nodesDown === 0 && podsNotReady === 0 && counts.failed === 0 && needsAttention === 0;
  let healthTone = nodesDown > 0 || s.summary.podsFailed > 0 ? "red" : active.length > 0 || podsNotReady > 0 ? "amber" : "mint";
  if (healthTone === "mint" && needsAttention > 0) healthTone = "amber";
  const healthText = healthTone === "red"
    ? "需要关注"
    : healthTone === "amber"
      ? (active.length > 0 ? "有任务进行中" : podsNotReady > 0 ? "有 Pod 未就绪" : "有待处理的实验")
      : "集群健康";
  const healthPillText = healthTone === "red"
    ? "存在异常副本"
    : active.length > 0
      ? "有实验正在注入故障"
      : podsNotReady > 0
        ? podsNotReady + " 个 Pod 未就绪"
        : needsAttention > 0
          ? needsAttention + " 个实验需要处理"
          : healthy ? "全部状态正常" : "存在未通过的实验";

  return '' +
    '<div class="page-head">' +
      '<div><p class="eyebrow">CLUSTER OVERVIEW</p>' +
      '<h2 class="page-title">' + esc(s.context || "本地集群") + " · " + esc(healthText) + "</h2>" +
      '<p class="page-sub">' + esc(s.summary.nodes) + " 个节点 · " + esc(s.summary.namespaces) + " 个命名空间 · " +
        esc(s.summary.deployments) + " 个工作负载 · " + esc(s.summary.pods) + " 个 Pod</p></div>" +
      '<div class="page-head-actions">' +
        '<span class="health-pill health-pill--' + healthTone + '"><span class="live-dot"></span>' + esc(healthPillText) + "</span>" +
        (writable ? '<a class="btn btn--primary" href="#/run">' + icon("play", 14) + " 启动实验</a>" : "") +
      "</div>" +
    "</div>" +
    '<div class="kpi-grid">' +
      kpi("就绪节点", s.summary.nodesReady + '<span class="kpi-sep">/</span>' + s.summary.nodes,
        (s.clusterVersion || "version unknown") + " · " + (nodesDown === 0 ? "全部 Ready" : nodesDown + " 个 NotReady"),
        "server", nodesDown === 0 ? "mint" : "red") +
      kpi("就绪 Pod", s.summary.podsReady + '<span class="kpi-sep">/</span>' + s.summary.pods,
        podsNotReady > 0
          ? podsNotReady + " 个未就绪 · " + s.summary.podsFailed + " Failed"
          : "全部 Ready",
        "box", podsNotReady === 0 ? "mint" : s.summary.podsFailed > 0 ? "red" : "amber") +
      kpi("承诺成立率", tested > 0 ? passRate + '<span class="kpi-unit">%</span>' : "—",
        cstats.fulfilled + " 成立 · " + cstats.violated + " 违反 · " + (cstats.wait + cstats.untested) + " 待验证",
        "shield", cstats.violated > 0 ? "amber" : "mint") +
      kpi("进行中实验", String(active.length),
        active.length > 0 ? active[0].name + " · " + phaseMeta(active[0].status.phase).label : "当前没有故障注入",
        "activity", active.length > 0 ? "amber" : "neutral") +
    "</div>" +
    '<div class="grid grid--7-5">' +
      renderCurrent(current, active.length > 0, writable) +
      renderCommitmentsCard(cstats, passRate) +
    "</div>" +
    '<div class="grid grid--7-5">' +
      renderWorkloads(s.deployments || [], s.namespaces || []) +
      renderRecent(counts, experiments) +
    "</div>" +
    renderEvents((s.events || []).slice(0, 8), "最近事件");
}

function kpi(label, valueHtml, hint, iconName, tone) {
  return '<article class="kpi kpi--' + tone + '">' +
    '<div class="kpi-top"><span class="kpi-label">' + esc(label) + "</span>" +
      '<span class="kpi-icon">' + icon(iconName, 17) + "</span></div>" +
    '<div class="kpi-value">' + valueHtml + "</div>" +
    '<p class="kpi-hint">' + esc(hint) + "</p></article>";
}

function renderCurrent(exp, live, writable) {
  if (!exp) {
    return '<section class="card card--spotlight">' +
      cardHead("EXPERIMENT", live ? "进行中的实验" : "最近一次实验", '<span class="card-meta">暂无</span>') +
      emptyState("还没有 ResilienceTest", "点击「启动实验」声明第一条韧性承诺", "flask") + "</section>";
  }
  const hp = hypothesisProgress(exp);
  const st = exp.status || {};
  const phase = st.phase || "Pending";
  const promiseStat = hp.hasResults
    ? hp.passed + '<em>/' + hp.total + "</em>"
    : (st.verdict === "Invalid" ? "未执行" : live ? "待观测" : "—");
  const samples = st.duringFault ? st.duringFault.sampleCount : st.baseline ? st.baseline.sampleCount : 0;
  const dur = parseDuration(exp.spec.duration);
  const start = parseDate(st.startedAt || exp.createdAt);
  const end = parseDate(st.completedAt) || new Date();
  const elapsed = start ? Math.max(0, (end - start) / 1000) : 0;
  const progress = dur > 0 ? Math.min(100, (elapsed / dur) * 100) : 0;
  const countdown = live && dur > 0 ? " / " + exp.spec.duration : "";
  const message = st.message || faultText(exp.spec.fault);
  const headTools = '<div class="card-head-tools">' +
    '<a class="link-btn" href="' + expHref(exp) + '">查看详情' + icon("chevron", 14) + "</a>" +
    (live && writable
      ? '<button type="button" class="btn btn--danger btn--sm" data-action="stop-experiment" data-ns="' +
        esc(exp.namespace) + '" data-name="' + esc(exp.name) + '">' + icon("x", 13) + " 停止</button>"
      : "") +
    "</div>";
  return '<section class="card card--spotlight' + (live ? " is-live" : "") + '">' +
    cardHead(live ? "OBSERVING NOW" : "LATEST EXPERIMENT", live ? "正在验证的承诺" : "最近一次实验",
      '<span class="card-meta">' + esc(fmtRelative(exp.createdAt)) + "</span>", headTools) +
    '<div class="spotlight-title"><a href="' + expHref(exp) + '">' + esc(exp.name) + "</a>" +
      '<span class="spotlight-ns">' + esc(exp.namespace) + "</span></div>" +
    '<div class="badge-row">' + phaseBadge(phase) + verdictBadge(st.verdict || "Pending") +
      '<span class="fault-chip">' + icon(faultIcon(exp.spec.fault), 14) + esc(faultText(exp.spec.fault)) + "</span>" +
      '<span class="muted-meta">' + icon("network", 14) + esc(exp.spec.target.namespace + " / " + exp.spec.target.selector) + "</span>" +
    "</div>" +
    '<div class="spotlight-stats">' +
      '<div><span>承诺通过</span><strong>' + promiseStat + "</strong></div>" +
      '<div><span>已运行</span><strong>' + esc(elapsedText(exp)) + "</strong></div>" +
      '<div><span>采样点</span><strong>' + esc(samples) + "</strong></div>" +
      '<div><span>故障时长</span><strong>' + esc(exp.spec.duration || "—") + "</strong></div>" +
    "</div>" +
    pipeline(exp) +
    (live
      ? '<div class="progress-wrap"><div class="progress"><i style="width:' + progress.toFixed(1) + '%"></i></div>' +
        '<span class="progress-label">' + esc(fmtDuration(elapsed)) + esc(countdown) + "</span></div>"
      : "") +
    '<p class="spotlight-msg">' + esc(message) + "</p>" +
    "</section>";
}

function renderCommitmentsCard(stats, passRate) {
  const total = stats.total;
  const segments = [
    { value: stats.fulfilled, tone: "mint" },
    { value: stats.violated, tone: "red" },
    { value: stats.wait, tone: "amber" },
    { value: stats.untested, tone: "slate" },
  ];
  const legend = [
    ["mint", "成立", stats.fulfilled],
    ["red", "违反", stats.violated],
    ["amber", "待验证", stats.wait],
    ["slate", "未验证", stats.untested],
  ].map(([tone, label, value]) =>
    '<li><span class="legend-dot legend-dot--' + tone + '"></span><span>' + label +
    '</span><b>' + value + "</b></li>").join("");
  return '<section class="card">' +
    cardHead("COMMITMENTS", "韧性承诺", '<span class="card-meta">' + total + " 条</span>",
      '<a class="link-btn" href="#/commitments">承诺账本' + icon("chevron", 14) + "</a>") +
    '<div class="donut-wrap">' +
      donut(segments, total > 0 ? passRate + "%" : "—", total > 0 ? "承诺成立率" : "暂无承诺", 148, 14) +
      '<ul class="legend">' + legend + "</ul>" +
    "</div>" +
    '<p class="card-foot">只统计已有结论的承诺；<span class="mono">Invalid</span> 实验不计入分母。</p>' +
    "</section>";
}

function renderWorkloads(deployments, namespaces) {
  const rows = deployments.slice(0, 6).map((d) => {
    return '<tr><td class="cell-main"><strong>' + esc(d.name) + '</strong><span class="cell-sub">' + esc(d.namespace) + "</span></td>" +
      '<td class="bar-cell">' + deploymentBar(d) + "</td>" +
      '<td class="cell-badge">' + deploymentBadge(d) + "</td></tr>";
  }).join("");
  return '<section class="card">' +
    cardHead("DESIRED VS ACTUAL", "期望状态 / 实际状态",
      '<span class="card-meta">' + esc(deployments.length) + " 个工作负载</span>",
      '<a class="link-btn" href="#/cluster">集群视图' + icon("chevron", 14) + "</a>") +
    (deployments.length
      ? '<table class="mini-table"><thead><tr><th>工作负载</th><th>副本进度</th><th>状态</th></tr></thead><tbody>' + rows + "</tbody></table>"
      : emptyState("当前命名空间没有工作负载", "切换命名空间或检查 Deployment", "box")) +
    '<p class="card-foot">左侧数字为 Ready 副本，右侧为 spec.replicas 声明的期望值。</p>' +
    "</section>";
}

function renderRecent(counts, experiments) {
  const terminal = experiments.filter((e) => !isActive(e) && (e.status && e.status.verdict)).slice(0, 4);
  const items = terminal.map((e) => {
    const v = verdictMeta(e.status.verdict);
    return '<a class="recent-row" href="' + expHref(e) + '">' +
      '<span class="recent-icon recent-icon--' + v.tone + '">' + icon(v.icon, 16) + "</span>" +
      '<span class="recent-main"><strong>' + esc(e.name) + "</strong>" +
      '<small>' + esc(faultText(e.spec.fault, true)) + " · " + esc(fmtRelative(e.status.completedAt || e.createdAt)) + "</small></span>" +
      verdictBadge(e.status.verdict) + "</a>";
  }).join("");
  return '<section class="card">' +
    cardHead("VERDICTS", "最近结论",
      '<span class="card-meta">' + counts.passed + " 成立 · " + counts.failed + " 未成立</span>") +
    (items || emptyState("还没有结论", "跑完一个实验后这里会出现判定", "shield")) +
    '<div class="verdict-strip">' +
      verdictStripItem("成立", counts.passed, "mint") +
      verdictStripItem("未成立", counts.failed, "red") +
      verdictStripItem("无法判定", counts.inconclusive, "amber") +
      verdictStripItem("配置无效", counts.invalid, "slate") +
    "</div></section>";
}

function verdictStripItem(label, value, tone) {
  return '<span class="verdict-strip-item"><b class="tone-' + tone + '">' + value + "</b>" + esc(label) + "</span>";
}

export function renderEvents(events, title) {
  const items = events.map((ev) => {
    const warning = ev.type === "Warning";
    return '<li class="tl-item' + (warning ? " tl-item--warning" : "") + '">' +
      '<span class="tl-dot"></span>' +
      '<div class="tl-body"><div class="tl-top"><span class="tl-reason">' + esc(ev.reason) + "</span>" +
      '<span class="tl-time" title="' + esc(ev.time) + '">' + esc(fmtClock(ev.time)) + "</span></div>" +
      '<p class="tl-msg">' + esc(ev.message) + "</p>" +
      '<div class="tl-meta"><span class="mono">' + esc(ev.object) + "</span>" +
      (ev.count > 1 ? '<span class="tl-count">×' + esc(ev.count) + "</span>" : "") +
      "</div></div></li>";
  }).join("");
  return '<section class="card">' +
    cardHead("EVENTS", title || "集群事件", '<span class="card-meta">最近 ' + events.length + " 条</span>",
      '<a class="link-btn" href="#/cluster">全部事件' + icon("chevron", 14) + "</a>") +
    (items ? '<ul class="timeline">' + items + "</ul>" : emptyState("暂无事件", "事件由 controller 与 kubelet 写入", "activity")) +
    "</section>";
}

// ---------- 运行实验 ----------

// 模板只是前端预填，最终仍然由用户在表单里确认。
// 阈值刻意与 config/samples 的实测数据对齐：
// 200ms 延迟往返约 400ms，P99 阈值留 600；30% 丢包 P99 会到 2s+，阈值留 3000。
export const RUN_TEMPLATES = {
  latency200: {
    label: "延迟 200ms（推荐）",
    duration: "1m",
    fault: { type: "netem", delay: "200ms", jitter: "50ms", loss: 0 },
    hypotheses: [
      { name: "错误率低于 1%", expression: "errorRate < 0.01" },
      { name: "P99 延迟低于 600ms", expression: "latencyP99 < 600" },
      { name: "至少 3 个副本就绪", expression: "readyReplicas >= 3" },
    ],
  },
  loss30: {
    label: "丢包 30%",
    duration: "1m",
    fault: { type: "netem", delay: "", jitter: "", loss: 30 },
    hypotheses: [
      { name: "错误率低于 5%", expression: "errorRate < 0.05" },
      { name: "P99 延迟低于 3s", expression: "latencyP99 < 3000" },
      { name: "副本数不减少", expression: "readyReplicas >= 3" },
    ],
  },
  podkill: {
    label: "删除 1 个 Pod（宽限 5s）",
    duration: "30s",
    fault: { type: "podkill", gracePeriod: 5 },
    hypotheses: [
      { name: "至少 2 个副本就绪", expression: "readyReplicas >= 2" },
      { name: "错误率低于 5%", expression: "errorRate < 0.05" },
    ],
  },
  custom: {
    label: "自定义",
    duration: "1m",
    fault: { type: "netem", delay: "200ms", jitter: "50ms", loss: 0 },
    hypotheses: [
      { name: "错误率低于 1%", expression: "errorRate < 0.01" },
      { name: "P99 延迟低于 600ms", expression: "latencyP99 < 600" },
    ],
  },
};

export function hypothesisRowHtml(h) {
  const item = h || { name: "", expression: "" };
  return '<div class="hyp-row" data-hypothesis-row>' +
    '<input type="text" data-hyp-name placeholder="承诺名称，例如 P99 延迟低于 600ms" maxlength="63" value="' + esc(item.name) + '" aria-label="承诺名称">' +
    '<input type="text" data-hyp-expr placeholder="CEL 表达式，例如 latencyP99 < 600" maxlength="1024" value="' + esc(item.expression) + '" aria-label="CEL 表达式">' +
    '<button type="button" class="icon-btn" data-hypothesis-remove aria-label="删除这条承诺" title="删除">' + icon("x", 14) + "</button>" +
    "</div>";
}

export function renderRun(state) {
  const s = state.snapshot;
  if (!s) return emptyState("没有数据", "等待快照加载", "layers");
  const writable = state.source === "live";
  const template = RUN_TEMPLATES.latency200;
  const deployments = (s.deployments || [])
    .filter((d) => Number(d.desired) > 0)
    .slice()
    .sort((a, b) => (a.namespace + "/" + a.name).localeCompare(b.namespace + "/" + b.name));
  const preferred = deployments.find((d) => d.namespace === "faultlab" && d.name === "probe") || deployments[0] || null;
  const targetNS = preferred ? preferred.namespace : "faultlab";
  const selector = preferred ? preferred.selector : "app=probe";
  const options = deployments.map((d) => {
    const value = d.namespace + "/" + d.name;
    const selected = preferred && d.namespace === preferred.namespace && d.name === preferred.name;
    return '<option value="' + esc(value) + '" data-ns="' + esc(d.namespace) + '" data-selector="' + esc(d.selector || "") + '"' +
      (selected ? " selected" : "") + ">" + esc(value) + " · " + esc(d.ready) + "/" + esc(d.desired) + "</option>";
  }).join("");

  const pageHead = '<div class="page-head">' +
    '<div><p class="eyebrow">RUN EXPERIMENT</p><h2 class="page-title">运行实验</h2>' +
      '<p class="page-sub">选目标、写承诺、定故障。dashboard 只创建 ResilienceTest；基线、注入、观测、恢复由 controller 执行。</p></div>' +
    '<div class="page-head-actions">' +
      '<span class="health-pill health-pill--' + (writable ? "mint" : "amber") + '"><span class="live-dot"></span>' +
        (writable ? "可写入集群" : "演示模式") + "</span>" +
    "</div></div>";

  if (!writable) {
    return pageHead +
      '<section class="card"><div class="empty-state">' + icon("alert", 30) +
        "<strong>当前是演示数据，不能创建实验</strong>" +
        "<span>连接真实集群后刷新本页即可启动实验。启动方式：<code>cd fl &amp;&amp; go run ./cmd/dashboard</code>（不要加 <code>-demo</code>）。</span>" +
      "</div></section>";
  }

  return pageHead +
    '<form class="card run-form" data-run-form novalidate>' +
      '<div class="form-error" id="run-error" role="alert" hidden></div>' +

      '<section class="form-section form-section--first">' +
        '<div class="form-section-head"><h3>目标</h3><span class="form-hint">选择 Deployment 会自动填 namespace / selector</span></div>' +
        '<div class="form-grid">' +
          '<label class="field field--wide"><span>目标工作负载</span><select id="run-target">' +
            '<option value="">手动填写</option>' + options +
          "</select></label>" +
          '<label class="field"><span>target.namespace</span><input id="run-target-ns" type="text" value="' + esc(targetNS) + '" autocomplete="off" spellcheck="false"></label>' +
          '<label class="field"><span>label selector</span><input id="run-target-selector" type="text" value="' + esc(selector) + '" autocomplete="off" spellcheck="false"></label>' +
        "</div>" +
        '<div class="form-grid">' +
          '<label class="field"><span>实验名称（可选）</span><input id="run-name" type="text" placeholder="留空自动生成 web-xxxxx" autocomplete="off" spellcheck="false"></label>' +
          '<label class="field"><span>模板</span><select id="run-template">' +
            Object.keys(RUN_TEMPLATES).map((key) => '<option value="' + esc(key) + '"' + (key === "latency200" ? " selected" : "") + ">" +
              esc(RUN_TEMPLATES[key].label) + "</option>").join("") +
          "</select></label>" +
        "</div>" +
      "</section>" +

      '<section class="form-section">' +
        '<div class="form-section-head"><h3>承诺（hypothesis）</h3>' +
          '<button type="button" class="btn btn--tiny" data-hypothesis-add>' + icon("plus", 13) + " 添加一条</button></div>" +
        '<div id="run-hypotheses">' + template.hypotheses.map(hypothesisRowHtml).join("") + "</div>" +
        '<p class="form-hint">可用变量：<code>errorRate</code> <code>latencyP50</code> <code>latencyP90</code> <code>latencyP99</code> ' +
          '<code>latencyMax</code> <code>latencyMean</code> <code>sampleCount</code> <code>readyReplicas</code>。' +
          "全部为真才算 Passed；表达式最终由 CEL 求值。</p>" +
      "</section>" +

      '<section class="form-section">' +
        '<div class="form-section-head"><h3>故障</h3><span class="form-hint">故障注入有破坏性，持续时间到期后 controller 自动恢复</span></div>' +
        '<div class="form-grid">' +
          '<label class="field"><span>fault.type</span><select id="run-fault-type">' +
            '<option value="netem" selected>netem（延迟 / 丢包）</option><option value="podkill">podkill（删 Pod）</option>' +
          "</select></label>" +
          '<label class="field"><span>持续时间</span><input id="run-duration" type="text" value="' + esc(template.duration) + '" placeholder="1m" autocomplete="off"></label>' +
        "</div>" +
        '<div class="form-grid" data-fault-netem>' +
          '<label class="field"><span>delay</span><input id="run-delay" type="text" value="' + esc(template.fault.delay || "") + '" placeholder="200ms" autocomplete="off"></label>' +
          '<label class="field"><span>jitter</span><input id="run-jitter" type="text" value="' + esc(template.fault.jitter || "") + '" placeholder="50ms" autocomplete="off"></label>' +
          '<label class="field"><span>loss（%）</span><input id="run-loss" type="number" min="0" max="100" step="1" value="' + esc(template.fault.loss || 0) + '"></label>' +
        "</div>" +
        '<div class="form-grid" data-fault-podkill hidden>' +
          '<label class="field"><span>gracePeriod（秒）</span><input id="run-grace" type="number" min="1" max="3600" step="1" value="' + esc(template.fault.gracePeriod || 30) + '"></label>' +
          '<p class="form-hint">删除目标 selector 匹配到的一个 Pod；宽限期越长，退出的过程越平缓。</p>' +
        "</div>" +
      "</section>" +

      '<section class="form-section">' +
        '<div class="form-section-head"><h3>采样</h3></div>' +
        '<div class="form-grid">' +
          '<label class="field"><span>sampleInterval</span><input id="run-sample-interval" type="text" value="2s" placeholder="2s" autocomplete="off"></label>' +
          '<label class="field"><span>endpoint</span><input id="run-endpoint" type="text" value="/healthz" placeholder="/healthz" autocomplete="off" spellcheck="false"></label>' +
          '<label class="field"><span>port</span><input id="run-port" type="number" min="1" max="65535" value="8080"></label>' +
        "</div>" +
      "</section>" +

      '<div class="form-actions">' +
        '<button type="submit" class="btn btn--primary" data-run-submit>' + icon("play", 14) + " 启动实验</button>" +
        '<a class="btn btn--ghost" href="#/experiments">取消</a>' +
        '<span class="form-hint">会创建一条 ResilienceTest；如果一直停在 Pending，检查 controller 是否在运行（<code>go run ./cmd/manager</code>）。</span>' +
      "</div>" +
    "</form>";
}

// ---------- 实验列表 ----------

export function renderExperiments(state) {
  const s = scoped(state.snapshot, state.ns);
  if (!s) return emptyState("没有数据", "等待快照加载", "layers");
  const writable = state.source === "live";
  const experiments = sortedByCreated(s.experiments || []);
  const counts = verdictCounts(experiments);
  const filters = [
    ["all", "全部", counts.total],
    ["running", "进行中", counts.running],
    ["passed", "成立", counts.passed],
    ["failed", "未成立", counts.failed],
    ["inconclusive", "无法判定", counts.inconclusive],
    ["invalid", "配置无效", counts.invalid],
  ];
  const chips = filters.map(([key, label, count]) =>
    '<button type="button" class="chip' + (state.expFilter === key ? " is-active" : "") +
    '" data-exp-filter="' + key + '">' + esc(label) + '<span>' + count + "</span></button>").join("");

  const rows = experiments.map((exp) => {
    const st = exp.status || {};
    const hp = hypothesisProgress(exp);
    const status = expStatusKey(exp);
    const search = searchText([exp.name, exp.namespace, exp.spec.target.selector,
      faultText(exp.spec.fault), phaseMeta(st.phase).label, verdictMeta(st.verdict).label,
      ...(exp.spec.hypothesis || []).map((h) => h.name)]);
    let hypCell = '<span class="muted">等待观测</span>';
    if (hp.hasResults) {
      hypCell = '<span class="hyp-count"><b class="' + (hp.failed > 0 ? "is-bad" : "is-good") + '">' +
        hp.passed + "</b>/" + hp.total + "</span>";
    } else if (!isActive(exp)) {
      hypCell = '<span class="muted">' + (st.verdict === "Invalid" ? "未执行" : "无数据") + "</span>";
    }
    return '<tr class="exp-row" data-exp-row data-status="' + status + '" data-search="' + esc(search) + '" data-href="' + expHref(exp) + '">' +
      '<td class="cell-main"><a class="row-link" href="' + expHref(exp) + '">' + esc(exp.name) + "</a>" +
        '<span class="cell-sub">' + esc(exp.namespace) + " · " + esc(fmtRelative(exp.createdAt)) + "</span></td>" +
      '<td class="cell-target"><span class="mono">' + esc(exp.spec.target.namespace) + "</span>" +
        '<span class="cell-sub mono">' + esc(exp.spec.target.selector) + "</span></td>" +
      '<td><span class="fault-chip fault-chip--sm">' + icon(faultIcon(exp.spec.fault), 13) + esc(faultText(exp.spec.fault, true)) + "</span></td>" +
      '<td>' + hypCell + "</td>" +
      '<td>' + phaseBadge(st.phase) + "</td>" +
      '<td>' + verdictBadge(st.verdict || "Pending") + "</td>" +
      '<td class="cell-duration mono">' + esc(elapsedText(exp)) + "</td>" +
      '<td class="cell-chev">' + icon("chevron", 15) + "</td></tr>";
  }).join("");

  return '' +
    '<div class="page-head">' +
      '<div><p class="eyebrow">EXPERIMENTS</p><h2 class="page-title">韧性实验</h2>' +
      '<p class="page-sub">每个实验先采基线，再注入故障，最后给出 Passed / Failed / Inconclusive / Invalid。</p></div>' +
      '<div class="page-head-actions">' +
        '<div class="page-head-stats">' +
          '<span><b>' + counts.passed + '</b>成立</span><span><b>' + counts.failed + '</b>未成立</span>' +
          '<span><b>' + counts.running + '</b>进行中</span>' +
        "</div>" +
        (writable ? '<a class="btn btn--primary" href="#/run">' + icon("play", 14) + " 启动实验</a>" : "") +
      "</div>" +
    "</div>" +
    '<section class="card card--flush">' +
      '<div class="toolbar">' +
        '<label class="search-box">' + icon("search", 16) +
          '<input id="exp-search" type="search" placeholder="搜索实验、命名空间、故障或假设…" value="' + esc(state.expQuery || "") + '" autocomplete="off">' +
        "</label>" +
        '<div class="chips" role="group" aria-label="按结论筛选">' + chips + "</div>" +
        '<span class="result-count" id="exp-count">' + experiments.length + " 个实验</span>" +
      "</div>" +
      '<div class="table-scroll">' +
        '<table class="data-table exp-table"><thead><tr>' +
          "<th>实验</th><th>目标</th><th>故障</th><th>承诺</th><th>阶段</th><th>结论</th><th>耗时</th><th></th>" +
        "</tr></thead><tbody>" + rows + "</tbody></table>" +
      "</div>" +
      '<div class="empty-state" id="exp-empty" hidden>' + icon("search", 28) +
        "<strong>没有匹配的实验</strong><span>换一个关键词，或切回「全部」。</span></div>" +
      (experiments.length === 0 ? emptyState("还没有实验", "点击「启动实验」声明第一条韧性承诺", "flask") : "") +
    "</section>";
}

// ---------- 承诺账本 ----------

export function renderCommitments(state) {
  const s = scoped(state.snapshot, state.ns);
  if (!s) return emptyState("没有数据", "等待快照加载", "layers");
  const commitments = buildCommitments(s);
  const stats = commitmentStats(commitments);
  const filters = [
    ["all", "全部", commitments.length],
    ["fulfilled", "成立", stats.fulfilled],
    ["violated", "违反", stats.violated],
    ["wait", "待验证", stats.wait],
    ["untested", "未验证", stats.untested],
  ];
  const matchStatus = (c, filter) => {
    if (filter === "all") return true;
    if (filter === "wait") return c.status === "breaching" || c.status === "pending";
    return c.status === filter;
  };
  const rows = commitments.map((c) => {
    const exp = c.experiment;
    const label = commitmentLabel(c.status);
    const search = searchText([c.name, c.expression, exp.name, exp.namespace, faultText(exp.spec.fault), label.label]);
    const visible = matchStatus(c, state.commitFilter);
    const actualChips = c.result
      ? varsIn(c.expression).map((name) => '<span class="mini-actual"><span>' + esc(name) + "</span><b>" +
          esc(formatActual(name, c.result.actual ? c.result.actual[name] : "")) + "</b></span>").join("")
      : '<span class="muted">—</span>';
    return '<tr class="commit-row" data-commit-row data-status="' + (c.status === "breaching" || c.status === "pending" ? "wait" : c.status) +
      '" data-search="' + esc(search) + '"' + (visible ? "" : " hidden") + ">" +
      '<td class="cell-main"><span class="commit-name">' + esc(c.name) + "</span>" +
        '<span class="expr-inline mono">' + esc(c.expression) + "</span></td>" +
      '<td class="cell-actual">' + actualChips + "</td>" +
      '<td><span class="state-badge state-badge--' + label.tone + '">' + icon(label.icon, 13) + esc(label.label) + "</span></td>" +
      '<td class="cell-target"><a class="row-link" href="' + expHref(exp) + '">' + esc(exp.name) + "</a>" +
        '<span class="cell-sub">' + esc(faultText(exp.spec.fault, true)) + " · " + esc(fmtRelative(exp.createdAt)) + "</span></td>" +
      "</tr>";
  }).join("");

  return '' +
    '<div class="page-head">' +
      '<div><p class="eyebrow">COMMITMENTS</p><h2 class="page-title">承诺账本</h2>' +
      '<p class="page-sub">把每次实验里的 hypothesis 摊平看：哪些承诺已经在故障下被证明，哪些还没有。</p></div>' +
      '<div class="page-head-stats"><span><b>' + stats.fulfilled + '</b>成立</span><span><b class="tone-red">' + stats.violated + '</b>违反</span><span><b>' + (stats.wait + stats.untested) + '</b>待验证</span></div>' +
    "</div>" +
    '<div class="stat-row">' +
      statBlock("承诺总数", stats.total, "所有实验的 hypothesis 之和", "neutral") +
      statBlock("已成立", stats.fulfilled, "在故障期间仍满足", "mint") +
      statBlock("已违反", stats.violated, "实验结束时不成立", "red") +
      statBlock("待验证", stats.wait + stats.untested, "观测中 / 实验未执行", "amber") +
    "</div>" +
    '<section class="card card--flush">' +
      '<div class="toolbar">' +
        '<div class="chips" role="group" aria-label="按承诺状态筛选">' +
          filters.map(([key, label, count]) => '<button type="button" class="chip' + (state.commitFilter === key ? " is-active" : "") +
            '" data-commit-filter="' + key + '">' + esc(label) + '<span>' + count + "</span></button>").join("") +
        "</div>" +
        '<span class="result-count" id="commit-count">' + commitments.length + " 条承诺</span>" +
      "</div>" +
      '<div class="table-scroll">' +
        '<table class="data-table commit-table"><thead><tr><th>承诺</th><th>故障期间实测</th><th>结论</th><th>所属实验</th></tr></thead>' +
        "<tbody>" + rows + "</tbody></table>" +
      "</div>" +
      '<div class="empty-state" id="commit-empty" hidden>' + icon("shield", 28) +
        "<strong>没有匹配的承诺</strong><span>换一个筛选条件。</span></div>" +
      (commitments.length === 0 ? emptyState("还没有承诺", "hypothesis 是 ResilienceTest 的第一等公民", "shield") : "") +
    "</section>";
}

function statBlock(label, value, hint, tone) {
  return '<div class="stat-block stat-block--' + tone + '"><span class="stat-label">' + esc(label) + "</span>" +
    '<strong class="stat-value">' + esc(value) + "</strong>" +
    '<span class="stat-hint">' + esc(hint) + "</span></div>";
}

// ---------- 实验详情 ----------

export function findExperiment(snapshot, namespace, name) {
  if (!snapshot) return null;
  return (snapshot.experiments || []).find((e) => e.namespace === namespace && e.name === name) || null;
}

export function renderExperimentDetail(state, namespace, name) {
  const exp = findExperiment(state.snapshot, namespace, name);
  if (!exp) {
    return '<div class="not-found">' + icon("search", 32) +
      "<h2>找不到这个实验</h2><p>它可能已被删除，或者链接里的命名空间不对。</p>" +
      '<a class="btn" href="#/experiments">' + icon("back", 15) + " 返回实验列表</a></div>";
  }
  const st = exp.status || {};
  const hp = hypothesisProgress(exp);
  const copyCmd = "kubectl -n " + exp.namespace + " get rt " + exp.name + " -o yaml";
  const messageTone = st.verdict === "Passed" ? "pass" : st.verdict === "Failed" ? "fail" :
    st.verdict === "Invalid" ? "invalid" : st.verdict === "Inconclusive" ? "warn" : "neutral";
  const canStop = state.source === "live" && (isActive(exp) || (st.phase || "Pending") === "Pending");
  const createdAt = parseDate(exp.createdAt);
  const stuckPending = (st.phase || "Pending") === "Pending" && createdAt && Date.now() - createdAt.getTime() > 15000;

  return '' +
    '<a class="back-link" href="#/experiments">' + icon("back", 15) + " 所有实验</a>" +
    '<header class="detail-head">' +
      '<div class="detail-title"><p class="detail-crumb">' + esc(exp.namespace) + " / ResilienceTest</p>" +
        "<h2>" + esc(exp.name) + "</h2>" +
        '<div class="badge-row">' + phaseBadge(st.phase) + verdictBadge(st.verdict || "Pending", true) +
          '<span class="fault-chip">' + icon(faultIcon(exp.spec.fault), 14) + esc(faultText(exp.spec.fault)) + "</span>" +
          '<span class="muted-meta">' + icon("clock", 14) + esc(elapsedText(exp)) + " · " + esc(exp.spec.duration) + "</span>" +
        "</div></div>" +
      '<div class="detail-actions">' +
        (canStop ? '<button type="button" class="btn btn--danger" data-action="stop-experiment" data-ns="' +
          esc(exp.namespace) + '" data-name="' + esc(exp.name) + '">' + icon("x", 15) + " 停止实验</button>" : "") +
        '<button type="button" class="btn btn--ghost" data-action="copy" data-copy="' + esc(copyCmd) + '">' +
          icon("copy", 15) + " 复制 kubectl</button>" +
      "</div>" +
    "</header>" +
    (st.message ? '<p class="detail-message detail-message--' + messageTone + '">' +
      icon(messageTone === "pass" ? "check" : messageTone === "neutral" ? "activity" : "alert", 16) +
      esc(st.message) + "</p>" : "") +
    (stuckPending ? '<div class="warning-box">' + icon("alert", 16) +
      "<div><p>实验已创建超过 15 秒，但还停在 Pending。controller 可能没有运行。</p>" +
      "<p>启动 controller：<code>cd fl &amp;&amp; go run ./cmd/manager</code></p></div></div>" : "") +
    '<div class="detail-pipeline">' + pipeline(exp) + "</div>" +
    '<div class="detail-layout">' +
      '<div class="detail-main">' +
        renderHypotheses(exp, hp) +
        renderMetrics(exp) +
        renderExperimentEvents(exp, state.snapshot.events || []) +
      "</div>" +
      '<aside class="detail-side">' +
        renderSpec(exp) +
        renderConditions(st.conditions || []) +
      "</aside>" +
    "</div>";
}

function renderHypotheses(exp, hp) {
  const st = exp.status || {};
  const results = st.hypothesisResults || [];
  const specs = (exp.spec && exp.spec.hypothesis) || [];
  const byName = new Map(results.map((r) => [r.name, r]));
  const active = isActive(exp);
  const items = specs.map((h, i) => {
    const result = byName.get(h.name) || results[i] || null;
    let state = "wait";
    let stateLabel = "待观测";
    let stateIcon = "clock";
    if (result) {
      if (result.passed) { state = "pass"; stateLabel = "成立"; stateIcon = "check"; }
      else if (active) { state = "warn"; stateLabel = "正在违反"; stateIcon = "alert"; }
      else { state = "fail"; stateLabel = "违反"; stateIcon = "x"; }
    } else if (!active) {
      state = "neutral";
      stateLabel = st.verdict === "Invalid" ? "未执行" : "未验证";
      stateIcon = "alert";
    }
    const vars = varsIn(h.expression);
    const chips = result
      ? vars.map((name) => {
          const during = result.actual ? result.actual[name] : "";
          const base = st.baseline ? st.baseline[name] : null;
          return '<span class="actual-pill"><span class="actual-name">' + esc(name) + "</span>" +
            (base !== null && base !== undefined ? '<span class="actual-base">' + esc(formatActual(name, base)) + "</span><span class=\"actual-arrow\">→</span>" : "") +
            "<b>" + esc(formatActual(name, during)) + "</b></span>";
        }).join("")
      : "";
    const msg = result && result.message ? '<p class="commit-message">' + esc(result.message) + "</p>" : "";
    return '<li class="commit commit--' + state + '">' +
      '<span class="commit-state">' + icon(stateIcon, 14) + "</span>" +
      '<div class="commit-body"><div class="commit-top"><strong>' + esc(h.name) + "</strong>" +
        '<span class="commit-state-label">' + esc(stateLabel) + "</span></div>" +
        '<code class="expr">' + esc(h.expression) + "</code>" +
        (chips ? '<div class="actual-list">' + chips + "</div>" : "") + msg +
      "</div></li>";
  }).join("");

  let meta = "无数据";
  if (st.verdict === "Invalid") meta = "未执行";
  else if (active && !hp.hasResults) meta = "等待观测";
  else if (hp.hasResults) {
    meta = '<b class="' + (hp.failed > 0 ? "tone-red" : "tone-mint") + '">' + hp.passed + "</b> / " + hp.total + " 成立";
  }
  return '<section class="card">' +
    cardHead("HYPOTHESES", "承诺 → 实测", '<span class="card-meta">' + meta + "</span>") +
    (items ? '<ul class="commit-list">' + items + "</ul>" : emptyState("没有假设", "CR 至少需要一条 hypothesis", "shield")) +
    "</section>";
}

const LATENCY_ROWS = [
  ["P50", "latencyP50"],
  ["P90", "latencyP90"],
  ["P99", "latencyP99"],
  ["Max", "latencyMax"],
  ["Mean", "latencyMean"],
];

function renderMetrics(exp) {
  const st = exp.status || {};
  const base = st.baseline;
  const cur = st.duringFault;
  if (!base && !cur) {
    return '<section class="card">' + cardHead("BASELINE VS FAULT", "基线 / 故障期间") +
      emptyState("没有采样数据", "实验在采集基线之前就被拦截（Verdict=Invalid），因此没有指标可比。", "activity") +
      "</section>";
  }
  const max = Math.max(1, ...LATENCY_ROWS.flatMap(([, key]) => [Number(base && base[key]) || 0, Number(cur && cur[key]) || 0]));
  const rows = LATENCY_ROWS.map(([label, key]) => {
    const b = Number((base && base[key]) || 0);
    const c = Number((cur && cur[key]) || 0);
    const bp = Math.max(0, Math.min(100, (b / max) * 100));
    const cp = Math.max(0, Math.min(100, (c / max) * 100));
    const delta = base && cur ? fmtRatio(b, c) : "—";
    const warn = base && cur && c > b * 1.5 && c - b > 5;
    return '<div class="metric-row">' +
      '<span class="metric-name">' + esc(label) + "</span>" +
      '<div class="metric-track"><i class="metric-bar metric-bar--base" style="width:' + bp.toFixed(1) + '%"></i>' +
        '<i class="metric-bar metric-bar--fault" style="width:' + cp.toFixed(1) + '%"></i></div>' +
      '<span class="metric-val mono">' + esc(base ? fmtNum(b, 2) : "—") + "</span>" +
      '<span class="metric-arrow">→</span>' +
      '<span class="metric-val metric-val--fault mono">' + esc(cur ? fmtNum(c, 2) : "—") + "</span>" +
      '<span class="metric-delta' + (warn ? " is-warn" : "") + '">' + esc(delta) + "</span>" +
    "</div>";
  }).join("");

  const sample = cur || base || {};
  const errorBase = base ? base.errorRate : null;
  const errorCur = cur ? cur.errorRate : null;
  return '<section class="card">' +
    cardHead("BASELINE VS FAULT", "基线 / 故障期间",
      '<span class="card-meta mono">' + esc(base && base.at ? "基线 " + fmtClock(base.at) : "无基线") + " · " +
        esc(cur && cur.at ? "故障 " + fmtClock(cur.at) : "无故障数据") + "</span>") +
    '<div class="metric-head"><span>延迟（ms）</span>' +
      '<span class="metric-legend"><i class="legend-swatch legend-swatch--base"></i>基线<i class="legend-swatch legend-swatch--fault"></i>故障期间</span>' +
    "</div>" +
    '<div class="metric-rows">' + rows + "</div>" +
    '<div class="stat-tiles">' +
      '<div class="tile"><span>采样点</span><strong>' + esc(sample.sampleCount || 0) + "</strong><small>" +
        esc(sample.successCount || 0) + " 成功 · " + esc(sample.failureCount || 0) + " 失败</small></div>" +
      '<div class="tile"><span>错误率</span><strong class="' + (Number(errorCur) > 0 ? "tone-red" : "") + '">' +
        esc(errorCur !== null && errorCur !== undefined ? fmtPct(errorCur) : "—") + "</strong><small>基线 " +
        esc(errorBase !== null && errorBase !== undefined ? fmtPct(errorBase) : "—") + "</small></div>" +
      '<div class="tile"><span>传输失败</span><strong>' + esc(sample.transportFailures || 0) + "</strong><small>HTTP 失败 " +
        esc(sample.httpFailures || 0) + "</small></div>" +
      '<div class="tile"><span>就绪副本</span><strong>' + esc(sample.readyReplicas || 0) + "</strong><small>基线 " +
        esc(base ? base.readyReplicas : "—") + "</small></div>" +
    "</div>" +
    '<p class="card-foot">延迟只统计成功样本；分位数采用最近秩。柱长按本轮最大值归一化。</p>' +
    "</section>";
}

function renderExperimentEvents(exp, events) {
  const target = "ResilienceTest/" + exp.name;
  const list = events.filter((ev) => ev.object === target && ev.namespace === exp.namespace).slice(0, 8);
  const body = list.map((ev) => {
    const warning = ev.type === "Warning";
    return '<li class="tl-item' + (warning ? " tl-item--warning" : "") + '">' +
      '<span class="tl-dot"></span><div class="tl-body"><div class="tl-top">' +
      '<span class="tl-reason">' + esc(ev.reason) + '</span><span class="tl-time">' + esc(fmtDateTime(ev.time)) + "</span></div>" +
      '<p class="tl-msg">' + esc(ev.message) + "</p></div></li>";
  }).join("");
  return '<section class="card">' +
    cardHead("EVENTS", "实验事件", '<span class="card-meta">' + list.length + " 条</span>") +
    (body ? '<ul class="timeline">' + body + "</ul>" : emptyState("暂无关联事件", "controller 的状态迁移会写 Event", "activity")) +
    "</section>";
}

function renderSpec(exp) {
  const st = exp.status || {};
  const pods = st.injectedPods || [];
  const podChips = pods.length
    ? '<div class="pod-chips">' + pods.map((p) => '<span class="pod-chip mono">' + esc(p) + "</span>").join("") + "</div>"
    : '<span class="muted">未注入</span>';
  const rows = [
    ["目标", '<span class="mono">' + esc(exp.spec.target.namespace + " / " + exp.spec.target.selector) + "</span>"],
    ["故障", '<span class="fault-inline">' + icon(faultIcon(exp.spec.fault), 14) + esc(faultText(exp.spec.fault)) + "</span>"],
    ["持续时间", esc(exp.spec.duration || "—")],
    ["采样间隔", esc(exp.spec.sampleInterval || "2s")],
    ["采样端点", '<span class="mono">' + esc((exp.spec.endpoint || "/healthz") + ":" + (exp.spec.port || 8080)) + "</span>"],
    ["实验对象", '<span class="mono">gen ' + esc(exp.generation || 0) + " / observed " + esc(exp.observedGeneration || 0) + "</span>"],
    ["创建时间", esc(fmtDateTime(exp.createdAt))],
  ].map(([k, v]) => '<div class="kv"><dt>' + esc(k) + "</dt><dd>" + v + "</dd></div>").join("");
  return '<section class="card">' +
    cardHead("SPEC", "实验规格", '<span class="card-meta">用户声明的期望</span>') +
    '<dl class="kv-list">' + rows + "</dl>" +
    '<div class="spec-pods"><span class="spec-label">注入 Pod</span>' + podChips + "</div>" +
    (exp.observedGeneration < exp.generation ? '<p class="spec-warn">' + icon("alert", 14) + " spec 已更新，等待 controller 重新调和。</p>" : "") +
    "</section>";
}

function conditionLabel(type) {
  if (type === "Completed") return "完成";
  if (type === "Injected") return "注入";
  return type;
}

function renderConditions(conditions) {
  const rows = conditions.map((c) => {
    const on = c.status === "True";
    return '<li class="condition"><span class="condition-state ' + (on ? "is-true" : "is-false") + '">' +
      esc(c.status) + "</span><div class=\"condition-body\"><div class=\"condition-top\"><strong>" +
      esc(conditionLabel(c.type)) + "</strong><span>" + esc(c.reason || "") + "</span></div>" +
      (c.message ? "<p>" + esc(c.message) + "</p>" : "") +
      (c.lastTransitionTime ? '<span class="condition-time">' + esc(fmtRelative(c.lastTransitionTime)) + "</span>" : "") +
      "</div></li>";
  }).join("");
  return '<section class="card">' +
    cardHead("CONDITIONS", "状态条件", '<span class="card-meta">' + conditions.length + " 条</span>") +
    (rows ? '<ul class="condition-list">' + rows + "</ul>" : emptyState("没有条件", "", "clock")) +
    "</section>";
}

// ---------- 集群 ----------

export function renderCluster(state) {
  const s = scoped(state.snapshot, state.ns);
  if (!s) return emptyState("没有数据", "等待快照加载", "layers");
  const nodes = s.nodes || [];
  const deployments = s.deployments || [];
  const pods = s.pods || [];
  const namespaces = s.namespaces || [];

  const nodeCards = nodes.map((n) => {
    const density = n.podsCapacity > 0 ? Math.min(100, (n.podsUsed / n.podsCapacity) * 100) : 0;
    const conds = (n.conditions || []).map((c) => {
      const abnormal = c.type === "Ready" ? c.status !== "True" : c.status === "True";
      return '<span class="cond-chip ' + (abnormal ? "is-bad" : "is-ok") + '" title="' + esc(c.message || "") + '">' +
        esc(c.type) + '<b>' + esc(c.status) + "</b></span>";
    }).join("");
    return '<article class="node-card">' +
      '<div class="node-head"><span class="node-icon">' + icon("server", 19) + "</span>" +
        '<div class="node-title"><strong>' + esc(n.name) + "</strong><span>" +
          esc((n.roles || []).join(" · ")) + " · " + esc(n.version || "") + "</span></div>" +
        '<span class="status-pill ' + (n.ready ? "is-ok" : "is-bad") + '"><span class="live-dot"></span>' +
          (n.ready ? "Ready" : "NotReady") + "</span></div>" +
      '<div class="node-facts">' +
        '<span><small>内网 IP</small><b class="mono">' + esc(n.internalIP || "—") + "</b></span>" +
        '<span><small>CPU</small><b>' + esc(n.cpu || "—") + " 核</b></span>" +
        '<span><small>内存</small><b>' + esc(formatMemory(n.memory)) + "</b></span>" +
        '<span><small>运行时长</small><b>' + esc(fmtDuration((Date.now() - (parseDate(n.createdAt) || Date.now())) / 1000)) + "</b></span>" +
      "</div>" +
      '<div class="node-density"><div class="density-label"><span>Pod 密度</span><b>' + esc(n.podsUsed) + " / " + esc(n.podsCapacity) + "</b></div>" +
        '<div class="bar bar--sky"><i style="width:' + density.toFixed(1) + '%"></i></div></div>' +
      '<div class="cond-chips">' + conds + "</div>" +
      (n.taints && n.taints.length ? '<div class="taint-row">' + icon("alert", 13) + n.taints.map((t) => '<span class="mono">' + esc(t) + "</span>").join("") + "</div>" : "") +
      "</article>";
  }).join("");

  const nsRows = namespaces.map((n) => '<tr><td class="cell-main"><span class="ns-name">' + esc(n.name) + "</span></td>" +
    '<td><span class="status-pill status-pill--sm ' + (n.phase === "Active" ? "is-ok" : "is-warn") + '">' + esc(n.phase) + "</span></td>" +
    '<td class="mono">' + esc(n.running) + " / " + esc(n.pods) + "</td>" +
    '<td class="mono">' + esc(n.deployments) + "</td>" +
    '<td class="mono">' + esc(fmtDuration((Date.now() - (parseDate(n.createdAt) || Date.now())) / 1000)) + "</td></tr>").join("");

  const depCards = deployments.map((d) => {
    const tone = toneForDeployment(d);
    const pct = d.desired > 0 ? Math.min(100, (d.ready / d.desired) * 100) : 0;
    return '<article class="deploy-card">' +
      '<div class="deploy-head"><div><strong>' + esc(d.name) + '</strong><span>' + esc(d.namespace) + "</span></div>" + deploymentBadge(d) + "</div>" +
      '<div class="deploy-count"><b class="tone-' + tone + '">' + esc(d.ready) + '</b><span>/ ' + esc(d.desired) + " 副本</span></div>" +
      '<div class="bar bar--' + tone + '"><i style="width:' + pct.toFixed(1) + '%"></i></div>' +
      '<div class="deploy-meta"><span>可用 ' + esc(d.available) + "</span><span>已更新 " + esc(d.updated) + "</span></div>" +
      '<div class="deploy-image mono" title="' + esc(d.image) + '">' + esc(d.image || "—") + "</div>" +
      (d.selector ? '<div class="deploy-selector mono">selector ' + esc(d.selector) + "</div>" : "") +
      "</article>";
  }).join("");

  const podRows = pods.map((p) => {
    const tone = p.phase === "Running" && p.ready ? "ok" : p.phase === "Failed" ? "bad" : "warn";
    return '<tr><td class="cell-main"><span class="pod-name mono">' + esc(p.name) + '</span><span class="cell-sub">' + esc(p.namespace) + "</span></td>" +
      '<td class="mono">' + esc(p.node || "—") + "</td>" +
      '<td><span class="status-pill status-pill--sm is-' + tone + '"><span class="live-dot"></span>' + esc(p.phase || "Unknown") + "</span></td>" +
      '<td class="mono">' + esc(p.readyContainers) + " / " + esc(p.totalContainers) + "</td>" +
      '<td class="mono ' + (p.restarts > 0 ? "tone-amber" : "") + '">' + esc(p.restarts) + "</td>" +
      '<td class="mono">' + esc(fmtDuration((Date.now() - (parseDate(p.createdAt) || Date.now())) / 1000)) + "</td>" +
      '<td class="cell-image mono" title="' + esc(p.image) + '">' + esc(p.image || "—") + "</td></tr>";
  }).join("");

  return '' +
    '<div class="page-head">' +
      '<div><p class="eyebrow">CLUSTER</p><h2 class="page-title">集群状态</h2>' +
      '<p class="page-sub">' + esc(s.context || "本地集群") + " · " + esc(s.clusterVersion || "版本未知") +
        " · " + esc(nodes.length) + " 个节点 · " + esc(namespaces.length) + " 个命名空间</p></div>" +
      '<div class="health-pill health-pill--' + (s.summary.nodesReady === s.summary.nodes ? "mint" : "red") + '">' +
        '<span class="live-dot"></span>' + s.summary.nodesReady + " / " + s.summary.nodes + " 节点 Ready</div>" +
    "</div>" +
    (s.warnings && s.warnings.length
      ? '<div class="warning-box">' + icon("alert", 16) + "<div>" + s.warnings.map((w) => "<p>" + esc(w) + "</p>").join("") + "</div></div>"
      : "") +
    '<div class="node-grid">' + (nodeCards || emptyState("没有节点", "", "server")) + "</div>" +
    '<div class="grid grid--5-7">' +
      '<section class="card">' + cardHead("NAMESPACES", "命名空间", '<span class="card-meta">' + namespaces.length + " 个</span>") +
        '<table class="mini-table ns-table"><thead><tr><th>名称</th><th>状态</th><th>Pod（运行/总数）</th><th>工作负载</th><th>存在时长</th></tr></thead><tbody>' +
        nsRows + "</tbody></table></section>" +
      '<section class="card">' + cardHead("DESIRED VS ACTUAL", "工作负载", '<span class="card-meta">' + deployments.length + " 个</span>") +
        (depCards ? '<div class="deploy-grid">' + depCards + "</div>" : emptyState("没有工作负载", "", "box")) + "</section>" +
    "</div>" +
    '<section class="card card--flush">' +
      cardHead("PODS", "Pod 列表", '<span class="card-meta">' + pods.length + " 个</span>") +
      '<div class="table-scroll table-scroll--pods"><table class="data-table pod-table"><thead><tr>' +
        "<th>Pod</th><th>节点</th><th>阶段</th><th>就绪</th><th>重启</th><th>年龄</th><th>镜像</th>" +
      "</tr></thead><tbody>" + podRows + "</tbody></table></div>" +
      (pods.length === 0 ? emptyState("当前命名空间没有 Pod", "", "box") : "") +
    "</section>" +
    '<section class="card card--flush">' +
      cardHead("EVENTS", "集群事件", '<span class="card-meta">最近 ' + (s.events || []).length + " 条</span>") +
      (((s.events || []).length)
        ? '<ul class="timeline timeline--wide">' + (s.events || []).slice(0, 20).map((ev) => {
            const warning = ev.type === "Warning";
            return '<li class="tl-item' + (warning ? " tl-item--warning" : "") + '"><span class="tl-dot"></span>' +
              '<div class="tl-body"><div class="tl-top"><span class="tl-reason">' + esc(ev.reason) + "</span>" +
              '<span class="tl-time">' + esc(fmtDateTime(ev.time)) + '</span></div><p class="tl-msg">' + esc(ev.message) + "</p>" +
              '<div class="tl-meta"><span class="mono">' + esc(ev.object) + "</span><span>" + esc(ev.namespace) + "</span></div></div></li>";
          }).join("") + "</ul>"
        : emptyState("暂无事件", "", "activity")) +
    "</section>";
}

function formatMemory(mem) {
  const text = String(mem || "");
  if (!text) return "—";
  const num = parseFloat(text);
  if (!Number.isFinite(num)) return text;
  if (text.indexOf("Ki") >= 0) {
    const gib = num / 1024 / 1024;
    return (gib >= 1 ? gib.toFixed(1) : gib.toFixed(2)) + " GiB";
  }
  if (text.indexOf("Mi") >= 0) return (num / 1024).toFixed(1) + " GiB";
  if (text.indexOf("Gi") >= 0) return num.toFixed(1) + " GiB";
  return text;
}
