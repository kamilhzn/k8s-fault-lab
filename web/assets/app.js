// app.js —— 数据加载、路由、刷新与事件委托。
//
// 三个必须理解的边界：
//
// 1. 数据源降级只发生在【首次加载】。
//    如果已经在看实时集群，某次刷新失败就绝不能偷偷切成演示数据 ——
//    那会让「刚才明明 3 个副本」突然变成假数据，比报错更危险。
//    正确做法是保留旧快照 + 顶部提示「刷新失败」。
//
// 2. 演示数据的相对时间会整体平移。
//    web/demo/snapshot.json 里的时间戳是固定的，直接打开会显示
//    「300 天前」。所以 demo 模式按 generatedAt 与当前时间的差
//    平移所有 ISO 时间，保证截图和演示永远新鲜。
//
// 3. 前端零构建。
//    没有 npm install、没有打包产物；静态服务器直接托管 web/，
//    本地用 go run ./cmd/dashboard 或任意静态文件服务器都能跑。

import {
  renderOverview, renderExperiments, renderCommitments, renderCluster,
  renderExperimentDetail, renderRun, RUN_TEMPLATES, hypothesisRowHtml,
} from "./views.js";
import { renderAIOps, renderIncidentDetail } from "./aiops.js";
import { fmtRelative, icon, parseDate } from "./ui.js";

const state = {
  snapshot: null,
  source: "live",
  loading: true,
  error: null,
  fallbackReason: null,
  refreshError: null,
  lastLoaded: null,
  route: { name: "overview" },
  ns: "all",
  expFilter: "all",
  expQuery: "",
  commitFilter: "all",
  autoRefresh: true,
  routeKey: "",
  aiops: null,
  aiopsDetail: null,
  aiopsDetailId: "",
  aiopsError: null,
  aiopsLoading: false,
};

const AUTO_REFRESH_MS = 10000;

// ---------- 数据 ----------

function isIsoDate(value) {
  if (typeof value !== "string" || value.length < 19) return false;
  return value.charAt(4) === "-" && value.charAt(7) === "-" &&
    (value.charAt(10) === "T" || value.charAt(10) === " ");
}

function rebaseDemoTimes(data) {
  const generated = parseDate(data.generatedAt);
  if (!generated) return;
  const offset = Date.now() - generated.getTime();
  if (!offset) return;
  const seen = new Set();
  const visit = (node) => {
    if (!node || typeof node !== "object" || seen.has(node)) return;
    seen.add(node);
    if (Array.isArray(node)) {
      for (const item of node) visit(item);
      return;
    }
    for (const key of Object.keys(node)) {
      const value = node[key];
      if (isIsoDate(value)) {
        const d = new Date(value);
        if (!Number.isNaN(d.getTime())) {
          node[key] = new Date(d.getTime() + offset).toISOString();
        }
      } else if (value && typeof value === "object") {
        visit(value);
      }
    }
  };
  visit(data);
  data.generatedAt = new Date().toISOString();
}

function normalize(raw, fallbackReason) {
  const data = Object.assign({}, raw || {});
  data.nodes = data.nodes || [];
  data.namespaces = data.namespaces || [];
  data.deployments = data.deployments || [];
  data.pods = data.pods || [];
  data.events = data.events || [];
  data.warnings = data.warnings || [];
  data.summary = data.summary || {
    nodes: data.nodes.length,
    nodesReady: data.nodes.filter((n) => n.ready).length,
    pods: data.pods.length,
    podsRunning: data.pods.filter((p) => p.phase === "Running").length,
    podsReady: data.pods.filter((p) => p.ready).length,
    podsPending: data.pods.filter((p) => p.phase === "Pending").length,
    podsFailed: data.pods.filter((p) => p.phase === "Failed").length,
    namespaces: data.namespaces.length,
    deployments: data.deployments.length,
  };
  // 兼容旧快照 / 静态 demo：没有 podsReady 时从 Pod.ready 现算。
  if (typeof data.summary.podsReady !== "number") {
    data.summary.podsReady = data.pods.filter((p) => p.ready).length;
  }
  data.experiments = (data.experiments || []).map((exp) => {
    const out = Object.assign({}, exp);
    out.spec = out.spec || { target: {}, hypothesis: [], fault: {} };
    out.spec.hypothesis = out.spec.hypothesis || [];
    out.spec.target = out.spec.target || {};
    out.spec.fault = out.spec.fault || {};
    out.status = out.status || {};
    out.status.hypothesisResults = out.status.hypothesisResults || [];
    out.status.injectedPods = out.status.injectedPods || [];
    out.status.conditions = out.status.conditions || [];
    return out;
  });
  if (data.source === "demo") {
    rebaseDemoTimes(data);
    data.source = "demo";
    data.generatedAt = new Date().toISOString();
  }
  if (!data.generatedAt) data.generatedAt = new Date().toISOString();
  data.fallbackReason = fallbackReason || null;
  return data;
}

