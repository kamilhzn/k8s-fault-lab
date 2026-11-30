# k8s-fault-lab

> **假设驱动的 K8s 韧性验证工具**
> 
> 不是「注入一个故障看看会怎样」，而是「声明服务该扛住什么，让机器去证明它对不对」。

![FaultLab 控制台](web/docs/overview.png)

*监控与操作台：集群状态、工作负载的期望 vs 实际、每条韧性承诺在故障期间是否成立，并可直接发起一次验证。*

![AI 运维](web/docs/aiops.png)

*AI 运维：异常检测 → 自动取证 → 模型分析 → 白名单修复 → 事件报告。*

---

## 这是什么

一句话：**你把韧性承诺写成 YAML，controller 负责证明它成立或不成立。**

```yaml
apiVersion: resilience.faultlab.io/v1alpha1
kind: ResilienceTest
metadata:
  name: probe-tolerates-200ms
  namespace: faultlab
spec:
  target:
    namespace: faultlab
    selector: app=probe

  # ↓ 用户声明的承诺。全部成立才算 PASSED。
  hypothesis:
    - name: 错误率低于 1%
      expression: "errorRate < 0.01"
    - name: P99 延迟低于 600ms
      expression: "latencyP99 < 600"
    - name: 至少 3 个副本就绪
      expression: "readyReplicas >= 3"

  fault:
    type: netem
    delay: 200ms
  duration: 1m
```

```bash
$ kubectl get rt
NAME                     PHASE       VERDICT   AGE
probe-tolerates-200ms    Succeeded   Passed    72s
```

### 和 Chaos Mesh 的区别

|  | Chaos Mesh | 本项目 |
|---|---|---|
| 一等公民 | **故障**（NetworkChaos / PodChaos） | **假设**（hypothesis） |
| 问的问题 | 「你要注入什么故障」 | 「你承诺服务能扛住什么」 |
| 成功标准 | 故障注入成功 | **假设成立与否** |
| 基线 | 无 | **有**：先证明无故障时达标，否则结论无法归因 |
| 结论 | 给你一堆指标 | **Passed / Failed / Inconclusive / Invalid** |

最关键的一步是**基线**：如果服务本来就不达标，注入后失败你分不清
「是故障导致的」还是「本来就不行」。所以本项目在注入前先采样验证 ——
基线不成立直接判 `Failed` 且**一次故障都不注入**。

---

## 控制台：看状态，也发起验证

实验跑完之后，结论、证据和期望状态散落在 YAML、`status` 和 Event 里。
`fl/cmd/dashboard` 把它们投影成一个零构建静态站 —— 不需要 npm，不需要构建。
除了看快照，它还能**创建 / 停止 ResilienceTest**：选目标、套模板、改假设、提交，
剩下的基线、注入、观测、恢复交给 controller。

| 视图 | 回答的问题 |
|---|---|
| **总览** | 集群是否健康？有没有实验正在注入？承诺成立率多少？ |
| **运行实验** | 选目标与模板，写承诺与故障参数，创建一条 ResilienceTest |
| **实验** | 每个实验是 Passed / Failed / Inconclusive / Invalid，可按结论筛选 |
| **承诺账本** | 把所有 hypothesis 摊平：哪些被证明、哪些只是「还没跑」 |
| **集群** | 节点容量、命名空间、工作负载的 desired/ready、Pod 与事件 |
| **AI 运维** | 自动检测异常、截取证据、模型分析、受控修复，并生成可下载的事件报告 |

<img src="web/docs/run.png" alt="运行实验：选目标、写承诺、定故障" width="760">

<img src="web/docs/experiment.png" alt="实验详情：基线 vs 故障期间" width="760">

```bash
# 只看演示：使用仓库内的演示快照，页面顶部会标注 DEMO（只读）
cd fl
go run ./cmd/dashboard -demo
# http://127.0.0.1:9090

# 连接真实集群：读取 KUBECONFIG / ~/.kube/config / in-cluster
go run ./cmd/dashboard
# 默认只监听 127.0.0.1；局域网访问用 -addr :9090

# 要启动实验，还需要 controller 在线
go run ./cmd/manager
```

