# FaultLab Console

> `k8s-fault-lab` 的监控与操作台：把 ResilienceTest 的「期望」和「实测」放在同一屏，并能声明、启动、停止实验。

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
    fl/internal/dashboard/actions.go     创建 / 删除 ResilienceTest + 输入校验
    fl/internal/dashboard/server.go      静态托管 + 读 / 写 JSON API + demo 回退

---

## 设计取舍

**为什么零构建？**
公开仓库的第一读者是面试官：clone 下来应该能直接看，而不是先 npm install
等三分钟。原生 ES Module + 手写 CSS 没有依赖、没有供应链、没有构建产物，
GitHub Pages 可以直接托管。代价是没有虚拟列表、没有组件库，页面多了要自己维护 ——
对这个规模（4 个视图 + 1 个详情）是划算的。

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
