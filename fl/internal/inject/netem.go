package inject

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/utils/ptr"
)

type NetemOption struct {
	Namespace     string
	LabelSelector string
	Delay         time.Duration // 延迟
	Jitter        time.Duration // 抖动
	Loss          float64       // 丢包率 0-100
	Corrupt       float64       // 包损坏率
	Duplicate     float64       // 重复率
	Bandwidth     string        // 带宽限制，如 "1mbit"
	Burst         string
	Latency       string
	Interface     string // 默认 eth0
	DryRun        bool
}

type NetemResult struct {
	Targets []string
	Fail    []string
	At      time.Time
	DryRun  bool
}

func Netem(ctx context.Context, cs kubernetes.Interface, cfg *rest.Config, o NetemOption) (*NetemResult, error) {
	if o.Namespace == "" {
		return nil, fmt.Errorf("namespace 不能为空")
	}
	if o.LabelSelector == "" {
		return nil, fmt.Errorf("拒绝执行：selector 为空会匹配全部 Pod，请显式指定如 app=probe")
	}
	if o.Delay.Milliseconds() == 0 && o.Loss == 0 {
		return nil, fmt.Errorf("至少执行延迟或丢包其中一个！")
	}

	list, err := cs.CoreV1().Pods(o.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: o.LabelSelector,
	})
	if err != nil {
		return nil, fmt.Errorf("列出 Pod 失败: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, fmt.Errorf("没有匹配的命名空间 %s 没有匹配 %q 的 Pod", o.Namespace, o.LabelSelector)
	}

	result := &NetemResult{
		At:      time.Now(),
		DryRun:  o.DryRun,
		Targets: make([]string, 0, len(list.Items)),
		Fail:    make([]string, 0, len(list.Items)),
	}

	// 补默认值。失败直接返回给用户，不在这里打印后继续。
	if err := o.withDefaults(); err != nil {
		return nil, err
	}

	cmds, err := buildTcCmds(o)
	if err != nil {
		return nil, err
	}

	// 先把要执行的命令打出来，再动手。
	// 这条习惯能让你在 tc 语法错误时少绕一大圈——之前就吃过亏。
	fmt.Fprintf(os.Stderr, "[DEBUG] 将执行 %d 条 tc 命令:\n", len(cmds))
	for i, c := range cmds {
		fmt.Fprintf(os.Stderr, "  %d) %s\n", i+1, c)
	}

	for i := range list.Items {
		p := &list.Items[i]

		hasEphemeral := false
		var ecStatus *corev1.ContainerStatus
		for i := range p.Status.EphemeralContainerStatuses {
			if p.Status.EphemeralContainerStatuses[i].Name == "netchaos" {
				ecStatus = &p.Status.EphemeralContainerStatuses[i]
				hasEphemeral = true
				break
			}
		}
		// 复用已有 netchaos：直接 exec 下发新规则。
		// 前提是容器仍在 Running——若之前实验失败导致它 Terminated，
		// exec 会报 "container not found"，这里的检查给出更明确的指引。
		if hasEphemeral {
			if ecStatus == nil || ecStatus.State.Running == nil {
				// 单个 Pod 的 netchaos 失效不应中断整个批次：
				// 多副本场景下，其余 Pod 仍应被注入，失败的记入 Fail
				// 由调用方汇总报告。之前的实现是直接 return，
				// 导致"匹配 3 个 Pod，第 1 个有问题就全军覆没"。
				result.Fail = append(result.Fail,
					fmt.Sprintf("%s（netchaos 未 Running，请重建 Pod）", p.Name))
				continue
			}
			out, err := applyTcCmds(ctx, cfg, cs, o.Namespace, p.Name, "netchaos", cmds)
			if err != nil {
				result.Fail = append(result.Fail,
					fmt.Sprintf("%s（复用容器下发失败: %v）", p.Name, err))
				_ = out
				continue
			}
			result.Targets = append(result.Targets, p.Name)
			continue
		}

		ec := corev1.EphemeralContainer{
			EphemeralContainerCommon: corev1.EphemeralContainerCommon{
				Name:    "netchaos",
				Image:   "localhost:5000/netshoot:latest",
				Command: []string{"sleep", "infinity"},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser:                ptr.To(int64(0)),
					RunAsNonRoot:             ptr.To(false),
					AllowPrivilegeEscalation: ptr.To(true),
					Capabilities: &corev1.Capabilities{
						Add: []corev1.Capability{"NET_ADMIN"},
					},
				},
			},
			TargetContainerName: "probe",
		}

		p.Spec.EphemeralContainers = append(p.Spec.EphemeralContainers, ec)

		if o.DryRun {
			// dry-run 不真的下发，但要让调用方知道「本来会注入哪些」。
			// 这是 Targets 在 dry-run 下的语义：匹配到的目标。
			result.Targets = append(result.Targets, p.Name)
			continue
		}

		_, err := cs.CoreV1().Pods(o.Namespace).UpdateEphemeralContainers(
			ctx, p.Name, p, metav1.UpdateOptions{})
		if err != nil {
			result.Fail = append(result.Fail,
				fmt.Sprintf("%s（创建临时容器失败: %v）", p.Name, err))
			continue
		}

		err = waitEphemeralRunning(ctx, cs, o.Namespace, p.Name, "netchaos")
		if err != nil {
			result.Fail = append(result.Fail,
				fmt.Sprintf("%s（等待 netchaos 就绪失败: %v）", p.Name, err))
			continue
		}

		out, err := applyTcCmds(ctx, cfg, cs, o.Namespace, p.Name, "netchaos", cmds)
		if err != nil {
			result.Fail = append(result.Fail,
				fmt.Sprintf("%s（tc 下发失败: %v，输出: %s）", p.Name, err, out))
			continue
		}

		// ★ Targets 只在【真的成功】时才追加。
		//
		//	这里原来写在创建临时容器之前，于是「匹配到 3 个 Pod、
		//	3 个全部注入失败」时 Targets 仍然是 3 —— 调用方用
		//	len(Targets) == 0 判「有没有注入成功」，永远不会成立。
		//
		//	后果：注入完全没生效，实验却进了 Observing 阶段，
		//	最后对着一个「没有故障的服务」判 Verdict=Passed。
		//	这正是本项目最想避免的那类错误结论：
		//	误报失败会让人去查，误报通过会让人放心地不去查。
		//
		//	现在 Targets 的语义统一成「真的注入成功的 Pod」，
		//	与 Recover 的 Targets（真的清理成功的 Pod）保持一致。
		result.Targets = append(result.Targets, p.Name)
	}

	return result, nil
}