在线演示（GitHub Pages，纯静态 + 演示快照，只读；首次需在 Settings → Pages 选择 GitHub Actions）：
<https://kamilhzn.github.io/k8s-fault-lab/>

数据契约、目录和设计取舍见 [`web/README.md`](web/README.md)。

---

## AI 运维：告警 → 证据 → 分析 → 修复 → 报告

<img src="web/docs/aiops-detail.png" alt="AI 运维详情：诊断、修复计划与事件报告" width="760">

控制台新增「AI 运维」页：detector 定时扫描指定 namespace 的异常，
在告警时刻**自动截取证据**，交给 LLM（未配置时回退规则引擎）分析，
按白名单工具执行修复，最后生成可下载的 Markdown 事件报告。

### 四条设计边界

**1. 把演练环境当成真实业务场景。**
detector 看的是工作负载本身：CrashLoopBackOff / ContainerError / OOMKilled /
NotReady / Pending / DeploymentUnavailable / NodeNotReady。
ResilienceTest 只是证据的一部分，不是触发条件；只有「已确认违反假设」的实验
才会额外生成一条事件，让 AI 判断是否 stop 实验。这样 AIOps 的逻辑不依赖
这个项目自己的实验，换成真实业务 namespace 也能跑。

**2. 证据由系统截取，模型不持有 Kubernetes client。**
告警发生时，平台冻结一份 Evidence：目标 Deployment 的 desired/ready/available、
Pod 与容器状态、最近 30 条 Event、容器日志尾部（单条 4 KiB、总量 16 KiB）、
关联实验与 baseline/duringFault 指标。模型收到的就是这份 JSON，
prompt 明确要求「证据已冻结，不要请求补充数据」——**没有 tool call，也没有
让模型自己跑 kubectl 的回路**。这样报告可复现，延迟和 API Server 压力也可控。

**3. 修复只走白名单工具，默认人工确认。**

| 工具 | 风险 | 自动执行 | 说明 |
|---|---|---|---|
| `restart_deployment` | low | ✅ | 给 Pod 模板加 restartedAt，滚动重启 |
| `delete_pod` | low | ✅ | 删除异常 Pod，由 ReplicaSet 重建 |
| `rollback_deployment` | medium | ❌ | 回滚到上一个 ReplicaSet 模板 |
| `scale_deployment` | medium | ❌ | 1–20 副本范围内调整 |
| `stop_resilience_test` | low | ✅ | 删除实验，finalizer 撤销故障 |
| `noop` | low | ✅ | 只记录结论，不改集群 |

服务端会再次校验：工具必须在目录内、namespace 必须在 `-ai-namespaces`
白名单、资源名必须等于事件 target 或出现在证据里。默认 `-ai-auto-remediate=false`，
只有 low risk + 显式开启才自动执行；回滚/扩缩容永远需要人工批准。

**4. 报告是能带走的交付物。**
每次分析生成 Markdown 报告（摘要、影响与时间线、证据、根因、处置、验证、
后续建议、模型/Token/Prompt 元数据），同时保存 JSON。页面可直接阅读/下载，
文件落在 `~/.faultlab/aiops/`；dashboard 重启后历史报告还在。

### 生命周期

```text
Detect（连续 2 次确认）
  → Incident（按 target 去重，5 分钟冷却）
  → EvidenceCollector（冻结证据）
  → LLMAnalyzer / rules fallback
  → Policy（白名单 + 目标归属 + 风险级别）
  → 人工批准 / 低风险自动执行
  → Verify（观察窗口）
  → Resolved + 报告
```

事件按 **target**（namespace + kind + name）聚合，而不是按 reason：
同一个 CrashLoop 不会先开一条 NotReady、再开一条 ContainerError。
连续 2 次扫描命中才建事件，避免一次瞬时抖动刷屏；连续 3 个扫描周期
未再命中则自动恢复。整个状态机在 `fl/internal/aiops/engine.go`。

