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

import { renderOverview, renderExperiments, renderCommitments, renderCluster, renderExperimentDetail } from "./views.js";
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
    podsPending: data.pods.filter((p) => p.phase === "Pending").length,
    podsFailed: data.pods.filter((p) => p.phase === "Failed").length,
    namespaces: data.namespaces.length,
    deployments: data.deployments.length,
  };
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
    try {
      const raw = await fetchJSON("./demo/snapshot.json");
      // 纯静态托管（GitHub Pages / python -m http.server）下 /api 必然 404。
      // 这不是故障，而是一种正常部署形态：用默认的「演示快照」文案，
      // 不要把它写成「无法访问 API」吓跑第一次打开页面的读者。
      const reason = apiError && apiError.status === 404 ? null : String(apiError.message || apiError);
      state.snapshot = normalize(raw, reason);
      state.source = "demo";
      state.fallbackReason = reason;
      state.refreshError = null;
      state.error = null;
      state.lastLoaded = Date.now();
    } catch (demoError) {
      state.error = "无法加载数据：" + String(apiError.message || apiError) +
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
  if (parts[0] === "commitments") return { name: "commitments" };
  if (parts[0] === "cluster") return { name: "cluster" };
  return { name: "notfound" };
}

function routeKey(route) {
  if (route.name === "experiment") return "experiment:" + route.ns + "/" + route.exp;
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
  else if (route.name === "commitments") html = renderCommitments(state);
  else if (route.name === "cluster") html = renderCluster(state);
  else if (route.name === "experiment") html = renderExperimentDetail(state, route.ns, route.exp);
  else html = renderNotFound();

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
    "<h2>无法加载数据</h2><p>" + escape(state.error) + "</p>" +
    '<p class="error-hint">试试：<code>go run ./cmd/dashboard -demo</code></p>' +
    '<button type="button" class="btn" data-action="refresh">' + icon("refresh", 15) + " 重新加载</button></div>";
}

function renderNotFound() {
  return '<div class="not-found">' + icon("search", 32) +
    "<h2>页面不存在</h2><p>这个地址没有对应的视图。</p>" +
    '<a class="btn" href="#/overview">回到总览</a></div>';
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
  experiments: ["EXPERIMENTS", "实验"],
  commitments: ["COMMITMENTS", "承诺"],
  cluster: ["CLUSTER", "集群"],
  experiment: ["EXPERIMENT DETAIL", "实验详情"],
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
  const eyebrowEl = document.getElementById("page-eyebrow");
  const titleEl = document.getElementById("page-title");
  if (eyebrowEl) eyebrowEl.textContent = meta[0];
  // 顶栏 h1 固定为「区名」，实验名只在正文和浏览器标题里出现，
  // 否则详情页会在同一屏重复两次实验名。
  if (titleEl) titleEl.textContent = meta[1];
  document.title = docTitle + " · FaultLab";

  const activeNav = route.name === "experiment" ? "experiments" : route.name;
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
    footer.innerHTML = "FaultLab · 只读控制台 · " +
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
      '<div class="banner-text"><strong>演示数据</strong><span>' + escape(note) + "</span></div>" +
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

let refreshTimer = null;

function scheduleAutoRefresh() {
  if (refreshTimer) clearInterval(refreshTimer);
  refreshTimer = setInterval(() => {
    if (state.autoRefresh && !document.hidden) load({ silent: true });
  }, AUTO_REFRESH_MS);
}

function bindEvents() {
  document.addEventListener("click", (event) => {
    const target = event.target instanceof Element ? event.target : null;
    if (!target) return;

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
      if (name === "refresh") load({ silent: false });
      else if (name === "toggle-auto") {
        state.autoRefresh = !state.autoRefresh;
        updateChrome();
        showToast(state.autoRefresh ? "已恢复自动刷新" : "已暂停自动刷新");
      } else if (name === "copy") {
        copyText(action.dataset.copy || "");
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
    if (target && target.id === "ns-filter") {
      state.ns = target.value;
      render();
    }
  });

  document.getElementById("auto-toggle").addEventListener("click", () => {
    state.autoRefresh = !state.autoRefresh;
    updateChrome();
    showToast(state.autoRefresh ? "已恢复自动刷新" : "已暂停自动刷新");
  });
  document.getElementById("refresh-btn").addEventListener("click", () => load({ silent: false }));

  window.addEventListener("hashchange", () => {
    state.route = parseRoute();
    const key = routeKey(state.route);
    const reset = key !== state.routeKey;
    state.routeKey = key;
    render({ resetScroll: reset });
  });

  document.addEventListener("visibilitychange", () => {
    if (!document.hidden && state.autoRefresh && state.lastLoaded && Date.now() - state.lastLoaded > AUTO_REFRESH_MS) {
      load({ silent: true });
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
}

boot();
