// Command fl —— K8s 故障演习工具的 CLI 入口。
//
// W2 第一版只实现：inject podkill
// 后续会加：inject cpu / inject netem / collect / diagnose
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"faultlab/fl/internal/collect"
	"faultlab/fl/internal/diff"
	"faultlab/fl/internal/inject"
	"faultlab/fl/internal/kube"
	"faultlab/fl/internal/scenarios"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	switch os.Args[1] {
	case "inject":
		runInject(os.Args[2:])
	case "collect":
		runCollectCmd(os.Args[2:])
	case "run":
		runRuncmd(os.Args[2:])
	case "scen":
		runScenario(os.Args[2:])
	case "version":
		fmt.Println("fl v0.2.0")
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知命令: %s\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `fl —— K8s 故障演习工具

用法:
  fl inject podkill [flags]    删除匹配的 Pod（模拟 Pod 被杀）
  fl inject cpu [flags]        占用 CPU（模拟 CPU 饱和）
  fl inject netem [flags]      注入网络延迟/丢包/限速
  fl inject netem recover      撤销已注入的 tc 规则
  fl collect [flags]           收集指定命名空间的 Pod/Event/Node 快照
  fl scen -f <yaml> [flags]    按 YAML 场景编排多阶段故障演习
  fl version                   显示版本

示例:
  fl inject netem -n faultlab -l app=probe --delay 200ms --yes
  fl inject netem -n faultlab -l app=probe --loss 30 --yes
  fl inject netem recover -n faultlab -l app=probe
  fl scen -f scenarios/cascade.yaml --yes -o report.md

安全约定:
  所有注入类命令默认 dry-run，必须显式 --yes 才真正执行；
  -l 选择器必填，空选择器会匹配整个命名空间，一律拒绝。
`)
}

func runInject(args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "缺少注入器类型，例如: fl inject podkill -h")
		os.Exit(2)
	}
	switch args[0] {
	case "podkill":
		runPodKill(args[1:])
	case "cpu":
		runCpu(args[1:])
	case "netem":
		// 先判长度再取 args[1]，否则 `fl inject netem` 会 index out of range
		if len(args) > 1 && args[1] == "recover" {
			runRecover(args[2:])
		} else {
			runNetem(args[1:])
		}
	default:
		fmt.Fprintf(os.Stderr, "未知注入器: %s\n", args[0])
		os.Exit(2)
	}
}

func runCpu(args []string) {
	fs := flag.NewFlagSet("cpu", flag.ExitOnError)
	var (
		ns       = fs.String("n", "faultlab", "命名空间")
		selector = fs.String("l", "", "标签选择器，如 app=probe（必填）")
		dur      = fs.Duration("dur", 30*time.Second, "占用 CPU 的持续时间")
		yes      = fs.Bool("yes", false, "确认执行（不加则为 dry-run）")
		kubeconf = fs.String("kubeconfig", "", "kubeconfig 路径，默认 ~/.kube/config")
		timeout  = fs.Duration("timeout", 120*time.Second, "整体超时")
		out      = fs.String("o", "text", "输出格式: text|json")
	)
	_ = fs.Parse(args)

	if *selector == "" {
		fmt.Fprintln(os.Stderr, "错误: -l 必填。空选择器会匹配命名空间内所有 Pod，极其危险。")
		fs.Usage()
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	cs, _, err := kube.New(kube.Options{Kubeconfig: *kubeconf})
	if err != nil {
		fmt.Fprintf(os.Stderr, "连接集群失败: %v\n", err)
		os.Exit(1)
	}

	res, err := inject.CPU(ctx, cs, inject.CPUOptions{
		Namespace:     *ns,
		LabelSelector: *selector,
		Duration:      *dur,
		DryRun:        !*yes,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "注入失败: %v\n", err)
		os.Exit(1)
	}
	if *out == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return
	}

	fmt.Printf("时间      : %s\n", res.At.Format(time.RFC3339))
	fmt.Printf("命名空间  : %s\n", *ns)
	fmt.Printf("选择器    : %s\n", *selector)
	fmt.Printf("匹配 Pod  : %d 个 %v\n", len(res.Targets), res.Targets)
	if res.DryRun {
		fmt.Println("模式      : DRY-RUN（未执行任何操作；加 --yes 才会真占用 CPU）")
		return
	}
	fmt.Printf("已注入    : %d 个 %v\n", len(res.Injected), res.Injected)
	fmt.Printf("持续时间  : %s\n", *dur)
}