function normalizeAIOps(raw) {
  const data = Object.assign({}, raw || {});
  data.status = data.status || {};
  data.incidents = data.incidents || [];
  data.demo = data.status.mode === "demo" || data.demo === true;
  if (data.demo) {
    if (!data.generatedAt) {
      data.generatedAt = data.status.startedAt || new Date().toISOString();
    }
    rebaseDemoTimes(data);
  }
  return data;
}

async function loadAIOps(options) {
  const silent = Boolean(options && options.silent);
  if (!state.aiops) {
    state.aiopsLoading = true;
    if (!silent) render();
  }
  try {
    const raw = await fetchJSON("./api/v1/aiops");
    state.aiops = normalizeAIOps(raw);
    state.aiopsError = null;
  } catch (err) {
    // 纯静态托管（GitHub Pages）没有 API，加载内置样例；
    // 其他错误必须报错，不能把样例伪装成实时事件。
    if (err && err.status === 404) {
      try {
        const raw = await fetchJSON("./demo/aiops.json");
        state.aiops = normalizeAIOps(raw);
        state.aiops.demo = true;
        state.aiopsError = null;
      } catch (demoErr) {
        state.aiopsError = "无法加载 AIOps 数据：" + String(err.message || err) +
          "；内置演示数据也不可用：" + String(demoErr.message || demoErr);
      }
    } else {
      state.aiopsError = "无法读取 AIOps 状态：" + String((err && err.message) || err) +
        "。请确认 dashboard 以 live 模式运行，或显式使用 -demo。";
    }
  }
  state.aiopsLoading = false;
  if (state.route.name === "incident") {
    await loadIncident(state.route.id, { silent: true });
    return;
  }
  if (state.route.name === "aiops") {
    render({ preserveFocus: silent, resetScroll: false });
  }
}

async function loadIncident(id, options) {
  const silent = Boolean(options && options.silent);
  state.aiopsDetailId = id;
  if (state.aiops && state.aiops.demo) {
    const found = (state.aiops.incidents || []).find((inc) => inc.id === id);
    state.aiopsDetail = found || null;
    if (!found) state.aiopsError = "演示数据里没有这个事件：" + id;
    if (state.route.name === "incident") render({ preserveFocus: silent, resetScroll: false });
    return;
  }
  try {
    const raw = await fetchJSON("./api/v1/incidents/" + encodeURIComponent(id));
    state.aiopsDetail = raw.incident || raw;
    state.aiopsError = null;
  } catch (err) {
    state.aiopsDetail = null;
    state.aiopsError = "无法读取事件详情：" + String((err && err.message) || err);
  }
  if (state.route.name === "incident") {
    render({ preserveFocus: silent, resetScroll: false });
  }
}

function refreshCurrent(options) {
  if (state.route.name === "aiops") return loadAIOps(options);
  if (state.route.name === "incident") return loadIncident(state.route.id, options);
  return load(options);
}

async function fetchJSON(url) {
  const res = await fetch(url, {
    cache: "no-store",
    headers: { Accept: "application/json" },
  });
  if (!res.ok) {
    const err = new Error("HTTP " + res.status);
    err.status = res.status;
    throw err;
  }
  return res.json();
}

async function load(options) {
  const silent = Boolean(options && options.silent);
  if (!state.snapshot) {
    state.loading = true;
    render();
  }
  const btn = document.getElementById("refresh-btn");
  if (btn) btn.classList.add("is-spinning");

  try {
    const raw = await fetchJSON("./api/v1/snapshot");
    state.snapshot = normalize(raw, null);
    state.source = state.snapshot.source === "demo" ? "demo" : "live";
    state.fallbackReason = null;
    state.refreshError = null;
    state.error = null;
    state.lastLoaded = Date.now();
  } catch (apiError) {
    // 已有实时快照时，刷新失败只提示，不切换数据源。
    if (state.snapshot && state.source === "live") {
      state.refreshError = String(apiError.message || apiError);
      state.loading = false;
      if (btn) btn.classList.remove("is-spinning");
      updateChrome();
      showToast("刷新失败，继续显示上次的快照", "warn");
      return;
    }
    // 只有 404 才回退演示快照：这是纯静态托管（GitHub Pages /
    // python -m http.server）的正常形态。503 / 网络错误说明「控制台在，
    // 但集群连不上」，此时必须报错，绝不能用演示数据假装集群正常 ——
    // 尤其这个控制台现在可以创建实验，数据源必须诚实。
    if (!apiError || apiError.status !== 404) {
      state.error = "无法连接集群：" + String((apiError && apiError.message) || apiError) +
        "。请确认 kubeconfig 指向可用集群；如需查看演示数据，请显式用 -demo 启动。";
      state.loading = false;
      if (btn) btn.classList.remove("is-spinning");
      render();
      return;
    }
    try {
      const raw = await fetchJSON("./demo/snapshot.json");
      state.snapshot = normalize(raw, null);
      state.source = "demo";
      state.fallbackReason = null;
      state.refreshError = null;
      state.error = null;
      state.lastLoaded = Date.now();
    } catch (demoError) {
      state.error = "无法加载数据：" + String((apiError && apiError.message) || apiError) +
        "；内置演示快照也不可用：" + String(demoError.message || demoError);
      state.loading = false;
      if (btn) btn.classList.remove("is-spinning");
      render();
      return;
    }
  }

  state.loading = false;
  if (btn) btn.classList.remove("is-spinning");
  syncNamespace();
  updateChrome();
  render({ preserveFocus: silent, resetScroll: false });
}