func Recover(ctx context.Context, cs kubernetes.Interface, cfg *rest.Config, o NetemOption) (*NetemResult, error) {
	if o.Namespace == "" {
		return nil, fmt.Errorf("namespace 不能为空")
	}
	if o.LabelSelector == "" {
		return nil, fmt.Errorf("拒绝执行：selector 为空会匹配全部 Pod，请显式指定如 app=probe")
	}

	list, err := cs.CoreV1().Pods(o.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: o.LabelSelector,
	})
	if err != nil {
		return nil, fmt.Errorf("列出 Pod 失败: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, fmt.Errorf("没有匹配的命名空间 %s 没有匹配 %q 的 Pod", o.Namespace, o.LabelSelector)
	}

	result := &NetemResult{
		Targets: make([]string, 0),
		Fail:    make([]string, 0),
		At:      time.Now(),
	}

	// 补默认接口名。Recover 不注入任何故障，所以不走 withDefaults
	// （它会对 loss/bandwidth 做校验），只补 Interface 即可。
	// 不补的话，调用方传空 Interface 会生成 "tc qdisc del dev  root" ——
	// 缺设备名的命令，tc 会报错但错误信息很难懂。
	if o.Interface == "" {
		o.Interface = "eth0"
	}

	for i := range list.Items {
		p := &list.Items[i]

		hasEphemeral := false
		var ecStatus *corev1.ContainerStatus
		for i := range p.Status.EphemeralContainerStatuses {
			if p.Status.EphemeralContainerStatuses[i].Name == "netchaos" {
				ecStatus = &p.Status.EphemeralContainerStatuses[i]
				hasEphemeral = true
				break
			}
		}

		// 没有 netchaos 的 Pod 直接跳过。
		//
		// 这是 recover 的正确语义：恢复到"无规则"状态，本来就没注入过的
		// Pod 已经是目标状态，不是错误。之前的实现在这里 continue 了，
		// 但 Target 里不记录——调用方无法区分"跳过了"和"失败了"。
		// 现在跳过即可，由 runRecover 汇总时说明。
		if !hasEphemeral {
			continue
		}

		if ecStatus == nil || ecStatus.State.Running == nil {
			// netchaos 已 Terminated：容器没了，tc 规则随 netns 一起消失，
			// 实际上已经是"恢复"状态。记录到 Fail 只为让用户知道
			// 这个 Pod 需要重建才能再用（临时容器不能删）。
			result.Fail = append(result.Fail,
				fmt.Sprintf("%s（netchaos 已终止，规则已随 netns 释放，但需重建 Pod 才能再次注入）", p.Name))
			continue
		}

		cmd := []string{fmt.Sprintf("tc qdisc del dev %s root 2>/dev/null || true", o.Interface)}
		out, err := applyTcCmds(ctx, cfg, cs, o.Namespace, p.Name, "netchaos", cmd)
		if err != nil {
			result.Fail = append(result.Fail,
				fmt.Sprintf("%s（清除规则失败: %v，输出: %s）", p.Name, err, out))
			continue
		}
		result.Targets = append(result.Targets, p.Name)
	}

	return result, nil
}

