# FaultLab Console

> `k8s-fault-lab` 的监控与操作台：把 ResilienceTest 的「期望」和「实测」放在同一屏，并能声明、启动、停止实验；
> 同时提供 AI 运维闭环：异常检测 → 自动取证 → 模型分析 → 白名单修复 → 事件报告。

![总览](docs/overview.png)

它不替代 kubectl，但提供**受控的写操作**：只创建 / 删除 ResilienceTest，
不直接操作 Pod、tc 或容器运行时。它解决的是另一个问题：
**实验跑完之后，结论、证据和期望状态散落在 YAML、status 和 Event 里，
面试官/同事没有耐心逐个 describe；而手动 apply 一条 CR 又容易把字段写错。**

在线演示：<https://kamilhzn.github.io/k8s-fault-lab/> （GitHub Pages，只有演示快照）

---

## 能看什么

### 总览

- 节点 / Pod / 承诺成立率 / 进行中实验四个 KPI；
- 当前实验的阶段管道（基线 → 注入 → 观测 → 恢复）与耗时；
- **期望 vs 实际**：Deployment 的 spec.replicas 与 Ready 副本；
- 最近结论、集群事件，以及「Phase 是过程，Verdict 是结论」的读法提示。

### 实验

按 Passed / Failed / Inconclusive / Invalid 筛选，点进任意实验：

![实验详情](docs/experiment.png)

- 每条 hypothesis 的表达式、基线值 → 故障期间实测值、成立/违反；
- baseline 与 duringFault 的 P50 / P90 / P99 / Max / Mean 并排对比；
- 故障参数、采样端点、注入 Pod、Conditions 与 Event 时间线。

### 运行实验

![运行实验](docs/run.png)

- 从 Deployment 列表选目标，自动填 `target.namespace` / `selector`，也可手动填写；
- 模板：延迟 200ms / 丢包 30% / 删除 1 个 Pod / 自定义；
- 每条 hypothesis 独立编辑，表单提示可用 CEL 变量；
- 提交后创建 ResilienceTest 并跳到详情页；实验进行中可以在详情页或总览点「停止实验」
  （删除 CR，由 controller 的 finalizer 撤销注入）。

> 写操作需要 controller 在线：`cd fl && go run ./cmd/manager`。
> 如果实验一直停在 Pending，先检查它。

### 承诺账本

把所有实验的 hypothesis 摊平，回答：**我承诺过什么？哪些已经被证明？
哪些只是「还没跑」？** 承诺状态分五种：

| 状态 | 含义 |
|---|---|
| 成立 | 实验结束，表达式为真 |
| 违反 | 实验结束，表达式为假 |
| 正在违反 | 观测中，已触发确认窗口，尚未判负 |
| 待观测 | 实验还在进行，尚无结果 |
| 未验证 | 实验没跑（Invalid / Inconclusive），不是「通过」 |

### 集群

节点容量与 Pod 密度、命名空间汇总、工作负载的 desired/ready、Pod 列表、事件流。
只显示 capacity，不伪造实时用量 —— 这个项目没有依赖 metrics-server。

![集群](docs/cluster.png)

### AI 运维

![AI 运维](docs/aiops.png)

detector 每 `-ai-interval` 扫描一次 `-ai-namespaces`，检测
CrashLoopBackOff / ContainerError / OOMKilled / NotReady / Pending /
DeploymentUnavailable / NodeNotReady；连续 2 次命中才创建事件。
告警时刻冻结证据包（Deployment、Pod、Event、日志尾部、关联实验），
交给 OpenAI-compatible 模型分析；未配置 key 时回退规则引擎并在报告里标注。

- 列表：严重度、目标、根因、状态、置信度、待确认动作数；
- 详情：AI 诊断、证据、修复计划（可勾选动作）、完整 Markdown 报告；
- 操作：立即巡检、批准修复、忽略、重新分析、下载 `.md`；
- 边界：证据由服务端截取，模型不持有 K8s client；修复只走白名单工具，
  namespace/目标归属/风险级别在服务端再次校验；默认人工确认。
- 演示模式（`-demo` 或 GitHub Pages）读取 `demo/aiops.json`，
  只读展示，不会调用真实集群。

