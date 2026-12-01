# FaultLab

**Hypothesis-driven resilience validation for Kubernetes.**

Most chaos tools start with a fault. FaultLab starts with a promise: *this service must keep its error rate below 1% and its P99 latency under 600 ms while the network degrades*. You declare that promise as a `ResilienceTest`; the controller establishes a baseline, injects the fault, evaluates the invariant, and returns an auditable verdict.

FaultLab is a compact reference implementation for lab and pre-production clusters, not a hosted multi-tenant chaos platform.

[![Go 1.22+](https://img.shields.io/badge/Go-1.22%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Kubernetes 1.25+](https://img.shields.io/badge/Kubernetes-1.25%2B-326CE5?logo=kubernetes&logoColor=white)](https://kubernetes.io/)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)
[![Tests: 381](https://img.shields.io/badge/tests-381-brightgreen)](fl/internal)
[![Live demo](https://img.shields.io/badge/demo-GitHub%20Pages-8b5cf6)](https://kamilhzn.github.io/k8s-fault-lab/)

**English** | [简体中文](README.zh-CN.md)

## Why FaultLab

| | Typical fault injection | FaultLab |
|---|---|---|
| Starting point | A fault to inject | A promise the service must keep |
| Success criterion | The fault was injected | The hypothesis held |
| Baseline | Optional | Mandatory gate |
| Output | Metrics and events | `Passed`, `Failed`, `Inconclusive`, `Invalid` |

The baseline is the important part. If a service already violates its SLO before any fault is injected, a failure afterwards cannot be attributed to the experiment. FaultLab samples the service first; if the baseline does not hold, the run is marked `Failed` and **no fault is injected**.

## Declare the invariant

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

  # Every expression must hold during the observation window.
  hypothesis:
    - name: error rate below 1%
      expression: "errorRate < 0.01"
    - name: P99 latency below 600ms
      expression: "latencyP99 < 600"
    - name: at least 3 replicas ready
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

`Phase` describes the lifecycle; `Verdict` describes the conclusion. They are deliberately independent: a run can complete successfully while the hypothesis fails. That is a valid — and useful — experimental result.

## Quick start

### Prerequisites

- Go 1.22+
- `kubectl`
- Kubernetes 1.25+ (tested on k3s `v1.36.5+k3s1`)

### Install and run

```bash
git clone https://github.com/kamilhzn/k8s-fault-lab.git
cd k8s-fault-lab

# 1. Deploy the sample service and install the CRD
kubectl apply -f app/deploy.yaml
kubectl -n faultlab rollout status deploy/probe
kubectl apply -f config/crd/

# 2. Start the controller (uses your kubeconfig)
cd fl
go run ./cmd/manager
```

In a second terminal, from the repository root, run an experiment:

```bash
kubectl apply -f config/samples/01-tolerates-latency.yaml
kubectl get rt -w
```

`config/rbac/` is only required when the manager runs **inside** the cluster with a ServiceAccount. For local runs, your kubeconfig provides the credentials.

## Console

![FaultLab console](web/docs/overview.png)

*The console projects live cluster state, desired vs. actual replicas, and resilience verdicts into a single view.*

FaultLab ships a zero-build web console. It reads the Kubernetes API directly, does not register an informer, and does not participate in the experiment state machine. A console failure cannot interrupt a running experiment.

- **Overview** — cluster health, active injections, and the current pass rate.
- **Experiments** — phase, verdict, baseline, fault window, and evidence for each run.
- **Claims ledger** — every hypothesis, flattened across experiments.
- **Cluster** — nodes, namespaces, workloads, pods, and events.
- **Run experiment** — choose a target and template, edit the hypotheses, and create a `ResilienceTest`.

```bash
cd fl
go run ./cmd/dashboard
# http://127.0.0.1:9090
```

For a read-only demo with bundled data:

```bash
go run ./cmd/dashboard -demo
```

The deployed demo is available at <https://kamilhzn.github.io/k8s-fault-lab/>. It is a static, read-only snapshot and cannot touch a cluster.

## AI operations

![AIOps incident view](web/docs/aiops.png)

*The AI operations view: incidents, model source, confidence, and remediation status.*

FaultLab includes an optional AIOps loop for the same workloads it tests:

```text
Detect → freeze evidence → LLM or rules → action policy → execute → verify → report
```

The design is intentionally narrow:

- **The environment is treated as a real production namespace.** The detector watches workloads directly — `CrashLoopBackOff`, `ErrImagePull`, `OOMKilled`, `NotReady`, `Pending`, `DeploymentUnavailable`, and node conditions. `ResilienceTest` objects are supporting evidence, not the trigger, so the same logic works outside this project.
- **The platform gathers evidence; the model never gets a Kubernetes client.** At alert time it freezes the workload state, pod/container status, recent events, log tails (4 KiB per container, 16 KiB per incident), and related experiments. The prompt explicitly forbids requesting more data. There is no tool-calling loop.
- **Writes go through a small allowlist.** The model returns structured JSON; the server validates the tool, namespace, target ownership, and risk before anything is executed. `rollback_deployment` and `scale_deployment` always require human approval.
- **Reports are portable artifacts.** Every incident produces Markdown and JSON under `~/.faultlab/aiops/`, including the evidence, root cause, actions, verification, and model metadata.

| Tool | Risk | Auto-execute | Effect |
|---|---|---|---|
| `restart_deployment` | low | yes* | Rolling restart via `restartedAt` |
| `delete_pod` | low | yes* | Delete and let the ReplicaSet recreate |
| `rollback_deployment` | medium | no | Roll back to the previous ReplicaSet template |
| `scale_deployment` | medium | no | Scale within 1–20 replicas |
| `stop_resilience_test` | low | yes* | Delete the experiment and let its finalizer remove the fault |
| `noop` | low | yes* | Record the conclusion without changing the cluster |

`*` Only when `-ai-auto-remediate` is explicitly enabled. The default is human approval.

### Model configuration

```bash
export FAULTLAB_AI_API_KEY=sk-...
export FAULTLAB_AI_BASE_URL=https://api.deepseek.com/v1
export FAULTLAB_AI_MODEL=deepseek-flash

cd fl
go run ./cmd/dashboard -ai-namespaces faultlab -ai-interval 15s
```

The default model is `deepseek-flash`. Any OpenAI-compatible `/v1/chat/completions` endpoint works. A typical incident consumes roughly 3.0k–3.6k prompt tokens and 1.1k–1.6k completion tokens; `max_tokens=3000` is a ceiling, not a target.

Without an API key, FaultLab falls back to deterministic rules and labels the result `source=rules`. It does not present rule output as a model conclusion.

### Verified on a live cluster

On a k3s cluster, setting the `probe` image to a non-existent `v404` produced `ImagePullBackOff`. `deepseek-flash` identified the bad rollout at 86% confidence and proposed `rollback_deployment`. After approval, the AIOps executor restored the previous template, `probe` returned to 3/3 ready, and the incident closed as `resolved`.

In a separate planned-fault run, the model recognized `FAIL_ON_START=1` as an expected experiment condition and chose `noop` instead of "fixing" it. The guardrail is as important as the remediation.

## Architecture

```mermaid
flowchart LR
  CR["ResilienceTest CR"] --> C["Controller"]
  C --> B["Baseline probe"]
  B -->|pass| I["Inject fault"]
  B -->|fail| F["Failed / Invalid"]
  I --> O["Observe + CEL evaluation"]
  O --> R["Recover"]
  R --> V["Verdict + status"]
```

The controller owns the lifecycle: baseline, injection, observation, recovery, finalizer cleanup, and status. Fault injectors and the hypothesis evaluator are separate packages, so the controller stays focused on state transitions.

The dashboard is an out-of-band view, not part of the control plane. AIOps runs in the dashboard process and is decoupled from the experiment controller. Incidents are stored as files rather than CRDs: evidence includes logs, its size is unbounded, and putting it in etcd would amplify API server writes.

## Testing

```bash
cd fl
go test ./...
go vet ./...
gofmt -l .
```

| Suite | Cases | Notes |
|---|---:|---|
| Unit tests | 381 | Pure logic; no cluster required. Includes 28 AIOps and 36 dashboard contract tests. |
| envtest | 17 (+3 subtests) | Real kube-apiserver + etcd; optional binaries. |

envtest is not decoration. The fake client does not increment `metadata.generation` or allow `deletionTimestamp` updates the way a real API server does, so generation-based predicates and finalizer cleanup cannot be tested with it. When the envtest assets are absent, those cases skip and `go test ./...` still passes.

## Measured behaviour

The sample probe (3 replicas, 10 QPS, 60 s, one concurrent client) was measured before and during fault injection:

| Scenario | Success | P50 | P99 |
|---|---:|---:|---:|
| Baseline, no fault | 501 / 501 | 0.78 ms | 1.71 ms |
| `netem` delay 200 ms | 111 / 111 | 401.49 ms | 402.85 ms |
| `netem` loss 30% | 97 / 98 | 202.43 ms | 2702.93 ms |

Two observations matter:

- A 200 ms delay appears as roughly 400 ms because `tc netem` applies to both request and response paths.
- A 30% packet loss produces only one error in 98 samples, but P99 rises to 2.7 s because TCP retransmits. **Packet loss is not the same as user-visible errors.** Use an HTTP-level fault if error handling is what you need to validate.

Percentiles use the nearest-rank definition (`ceil(p × N)`) and only successful samples, matching `internal/probe/aggregate.go`.

## Project layout

```text
fl/
├── api/v1alpha1/          CRD types
├── cmd/
│   ├── manager/           Controller manager
│   ├── dashboard/         Console and AIOps host
│   └── fl/                CLI for immediate fault experiments
├── config/
│   ├── crd/               CRD manifests
│   ├── rbac/              Minimal in-cluster permissions
│   └── samples/           Example ResilienceTests
└── internal/
    ├── controller/        Lifecycle and verdicts
    ├── inject/            netem, pod-kill, CPU injection
    ├── probe/             Sampling, aggregation, CEL evaluation
    ├── aiops/             Detection, evidence, analysis, actions, reports
    ├── dashboard/         API, snapshot collection, static serving
    └── scenarios/         Multi-stage YAML scenarios

web/
├── assets/                Native ES modules and CSS (no build step)
├── demo/                  Static snapshots for GitHub Pages
└── docs/                  README screenshots
```

Console design and the HTTP contract are documented in [`web/README.md`](web/README.md) (Chinese).

## Limitations and security

| Limitation | Impact |
|---|---|
| Ephemeral containers cannot be removed | Cleanup relies on `tc qdisc del`; the container remains until the pod is recreated. |
| `netem` mainly affects new connections | Established TCP connections are masked by retransmission. |
| Kubernetes 1.25+ required | Older clusters need a privileged DaemonSet instead of ephemeral containers. |
| CPU faults are CLI-only | The CRD currently supports `netem` and `podkill`. |
| CRD manifests are hand-written | No `controller-gen`; schema and tests guard the drift. |
| No manager Deployment manifest | Run the manager locally, or package it yourself; RBAC is provided. |
| Dashboard has no authentication | It binds to `127.0.0.1` by default and can create/delete experiments. Do not expose it publicly. |
| AIOps is single-instance | Incidents live on local disk; there is no HA or multi-tenant storage. |
| Logs are truncated, not redacted | Do not connect namespaces whose logs contain secrets or personal data. |

Security notes:

- Never commit `FAULTLAB_AI_API_KEY`, kubeconfigs, or incident reports containing sensitive logs.
- Keep `-ai-namespaces` narrow. The namespace allowlist is a safety boundary, not a complete authorization system.
- The GitHub Pages demo is static and read-only; it has no cluster credentials.

## Contributing

Issues and pull requests are welcome. Before opening a PR:

```bash
cd fl
gofmt -l .
go test ./...
go vet ./...
```

Please keep behavior changes covered by tests, avoid committing generated binaries or credentials, and update `README.zh-CN.md` when user-facing documentation changes.

## License

[MIT](LICENSE)