func applyTcCmds(ctx context.Context, cfg *rest.Config, cs kubernetes.Interface,
	ns, pod, container string, cmds []string) (string, error) {

	var allOut strings.Builder
	for i, c := range cmds {
		out, err := execOne(ctx, cfg, cs, ns, pod, container, c)
		allOut.WriteString(out)
		if err != nil {
			return allOut.String(), fmt.Errorf("第 %d/%d 条失败：%s -> %w", i+1, len(cmds), c, err)
		}
	}
	return allOut.String(), nil
}

func execOne(ctx context.Context, cfg *rest.Config, cs kubernetes.Interface,
	ns, pod, container string, cmd string) (string, error) {

	req := cs.CoreV1().RESTClient().Post().
		Resource("pods").Name(pod).
		Namespace(ns).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   []string{"sh", "-c", cmd},
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)

	ex, err := remotecommand.NewSPDYExecutor(cfg, "POST", req.URL())
	if err != nil {
		return "", err
	}

	var stdout, stderr bytes.Buffer
	err = ex.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: &stdout, Stderr: &stderr,
	})

	if stderr.Len() > 0 {
		// 注意：tc 的警告也走 stderr，这里一律当失败处理更安全。
		// 若将来遇到"无害警告"导致误报，再按前缀过滤。
		return stdout.String(), fmt.Errorf("%s", strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), err
}