修复工具：`restart_deployment` / `delete_pod` / `rollback_deployment` /
`scale_deployment` / `stop_resilience_test` / `noop`。
自动执行只允许 low risk，且需要显式 `-ai-auto-remediate`。

---

## 启动

### 1. 演示模式（不需要集群）

    cd fl
    go run ./cmd/dashboard -demo
    # http://127.0.0.1:9090

数据来自 web/demo/snapshot.json，页面顶部会显示醒目的 **DEMO** 标记
和「演示数据」横幅。快照里的 baseline / delay 指标来自公开 README 的实测表，
另外补了几个合成实验来展示 Failed / Inconclusive / Invalid / Observing 四种状态。

### 2. 连接真实集群

    cd fl
    go run ./cmd/dashboard
    # 默认 127.0.0.1:9090；从局域网访问用 -addr :9090
    # 读取 KUBECONFIG / ~/.kube/config / in-cluster

它使用你当前的 kubeconfig，所以**不需要**额外 apply RBAC（和 go run ./cmd/manager 一样）。
如果 CRD 还没装，页面仍然能显示 Pod / Node / Deployment，只是实验列表为空并给出 warning。

默认**不会**回退演示数据：集群连不上就直接报错。要写实验，还需要 controller 在线：

    cd fl
    go run ./cmd/manager
    # metrics 默认 :8080，可用 -metrics-bind-address=0 关闭

### 3. 纯静态托管（GitHub Pages / 任意文件服务器）

web/ 是零构建的静态目录，直接托管即可：

    cd web
    python3 -m http.server 8080

没有 /api/v1/snapshot 时，前端会自动 fetch demo/snapshot.json，
并在顶部标明这是演示数据。**不会**把演示数据伪装成真实集群。

### 4. 发布演示到 GitHub Pages

仓库自带 `.github/workflows/pages.yml`：push 到 `main` 且改动涉及 `web/**` 时，
自动把 `web/` 作为静态站点发布。首次启用需要在
**Settings → Pages → Build and deployment → Source** 选择 **GitHub Actions**。

线上只跑 `web/demo/snapshot.json`，不会连接任何集群；要让它连真实集群，
必须自己部署 `cmd/dashboard`（见上一节）。

### 常用参数

| 参数 | 默认 | 说明 |
|---|---|---|
| -addr | 127.0.0.1:9090 | 监听地址；局域网访问用 :9090（无鉴权，慎用） |
| -web | 自动查找 | 前端目录（web/ 或 ../web） |
| -kubeconfig | 空 | 显式指定 kubeconfig |
| -demo | false | 强制演示模式，完全不连集群；只读 |
| -demo-fallback | false | 集群不可达时回退演示数据（默认关闭） |
| -aiops | true | 启用 AIOps 检测/取证/分析/修复/报告 |
| -ai-interval | 20s | 扫描间隔；连续 2 次命中才建事件 |
| -ai-namespaces | faultlab | AIOps 允许检测和操作的 namespace，逗号分隔 |
| -ai-auto-remediate | false | 自动执行 low risk 动作；回滚/扩缩容仍需人工 |
| -ai-data-dir | ~/.faultlab/aiops | JSON + Markdown 报告目录 |
| -ai-base-url | https://api.deepseek.com/v1 | OpenAI-compatible base URL（也可用环境变量） |
| -ai-model | deepseek-flash | 模型名（也可用 FAULTLAB_AI_MODEL） |
| -ai-restart-threshold | 5 | 容器重启次数达到多少算异常 |

AI Key 只从环境变量读（避免出现在 `ps` 里）：`FAULTLAB_AI_API_KEY`。
没有 key 时自动回退规则引擎，报告标注 `source=rules`。

---

## 数据契约

### GET /api/v1/snapshot

返回一个完整快照。顶层字段：

| 字段 | 说明 |
|---|---|
| generatedAt | 快照生成时间（RFC3339） |
| source | live 或 demo |
| context | 当前 kubeconfig context |
| clusterVersion | apiserver GitVersion |
| notice | 回退演示数据时的说明 |
| warnings | CRD 缺失、Event 读取失败等降级信息 |
| summary | 节点 / Pod / 命名空间 / 工作负载聚合值（`podsReady` 是 Ready 的 Pod 数，不是 phase=Running 的数） |
| nodes / namespaces / deployments / pods / events | 集群视图 |
| experiments | ResilienceTest 的 spec + status 投影 |