### 配置模型

```bash
export FAULTLAB_AI_API_KEY=sk-...
export FAULTLAB_AI_BASE_URL=https://api.deepseek.com/v1
export FAULTLAB_AI_MODEL=deepseek-flash

cd fl
go run ./cmd/dashboard -addr :9090 -ai-namespaces faultlab -ai-interval 15s
# 可选：只自动执行低风险动作
# go run ./cmd/dashboard -ai-auto-remediate
```

任何 OpenAI-compatible `/v1/chat/completions` 服务都可以接：DeepSeek、
OpenAI、vLLM、Ollama（key 可填任意占位符）。默认模型是 `deepseek-flash`；
一次实测证据包约 3.0k–3.6k prompt tokens、诊断约 1.1k–1.6k completion tokens，
`max_tokens=3000` 只作上限，避免长根因被截断。**没有 API Key 也能跑**：
自动回退到规则引擎，报告和 UI 会明确标注 `source=rules`，不会伪装成模型输出。

API：

- `GET /api/v1/aiops`：状态 + 事件列表；
- `GET /api/v1/incidents/{id}`：完整证据/诊断/报告；
- `GET /api/v1/incidents/{id}/report`：下载 Markdown；
- `POST /api/v1/aiops/scan`：立即巡检；
- `POST /api/v1/incidents/{id}/actions`：批准动作；
- `POST /api/v1/incidents/{id}/ignore` / `reanalyze`：降噪 / 重新分析。

---

## 核心设计

### 1. Phase 与 Verdict 分离

```
Phase   : Pending → Baseline → Injecting → Observing → Recovering → Succeeded/Failed
Verdict : Pending / Passed / Failed / Inconclusive / Invalid
```

**Phase 描述过程，Verdict 描述结论。** 它们不是一一对应的：

| Phase | Verdict | 含义 |
|---|---|---|
| Succeeded | Passed | 实验跑完，假设成立 |
| Succeeded | Failed | 实验跑完，**假设不成立** —— 这是有价值的成功 |
| Succeeded | Inconclusive | 跑完了但没采到数据（目标不可达） |
| Failed | Invalid | **实验压根没跑**，YAML 写错了 |

第三行和第四行是最容易做错的地方：

- **零样本绝不能判 Passed**。Pod 全部消失时 `latencyP99=0`、`errorRate=0`，
  阈值型假设会全部「通过」—— 对着一个不可达的服务报「表现完美」。
  所以 `finalVerdict` 先看数据够不够，再看假设过不过。
- **Invalid 不能并入 Failed**。`Failed` 是「你的服务不行」，`Invalid` 是「你的 YAML 不行」。
  混在一起，用户会去查服务、查网络、查 Pod，而真相是他少打了一个字母。

### 2. `GenerationChangedPredicate` 和它的代价

观测阶段每轮都写 status。如果不加 predicate，写 status 会触发 watch 事件 →
立刻又 Reconcile → 又采样，采样间隔完全失控（设计 2s 一次，实际每秒几百次）。

所以装 `GenerationChangedPredicate`：只在 `metadata.generation` 变化时放行。

**代价**：所有状态转移都必须**显式** `requeueNow()`。原来靠「写 status 顺带
触发下一轮」的代码会静默停住，而且不报错 —— 对象永久卡在某个 Phase。

**还有一个洞必须补**：`kubectl delete` 只改 metadata（设置 `deletionTimestamp`），
generation 不变 → 事件被 predicate 拦掉 → `handleDeletion` 永不执行 →
finalizer 永远摘不掉 → **每个 CR 都删不掉**。

`reconcileFilter` 用 `predicate.Or` 补一个条件：deletionTimestamp 从「无」变「有」时放行。
这条路径由 `TestEnvtestDeleteWhileObserving` 在**真实 API Server** 上验证。

### 3. 连击确认：抖动 ≠ 故障

