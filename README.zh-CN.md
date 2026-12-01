# FaultLab

**面向 Kubernetes 的假设驱动韧性验证工具。**

多数混沌工具从「注入什么故障」开始；FaultLab 从「服务必须扛住什么」开始：*网络退化期间，错误率必须低于 1%，P99 延迟必须低于 600 ms*。你把这条承诺声明成 `ResilienceTest`，controller 负责建立基线、注入故障、验证假设，并给出可审计的结论。

FaultLab 是面向实验集群与预发环境的精简参考实现，不是托管式的多租户混沌平台。

[![Go 1.22+](https://img.shields.io/badge/Go-1.22%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Kubernetes 1.25+](https://img.shields.io/badge/Kubernetes-1.25%2B-326CE5?logo=kubernetes&logoColor=white)](https://kubernetes.io/)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)
[![Tests: 381](https://img.shields.io/badge/tests-381-brightgreen)](fl/internal)
[![在线演示](https://img.shields.io/badge/demo-GitHub%20Pages-8b5cf6)](https://kamilhzn.github.io/k8s-fault-lab/)

[English](README.md) | **简体中文**

## 为什么需要 FaultLab

| | 典型故障注入 | FaultLab |
|---|---|---|
| 起点 | 要注入什么故障 | 服务必须守住什么承诺 |
| 成功标准 | 故障注入成功 | 假设是否成立 |
| 基线 | 可选 | 强制门禁 |
| 输出 | 指标与事件 | `Passed`、`Failed`、`Inconclusive`、`Invalid` |

最关键的是**基线**。如果服务在注入前已经不达标，注入后的失败就无法归因于故障。FaultLab 会先采样验证基线；基线不成立时直接判 `Failed`，并且**一次故障都不注入**。

## 声明你的承诺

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

  # 观测窗口内每一条都必须成立。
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

```text
$ kubectl get rt
NAME                     PHASE       VERDICT   AGE
probe-tolerates-200ms    Succeeded   Passed    72s
```

`Phase` 描述生命周期，`Verdict` 描述实验结论。两者刻意分离：实验可以正常跑完，而假设不成立——这同样是一条有价值的实验结果，只是它不是「通过」。

## 快速开始

### 前置条件

- Go 1.22+
- `kubectl`
- Kubernetes 1.25+（已在 k3s `v1.36.5+k3s1` 上验证）

### 安装并运行

```bash
git clone https://github.com/kamilhzn/k8s-fault-lab.git
cd k8s-fault-lab

# 1. 部署示例服务并安装 CRD
kubectl apply -f app/deploy.yaml
kubectl -n faultlab rollout status deploy/probe
kubectl apply -f config/crd/

# 2. 启动 controller（使用本机 kubeconfig）
cd fl
go run ./cmd/manager
```

另开一个终端，在仓库根目录跑一次实验：

```bash
kubectl apply -f config/samples/01-tolerates-latency.yaml
kubectl get rt -w
```

`config/rbac/` 只在 manager 以 ServiceAccount 运行在**集群内**时需要；本机运行直接使用你的 kubeconfig，不需要先 apply RBAC。

## 控制台

![FaultLab 控制台](web/docs/overview.png)

*控制台把实时集群状态、期望副本 vs 实际副本、每条韧性承诺的结论投影到同一个视图。*

控制台是零构建静态站：不需要 npm，不需要打包。它直接读取 Kubernetes API，不注册 informer，也不参与实验状态机——控制台挂掉不会影响任何正在运行的实验。

- **总览**：集群健康度、当前注入、承诺成立率。
- **实验**：每条实验的 phase、verdict、基线与故障窗口。
- **承诺账本**：把所有 hypothesis 摊平，查看哪些被证明、哪些还没跑。
- **集群**：节点、命名空间、工作负载、Pod 与事件。
- **运行实验**：选择目标与模板、编辑假设，创建 `ResilienceTest`。

```bash
cd fl
go run ./cmd/dashboard
# http://127.0.0.1:9090
```

只看内置演示数据（只读）：

```bash
go run ./cmd/dashboard -demo
```

在线演示：<https://kamilhzn.github.io/k8s-fault-lab/>。它使用静态快照，只读，不会连接任何集群。

## AI 运维

![AIOps 事件视图](web/docs/aiops.png)

*AI 运维视图：事件、分析来源、置信度与修复状态。*

针对同一批工作负载，FaultLab 还提供一条可选的 AIOps 闭环：

```text
检测 → 冻结证据 → LLM 或规则引擎 → 动作策略 → 执行 → 验证 → 报告
```

设计边界刻意收得很窄：

- **把演练环境当成真实业务 namespace。** detector 直接监控工作负载本身：`CrashLoopBackOff`、`ErrImagePull`、`OOMKilled`、`NotReady`、`Pending`、`DeploymentUnavailable` 以及节点异常。`ResilienceTest` 只是辅助证据，不是触发条件，因此这套逻辑可以脱离本项目，接到真实业务 namespace。
- **证据由平台截取，模型不持有 Kubernetes client。** 告警发生时冻结工作负载状态、Pod/容器状态、最近事件、日志尾部（单容器 4 KiB、单个事件 16 KiB）和关联实验。prompt 明确要求「证据已冻结，不要请求补充数据」，**没有 tool call，也没有让模型自己执行 kubectl 的回路**。
- **写操作只走白名单。** 模型返回结构化 JSON，服务端再次校验工具名、namespace、目标归属和风险级别；执行前不会把 kubeconfig 交给模型。`rollback_deployment` 与 `scale_deployment` 永远需要人工批准。
- **报告是可带走的交付物。** 每条事件生成 Markdown + JSON，保存在 `~/.faultlab/aiops/`，包含证据、根因、动作、验证和模型元数据。

| 工具 | 风险 | 自动执行 | 作用 |
|---|---|---|---|
| `restart_deployment` | low | 是* | 给 Pod 模板加 `restartedAt`，滚动重启 |
| `delete_pod` | low | 是* | 删除异常 Pod，由 ReplicaSet 重建 |
| `rollback_deployment` | medium | 否 | 回滚到上一个 ReplicaSet 模板 |
| `scale_deployment` | medium | 否 | 在 1–20 副本内调整 |
| `stop_resilience_test` | low | 是* | 删除实验，由 finalizer 撤销故障 |
| `noop` | low | 是* | 只记录结论，不修改集群 |

`*` 仅在显式开启 `-ai-auto-remediate` 时生效；默认路径是人工确认。

### 配置模型

```bash
export FAULTLAB_AI_API_KEY=sk-...
export FAULTLAB_AI_BASE_URL=https://api.deepseek.com/v1
export FAULTLAB_AI_MODEL=deepseek-flash

cd fl
go run ./cmd/dashboard -ai-namespaces faultlab -ai-interval 15s
```

默认模型是 `deepseek-flash`，也支持任意 OpenAI-compatible `/v1/chat/completions` 服务。一次真实事件约消耗 3.0k–3.6k prompt tokens、1.1k–1.6k completion tokens；`max_tokens=3000` 只是上限，不是目标消耗。

没有 API Key 时自动回退到确定性规则，并在 UI 与报告中标注 `source=rules`，不会把规则输出包装成模型结论。

### 真实集群验证

在 k3s 上把 `probe` 镜像改成不存在的 `v404` 后，AIOps 检测到 `ImagePullBackOff`；`deepseek-flash` 以 86% 置信度判断为错误发布，并给出 `rollback_deployment`。人工批准后回滚到上一版模板，`probe` 恢复 3/3 Ready，事件以 `resolved` 关闭。

另一次计划内故障（`FAIL_ON_START=1`）中，模型识别出这是实验预期异常，选择 `noop` 而不是强行重启或回滚。**能修，也知道什么时候不该修**，这条边界比单次修复更重要。

## 架构

```mermaid
flowchart LR
  CR["ResilienceTest CR"] --> C["Controller"]
  C --> B["基线采样"]
  B -->|成立| I["注入故障"]
  B -->|不成立| F["Failed / Invalid"]
  I --> O["观测 + CEL 求值"]
  O --> R["恢复"]
  R --> V["Verdict + status"]
```

controller 负责完整生命周期：基线、注入、观测、恢复、finalizer 清理和 status。故障注入器与假设求值器拆成独立包，controller 只负责状态迁移。

控制台是旁路视图，不属于控制面；AIOps 跑在 dashboard 进程里，与实验 controller 解耦。事件不新增 CRD，而是落在本地文件：证据包含日志、体积不可控，放进 etcd 反而会放大 API Server 写入。

## 测试

```bash
cd fl
go test ./...
go vet ./...
gofmt -l .
```

| 类型 | 用例数 | 说明 |
|---|---:|---|
| 单元测试 | 381 | 纯逻辑，无需集群；含 AIOps 28 条、控制台契约 36 条 |
| envtest | 17（+3 子用例）| 真实 kube-apiserver + etcd；可选二进制 |

envtest 不是装饰。fake client 不会像真实 API Server 那样递增 `metadata.generation`，也不允许更新 `deletionTimestamp`，因此基于 generation 的 predicate 和 finalizer 清理路径在 fake client 下根本测不了。未安装 envtest 资产时这些用例自动 SKIP，`go test ./...` 仍然通过。

## 实测数据

示例探针（3 副本，10 QPS，60 秒，单并发）在注入前后的结果：

| 场景 | 成功/总数 | P50 | P99 |
|---|---:|---:|---:|
| 基线，无故障 | 501 / 501 | 0.78 ms | 1.71 ms |
| `netem` 延迟 200 ms | 111 / 111 | 401.49 ms | 402.85 ms |
| `netem` 丢包 30% | 97 / 98 | 202.43 ms | 2702.93 ms |

两个值得说明的现象：

- 200 ms 延迟最终表现为约 400 ms，因为 `tc netem` 在请求和响应两个方向各生效一次。
- 30% 丢包只造成 98 个样本中的 1 个错误，但 P99 被 TCP 重传推到 2.7 秒。**丢包率不等于用户感知的错误率**；如果要验证错误处理，应该使用 HTTP 层故障。

分位数使用最近秩定义（`ceil(p × N)`），且只统计成功样本，与 `internal/probe/aggregate.go` 一致。

## 目录结构

```text
fl/
├── api/v1alpha1/          CRD 类型
├── cmd/
│   ├── manager/           Controller manager
│   ├── dashboard/         控制台与 AIOps 宿主
│   └── fl/                即时故障实验 CLI
├── config/
│   ├── crd/               CRD 清单
│   ├── rbac/              集群内最小权限
│   └── samples/           示例 ResilienceTest
└── internal/
    ├── controller/        状态机与 verdict
    ├── inject/            netem / podkill / CPU 注入
    ├── probe/             采样、聚合、CEL 求值
    ├── aiops/             检测、证据、分析、动作、报告
    ├── dashboard/         API、快照采集、静态托管
    └── scenarios/         多阶段 YAML 编排

web/
├── assets/                原生 ES Module + CSS（零构建）
├── demo/                  GitHub Pages 静态快照
└── docs/                  README 截图
```

控制台设计与 HTTP 契约见 [`web/README.md`](web/README.md)。

## 限制与安全

| 限制 | 影响 |
|---|---|
| 临时容器不能删除 | 清理依赖 `tc qdisc del`；容器本身留到 Pod 重建 |
| `netem` 主要影响新建连接 | 已建立的 TCP 连接会被重传机制掩盖 |
| 需要 Kubernetes 1.25+ | 更老的集群需要 privileged DaemonSet |
| CPU 故障仅 CLI 支持 | CRD 当前只支持 `netem` 与 `podkill` |
| CRD 清单为手写 | 未引入 `controller-gen`，靠 schema 与测试兜底 |
| 没有 manager Deployment 清单 | 本机运行或自行打包；RBAC 已提供 |
| 控制台没有鉴权 | 默认只监听 `127.0.0.1`，且能创建/删除实验，禁止直接暴露公网 |
| AIOps 单实例 | 事件落本地磁盘，无 HA 或多租户存储 |
| 日志只截断、不脱敏 | 不要把含密钥或个人数据的 namespace 接入模型 |

安全边界：

- 不要提交 `FAULTLAB_AI_API_KEY`、kubeconfig 或包含敏感日志的事件报告。
- 保持 `-ai-namespaces` 足够窄；namespace 白名单是安全边界，但不是完整的授权系统。
- GitHub Pages 演示是纯静态、只读的，不持有任何集群凭据。

## 参与贡献

欢迎提交 Issue 与 Pull Request。提交前请运行：

```bash
cd fl
gofmt -l .
go test ./...
go vet ./...
```

行为变更请补充测试；不要提交构建产物或凭据；涉及用户文档的修改请同步更新 `README.md`。

## License

[MIT](LICENSE)