experiments[] 里每一项保留 spec 与 status 的原始语义：

- spec.target / spec.hypothesis / spec.fault / spec.duration / spec.endpoint；
- status.phase / status.verdict / status.baseline / status.duringFault；
- status.hypothesisResults（含 actual 实测值）/ injectedPods / conditions / message。

只做了三件事：时间统一成 RFC3339、拍平 Pod/Deployment status、去掉 managedFields
等无关字段。完整样例见 web/demo/snapshot.json。

### POST /api/v1/experiments

创建一条 ResilienceTest。请求体与 CRD spec 对齐：

```json
{
  "namespace": "faultlab",
  "name": "web-optional",
  "target": {"namespace": "faultlab", "selector": "app=probe"},
  "hypothesis": [
    {"name": "错误率低于 1%", "expression": "errorRate < 0.01"}
  ],
  "fault": {"type": "netem", "delay": "200ms", "jitter": "50ms"},
  "duration": "1m",
  "sampleInterval": "2s",
  "endpoint": "/healthz",
  "port": 8080
}
```

- `name` 省略时使用 `GenerateName: web-`；
- 返回 201 与 `{"experiment": ...}`；
- 输入不合法返回 400，跨站请求 403，演示模式 409。

### DELETE /api/v1/experiments/{namespace}/{name}

删除 CR = 停止实验。controller 的 finalizer 负责撤销 tc / 清理注入，
dashboard 不做直接清理；删除请求返回 200 后，CR 可能短暂处于 Terminating。

### GET /api/v1/health

返回 `{"status":"ok","mode":"live|demo","writable":true,"time":"..."}`。

### GET /api/v1/aiops

返回运营状态 + 事件摘要列表（不携带日志正文）：

```json
{
  "status": {
    "enabled": true, "mode": "live", "provider": "rules",
    "model": "deepseek-flash", "hasApiKey": false,
    "autoRemediate": false, "namespaces": ["faultlab"],
    "intervalSeconds": 20, "counts": {"total": 1, "open": 1, "awaiting": 1}
  },
  "incidents": [
    {"id": "INC-...", "severity": "critical", "status": "awaiting_approval",
     "target": {"kind": "Deployment", "namespace": "faultlab", "name": "crash"},
     "summary": "...", "pendingActions": 1}
  ]
}
```

### GET /api/v1/incidents/{id}

完整事件：alerts、evidence、diagnosis、actions、report。

### GET /api/v1/incidents/{id}/report

下载 Markdown 报告，`Content-Type: text/markdown`。

### POST /api/v1/aiops/scan

立即巡检。demo 模式返回 409。

### POST /api/v1/incidents/{id}/actions

批准并执行动作：

```json
{"actionIds": ["a1"]}
```

返回 202；动作异步执行，客户端轮询事件详情。服务端会再次做白名单、
namespace、目标归属与风险级别校验。

### POST /api/v1/incidents/{id}/ignore / reanalyze

ignore 接收 `{"reason":"..."}`；reanalyze 用最新证据重新分析。
两者都是 200/202，demo 模式 409。

---

## 目录

    web/
    ├── index.html          应用外壳（导航 / 顶栏 / 挂载点）
    ├── assets/
    │   ├── styles.css      设计令牌 + 基础样式
    │   ├── aiops.css       AI 运维页样式
    │   ├── ui.js           格式化、徽章、阶段管道、环形图
    │   ├── views.js        总览 / 实验 / 承诺 / 集群 / 详情
    │   ├── aiops.js        AI 运维列表 / 事件详情 / 安全 Markdown
    │   └── app.js          请求、降级、hash 路由、筛选、自动刷新
    ├── demo/
    │   ├── snapshot.json   固定演示快照（时间戳会在浏览器里平移）
    │   └── aiops.json      AI 运维事件样例（只读）
    └── docs/               README 用的截图

后端在 fl/cmd/dashboard 与 fl/internal/dashboard：

    fl/cmd/dashboard/main.go             启动、flag、优雅退出
    fl/internal/aiops/                   检测 / 证据 / LLM / 修复 / 报告 / 引擎
    fl/internal/dashboard/snapshot.go    List 集群 → DTO（含降级 warning）
    fl/internal/dashboard/actions.go     创建 / 删除 ResilienceTest + 输入校验
    fl/internal/dashboard/server.go      静态托管 + 读 / 写 JSON API + demo 回退