观测期一次采样违反假设就中止，会被网络抖动误判。所以有确认窗口：

```
首次违反  → 记 BreachSince，继续观测
窗口内恢复 → 清零（这是「持续违反」和「累计违反」的分界线）
持续超窗  → 中止，判 Failed
```

窗口大小 = `max(3 × sampleInterval, 6s)`。优先级是**中止 > 到期**：
最后几秒持续违反且同时到期时，必须报「假设被打破」——
否则一个正在挂掉的服务会被静默判成「正常结束」。

### 4. 分位数口径

用**最近秩**（nearest-rank，`ceil(p × N)`）而不是 `int(n*p)` 向下取整。
两者在 baseline 的 501 个样本上 P90 差 0.01ms（1.11 vs 1.10）、
P99 差 0.03ms（1.71 vs 1.68）—— 数值小，但向下取整在
小样本下会系统性低估长尾，而这正是分位数要回答的问题。

---

## 架构

```
                    ┌──────────────────────────────┐
  kubectl apply ───►│  ResilienceTest CR           │
                    └──────────────┬───────────────┘
                                   │ watch
                    ┌──────────────▼───────────────┐
                    │  controller (状态机)          │
                    │  Baseline → Inject → Observe  │
                    │  → Recover → Verdict          │
                    └───┬──────────────────────┬───┘
                        │                      │
          ┌─────────────▼────────┐   ┌─────────▼──────────┐
          │ internal/inject      │   │ internal/probe     │
          │  netem: 临时容器+tc  │   │  Sampler: HTTP 采样│
          │  podkill: 删 Pod     │   │  Aggregate: 分位数 │
          └──────────────────────┘   │  Evaluate: CEL     │
                                     └────────────────────┘
```

控制台（`cmd/dashboard`）是旁路视图：直接 List API Server，不注册 informer、
不参与状态机；写操作只创建/删除 ResilienceTest —— 它挂了不影响任何正在跑的实验。

AIOps 也跑在 dashboard 进程里，但和实验状态机完全解耦：

```text
Detector ──► EvidenceCollector ──► LLM / rules ──► Action policy ──► Executor
   │              │                                      │
   └── 2 次确认 ───┘                                      └── restart / rollback /
                                                              delete / stop / scale
                                      │
                                      ▼
                              Incident + Markdown report
                              ~/.faultlab/aiops/{id}.json/.md
```

它没有新增 CRD：事件是 append-only 的运营记录，证据含日志、体积不可控，
放 etcd 反而会放大 API Server 写入；文件存储让报告可以脱离集群直接下载。

### 代码结构（一个文件一件事）

```
fl/
├── api/v1alpha1/          CRD 类型定义
├── cmd/
│   ├── fl/                CLI（即时调试：注入→立刻看效果）
│   ├── manager/           controller manager（声明式验证）
│   └── dashboard/         控制台（快照 + 创建/停止实验 + 静态托管）
├── config/
│   ├── crd/               CRD 清单
│   ├── rbac/              最小权限 ClusterRole
│   └── samples/           三个示例 CR
└── internal/
    ├── controller/        状态机
    │   ├── resiliencetest_controller.go  Reconcile 骨架
    │   ├── baseline.go    stepBaseline
    │   ├── inject.go      stepInject / injectNetem / injectPodKill
    │   ├── observe.go     stepObserve
    │   ├── recover.go     stepRecover / finalVerdict
    │   ├── status.go      四个 mark* 出口 + conditions
    │   ├── validate.go    CR 合法性校验
    │   ├── faultops.go    与 inject 包的唯一边界
    │   ├── podfacts.go    从 Pod 读事实（URL / Ready 计数）
    │   ├── runtime.go     manager 注册 / 事件过滤 / requeue
    │   └── observe_helpers.go  纯函数（可脱离 K8s 测试）
    ├── dashboard/         快照采集 / 创建与停止实验 / 静态托管 / demo 回退
    ├── aiops/             AIOps：检测 / 证据 / LLM / 白名单修复 / 报告 / 引擎
    ├── inject/           故障注入器（netem / podkill / cpu）
    ├── probe/            假设验证器（采样 / 聚合 / CEL 求值）
    ├── collect/          证据采集（Pod / Event / EndpointSlice / Node）
    ├── scenarios/        YAML 多阶段场景编排
    └── kube/             client-go 装配

web/                      零构建控制台（原生 ES Module + 手写 CSS + demo 快照）
├── index.html
├── assets/               ui.js / views.js / aiops.js / app.js / styles.css / aiops.css
├── demo/snapshot.json    演示数据（时间戳会在浏览器里平移）
├── demo/aiops.json       AI 运维事件样例（只读）
└── docs/                 README 截图
```

