# FaultLab Console

> `k8s-fault-lab` 的只读监控台：把 ResilienceTest 的「期望」和「实测」放在同一屏。

![总览](docs/overview.png)

它不替代 kubectl，也不提供「一键注入」按钮。它解决的是另一个问题：
**实验跑完之后，结论、证据和期望状态散落在 YAML、status 和 Event 里，
面试官/同事没有耐心逐个 describe。**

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
    # 默认读取 KUBECONFIG / ~/.kube/config / in-cluster

它使用你当前的 kubeconfig，所以**不需要**额外 apply RBAC（和 go run ./cmd/manager 一样）。
如果 CRD 还没装，页面仍然能显示 Pod / Node / Deployment，只是实验列表为空并给出 warning。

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
| -addr | :9090 | 监听地址 |
| -web | 自动查找 | 前端目录（web/ 或 ../web） |
| -kubeconfig | 空 | 显式指定 kubeconfig |
| -demo | false | 强制演示模式，完全不连集群 |
| -demo-fallback | true | 集群不可达时回退演示数据（页面会标注） |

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
| summary | 节点 / Pod / 命名空间 / 工作负载聚合值 |
| nodes / namespaces / deployments / pods / events | 集群视图 |
| experiments | ResilienceTest 的 spec + status 投影 |

experiments[] 里每一项保留 spec 与 status 的原始语义：

- spec.target / spec.hypothesis / spec.fault / spec.duration / spec.endpoint；
- status.phase / status.verdict / status.baseline / status.duringFault；
- status.hypothesisResults（含 actual 实测值）/ injectedPods / conditions / message。

只做了三件事：时间统一成 RFC3339、拍平 Pod/Deployment status、去掉 managedFields
等无关字段。完整样例见 web/demo/snapshot.json。

### GET /api/v1/health

返回 `{"status":"ok","mode":"live|demo","time":"..."}`。

---

## 目录

    web/
    ├── index.html          应用外壳（导航 / 顶栏 / 挂载点）
    ├── assets/
    │   ├── styles.css      设计令牌 + 全部样式
    │   ├── ui.js           格式化、徽章、阶段管道、环形图
    │   ├── views.js        总览 / 实验 / 承诺 / 集群 / 详情
    │   └── app.js          请求、降级、hash 路由、筛选、自动刷新
    ├── demo/
    │   └── snapshot.json   固定演示快照（时间戳会在浏览器里平移）
    └── docs/               README 用的截图

后端在 fl/cmd/dashboard 与 fl/internal/dashboard：

    fl/cmd/dashboard/main.go             启动、flag、优雅退出
    fl/internal/dashboard/snapshot.go    List 集群 → DTO（含降级 warning）
    fl/internal/dashboard/server.go      静态托管 + 只读 JSON API + demo 回退

---

## 设计取舍

**为什么零构建？**
公开仓库的第一读者是面试官：clone 下来应该能直接看，而不是先 npm install
等三分钟。原生 ES Module + 手写 CSS 没有依赖、没有供应链、没有构建产物，
GitHub Pages 可以直接托管。代价是没有虚拟列表、没有组件库，页面多了要自己维护 ——
对这个规模（4 个视图 + 1 个详情）是划算的。

**为什么只读？**
监控台崩溃不能影响正在观测的实验；更重要的是，把一个「注入故障」按钮
放在演示页面上，迟早会有人误点。写操作只走 kubectl apply 与 CLI。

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

---

## 已知边界

- 没有接 metrics-server：节点只显示 capacity / Pod 密度，不显示实时 CPU、内存用量。
- 快照缓存 2 秒，轮询 10 秒；不是 watch/WebSocket，大集群高频刷新会给 apiserver 压力。
- 表格没有虚拟滚动；Pod 数上千时集群页会变慢（实验室规模没问题）。
- 演示快照是合成数据，只用于展示 UI；真实结论以集群里的 status 为准。
- 默认监听 `:9090` 且**没有鉴权**，只适合本机 / 内网。公网部署前必须加反向代理鉴权；
  GitHub Pages 上只有合成数据，不暴露集群。
