// ui.js —— 纯展示工具：格式化、徽章、管道图、环形图。
//
// 这里刻意不依赖任何框架：页面只有 4 个视图，用模板字符串 + 事件委托
// 已经足够，引入 React/Vue 反而会让公开仓库多出 package.json、
// lockfile、构建产物三套东西。
//
// 安全约定：所有来自集群的字符串都必须经过 esc() 再进 HTML。
// 集群里的 Pod 名、Event message 都是不可信输入（任何有权限的人
// 都能写），不能直接拼进 innerHTML。

export const KNOWN_VARS = [
  "errorRate", "latencyP50", "latencyP90", "latencyP99",
  "latencyMax", "latencyMean", "sampleCount", "readyReplicas",
];

const ESC = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" };

export function esc(value) {
  return String(value === undefined || value === null ? "" : value)
    .replace(/[&<>"']/g, (ch) => ESC[ch]);
}

const ICONS = {
  overview: '<rect x="3" y="3" width="7" height="7" rx="1.6"/><rect x="14" y="3" width="7" height="7" rx="1.6"/><rect x="3" y="14" width="7" height="7" rx="1.6"/><rect x="14" y="14" width="7" height="7" rx="1.6"/>',
  flask: '<path d="M9 3h6"/><path d="M10 3v5.1L4.8 17.3A2 2 0 0 0 6.6 20h10.8a2 2 0 0 0 1.8-2.7L14 8.1V3"/><path d="M7.2 14h9.6"/>',
  shield: '<path d="M12 3 4.5 6v6c0 4.4 3.1 7.6 7.5 9 4.4-1.4 7.5-4.6 7.5-9V6L12 3Z"/><path d="m9 12 2 2 4-4"/>',
  server: '<rect x="3" y="4" width="18" height="7" rx="2"/><rect x="3" y="13" width="18" height="7" rx="2"/><path d="M7 7.5h.01M7 16.5h.01"/>',
  refresh: '<path d="M20 11a8 8 0 1 0-.7 4.5"/><path d="M20 4v7h-7"/>',
  pause: '<rect x="7" y="5" width="4" height="14" rx="1.2"/><rect x="13" y="5" width="4" height="14" rx="1.2"/>',
  play: '<path d="m8 5 11 7-11 7V5Z"/>',
  check: '<path d="m5 12 4.5 4.5L19 7"/>',
  x: '<path d="M6 6l12 12M18 6 6 18"/>',
  alert: '<path d="M12 3 2.8 19a1.5 1.5 0 0 0 1.3 2.2h15.8a1.5 1.5 0 0 0 1.3-2.2L12 3Z"/><path d="M12 9v4M12 17h.01"/>',
  clock: '<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3.5 2"/>',
  activity: '<path d="M3 12h4l2.5-7 5 14L17 12h4"/>',
  copy: '<rect x="9" y="9" width="12" height="12" rx="2"/><path d="M5 15H4a1 1 0 0 1-1-1V4a1 1 0 0 1 1-1h10a1 1 0 0 1 1 1v1"/>',
  plus: '<path d="M12 5v14M5 12h14"/>',
  search: '<circle cx="11" cy="11" r="7"/><path d="m20 20-3.5-3.5"/>',
  zap: '<path d="M13 2 4 14h7l-1 8 9-12h-7l1-8Z"/>',
  box: '<path d="m21 8-9-5-9 5 9 5 9-5Z"/><path d="m3 8v8l9 5 9-5V8"/><path d="M12 13v8"/>',
  network: '<rect x="9" y="3" width="6" height="6" rx="1.5"/><rect x="2" y="15" width="6" height="6" rx="1.5"/><rect x="16" y="15" width="6" height="6" rx="1.5"/><path d="M12 9v3M5 15v-3h14v3"/>',
  layers: '<path d="m12 3 9 5-9 5-9-5 9-5Z"/><path d="m3 13 9 5 9-5"/>',
  chevron: '<path d="m9 6 6 6-6 6"/>',
  back: '<path d="M19 12H5M11 18l-6-6 6-6"/>',
  external: '<path d="M14 4h6v6M20 4l-9 9"/><path d="M19 13v6a1 1 0 0 1-1 1H5a1 1 0 0 1-1-1V6a1 1 0 0 1 1-1h6"/>',
  terminal: '<path d="m5 7 5 5-5 5M12 17h7"/>',
  gauge: '<path d="M12 14a2 2 0 1 0 0-4 2 2 0 0 0 0 4Z"/><path d="M13.4 12.6 19 7"/><path d="M3.5 19a9 9 0 1 1 17 0"/>',
  cpu: '<rect x="6" y="6" width="12" height="12" rx="2"/><path d="M9 2v3M15 2v3M9 19v3M15 19v3M2 9h3M2 15h3M19 9h3M19 15h3"/>',
  memory: '<rect x="3" y="7" width="18" height="10" rx="2"/><path d="M7 17v3M12 17v3M17 17v3M7 7v10M17 7v10"/>',
  dot: '<circle cx="12" cy="12" r="4" fill="currentColor" stroke="none"/>',
  spark: '<path d="m12 3 1.9 5.1L19 10l-5.1 1.9L12 17l-1.9-5.1L5 10l5.1-1.9L12 3Z"/><path d="M19 15v4M17 17h4"/>',
  wrench: '<path d="M14.5 6.5a4 4 0 0 0-5.4 5.4L4 17l3 3 5.1-5.1a4 4 0 0 0 5.4-5.4l-2.5 2.5-2.5-2.5 2.5-2.5Z"/>',
  report: '<path d="M6 3h9l4 4v14H6V3Z"/><path d="M15 3v5h5M9 12h6M9 16h6"/>',
  scan: '<path d="M4 8V5a1 1 0 0 1 1-1h3M16 4h3a1 1 0 0 1 1 1v3M20 16v3a1 1 0 0 1-1 1h-3M8 20H5a1 1 0 0 1-1-1v-3"/><path d="M7 12h10"/>',
  bot: '<rect x="5" y="8" width="14" height="11" rx="3"/><path d="M12 4v4M9 13h.01M15 13h.01M9 16h6"/>',
};

export function icon(name, size = 16, cls = "") {
  const body = ICONS[name] || ICONS.dot;
  return '<svg class="icon ' + esc(cls) + '" width="' + size + '" height="' + size +
    '" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" ' +
    'stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">' + body + "</svg>";
}

export function fmtNum(v, digits = 0) {
  const n = Number(v);
  if (!Number.isFinite(n)) return "—";
  return n.toFixed(digits);
}

export function fmtLatency(v) {
  const n = Number(v);
  if (!Number.isFinite(n)) return "—";
  if (n >= 1000) return (n / 1000).toFixed(2) + "s";
  return n.toFixed(2) + "ms";
}

export function fmtPct(frac, digits = 2) {
  const n = Number(frac);
  if (!Number.isFinite(n)) return "—";
  if (n > 0 && n < 0.00005) return "<0.01%";
  return (n * 100).toFixed(digits) + "%";
}

export function fmtRatio(a, b) {
  const base = Number(a);
  const cur = Number(b);
  if (!Number.isFinite(base) || !Number.isFinite(cur)) return "—";
  if (base === 0) return cur === 0 ? "持平" : "新增";
  const r = cur / base;
  if (r >= 100) return "×" + r.toFixed(0);
  if (r >= 10) return "×" + r.toFixed(1);
  return "×" + r.toFixed(2);
}

export function fmtDuration(seconds) {
  const s = Math.max(0, Math.round(Number(seconds) || 0));
  if (s < 60) return s + "s";
  if (s < 3600) return Math.floor(s / 60) + "m " + String(s % 60).padStart(2, "0") + "s";
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  return h + "h " + String(m).padStart(2, "0") + "m";
}

export function parseDate(value) {
  if (!value) return null;
  const d = new Date(value);
  return Number.isNaN(d.getTime()) ? null : d;
}

export function fmtDateTime(value) {
  const d = parseDate(value);
  if (!d) return "—";
  const mm = String(d.getMonth() + 1).padStart(2, "0");
  const dd = String(d.getDate()).padStart(2, "0");
  const hh = String(d.getHours()).padStart(2, "0");
  const mi = String(d.getMinutes()).padStart(2, "0");
  return mm + "-" + dd + " " + hh + ":" + mi;
}

export function fmtClock(value) {
  const d = parseDate(value);
  if (!d) return "—";
  const hh = String(d.getHours()).padStart(2, "0");
  const mi = String(d.getMinutes()).padStart(2, "0");
  const ss = String(d.getSeconds()).padStart(2, "0");
  return hh + ":" + mi + ":" + ss;
}

export function fmtRelative(value) {
  const d = parseDate(value);
  if (!d) return "—";
  const diff = Math.floor((Date.now() - d.getTime()) / 1000);
  if (diff < 5) return "刚刚";
  if (diff < 60) return diff + " 秒前";
  if (diff < 3600) return Math.floor(diff / 60) + " 分钟前";
  if (diff < 86400) return Math.floor(diff / 3600) + " 小时前";
  if (diff < 86400 * 30) return Math.floor(diff / 86400) + " 天前";
  return fmtDateTime(d);
}

// parseDuration 解析 Go 的 time.ParseDuration 语法（1m30s / 1.5h / 300ms），
// 而不是只看最后一个字符。原来只支持 "90s" 这种单单位写法，
// 用户写 "1m30s" 时进度条会直接变成 0 —— 集群侧明明能跑，页面却不动。
const DURATION_UNITS = {
  ns: 1e-9, us: 1e-6, "µs": 1e-6, "μs": 1e-6,
  ms: 1e-3, s: 1, m: 60, h: 3600, d: 86400,
};

export function parseDuration(value) {
  const text = String(value || "").trim();
  if (!text) return 0;
  const re = /(\d+(?:\.\d+)?)(ns|us|µs|μs|ms|s|m|h|d)/g;
  let total = 0;
  let index = 0;
  let match;
  while ((match = re.exec(text)) !== null) {
    // 中间有无法识别的字符就整体判非法，避免把 "1m-30s" 解析成 90。
    if (match.index !== index) return 0;
    const factor = DURATION_UNITS[match[2]];
    if (factor === undefined) return 0;
    total += Number(match[1]) * factor;
    index = re.lastIndex;
  }
  return index === text.length ? total : 0;
}

const PHASES = {
  Pending: { label: "待开始", tone: "neutral", stage: 0, active: false },
  Baseline: { label: "采集基线", tone: "sky", stage: 0, active: true },
  Injecting: { label: "注入中", tone: "violet", stage: 1, active: true },
  Observing: { label: "观测中", tone: "amber", stage: 2, active: true },
  Recovering: { label: "恢复中", tone: "sky", stage: 3, active: true },
  Succeeded: { label: "已完成", tone: "mint", stage: 4, active: false },
  Failed: { label: "已结束", tone: "red", stage: 4, active: false },
};

export function phaseMeta(phase) {
  // 新建的 CR 在 controller 写 status 之前 phase 是空串；
  // 它不是「未知」，而是「待开始」。
  if (!phase) return PHASES.Pending;
  return PHASES[phase] || { label: phase, tone: "neutral", stage: 0, active: false };
}

const VERDICTS = {
  Passed: { label: "成立", en: "PASSED", tone: "pass", icon: "check" },
  Failed: { label: "未成立", en: "FAILED", tone: "fail", icon: "x" },
  Inconclusive: { label: "无法判定", en: "INCONCLUSIVE", tone: "warn", icon: "alert" },
  Invalid: { label: "配置无效", en: "INVALID", tone: "invalid", icon: "alert" },
  Pending: { label: "待判定", en: "PENDING", tone: "pending", icon: "clock" },
};

export function verdictMeta(verdict) {
  return VERDICTS[verdict] || VERDICTS.Pending;
}

export function verdictBadge(verdict, big = false) {
  const v = verdictMeta(verdict);
  return '<span class="verdict verdict--' + v.tone + (big ? " verdict--lg" : "") + '">' +
    icon(v.icon, big ? 17 : 14) +
    '<span class="verdict-label">' + esc(v.label) + "</span>" +
    '<span class="verdict-en">' + esc(v.en) + "</span></span>";
}

export function phaseBadge(phase) {
  const p = phaseMeta(phase);
  return '<span class="phase phase--' + p.tone + (p.active ? " is-live" : "") + '">' +
    '<span class="phase-dot"></span>' + esc(p.label) + "</span>";
}

export function isActive(exp) {
  return phaseMeta(exp.status && exp.status.phase).active;
}

export function faultText(fault, short = false) {
  if (!fault) return "未指定";
  if (fault.type === "podkill") {
    if (short) return "podkill";
    const grace = Number(fault.gracePeriod || 0);
    return "podkill · 删除 Pod" + (grace > 0 ? "（宽限 " + grace + "s）" : "（0s 强杀）");
  }
  if (fault.type === "netem") {
    const parts = [];
    if (fault.delay && fault.delay !== "0ms") parts.push("延迟 " + fault.delay);
    if (fault.jitter && fault.jitter !== "0ms") parts.push("抖动 " + fault.jitter);
    if (Number(fault.loss) > 0) parts.push("丢包 " + fmtNum(fault.loss, 0) + "%");
    if (parts.length === 0) return short ? "netem" : "netem · 未配置参数";
    return "netem · " + parts.join(" · ");
  }
  return fault.type || "未指定";
}

export function faultIcon(fault) {
  if (!fault) return "zap";
  if (fault.type === "podkill") return "box";
  return "activity";
}

export function stageOf(exp) {
  const st = exp.status || {};
  // Invalid 表示校验没过，实验一步都没执行。若不在这里短路，
  // 下面的 Failed 启发式会把「基线」标成红色失败，
  // 与「实验没有进入基线阶段」的提示自相矛盾。
  if (st.verdict === "Invalid") return 0;
  const p = st.phase || "Pending";
  if (p === "Pending") return 0;
  if (p === "Baseline") return 0;
  if (p === "Injecting") return 1;
  if (p === "Observing") return 2;
  if (p === "Recovering") return 3;
  if (p === "Succeeded") return 4;
  if (p === "Failed") {
    if (st.duringFault) return 4;
    if (st.startedAt) return 3;
    if (st.baseline) return 2;
    return 1;
  }
  return 0;
}

export function pipeline(exp) {
  const stage = stageOf(exp);
  const active = isActive(exp);
  const verdict = (exp.status && exp.status.verdict) || "";
  // Invalid 没有「失败的阶段」——失败发生在进入管道之前，交给下方 note 说明。
  const failed = (exp.status && exp.status.phase) === "Failed" && verdict !== "Invalid";
  const steps = [
    { label: "基线", time: exp.status && exp.status.baseline ? exp.status.baseline.at : null },
    { label: "注入", time: exp.status && exp.status.startedAt },
    { label: "观测", time: null },
    { label: "恢复", time: exp.status && exp.status.completedAt },
  ];
  const items = steps.map((step, i) => {
    let state = "upcoming";
    if (i < stage) state = "done";
    if (active && i === stage) state = "current";
    if (failed && i === stage - 1) state = "failed";
    const time = step.time ? '<span class="step-time">' + esc(fmtClock(step.time)) + "</span>" : "";
    return '<li class="pipeline-step is-' + state + '">' +
      '<span class="step-dot">' + (state === "done" ? icon("check", 11) : state === "failed" ? icon("x", 11) : state === "current" ? '<span class="step-pulse"></span>' : "") + "</span>" +
      '<span class="step-label">' + esc(step.label) + "</span>" + time + "</li>";
  }).join("");
  const invalid = exp.status && exp.status.verdict === "Invalid";
  const note = invalid
    ? '<p class="pipeline-note">配置校验未通过，实验没有进入基线阶段。</p>'
    : "";
  return '<div class="pipeline' + (failed ? " pipeline--failed" : "") + '">' + '<ol class="pipeline-list">' + items + "</ol>" + note + "</div>";
}

export function varsIn(expression) {
  const found = [];
  const text = String(expression || "");
  for (const name of KNOWN_VARS) {
    const idx = text.indexOf(name);
    if (idx >= 0) found.push({ name, idx });
  }
  found.sort((a, b) => a.idx - b.idx);
  return found.map((x) => x.name);
}

export function formatActual(name, value) {
  if (value === undefined || value === null || value === "") return "—";
  const raw = String(value);
  if (name === "errorRate") return fmtPct(Number(value), 2);
  if (name === "sampleCount" || name === "readyReplicas") return raw;
  const n = Number(value);
  if (!Number.isFinite(n)) return raw;
  return n.toFixed(2) + (name.indexOf("latency") === 0 ? "ms" : "");
}

export function buildCommitments(snapshot) {
  const list = [];
  const experiments = (snapshot && snapshot.experiments) || [];
  for (const exp of experiments) {
    const results = (exp.status && exp.status.hypothesisResults) || [];
    const byName = new Map(results.map((r) => [r.name, r]));
    const specs = (exp.spec && exp.spec.hypothesis) || [];
    specs.forEach((h, i) => {
      const result = byName.get(h.name) || results[i] || null;
      const active = isActive(exp);
      let status = "untested";
      if (result) {
        if (result.passed) status = "fulfilled";
        else status = active ? "breaching" : "violated";
      } else if (active) {
        status = "pending";
      }
      list.push({
        key: exp.namespace + "/" + exp.name + "/" + i,
        name: h.name,
        expression: h.expression,
        result,
        experiment: exp,
        active,
        status,
      });
    });
  }
  return list;
}

export function commitmentStats(list) {
  const stats = { total: list.length, fulfilled: 0, violated: 0, wait: 0, untested: 0 };
  for (const c of list) {
    if (c.status === "fulfilled") stats.fulfilled++;
    else if (c.status === "violated") stats.violated++;
    else if (c.status === "untested") stats.untested++;
    else stats.wait++;
  }
  return stats;
}

export function commitmentLabel(status) {
  if (status === "fulfilled") return { label: "成立", tone: "pass", icon: "check" };
  if (status === "violated") return { label: "违反", tone: "fail", icon: "x" };
  if (status === "breaching") return { label: "正在违反", tone: "warn", icon: "alert" };
  if (status === "pending") return { label: "待观测", tone: "pending", icon: "clock" };
  return { label: "未验证", tone: "neutral", icon: "clock" };
}

export function donut(segments, centerValue, centerLabel, size = 140, stroke = 13) {
  const total = segments.reduce((sum, s) => sum + Math.max(0, Number(s.value) || 0), 0);
  const r = (size - stroke) / 2;
  const c = 2 * Math.PI * r;
  let offset = 0;
  let circles = "";
  if (total > 0) {
    for (const seg of segments) {
      const value = Math.max(0, Number(seg.value) || 0);
      if (value === 0) continue;
      const len = (value / total) * c;
      circles += '<circle class="donut-seg ' + esc(seg.tone) + '" cx="' + size / 2 + '" cy="' + size / 2 +
        '" r="' + r + '" stroke-width="' + stroke + '" stroke-dasharray="' + len.toFixed(2) + " " + (c - len).toFixed(2) +
        '" stroke-dashoffset="' + (-offset).toFixed(2) + '"></circle>';
      offset += len;
    }
  } else {
    circles = '<circle class="donut-seg empty" cx="' + size / 2 + '" cy="' + size / 2 + '" r="' + r +
      '" stroke-width="' + stroke + '" stroke-dasharray="0 ' + c.toFixed(2) + '"></circle>';
  }
  return '<div class="donut" style="--donut-size:' + size + 'px">' +
    '<svg viewBox="0 0 ' + size + " " + size + '" width="' + size + '" height="' + size + '" aria-hidden="true">' + circles + "</svg>" +
    '<div class="donut-center"><strong>' + esc(centerValue) + "</strong><span>" + esc(centerLabel) + "</span></div></div>";
}

export function expHref(exp) {
  return "#/experiments/" + encodeURIComponent(exp.namespace) + "/" + encodeURIComponent(exp.name);
}

export function elapsedText(exp) {
  const start = parseDate((exp.status && exp.status.startedAt) || exp.createdAt);
  if (!start) return "—";
  const end = parseDate(exp.status && exp.status.completedAt) || new Date();
  return fmtDuration(Math.max(0, (end.getTime() - start.getTime()) / 1000));
}

export function statusText(type) {
  return type === "Warning" ? "警告" : "正常";
}

export function truthyStatus(status) {
  return status === "True";
}