---

## 测试

```bash
# 单元测试（不需要集群）
go test ./...

# envtest：真实 kube-apiserver + etcd
eval $(setup-envtest use 1.31.x -p env)
go test ./internal/controller/ -run TestEnvtest -v
```

| 类型 | 用例数 | 说明 |
|---|---:|---|
| 单元测试 | 381 | 纯逻辑，毫秒级，不需要集群（含 AIOps 28 条、控制台读/写契约 36 条） |
| envtest | 17（+3 子用例）| 真实 kube-apiserver + etcd，约 12s |

> 不装 envtest 二进制时，17 条 envtest 用例自动 SKIP，`go test ./...` 仍然全绿 ——
> 它是可选依赖，不该因为没装就让整个包变红。

### 为什么必须有 envtest

fake client **不是** API Server。实测它在几个关键行为上是假的：

```
创建后                generation = 0
改 spec 后            generation = 0      ← 真 API Server 会 +1
改 metadata 后        generation = 0
SetDeletionTimestamp → error: metadata.deletionTimestamp field is immutable
```

这直接击穿了两个核心机制：`GenerationChangedPredicate` 的判据（generation 变没变），
和 finalizer 的触发条件（deletionTimestamp）。**所以删除路径和状态机续跑，
在 fake client 下根本测不了。**

envtest 覆盖的 7 个边界场景：

1. 连续 Reconcile 5 次只注入一次（幂等性）
2. controller 重启不重复注入（status 足以恢复状态机）
3. 注入成功但写 status 失败（注入被重放，靠 netem 幂等兜住）
4. 基线失败不注入故障
5. 删除 CR 时正在观测（finalizer 正确撤销）
6. 目标 Pod 中途被删（不能判 Passed）
7. 表达式写错判 Invalid（顺带验证 CRD 的 CEL 规则）

---

## 快速开始

顺序不能乱：`app/deploy.yaml` 里带 `Namespace: faultlab`，
而 CRD 的示例、RBAC 的 ServiceAccount 都落在那个命名空间里。

```bash
# 1) 先建命名空间 + 部署被测服务（3 副本探测服务，385 行）
kubectl apply -f app/deploy.yaml
kubectl -n faultlab rollout status deploy/probe

# 2) 装 CRD
kubectl apply -f config/crd/
kubectl get crd resiliencetests.resilience.faultlab.io

# 3) 起 controller
#    ⚠️ 集群外跑（最常见）：用你自己的 kubeconfig，走的是你的权限，
#       所以【不需要】apply config/rbac/ —— 那是给集群内 ServiceAccount 用的。
go run ./cmd/manager &

# 4) 跑一个实验
kubectl apply -f config/samples/01-tolerates-latency.yaml
kubectl get rt -w        # 期望最终 Phase=Succeeded / Verdict=Passed

# 5) 起控制台（含 AIOps；未配置模型时自动用规则引擎）
export FAULTLAB_AI_API_KEY=sk-...          # 可选
export FAULTLAB_AI_BASE_URL=https://api.deepseek.com/v1
export FAULTLAB_AI_MODEL=deepseek-flash
go run ./cmd/dashboard -addr :9090 -ai-namespaces faultlab
```