// ---------- 路由 ----------

function parseRoute() {
  let hash = location.hash || "";
  if (hash.charAt(0) === "#") hash = hash.slice(1);
  const parts = hash.split("/").filter(Boolean);
  if (parts.length === 0 || parts[0] === "overview") return { name: "overview" };
  if (parts[0] === "experiments") {
    if (parts.length >= 3) {
      try {
        return { name: "experiment", ns: decodeURIComponent(parts[1]), exp: decodeURIComponent(parts[2]) };
      } catch (err) {
        return { name: "notfound" };
      }
    }
    return { name: "experiments" };
  }
  if (parts[0] === "run") return { name: "run" };
  if (parts[0] === "commitments") return { name: "commitments" };
  if (parts[0] === "cluster") return { name: "cluster" };
  if (parts[0] === "aiops") {
    if (parts.length >= 2) {
      try {
        return { name: "incident", id: decodeURIComponent(parts[1]) };
      } catch (err) {
        return { name: "notfound" };
      }
    }
    return { name: "aiops" };
  }
  return { name: "notfound" };
}

function routeKey(route) {
  if (route.name === "experiment") return "experiment:" + route.ns + "/" + route.exp;
  if (route.name === "incident") return "incident:" + route.id;
  return route.name;
}

// ---------- 渲染 ----------

function render(options) {
  const opts = options || {};
  const view = document.getElementById("view");
  if (!view) return;

  if (state.error && !state.snapshot) {
    view.innerHTML = renderError();
    return;
  }
  if (!state.snapshot) {
    view.innerHTML = renderSkeleton();
    return;
  }

  const scrollY = window.scrollY;
  const active = document.activeElement;
  const focusId = active && active.id ? active.id : null;
  const selection = active && typeof active.selectionStart === "number" ? active.selectionStart : null;

  const route = state.route;
  let html = "";
  if (route.name === "overview") html = renderOverview(state);
  else if (route.name === "experiments") html = renderExperiments(state);
  else if (route.name === "run") html = renderRun(state);
  else if (route.name === "commitments") html = renderCommitments(state);
  else if (route.name === "cluster") html = renderCluster(state);
  else if (route.name === "experiment") html = renderExperimentDetail(state, route.ns, route.exp);
  else if (route.name === "aiops") {
    if (state.aiopsError) html = renderAIOpsError();
    else if (!state.aiops) html = renderAIOpsSkeleton();
    else html = renderAIOps(state);
  } else if (route.name === "incident") {
    if (state.aiopsError && !state.aiopsDetail) html = renderAIOpsError();
    else if (!state.aiops) html = renderAIOpsSkeleton();
    else html = renderIncidentDetail(state, route.id);
  } else html = renderNotFound();

  view.innerHTML = html;
  updateChrome();
  applyExpFilters();
  applyCommitFilters();

  if (opts.resetScroll) {
    window.scrollTo(0, 0);
  } else if (scrollY > 0) {
    window.scrollTo(0, scrollY);
  }
  if (focusId) {
    const el = document.getElementById(focusId);
    if (el) {
      el.focus();
      if (selection !== null && typeof el.setSelectionRange === "function") {
        try { el.setSelectionRange(selection, selection); } catch (err) { /* 非文本输入 */ }
      }
    }
  }
}

function renderSkeleton() {
  return '<div class="skeleton">' +
    '<div class="sk-head"><span class="sk-line sk-line--sm"></span><span class="sk-line sk-line--lg"></span></div>' +
    '<div class="sk-kpis">' + '<div class="sk-card"></div>'.repeat(4) + "</div>" +
    '<div class="sk-columns"><div class="sk-panel sk-panel--wide"></div><div class="sk-panel"></div></div>' +
    '<div class="sk-columns"><div class="sk-panel"></div><div class="sk-panel"></div></div>' +
    "</div>";
}

function renderError() {
  return '<div class="error-state">' + icon("alert", 34) +
    "<h2>无法连接集群</h2><p>" + escape(state.error) + "</p>" +
    '<p class="error-hint">控制台不会自动切到演示数据。确认 kubeconfig 后重试；<br>' +
      "只想看演示 UI 的话，显式启动：<code>go run ./cmd/dashboard -demo</code></p>" +
    '<button type="button" class="btn" data-action="refresh">' + icon("refresh", 15) + " 重新加载</button></div>";
}