func runPodKill(args []string) {
	fs := flag.NewFlagSet("podkill", flag.ExitOnError)
	var (
		ns       = fs.String("n", "faultlab", "命名空间")
		selector = fs.String("l", "", "标签选择器，如 app=probe（必填）")
		grace    = fs.Int64("grace", 30, "宽限期秒数；0=立即强制删除")
		yes      = fs.Bool("yes", false, "确认执行（不加则为 dry-run）")
		kubeconf = fs.String("kubeconfig", "", "kubeconfig 路径，默认 ~/.kube/config")
		timeout  = fs.Duration("timeout", 60*time.Second, "整体超时")
		out      = fs.String("o", "text", "输出格式: text|json")
		one      = fs.Bool("one", false, "只杀匹配中的一个 Pod")
	)
	_ = fs.Parse(args)

	if *selector == "" {
		fmt.Fprintln(os.Stderr, "错误: -l 必填。空选择器会匹配命名空间内所有 Pod，极其危险。")
		fs.Usage()
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	cs, _, err := kube.New(kube.Options{Kubeconfig: *kubeconf})
	if err != nil {
		fmt.Fprintf(os.Stderr, "连接集群失败: %v\n", err)
		os.Exit(1)
	}

	res, err := inject.PodKill(ctx, cs, inject.PodKillOptions{
		Namespace:     *ns,
		LabelSelector: *selector,
		GracePeriod:   *grace,
		DryRun:        !*yes,
		JustOne:       *one,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "注入失败: %v\n", err)
		os.Exit(1)
	}

	if *out == "json" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return
	}

	fmt.Printf("时间      : %s\n", res.At.Format(time.RFC3339))
	fmt.Printf("命名空间  : %s\n", *ns)
	fmt.Printf("选择器    : %s\n", *selector)
	fmt.Printf("匹配 Pod  : %d 个 %v\n", len(res.Targets), res.Targets)
	if res.DryRun {
		fmt.Println("模式      : DRY-RUN（未执行任何操作；加 --yes 才会真删）")
		return
	}
	fmt.Printf("已删除    : %d 个 %v\n", len(res.Deleted), res.Deleted)
	fmt.Printf("宽限期    : %ds\n", *grace)
}