`config/rbac/` 只在**集群内**部署 manager 时才需要，而且要**先**有 `faultlab`
命名空间（上一步已经建好了）。顺序颠倒会报
`serviceaccount "resiliencetest-controller" not found` 之类的错。

---

## 已知限制

| 限制 | 原因 | 影响 |
|---|---|---|
| 临时容器**不能删除** | K8s 特性：`ephemeralContainers` 只支持追加 | 清理靠 `tc qdisc del`，容器本身留到 Pod 重建 |
| netem 只影响**新建连接**明显 | 已建立 TCP 连接有重传补偿 | 30% 丢包实测错误率只有 1%（98 个样本里 1 个），但 P99 涨到 2.7s |
| 需要 K8s 1.25+ | 临时容器 GA 版本 | 更老的集群要降级到 privileged DaemonSet |
| `isNoPodsErr` 靠字符串匹配 | inject 包没导出哨兵错误 | 文案改动会静默破坏「Pod 已不存在」的判断；`internal/controller/faultops.go` 有注释说明 |
| CRD 手写，非 controller-gen 生成 | 阶段 1 未引入工具链 | `types.go` 和 yaml 可能脱节，靠 `probe/crd_schema_test.go` 加 envtest 装 CRD 兜 |
| manager **没有 Deployment 清单** | 部署产物尚未做 | 只能集群外 `go run`，或自己写 Deployment（RBAC 已备好） |
| `internal/collect` 只接在 CLI 路径 | CR 路径不落证据包 | 实验结束只有 `status`，没有 Event/Pod 快照存档 |
| `fault.type` 只有 netem / podkill | CRD enum 未含 cpu | CLI 支持 `inject cpu`，CR 里还不能用 |
| 临时容器 `targetContainerName` 写死为 `probe` | 见 `internal/inject/netem.go` | 被测 Deployment 的容器名不叫 `probe` 时注入会失败（应改为按 spec 取，是个已知待办） |
| 控制台默认监听 `127.0.0.1:9090` 且**没有鉴权**，但可以创建/删除实验 | 定位是本机 / 内网的受控面板 | 用 `-addr :9090` 放开到局域网前必须加边界防护；GitHub Pages 上只有只读演示数据 |
| 控制台快照缓存 2s、前端轮询 10s | 刻意不用 watch / WebSocket | 大集群高频刷新会给 apiserver 压力；实验室规模无感 |
| AIOps 未配置模型时用规则引擎 | 不把无模型包装成「AI 结论」 | 报告会标注 `source=rules`；语义级根因需要配置 `FAULTLAB_AI_API_KEY` |
| AIOps 事件存本地文件 | 单 dashboard 实例，无 HA | 多副本需要换对象存储/ConfigMap；dashboard 重启不丢已落盘报告 |
| 证据日志只截断、不脱敏 | 4 KiB/条、16 KiB/事件，避免把日志全量送外部模型 | 不要把含密钥/个人数据的日志接入；生产需要额外 redaction |
| AIOps 是单轮分析，没有 tool loop | 证据冻结保证可复现与低延迟 | 模型不能自行补查；需要更多信息时人工点「重新分析」 |
| 没有 metrics-server / Prometheus 时序 | 不依赖非默认组件 | 证据是告警时刻的 point-in-time 快照，趋势要另接监控系统 |

---

## 设计取舍（面试常问）

### 为什么 CR 只做单阶段，多阶段留给 YAML 场景？

CR 的语义是**期望状态**（声明式、天然幂等）；多阶段是**时间序列**（有状态流程）。
把流程塞进 CRD 会让 reconcile 很难保持幂等 —— 它会变成一个带状态的 job 队列。
所以职责划分：**CR 管单阶段生命周期（含 finalizer 清理），场景文件管多阶段编排。**

### 为什么保留 CLI 而不全改成 CR？

调试时你想立刻看到 tc 规则有没有生效，等 controller 走完状态机太慢。
验收时需要可追溯的记录，CLI 的终端输出做不到。两种交互模式各有其位。

### 为什么不重写 inject 包（它用的是 `kubernetes.Interface`）？