// waitEphemeralRunning 轮询直到临时容器 Running。
//
// 三个要点（都是之前踩坑换来的）：
//  1. 先查后等：tc 执行只要几毫秒，先 sleep 500ms 再查可能错过 Terminated 状态
//  2. 独立总超时：不能用外层 ctx.Done() 兜底——外层没设超时就会永久挂住
//  3. 错误带上 Message：Terminated.Message 常有 kubelet 给的失败原因
func waitEphemeralRunning(ctx context.Context, clientset kubernetes.Interface, ns, podName, epiName string) error {
	const totalTimeout = 90 * time.Second
	deadline := time.Now().Add(totalTimeout)

	for {
		pod, err := clientset.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("查询 Pod 状态失败: %w", err)
		}

		for _, s := range pod.Status.EphemeralContainerStatuses {
			if s.Name != epiName {
				continue
			}
			if s.State.Running != nil {
				return nil
			}
			if s.State.Terminated != nil {
				return fmt.Errorf("容器已终止（exitCode=%d, reason=%s, message=%s），"+
					"请查看日志定位原因：kubectl -n %s logs %s -c %s",
					s.State.Terminated.ExitCode,
					s.State.Terminated.Reason,
					s.State.Terminated.Message,
					ns, podName, epiName)
			}
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("等待 %s 就绪超过 %s，请检查镜像是否能正常拉取（localhost:5000/netshoot:latest）",
				epiName, totalTimeout)
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("等待临时容器 %s 就绪被中断: %w", epiName, ctx.Err())
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// buildTcCmds 生成按顺序执行的 tc 命令列表。
//
// 为什么是列表而不是一条字符串？
//
//	netem 和 tbf/htb 都要占用 root qdisc，而一块网卡只能有一个 root qdisc。
//	想同时做"限速 + 延迟"，必须建层级：
//	    root(htb，负责限速) -> class 1:10 -> netem(负责延迟/丢包)
//	这需要多条带 handle/parent 依赖的命令，一条拼不出来。
func buildTcCmds(o NetemOption) ([]string, error) {
	dev := o.Interface

	// 永远先清 root。
	// 层级重建必须从零开始；eth0 默认的 noqueue 删不掉，所以忽略错误。
	cmds := []string{
		fmt.Sprintf("tc qdisc del dev %s root 2>/dev/null || true", dev),
	}

	netemArgs := buildNetemArgs(o)
	hasNetem := len(netemArgs) > 0
	hasRate := o.Bandwidth != ""

	if !hasNetem && !hasRate {
		return nil, fmt.Errorf("未指定任何网络故障参数（delay/loss/bandwidth 至少一项）")
	}

	switch {
	case hasRate && hasNetem:
		// 组合场景：htb 限速 + class + netem 延迟
		cmds = append(cmds,
			fmt.Sprintf("tc qdisc add dev %s root handle 1: htb default 10", dev),
			// htb 用 cburst（不是 latency）——latency 是 tbf 专有参数
			fmt.Sprintf("tc class add dev %s parent 1: classid 1:10 htb rate %s burst %s cburst %s",
				dev, o.Bandwidth, o.Burst, o.Burst),
			fmt.Sprintf("tc qdisc add dev %s parent 1:10 handle 10: netem %s",
				dev, strings.Join(netemArgs, " ")),
		)
	case hasRate:
		// 纯限速：tbf 用 latency 控制队列长度
		cmds = append(cmds,
			fmt.Sprintf("tc qdisc add dev %s root handle 1: tbf rate %s burst %s latency %s",
				dev, o.Bandwidth, o.Burst, o.Latency),
		)
	default:
		// 纯延迟/丢包：netem 直接挂 root
		cmds = append(cmds,
			fmt.Sprintf("tc qdisc add dev %s root handle 1: netem %s",
				dev, strings.Join(netemArgs, " ")),
		)
	}
	return cmds, nil
}

// buildNetemArgs 生成 netem 的参数词元。
//
// 每个关键字都是独立元素（"delay"、"loss" ...），
// 这样拼接时不可能漏掉关键字——之前把 "delay" 漏掉导致 tc 报 usage 就是这类错误。
//
//	tc qdisc add dev eth0 root handle 1: netem delay 200ms 40ms loss 10.00%
//	                                          ^^^^^ 忘了它 → What is "200ms"?
func buildNetemArgs(o NetemOption) []string {
	var a []string
	if o.Delay > 0 {
		a = append(a, "delay", fmt.Sprintf("%dms", o.Delay.Milliseconds()))
		if o.Jitter > 0 {
			// netem 语法的第二个位置参数就是 jitter，不需要关键字
			a = append(a, fmt.Sprintf("%dms", o.Jitter.Milliseconds()))
		}
	}
	if o.Loss > 0 {
		a = append(a, "loss", fmt.Sprintf("%.2f%%", o.Loss))
	}
	if o.Corrupt > 0 {
		a = append(a, "corrupt", fmt.Sprintf("%.2f%%", o.Corrupt))
	}
	if o.Duplicate > 0 {
		a = append(a, "duplicate", fmt.Sprintf("%.2f%%", o.Duplicate))
	}
	return a
}

// withDefaults 补全默认值并做参数校验。
//
// 设计原则：库函数不 os.Exit，只返回 error 由调用方决定怎么处理。
// 好处是 cmd 层可以决定"打印并退出"，测试里也能断言错误。
func (o *NetemOption) withDefaults() error {
	if o.Interface == "" {
		o.Interface = "eth0"
	}

	// 百分比参数范围校验：超出会被 tc 拒绝，提前拦住更友好
	if o.Loss < 0 || o.Loss > 100 {
		return fmt.Errorf("loss 必须在 0-100 之间，收到: %.2f", o.Loss)
	}
	if o.Corrupt < 0 || o.Corrupt > 100 {
		return fmt.Errorf("corrupt 必须在 0-100 之间，收到: %.2f", o.Corrupt)
	}
	if o.Duplicate < 0 || o.Duplicate > 100 {
		return fmt.Errorf("duplicate 必须在 0-100 之间，收到: %.2f", o.Duplicate)
	}

	if o.Bandwidth == "" {
		return nil
	}

	if o.Burst == "" {
		burst, err := defaultBurst(o.Bandwidth)
		if err != nil {
			return err
		}
		o.Burst = burst
	}
	if o.Latency == "" {
		// tbf 控制队列长度的参数，400ms 是 tc 官方示例里的常用值
		o.Latency = "400ms"
	}
	return nil
}

// defaultBurst 按 rate 推算合理的 burst，约为 rate 的 1/30（≈33ms 突发）。
//
// 为什么需要它：tbf/htb 的 burst 太小会把正常 TCP 突发压掉，导致实际吞吐
// 远低于配置值；太小还可能低于 MTU 而直接失败。给个合理默认值能让用户
// 只写 --bandwidth 1mbit 就跑起来。
//
// 返回 error 而不是 os.Exit：库函数不该终结进程。
func defaultBurst(rate string) (string, error) {
	var unit string
	var mult float64 // 换算到 kbit 的倍率
	switch {
	case strings.HasSuffix(rate, "kbit"):
		unit, mult = "kbit", 1
	case strings.HasSuffix(rate, "mbit"):
		unit, mult = "mbit", 1000
	case strings.HasSuffix(rate, "gbit"):
		unit, mult = "gbit", 1000000
	default:
		return "", fmt.Errorf("带宽后缀必须是 kbit/mbit/gbit，收到: %q", rate)
	}

	// 注意用 TrimSuffix 而非切片：单位长度是 4，硬编码下标容易算错
	numStr := strings.TrimSuffix(rate, unit)
	f, err := strconv.ParseFloat(numStr, 64)
	if err != nil || f <= 0 {
		return "", fmt.Errorf("带宽数值非法: %q（示例: 1mbit、100kbit）", rate)
	}

	totalKbit := f * mult
	burstKbit := totalKbit / 30

	// 下限：必须装得下一个 MTU（1500 字节 = 12 kbit），
	// 否则 tbf 会大量丢包甚至报 Invalid argument。
	const minBurstKbit = 12
	if burstKbit < minBurstKbit {
		burstKbit = minBurstKbit
	}

	// 选合适单位，避免输出 "0.03mbit" 这种
	if burstKbit >= 1000 {
		return fmt.Sprintf("%.2fmbit", burstKbit/1000), nil
	}
	return fmt.Sprintf("%.0fkbit", burstKbit), nil
}