function renderNotFound() {
  return '<div class="not-found">' + icon("search", 32) +
    "<h2>页面不存在</h2><p>这个地址没有对应的视图。</p>" +
    '<a class="btn" href="#/overview">回到总览</a></div>';
}

function renderAIOpsError() {
  return '<div class="error-state">' + icon("alert", 34) +
    "<h2>无法读取 AI 运维</h2><p>" + escape(state.aiopsError) + "</p>" +
    '<p class="error-hint">AIOps 只在 live dashboard 中运行；纯静态演示会读取 web/demo/aiops.json。</p>' +
    '<button type="button" class="btn" data-action="refresh">' + icon("refresh", 15) + " 重新加载</button></div>";
}

function renderAIOpsSkeleton() {
  return '<div class="skeleton"><div class="sk-head"><span class="sk-line sk-line--sm"></span>' +
    '<span class="sk-line sk-line--lg"></span></div>' +
    '<div class="sk-kpis">' + '<div class="sk-card"></div>'.repeat(4) + "</div>" +
    '<div class="sk-columns"><div class="sk-panel sk-panel--wide"></div><div class="sk-panel"></div></div></div>';
}

function escape(value) {
  return String(value === undefined || value === null ? "" : value)
    .replace(/[&<>"']/g, (ch) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[ch]));
}

// ---------- 顶部/侧栏 ----------

// 顶栏只放「当前在哪个区」，完整标题留给页面正文，
// 避免同一屏出现两个一模一样的标题（视觉噪音）。
const PAGE_META = {
  overview: ["OVERVIEW", "总览"],
  run: ["RUN EXPERIMENT", "运行"],
  experiments: ["EXPERIMENTS", "实验"],
  commitments: ["COMMITMENTS", "承诺"],
  cluster: ["CLUSTER", "集群"],
  experiment: ["EXPERIMENT DETAIL", "实验详情"],
  aiops: ["AI OPS", "AI 运维"],
  incident: ["INCIDENT DETAIL", "事件详情"],
  notfound: ["NOT FOUND", "页面不存在"],
};

function updateChrome() {
  const s = state.snapshot;
  const route = state.route;
  const meta = PAGE_META[route.name] || PAGE_META.notfound;
  let docTitle = meta[1];
  if (route.name === "experiment" && s) {
    const exp = (s.experiments || []).find((e) => e.namespace === route.ns && e.name === route.exp);
    if (exp) docTitle = exp.name;
  }
  if (route.name === "incident" && route.id) docTitle = route.id;
  const eyebrowEl = document.getElementById("page-eyebrow");
  const titleEl = document.getElementById("page-title");
  if (eyebrowEl) eyebrowEl.textContent = meta[0];
  // 顶栏 h1 固定为「区名」，实验名只在正文和浏览器标题里出现，
  // 否则详情页会在同一屏重复两次实验名。
  if (titleEl) titleEl.textContent = meta[1];
  document.title = docTitle + " · FaultLab";

  const activeNav = route.name === "experiment" ? "experiments" : route.name === "incident" ? "aiops" : route.name;
  const nsWrap = document.querySelector(".ns-select");
  if (nsWrap) nsWrap.hidden = route.name === "aiops" || route.name === "incident";
  document.querySelectorAll("[data-nav]").forEach((el) => {
    const on = el.dataset.nav === activeNav;
    el.classList.toggle("is-active", on);
    if (on) el.setAttribute("aria-current", "page");
    else el.removeAttribute("aria-current");
  });

  const source = document.getElementById("source-pill");
  if (source) {
    const live = state.source === "live";
    source.className = "source-pill " + (live ? "is-live" : "is-demo");
    source.innerHTML = '<span class="live-dot"></span>' + (live ? "LIVE" : "DEMO");
    source.title = live ? "正在读取当前 kubeconfig 指向的集群" : "演示快照，未连接集群";
  }

  const chip = document.getElementById("cluster-chip");
  if (chip) {
    if (s) {
      chip.innerHTML = '<span class="chip-line"><span class="live-dot ' + (s.summary.nodesReady === s.summary.nodes ? "is-ok" : "is-bad") + '"></span>' +
        '<b>' + escape(s.context || "本地集群") + "</b></span>" +
        '<span class="chip-sub">' + escape(s.clusterVersion || "version unknown") + " · " +
        escape(s.summary.nodesReady) + "/" + escape(s.summary.nodes) + " 节点</span>";
    } else {
      chip.innerHTML = '<span class="chip-line"><span class="live-dot"></span><b>正在连接…</b></span>';
    }
  }

  const auto = document.getElementById("auto-toggle");
  if (auto) {
    auto.classList.toggle("is-on", state.autoRefresh);
    auto.setAttribute("aria-pressed", state.autoRefresh ? "true" : "false");
    auto.innerHTML = icon(state.autoRefresh ? "pause" : "play", 14) + (state.autoRefresh ? "自动刷新" : "已暂停");
    auto.title = state.autoRefresh ? "点击暂停 10s 自动刷新" : "点击恢复 10s 自动刷新";
  }

  const banner = document.getElementById("banner");
  if (banner) banner.innerHTML = buildBanners(s);

  const footer = document.getElementById("foot-meta");
  if (footer) {
    footer.innerHTML = "FaultLab · 韧性控制台 · " +
      (state.lastLoaded ? "快照更新于 " + escape(fmtRelative(new Date(state.lastLoaded).toISOString())) : "等待数据");
  }

  syncNamespaceOptions(s);
}

function buildBanners(s) {
  const items = [];
  if (s && s.source === "demo") {
    const note = s.notice || (state.fallbackReason
      ? "无法访问 /api/v1/snapshot（" + state.fallbackReason + "），已加载内置演示快照。"
      : "当前展示内置演示快照（web/demo/snapshot.json），不会连接真实集群。");
    items.push('<div class="banner banner--demo">' + icon("flask", 17) +
      '<div class="banner-text"><strong>演示数据 · 不可写入</strong><span>' + escape(note) +
      " 演示模式只能浏览，不能创建或停止实验。</span></div>" +
      '<code class="banner-code">go run ./cmd/dashboard</code></div>');
  }
  if (state.refreshError) {
    items.push('<div class="banner banner--warn">' + icon("alert", 17) +
      '<div class="banner-text"><strong>刷新失败</strong><span>继续显示上一次成功获取的快照（' +
      escape(state.refreshError) + "）。</span></div></div>");
  }
  if (s && s.warnings && s.warnings.length) {
    items.push('<div class="banner banner--warn">' + icon("alert", 17) +
      '<div class="banner-text"><strong>部分数据缺失</strong><span>' +
      s.warnings.map((w) => escape(w)).join(" · ") + "</span></div></div>");
  }
  return items.join("");
}

function syncNamespace() {
  if (!state.snapshot) return;
  const names = new Set((state.snapshot.namespaces || []).map((n) => n.name));
  for (const d of state.snapshot.deployments || []) names.add(d.namespace);
  for (const e of state.snapshot.experiments || []) names.add(e.namespace);
  if (state.ns !== "all" && !names.has(state.ns)) state.ns = "all";
}

function syncNamespaceOptions(s) {
  const select = document.getElementById("ns-filter");
  if (!select) return;
  const names = new Set();
  if (s) {
    for (const n of s.namespaces || []) names.add(n.name);
    for (const d of s.deployments || []) names.add(d.namespace);
    for (const e of s.experiments || []) names.add(e.namespace);
  }
  const list = Array.from(names).sort();
  const signature = list.join(",") + "|" + state.ns;
  if (select.dataset.signature === signature) return;
  select.dataset.signature = signature;
  select.innerHTML = '<option value="all">全部命名空间</option>' +
    list.map((name) => '<option value="' + escape(name) + '"' + (state.ns === name ? " selected" : "") + ">" +
      escape(name) + "</option>").join("");
}

// ---------- 筛选 ----------

function applyExpFilters() {
  const rows = Array.from(document.querySelectorAll("[data-exp-row]"));
  if (!rows.length) return;
  const query = (state.expQuery || "").trim().toLowerCase();
  let shown = 0;
  for (const row of rows) {
    const statusOK = state.expFilter === "all" || row.dataset.status === state.expFilter;
    const queryOK = !query || (row.dataset.search || "").indexOf(query) >= 0;
    const show = statusOK && queryOK;
    row.hidden = !show;
    if (show) shown++;
  }
  const count = document.getElementById("exp-count");
  if (count) count.textContent = shown + " 个实验";
  const empty = document.getElementById("exp-empty");
  if (empty) empty.hidden = shown > 0;
}

function applyCommitFilters() {
  const rows = Array.from(document.querySelectorAll("[data-commit-row]"));
  if (!rows.length) return;
  let shown = 0;
  for (const row of rows) {
    const show = state.commitFilter === "all" || row.dataset.status === state.commitFilter;
    row.hidden = !show;
    if (show) shown++;
  }
  const count = document.getElementById("commit-count");
  if (count) count.textContent = shown + " 条承诺";
  const empty = document.getElementById("commit-empty");
  if (empty) empty.hidden = shown > 0;
}

function setActiveChip(attribute, value) {
  document.querySelectorAll("[" + attribute + "]").forEach((btn) => {
    btn.classList.toggle("is-active", btn.getAttribute(attribute) === value);
  });
}

// ---------- 交互 ----------

function showToast(message, tone) {
  const toast = document.getElementById("toast");
  if (!toast) return;
  toast.textContent = message;
  toast.className = "toast is-visible" + (tone ? " toast--" + tone : "");
  clearTimeout(showToast.timer);
  showToast.timer = setTimeout(() => { toast.className = "toast"; }, 2600);
}

async function copyText(text) {
  try {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(text);
    } else {
      throw new Error("clipboard unavailable");
    }
  } catch (err) {
    const area = document.createElement("textarea");
    area.value = text;
    area.setAttribute("readonly", "");
    area.style.position = "fixed";
    area.style.opacity = "0";
    document.body.appendChild(area);
    area.select();
    try { document.execCommand("copy"); } catch (e) { /* 忽略 */ }
    document.body.removeChild(area);
  }
  showToast("已复制到剪贴板");
}

// ---------- 写操作 ----------

async function apiWrite(method, url, body) {
  const opts = {
    method,
    cache: "no-store",
    headers: { Accept: "application/json" },
  };
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(url, opts);
  const text = await res.text();
  let data = null;
  if (text) {
    try { data = JSON.parse(text); } catch (err) { /* 非 JSON 错误页 */ }
  }
  if (!res.ok) {
    const message = (data && (data.error || data.message)) || ("HTTP " + res.status);
    throw new Error(message);
  }
  return data || {};
}

function showRunError(message) {
  const box = document.getElementById("run-error");
  if (!box) {
    showToast(message, "warn");
    return;
  }
  box.textContent = message;
  box.hidden = false;
  box.scrollIntoView({ block: "nearest", behavior: "smooth" });
}

function clearRunError() {
  const box = document.getElementById("run-error");
  if (box) {
    box.hidden = true;
    box.textContent = "";
  }
}

function formValue(form, selector) {
  const el = form.querySelector(selector);
  return el ? String(el.value || "").trim() : "";
}

function syncFaultFields() {
  const select = document.getElementById("run-fault-type");
  const type = select ? select.value : "netem";
  const netem = document.querySelector("[data-fault-netem]");
  const podkill = document.querySelector("[data-fault-podkill]");
  if (netem) netem.hidden = type !== "netem";
  if (podkill) podkill.hidden = type !== "podkill";
}

function applyRunTemplate(key) {
  const tpl = RUN_TEMPLATES[key];
  if (!tpl) return;
  const set = (id, value) => {
    const el = document.getElementById(id);
    if (el) el.value = value;
  };
  set("run-duration", tpl.duration);
  set("run-fault-type", tpl.fault.type);
  if (tpl.fault.type === "netem") {
    set("run-delay", tpl.fault.delay || "");
    set("run-jitter", tpl.fault.jitter || "");
    set("run-loss", String(tpl.fault.loss || 0));
  } else {
    set("run-grace", String(tpl.fault.gracePeriod || 30));
  }
  const box = document.getElementById("run-hypotheses");
  if (box) box.innerHTML = tpl.hypotheses.map(hypothesisRowHtml).join("");
  syncFaultFields();
}

function addHypothesisRow() {
  const box = document.getElementById("run-hypotheses");
  if (!box) return;
  box.insertAdjacentHTML("beforeend", hypothesisRowHtml({ name: "", expression: "" }));
  const inputs = box.querySelectorAll("[data-hyp-name]");
  if (inputs.length) inputs[inputs.length - 1].focus();
}

function collectHypotheses(form) {
  return Array.from(form.querySelectorAll("[data-hypothesis-row]"))
    .map((row) => {
      const name = row.querySelector("[data-hyp-name]");
      const expr = row.querySelector("[data-hyp-expr]");
      return {
        name: name ? String(name.value).trim() : "",
        expression: expr ? String(expr.value).trim() : "",
      };
    })
    .filter((h) => h.name || h.expression);
}

function buildRunRequest(form) {
  const targetNS = formValue(form, "#run-target-ns");
  const selector = formValue(form, "#run-target-selector");
  const name = formValue(form, "#run-name");
  const faultType = formValue(form, "#run-fault-type");
  const duration = formValue(form, "#run-duration");
  const sampleInterval = formValue(form, "#run-sample-interval");
  const endpoint = formValue(form, "#run-endpoint");
  const port = Number(formValue(form, "#run-port"));
  const hypothesis = collectHypotheses(form);

  if (!targetNS) throw new Error("target.namespace 不能为空");
  if (!selector) throw new Error("target.selector 不能为空");
  if (!hypothesis.length) throw new Error("至少需要一条承诺");
  for (const h of hypothesis) {
    if (!h.name) throw new Error("每条承诺都需要名称");
    if (!h.expression) throw new Error("每条承诺都需要 CEL 表达式");
  }
  if (name && !/^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/.test(name)) {
    throw new Error("实验名称只能包含小写字母、数字和 -");
  }
  if (!/^[0-9]+(s|m)$/.test(duration)) throw new Error("持续时间只支持 30s / 1m 这种写法");
  if (!/^[0-9]+(ms|s)$/.test(sampleInterval)) throw new Error("采样间隔只支持 500ms / 2s 这种写法");
  if (!Number.isInteger(port) || port < 1 || port > 65535) throw new Error("端口必须在 1-65535 之间");

  const fault = { type: faultType };
  if (faultType === "netem") {
    const delay = formValue(form, "#run-delay");
    const jitter = formValue(form, "#run-jitter");
    const loss = Number(formValue(form, "#run-loss") || 0);
    if (jitter && !delay) throw new Error("设置 jitter 时必须同时设置 delay");
    if (!delay && !(loss > 0)) throw new Error("netem 至少需要 delay 或 loss 之一");
    if (delay && !/^[0-9]+ms$/.test(delay)) throw new Error("delay 只支持 200ms 这种写法");
    if (jitter && !/^[0-9]+ms$/.test(jitter)) throw new Error("jitter 只支持 50ms 这种写法");
    if (!Number.isFinite(loss) || loss < 0 || loss > 100) throw new Error("loss 必须在 0-100 之间");
    if (delay) fault.delay = delay;
    if (jitter) fault.jitter = jitter;
    if (loss > 0) fault.loss = loss;
  } else if (faultType === "podkill") {
    const grace = Number(formValue(form, "#run-grace") || 30);
    if (!Number.isInteger(grace) || grace < 1 || grace > 3600) throw new Error("gracePeriod 必须在 1-3600 秒之间");
    fault.gracePeriod = grace;
  } else {
    throw new Error("未知的故障类型");
  }

  return {
    namespace: targetNS,
    ...(name ? { name } : {}),
    target: { namespace: targetNS, selector },
    hypothesis,
    fault,
    duration,
    sampleInterval,
    endpoint,
    port,
  };
}

async function submitRun(form) {
  clearRunError();
  const btn = form.querySelector("[data-run-submit]");
  const original = btn ? btn.innerHTML : "";
  if (btn) {
    btn.disabled = true;
    btn.textContent = "启动中…";
  }
  try {
    const payload = buildRunRequest(form);
    const data = await apiWrite("POST", "./api/v1/experiments", payload);
    const exp = data.experiment;
    if (!exp || !exp.namespace || !exp.name) throw new Error("服务器没有返回实验对象");
    showToast("实验已创建：" + exp.name);
    await load({ silent: true });
    location.hash = "#/experiments/" + encodeURIComponent(exp.namespace) + "/" + encodeURIComponent(exp.name);
  } catch (err) {
    showRunError(String(err.message || err));
    if (btn) {
      btn.disabled = false;
      btn.innerHTML = original;
    }
  }
}

async function aiopsScan() {
  try {
    await apiWrite("POST", "./api/v1/aiops/scan");
    showToast("巡检完成，事件已刷新");
    await loadAIOps({ silent: true });
  } catch (err) {
    showToast("巡检失败：" + String(err.message || err), "warn");
  }
}

async function approveIncident(id) {
  const ids = Array.from(document.querySelectorAll("[data-action-id]:checked"))
    .map((el) => el.dataset.actionId);
  if (!ids.length) {
    showToast("请先选择要执行的修复动作", "warn");
    return;
  }
  const ok = window.confirm("执行选中的 " + ids.length + " 个修复动作？\n\n" +
    "动作会再次经过 namespace 白名单和目标归属校验；执行后进入观察窗口。");
  if (!ok) return;
  try {
    await apiWrite("POST", "./api/v1/incidents/" + encodeURIComponent(id) + "/actions", { actionIds: ids });
    showToast("修复已开始执行");
    await loadAIOps({ silent: true });
  } catch (err) {
    showToast("执行失败：" + String(err.message || err), "warn");
  }
}

async function ignoreIncident(id) {
  const reason = window.prompt("忽略这个事件的原因（可留空）：", "已确认，非本次变更引入");
  if (reason === null) return;
  try {
    await apiWrite("POST", "./api/v1/incidents/" + encodeURIComponent(id) + "/ignore", { reason });
    showToast("已忽略该事件");
    state.aiopsDetail = null;
    location.hash = "#/aiops";
    await loadAIOps({ silent: true });
  } catch (err) {
    showToast("忽略失败：" + String(err.message || err), "warn");
  }
}

async function reanalyzeIncident(id) {
  const ok = window.confirm("用最新证据重新分析这个事件？\n\n会重新采集 Pod/事件/日志，并替换当前修复建议。");
  if (!ok) return;
  try {
    await apiWrite("POST", "./api/v1/incidents/" + encodeURIComponent(id) + "/reanalyze");
    showToast("已开始重新分析");
    await loadAIOps({ silent: true });
  } catch (err) {
    showToast("重新分析失败：" + String(err.message || err), "warn");
  }
}

async function stopExperiment(namespace, name) {
  if (!namespace || !name) return;
  const ok = window.confirm("停止实验 " + name + "？\n\n会删除 ResilienceTest；controller 会撤销已注入的故障。");
  if (!ok) return;
  try {
    await apiWrite("DELETE", "./api/v1/experiments/" + encodeURIComponent(namespace) + "/" + encodeURIComponent(name));
    showToast("已请求停止：" + name);
    await load({ silent: true });
    location.hash = "#/experiments";
  } catch (err) {
    showToast("停止失败：" + String(err.message || err), "warn");
  }
}

let refreshTimer = null;

function scheduleAutoRefresh() {
  if (refreshTimer) clearInterval(refreshTimer);
  refreshTimer = setInterval(() => {
    if (state.autoRefresh && !document.hidden) refreshCurrent({ silent: true });
  }, AUTO_REFRESH_MS);
}

function bindEvents() {
  document.addEventListener("click", (event) => {
    const target = event.target instanceof Element ? event.target : null;
    if (!target) return;

    if (target.closest("[data-hypothesis-add]")) {
      addHypothesisRow();
      return;
    }
    const removeHyp = target.closest("[data-hypothesis-remove]");
    if (removeHyp) {
      const row = removeHyp.closest("[data-hypothesis-row]");
      if (row) row.remove();
      const box = document.getElementById("run-hypotheses");
      if (box && !box.querySelector("[data-hypothesis-row]")) addHypothesisRow();
      return;
    }

    const expFilter = target.closest("[data-exp-filter]");
    if (expFilter) {
      state.expFilter = expFilter.dataset.expFilter;
      setActiveChip("data-exp-filter", state.expFilter);
      applyExpFilters();
      return;
    }
    const commitFilter = target.closest("[data-commit-filter]");
    if (commitFilter) {
      state.commitFilter = commitFilter.dataset.commitFilter;
      setActiveChip("data-commit-filter", state.commitFilter);
      applyCommitFilters();
      return;
    }
    const action = target.closest("[data-action]");
    if (action) {
      const name = action.dataset.action;
      if (name === "refresh") refreshCurrent({ silent: false });
      else if (name === "aiops-scan") aiopsScan();
      else if (name === "incident-approve") approveIncident(action.dataset.id);
      else if (name === "incident-ignore") ignoreIncident(action.dataset.id);
      else if (name === "incident-reanalyze") reanalyzeIncident(action.dataset.id);
      else if (name === "toggle-auto") {
        state.autoRefresh = !state.autoRefresh;
        updateChrome();
        showToast(state.autoRefresh ? "已恢复自动刷新" : "已暂停自动刷新");
      } else if (name === "copy") {
        copyText(action.dataset.copy || "");
      } else if (name === "stop-experiment") {
        stopExperiment(action.dataset.ns, action.dataset.name);
      }
      return;
    }
    const row = target.closest("[data-href]");
    if (row && !target.closest("a, button")) {
      location.hash = row.dataset.href.replace(/^#/, "");
    }
  });

  document.addEventListener("input", (event) => {
    const target = event.target;
    if (target && target.id === "exp-search") {
      state.expQuery = target.value;
      applyExpFilters();
    }
  });

  document.addEventListener("change", (event) => {
    const target = event.target;
    if (!target) return;
    if (target.id === "ns-filter") {
      state.ns = target.value;
      render();
    } else if (target.id === "run-target") {
      const opt = target.selectedOptions && target.selectedOptions[0];
      if (opt && opt.dataset && opt.dataset.ns) {
        const ns = document.getElementById("run-target-ns");
        const sel = document.getElementById("run-target-selector");
        if (ns) ns.value = opt.dataset.ns;
        if (sel) sel.value = opt.dataset.selector || "";
      }
    } else if (target.id === "run-template") {
      applyRunTemplate(target.value);
    } else if (target.id === "run-fault-type") {
      syncFaultFields();
    }
  });

  document.addEventListener("submit", (event) => {
    const form = event.target && event.target.closest ? event.target.closest("[data-run-form]") : null;
    if (!form) return;
    event.preventDefault();
    submitRun(form);
  });

  document.getElementById("auto-toggle").addEventListener("click", () => {
    state.autoRefresh = !state.autoRefresh;
    updateChrome();
    showToast(state.autoRefresh ? "已恢复自动刷新" : "已暂停自动刷新");
  });
  document.getElementById("refresh-btn").addEventListener("click", () => refreshCurrent({ silent: false }));

  window.addEventListener("hashchange", () => {
    state.route = parseRoute();
    const key = routeKey(state.route);
    const reset = key !== state.routeKey;
    state.routeKey = key;
    if (state.route.name === "incident" && state.aiopsDetail && state.aiopsDetail.id !== state.route.id) {
      state.aiopsDetail = null;
    }
    render({ resetScroll: reset });
    if (state.route.name === "aiops" && !state.aiops) {
      loadAIOps({ silent: true });
    } else if (state.route.name === "incident") {
      if (!state.aiops) loadAIOps({ silent: true });
      else loadIncident(state.route.id, { silent: true });
    }
  });

  document.addEventListener("visibilitychange", () => {
    if (!document.hidden && state.autoRefresh && state.lastLoaded && Date.now() - state.lastLoaded > AUTO_REFRESH_MS) {
      refreshCurrent({ silent: true });
    }
  });
}

function boot() {
  state.route = parseRoute();
  state.routeKey = routeKey(state.route);
  if (!location.hash) {
    history.replaceState(null, "", "#/overview");
    state.route = parseRoute();
    state.routeKey = routeKey(state.route);
  }
  updateChrome();
  render();
  bindEvents();
  scheduleAutoRefresh();
  load({ silent: false });
  loadAIOps({ silent: true });
}

boot();