`inject` 有 100+ 个测试用例，接收的是 client-go 的 `kubernetes.Interface`；
而 controller-runtime 的 `client.Client` 是另一套接口，两者不能互换。
为了「架构纯洁」去重写已经充分测试的代码，风险大于收益。

这是**有意识的取舍**：降低改造风险优先于架构一致性。

### 为什么不让模型自己调 kubectl / 做多轮 tool call？

因为这会同时牺牲三件事：**可复现、延迟、权限**。

- 证据如果由模型自己查，两次分析看到的集群状态不同，报告无法复盘；
- 每次 tool call 都是一次 API Server 往返，告警风暴时会把控制面压得更糟；
- 模型一旦持有 kubeconfig，它能查的东西就远超过一次诊断需要。

所以这里把职责拆开：**平台负责取证（Read）和白名单执行（Write），模型只做
判断和选动作**。模型输出的是结构化 JSON（summary/rootCause/actions），
服务端再校验 namespace、资源归属和风险级别。代价是模型不能自己补查，
但这个代价换来的是可审计、可回滚、可复现。

---

## 效果数据

对同一个探测服务（3 副本，10 QPS，60s，单并发）注入不同故障后实测，已排除 warmup：

| 场景 | 成功/总数 | 成功率 | P50 | P90 | P99 | Max | 均值 |
|---|---:|---:|---:|---:|---:|---:|---:|
| baseline（无故障） | 501 / 501 | 100% | 0.78ms | 1.11ms | 1.71ms | 6.96ms | 0.85ms |
| delay 200ms | 111 / 111 | 100% | 401.49ms | 401.91ms | 402.85ms | 409.28ms | 401.61ms |
| loss 30% | 97 / 98 | 99.0% | 202.43ms | 1248.22ms | 2702.93ms | 2702.93ms | 458.02ms |

> 分位数只统计**成功的样本**（失败/超时没有有意义的延迟），口径与
> `internal/probe/aggregate.go` 一致：最近秩 `ceil(p×N)`，取排序后第 `ceil(pN)` 个。

三个值得说明的观察：

**① 延迟是精确叠加的。** 注入 200ms 后 P50 从 0.78ms → 401.49ms。
不是 200ms 而是约 2 倍 —— 因为 `tc netem` 在请求和响应两个方向各生效一次。
这个「2 倍」不是 bug，是 egress/ingress 双向延迟的必然结果。

**② 丢包会转化成延迟，而不是错误。** 注入 30% 丢包后：
- 成功率只降到 99.0%（98 个样本里 1 个失败）
- 但 P99 从 1.71ms 涨到 **2702.93ms**（约 1580 倍）

原因是 **TCP 重传补偿**：包丢了会重传，用户端感知到的是「慢」而不是「错」。
这记录了一个真实的认知边界 —— **`tc netem` 的丢包率不等于用户感知的错误率。**
如果想验证「服务能不能扛住错误」，丢包不是合适的故障类型，得用 HTTP 层故障。

**③ 分位数必须配合样本量看。** baseline 有 501 个样本，P99 才有统计意义；
delay200 只有 111 个样本，P99 实际上接近最大值。这也是为什么 status 里
同时存 `sampleCount` 和 `successCount`/`failureCount` —— 只看比率会被分母骗。

> **复现方式**：`measure.sh` 采样（60s / 0.1s 间隔 ≈ 10 QPS / 单并发 / 首 5 条预热）
> → 聚合按 `internal/probe/aggregate.go` 的最近秩口径计算。原始 CSV 与采集脚本
> 放在私有仓库（`scripts/`、`result/`），这里只放结论。
>
> ⚠️ 私有的 `stats.sh` 用的是 `int(n×p)` 向下取整，比最近秩**少取一档**，
> 所以同一份 CSV 两个工具会差一点（baseline P90：1.10 vs 1.11）。
> 上表以 `aggregate.go` 为准 —— 最近秩是分位数的正确定义，脚本那个是历史实现。

---

## License

MIT