---

## 设计取舍

**为什么零构建？**
公开仓库的第一读者是面试官：clone 下来应该能直接看，而不是先 npm install
等三分钟。原生 ES Module + 手写 CSS 没有依赖、没有供应链、没有构建产物，
GitHub Pages 可以直接托管。代价是没有虚拟列表、没有组件库，页面多了要自己维护 ——
对这个规模（6 个视图 + 1 个详情）是划算的。

**为什么写操作只做 CR 创建/删除？**
故障必须有 spec（目标、假设、持续时间），否则结论无法归因；撤销也必须走
controller 的 finalizer，直接 kill Pod / 改 tc 会留下无法清理的规则。
所以控制台只碰 CR：**dashboard 挂了不影响正在跑的实验，误点也最多是创建一条
可删除的 CR，而不是直接对生产 Pod 动手。**

**为什么演示数据要平移时间？**
snapshot.json 里的时间是固定的。直接打开会显示「300 天前」，
截图也永远像过期数据。所以 demo 模式按 generatedAt 与当前时间的差
平移所有 ISO 时间戳，保证「5 分钟前」永远是真的 5 分钟前。

**为什么刷新失败不切演示数据？**
只有**首次加载**允许回退。已经在看实时集群时，某次刷新失败必须保留旧快照
并提示「刷新失败」；否则 3 个副本会突然变成假数据，比白屏更危险。

**为什么没有图表库？**
需要画的只有：横向对比条、环形占比、阶段管道。手写 CSS/SVG 总共几百行，
换来零依赖和完全可控的视觉；引入 ECharts 会让「clone 即看」变成「先装依赖」。

**为什么 AI 分析不让模型自己调工具？**
模型如果自己 List/Logs，会出现三个问题：同一事件两次分析看到的集群不同、
告警风暴时 API Server 被二次压垮、模型持有的权限远超诊断所需。
所以平台先冻结 Evidence，模型只做判断和选动作；写操作再由服务端按
namespace/目标归属/风险级别复核。代价是不能自动补查，但换来可复现和可审计。

**为什么事件按 target 而不是 reason 聚合？**
同一个 CrashLoop 会先表现为 NotReady、再变成 ContainerError/CrashLoopBackOff。
按 reason 建事件会把一条故障拆成三条，运营视图直接失效。所以 dedup key 用
namespace + kind + name，连续 2 次扫描确认后才建事件，5 分钟内不重复开。

**为什么 AIOps 不新增 CRD？**
事件是 append-only 运营记录，证据里含日志，单个对象可能几十 KB；
放 etcd 会放大 API Server 写入，也不适合直接下载 Markdown。文件存储让
报告脱离集群也能看；要集群化时替换 Store 即可。

---

## 已知边界

- 没有接 metrics-server：节点只显示 capacity / Pod 密度，不显示实时 CPU、内存用量。
- 快照缓存 2 秒，轮询 10 秒；不是 watch/WebSocket，大集群高频刷新会给 apiserver 压力。
- 表格没有虚拟滚动；Pod 数上千时集群页会变慢（实验室规模没问题）。
- 演示快照是合成数据，只用于展示 UI；真实结论以集群里的 status 为准。
- 默认监听 `127.0.0.1:9090`，没有鉴权；用 `:9090` 放开到局域网前必须加边界防护。
- 演示模式只读：GitHub Pages / `-demo` 下「运行实验」页会明确提示不可写入。
- 控制台只创建 / 删除 ResilienceTest，真正的注入和恢复由 controller 完成；
  controller 不在线时实验会停在 Pending。
- AIOps 默认人工确认；开启 `-ai-auto-remediate` 也只自动执行 low risk，
  回滚/扩缩容必须人工。
- 证据日志只做 4 KiB/条、16 KiB/事件的截断，不做脱敏；不要把含密钥的日志接入。
- AIOps 事件存本地 `~/.faultlab/aiops`，单 dashboard 实例；多副本需换 Store。
- 未配置模型 key 时回退规则引擎，报告标注 `source=rules`；语义级根因需要模型。
- 证据是告警时刻的 point-in-time 快照，没有 Prometheus 时序；趋势分析要另接监控。