func runNetem(args []string) {
	fs := flag.NewFlagSet("netem", flag.ExitOnError)
	var (
		ns        = fs.String("n", "faultlab", "命名空间")
		selector  = fs.String("l", "", "标签选择器，如 app=probe（必填）")
		delay     = fs.Duration("delay", 0*time.Millisecond, "增加延时")
		jitter    = fs.Duration("jitter", 0*time.Millisecond, "允许抖动（必须与 -delay 一起用）")
		bandwidth = fs.String("bandwidth", "", "带宽限制，如 1mbit（不填则不做限速）")
		loss      = fs.Float64("loss", 0, "丢包率 0-100")
		kubeconf  = fs.String("kubeconfig", "", "kubeconfig 路径，默认 ~/.kube/config")
		timeout   = fs.Duration("timeout", 60*time.Second, "整体超时")
		intf      = fs.String("intf", "eth0", "接口地址")
		yes       = fs.Bool("yes", false, "确认信号，默认不真正执行")
	)

	_ = fs.Parse(args)

	if *selector == "" {
		fmt.Fprintln(os.Stderr, "错误: -l 必填。空选择器会匹配命名空间内所有 Pod，极其危险。")
		fs.Usage()
		os.Exit(2)
	}

	// 参数互斥检查放在连集群之前：
	// 让用户在 200ms 内看到参数错误，而不是等连接、列 Pod 之后
	if *bandwidth != "" && (*delay > 0 || *loss > 0) {
		fmt.Fprintln(os.Stderr,
			"错误: -bandwidth 不能与 -delay/-loss 同时使用。\n"+
				"说明: 目前实现里限速与延迟的组合走 htb 层级，尚未做完整的\n"+
				"      层级清理，混用容易在多次实验间留下残留规则。\n"+
				"      请分两次执行，或在场景文件里分别建阶段。")
		os.Exit(2)
	}
	if *jitter > 0 && *delay == 0 {
		fmt.Fprintln(os.Stderr, "错误: -jitter 必须与 -delay 一起使用（netem 语法要求）")
		os.Exit(2)
	}
	if *delay == 0 && *loss == 0 && *bandwidth == "" {
		fmt.Fprintln(os.Stderr, "错误: 必须指定 -delay、-loss 或 -bandwidth 中至少一个")
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	cs, cfg, err := kube.New(kube.Options{Kubeconfig: *kubeconf})
	if err != nil {
		fmt.Fprintf(os.Stderr, "连接集群失败: %v\n", err)
		os.Exit(1)
	}

	res, err := inject.Netem(ctx, cs, cfg, inject.NetemOption{
		Namespace:     *ns,
		LabelSelector: *selector,
		Delay:         *delay,
		Jitter:        *jitter,
		Loss:          *loss,
		Bandwidth:     *bandwidth,
		Interface:     *intf,
		DryRun:        !*yes,
	})
	// 这里必须先判 err 再解引用 res。
	// 之前只打印错误却继续往下走，res 为 nil 时 fmt.Println(res.At)
	// 直接 panic —— 用户看到的是 Go 运行时堆栈，完全盖住了真实原因。
	if err != nil {
		fmt.Fprintf(os.Stderr, "netem 注入失败: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("注入时间  : %s\n", res.At.Format(time.RFC3339))
	if res.DryRun {
		fmt.Printf("模式      : DRY-RUN（未下发任何 tc 规则；加 --yes 才真注入）\n")
		fmt.Printf("将注入    : %d 个 Pod %v\n", len(res.Targets), res.Targets)
		return
	}
	fmt.Printf("已注入    : %d 个 Pod %v\n", len(res.Targets), res.Targets)
	if len(res.Fail) != 0 {
		fmt.Printf("失败      : %d 个 %v\n", len(res.Fail), res.Fail)
	}
}

func runRecover(args []string) {
	fs := flag.NewFlagSet("recover", flag.ExitOnError)
	var (
		ns       = fs.String("n", "faultlab", "命名空间")
		selector = fs.String("l", "", "标签选择器，如 app=probe（必填）")
		kubeconf = fs.String("kubeconfig", "", "kubeconfig 路径，默认 ~/.kube/config")
		timeout  = fs.Duration("timeout", 60*time.Second, "整体超时")
		intf     = fs.String("intf", "eth0", "接口地址")
	)

	_ = fs.Parse(args)

	// 与 podkill/netem 保持一致：空 selector 会匹配全命名空间，
	// 虽然 recover 只是删 tc 规则（破坏性低），但"无差别改动所有 Pod"
	// 依然违反工具的安全约定，必须同样拒绝。
	if *selector == "" {
		fmt.Fprintln(os.Stderr, "错误: -l 必填。空选择器会匹配命名空间内所有 Pod。")
		fs.Usage()
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	cs, cfg, err := kube.New(kube.Options{Kubeconfig: *kubeconf})
	if err != nil {
		fmt.Fprintf(os.Stderr, "连接集群失败: %v\n", err)
		os.Exit(1)
	}

	res, err := inject.Recover(ctx, cs, cfg, inject.NetemOption{
		Namespace:     *ns,
		LabelSelector: *selector,
		Interface:     *intf,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "执行恢复失败：%v\n", err)
		os.Exit(1)
	}

	fmt.Printf("临时容器配置恢复成功[%s]\n", res.At.String())
	fmt.Printf("共计%d个Pod：%s \n已成功清除配置，其余Pod无netchaos\n", len(res.Targets), res.Targets)
}

func runCollectCmd(args []string) {
	fs := flag.NewFlagSet("collect", flag.ExitOnError)
	var (
		ns       = fs.String("n", "faultlab", "命名空间")
		out      = fs.String("o", "output.json", "输出文件名")
		kubeconf = fs.String("kubeconfig", "", "kubeconfig 路径，默认 ~/.kube/config")
		timeout  = fs.Duration("timeout", 60*time.Second, "整体超时")
	)
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	cs, _, err := kube.New(kube.Options{Kubeconfig: *kubeconf})
	if err != nil {
		fmt.Fprintf(os.Stderr, "连接集群失败: %v\n", err)
		os.Exit(1)
	}

	res, err := collect.Collect(ctx, cs, collect.CollectOptions{
		Namespace: *ns,
		Output:    *out,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "收集数据失败: %v\n", err)
		os.Exit(1)
	}

	if res.Filename != "" {
		fmt.Printf("收集结果已写入: %s\n", res.Filename)
	} else {
		fmt.Println("收集结果: ", res.Filename)
	}
}

func runRuncmd(args []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	var (
		ns       = fs.String("n", "faultlab", "命名空间")
		selector = fs.String("l", "", "标签选择器，如 app=probe（必填）")
		one      = fs.Bool("one", false, "只杀匹配中的一个 Pod")
		wait     = fs.Duration("wait", 15*time.Second, "注入后等待恢复的时间")
		yes      = fs.Bool("yes", false, "确认执行（不加则为 dry-run）")
		kubeconf = fs.String("kubeconfig", "", "kubeconfig 路径")
		timeout  = fs.Duration("timeout", 120*time.Second, "整体超时")
		out      = fs.String("o", "report.md", "报告输出路径")
	)
	_ = fs.Parse(args)

	if *selector == "" {
		fmt.Fprintln(os.Stderr, "错误: -l 必填")
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	// 1. 连接集群
	cs, _, err := kube.New(kube.Options{Kubeconfig: *kubeconf})
	if err != nil {
		fmt.Fprintf(os.Stderr, "连接集群失败: %v\n", err)
		os.Exit(1)
	}

	// 2. 如果是 Dry-Run，只打印计划
	if !*yes {
		fmt.Println("=========================================")
		fmt.Println("⚠️  DRY-RUN 模式：未执行任何实际操作")
		fmt.Println("=========================================")
		fmt.Printf("步骤 1: 采集注入前快照 (命名空间: %s)\n", *ns)
		fmt.Printf("步骤 2: 注入 podkill (选择器: %s, One: %v)\n", *selector, *one)
		fmt.Printf("步骤 3: 等待 %s\n", *wait)
		fmt.Printf("步骤 4: 采集注入后快照并生成报告: %s\n", *out)
		fmt.Println("\n加 --yes 才会真正执行以上流程。")
		return
	}

	fmt.Println(">>> [1/4] 正在采集注入前快照...")
	beforeTemp := fmt.Sprintf("fl-before-%d.json", os.Getpid())
	_, err = collect.Collect(ctx, cs, collect.CollectOptions{
		Namespace: *ns,
		Output:    beforeTemp,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "前置采集失败: %v\n", err)
		os.Exit(1)
	}
	defer os.Remove(beforeTemp)

	fmt.Println(">>> [2/4] 正在执行注入 (PodKill)...")
	_, err = inject.PodKill(ctx, cs, inject.PodKillOptions{
		Namespace:     *ns,
		LabelSelector: *selector,
		DryRun:        false,
		JustOne:       *one,
		GracePeriod:   30,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "注入失败: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf(">>> [3/4] 等待 %s 让系统恢复...\n", *wait)
	select {
	case <-time.After(*wait):
	case <-ctx.Done():
		fmt.Println("超时或手动取消")
		os.Exit(1)
	}

	fmt.Println(">>> [4/4] 正在采集注入后快照并进行对比...")
	afterTemp := fmt.Sprintf("fl-after-%d.json", os.Getpid())
	_, err = collect.Collect(ctx, cs, collect.CollectOptions{
		Namespace: *ns,
		Output:    afterTemp,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "后置采集失败: %v\n", err)
		os.Exit(1)
	}
	defer os.Remove(afterTemp)

	// 载入快照
	before, err := collect.LoadSnapshot(beforeTemp)
	if err != nil {
		fmt.Fprintf(os.Stderr, "before信息解析失败：%v\n", err)
		os.Exit(1)
	}
	after, err := collect.LoadSnapshot(afterTemp)
	if err != nil {
		fmt.Fprintf(os.Stderr, "after信息解析失败：%v\n", err)
		os.Exit(1)
	}

	// 计算差异
	report := diff.Compare(before, after)

	if err := os.WriteFile(*out, []byte(report), 0644); err != nil {
		fmt.Fprintf(os.Stderr, "写入报告失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("报告已生成: %s\n", *out)
}

func runScenario(args []string) {
	fs := flag.NewFlagSet("scen", flag.ExitOnError)
	var (
		file     = fs.String("f", "", "场景文件路径（必填）")
		yes      = fs.Bool("yes", false, "确认执行（不加则只打印执行计划）")
		kubeconf = fs.String("kubeconfig", "", "kubeconfig 路径")
		out      = fs.String("o", "", "报告输出路径（为空则只打印到终端）")
		timeout  = fs.Duration("timeout", 10*time.Minute, "整体超时")
	)
	_ = fs.Parse(args)

	if *file == "" {
		fmt.Fprintln(os.Stderr, "错误: -f 必填")
		os.Exit(2)
	}

	// 先解析场景文件：语法错误应该在连集群之前就暴露
	scen, err := scenarios.Load(*file)
	if err != nil {
		fmt.Fprintf(os.Stderr, "场景文件 %s 加载失败: %v\n", *file, err)
		os.Exit(1)
	}

	// 阶段参数校验也放在连集群之前。
	//
	// 这一条是被 dry-run 实测逼出来的：原来只在 buildExecutor 里校验
	// netem 的 delay/loss，而 buildExecutor 要等真正执行时才调用，
	// 于是 dry-run 打印出的计划"看起来一切正常"，
	// 加 --yes 跑起来才在第 2 个阶段报错——那时第 1 个阶段已经注入过了。
	// dry-run 的核心价值就是"零副作用地发现问题"，校验必须前置到这里。
	if err := scen.ValidateStages(); err != nil {
		fmt.Fprintf(os.Stderr, "场景 %s 校验失败: %v\n", scen.Metadata.Name, err)
		os.Exit(1)
	}

	// Dry-run：把计划打出来，不连集群也不执行任何操作
	if !*yes {
		fmt.Println("=========================================")
		fmt.Println("⚠️  DRY-RUN 模式：未执行任何实际操作")
		fmt.Println("=========================================")
		fmt.Printf("场景      : %s\n", scen.Metadata.Name)
		if scen.Metadata.Description != "" {
			fmt.Printf("描述      : %s\n", scen.Metadata.Description)
		}
		fmt.Printf("命名空间  : %s\n", scen.Spec.Namespace)
		fmt.Printf("选择器    : %s\n", scen.Spec.Selector)
		fmt.Printf("阶段数    : %d\n\n", len(scen.Spec.Stages))
		for i, st := range scen.Spec.Stages {
			dur := st.Duration
			if dur == "" {
				dur = "-"
			}
			fmt.Printf("  [%d] %-24s action=%-8s duration=%s", i+1, st.Name, st.Action, dur)
			if len(st.Params) > 0 {
				fmt.Printf(" params=%v", st.Params)
			}
			fmt.Println()
		}
		fmt.Println("\n加 --yes 才会真正执行以上流程。")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	cs, cfg, err := kube.New(kube.Options{Kubeconfig: *kubeconf})
	if err != nil {
		fmt.Fprintf(os.Stderr, "连接集群失败: %v\n", err)
		os.Exit(1)
	}

	runner := scenarios.NewRunner(scen, cs, cfg)
	res, err := runner.Run(ctx)

	// 即使中途失败也要把已执行的阶段打出来，否则丢失现场
	printScenarioResult(res)

	if err != nil {
		fmt.Fprintf(os.Stderr, "\n场景执行失败: %v\n", err)
		os.Exit(1)
	}

	if *out != "" {
		report := res.RenderMarkdown()
		if werr := os.WriteFile(*out, []byte(report), 0644); werr != nil {
			fmt.Fprintf(os.Stderr, "写入报告失败: %v\n", werr)
			os.Exit(1)
		}
		fmt.Printf("\n报告已生成: %s\n", *out)
	}
}

// printScenarioResult 以表格形式打印各阶段执行情况。
func printScenarioResult(res *scenarios.RunResult) {
	if res == nil {
		return
	}
	fmt.Printf("\n场景：%s\n", res.Scenario)
	fmt.Printf("总耗时：%s\n\n", res.EndedAt.Sub(res.StartedAt).Round(time.Millisecond))
	fmt.Printf("%-4s %-24s %-10s %-12s %s\n", "#", "阶段", "动作", "耗时", "结果")
	fmt.Println(strings.Repeat("-", 88))
	for _, s := range res.Stages {
		desc := s.Desc
		if desc == "" && s.Error == "" {
			desc = "(未执行)"
		}
		if s.Error != "" {
			desc = "❌ " + s.Error
		}
		fmt.Printf("%-4d %-24s %-10s %-12s %s\n",
			s.Index+1, s.Name, s.Action,
			s.Duration.Round(time.Millisecond).String(), desc)
	}
	fmt.Println()
}
