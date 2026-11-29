package inject

import (
	"strings"
	"testing"
	"time"
)

// TestBuildNetemArgs 验证 netem 参数词元的生成。
//
// 这个测试的直接动机：之前把 "delay" 关键字漏掉，导致 tc 报
//
//	What is "200ms"?  /  Usage: ... netem [ limit PACKETS ] ...
//
// 而因为是运行时才发现，白排查了一轮。
// 纯字符串函数加个测试，这类错误根本进不了运行时。
func TestBuildNetemArgs(t *testing.T) {
	tests := []struct {
		name string
		opt  NetemOption
		want string
	}{
		{
			name: "只有延迟",
			opt:  NetemOption{Delay: 200 * time.Millisecond},
			want: "delay 200ms",
		},
		{
			name: "延迟加抖动",
			opt:  NetemOption{Delay: 200 * time.Millisecond, Jitter: 40 * time.Millisecond},
			want: "delay 200ms 40ms",
		},
		{
			name: "延迟加丢包",
			opt:  NetemOption{Delay: 200 * time.Millisecond, Loss: 10},
			want: "delay 200ms loss 10.00%",
		},
		{
			name: "延迟抖动丢包齐全",
			opt: NetemOption{
				Delay:  200 * time.Millisecond,
				Jitter: 40 * time.Millisecond,
				Loss:   10,
			},
			want: "delay 200ms 40ms loss 10.00%",
		},
		{
			name: "只有丢包",
			opt:  NetemOption{Loss: 30},
			want: "loss 30.00%",
		},
		{
			name: "损坏与重复",
			opt:  NetemOption{Corrupt: 5, Duplicate: 2},
			want: "corrupt 5.00% duplicate 2.00%",
		},
		{
			name: "无参数",
			opt:  NetemOption{},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := strings.Join(buildNetemArgs(tt.opt), " ")
			if got != tt.want {
				t.Errorf("\n got: %q\nwant: %q", got, tt.want)
			}
		})
	}
}

// TestBuildTcCmds 验证三种结构：纯 netem、纯限速、层级组合。
func TestBuildTcCmds(t *testing.T) {
	t.Run("纯延迟用 netem 挂 root", func(t *testing.T) {
		opt := NetemOption{Delay: 200 * time.Millisecond, Interface: "eth0"}
		cmds, err := buildTcCmds(opt)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// 第一条是清理，第二条是 netem
		if len(cmds) != 2 {
			t.Fatalf("期望 2 条命令，实际 %d 条: %v", len(cmds), cmds)
		}
		if !strings.Contains(cmds[1], "netem delay 200ms") {
			t.Errorf("第二条应含 'netem delay 200ms'，实际: %s", cmds[1])
		}
		if strings.Contains(cmds[1], "htb") || strings.Contains(cmds[1], "tbf") {
			t.Errorf("纯延迟不应出现限速 qdisc，实际: %s", cmds[1])
		}
	})

	t.Run("纯限速用 tbf", func(t *testing.T) {
		opt := NetemOption{
			Bandwidth: "1mbit", Burst: "32kbit", Latency: "400ms", Interface: "eth0",
		}
		cmds, err := buildTcCmds(opt)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(cmds) != 2 {
			t.Fatalf("期望 2 条命令，实际 %d 条: %v", len(cmds), cmds)
		}
		if !strings.Contains(cmds[1], "tbf rate 1mbit") {
			t.Errorf("应使用 tbf，实际: %s", cmds[1])
		}
	})

	t.Run("限速加延迟建 htb 层级", func(t *testing.T) {
		opt := NetemOption{
			Delay:     200 * time.Millisecond,
			Bandwidth: "1mbit",
			Burst:     "32kbit",
			Latency:   "400ms",
			Interface: "eth0",
		}
		cmds, err := buildTcCmds(opt)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		// 清理 + htb root + class + netem = 4 条
		if len(cmds) != 4 {
			t.Fatalf("期望 4 条命令，实际 %d 条:\n%s", len(cmds), strings.Join(cmds, "\n"))
		}
		if !strings.Contains(cmds[1], "root handle 1: htb") {
			t.Errorf("第二条应为 htb root，实际: %s", cmds[1])
		}
		if !strings.Contains(cmds[2], "classid 1:10") {
			t.Errorf("第三条应为 class，实际: %s", cmds[2])
		}
		// htb 必须用 cburst，不能是 latency —— latency 是 tbf 专有参数
		if strings.Contains(cmds[2], "latency") {
			t.Errorf("htb 的 class 不应含 latency（该参数属于 tbf）: %s", cmds[2])
		}
		if !strings.Contains(cmds[2], "cburst") {
			t.Errorf("htb 的 class 应含 cburst: %s", cmds[2])
		}
		if !strings.Contains(cmds[3], "parent 1:10 handle 10: netem") {
			t.Errorf("第四条应为挂在 class 下的 netem，实际: %s", cmds[3])
		}
	})

	t.Run("无参数应报错", func(t *testing.T) {
		opt := NetemOption{Interface: "eth0"}
		if _, err := buildTcCmds(opt); err == nil {
			t.Error("无任何故障参数时应返回错误，实际返回 nil")
		}
	})
}

// TestDefaultBurst 验证 burst 推算。
//
// 覆盖两个曾经的 bug：
//  1. 后缀长度按 4 算（kbit/mbit/gbit 都是 4 字符），不是 3
//  2. 条件必须是 && 而非 ||，否则恒为真、永远报错
func TestDefaultBurst(t *testing.T) {
	tests := []struct {
		rate string
		want string
	}{
		{"1mbit", "33kbit"},
		{"10mbit", "333kbit"},
		{"100mbit", "3.33mbit"},
		{"1gbit", "33.33mbit"},
		{"100kbit", "12kbit"}, // 3.3kbit → 触发 MTU 下限
		{"300kbit", "12kbit"}, // 10kbit → 仍低于 12kbit，抬到 12kbit
		{"600kbit", "20kbit"}, // 20kbit 已高于下限，保持原值
	}

	for _, tt := range tests {
		t.Run(tt.rate, func(t *testing.T) {
			got, err := defaultBurst(tt.rate)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("rate=%s: got %q, want %q", tt.rate, got, tt.want)
			}
		})
	}
}

// TestDefaultBurstInvalid 确保非法输入返回错误而不是 panic/退出进程。
func TestDefaultBurstInvalid(t *testing.T) {
	bad := []string{
		"",       // 空
		"1m",     // 无合法后缀
		"abc",    // 完全非法
		"1mbps",  // 单位写错
		"0mbit",  // 零值
		"-1mbit", // 负数
		"1.5",    // 没有单位
		"mbit",   // 没有数值
	}
	for _, r := range bad {
		if _, err := defaultBurst(r); err == nil {
			t.Errorf("%q 应当报错，但没有", r)
		}
	}
}

// TestWithDefaults 验证默认值填充与参数校验。
func TestWithDefaults(t *testing.T) {
	t.Run("填充接口与 burst/latency", func(t *testing.T) {
		o := NetemOption{Bandwidth: "1mbit"}
		if err := o.withDefaults(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if o.Interface != "eth0" {
			t.Errorf("Interface 应为 eth0，实际 %q", o.Interface)
		}
		if o.Burst != "33kbit" {
			t.Errorf("Burst 应为 33kbit，实际 %q", o.Burst)
		}
		if o.Latency == "" {
			t.Error("Latency 不应为空")
		}
	})

	t.Run("用户指定值不被覆盖", func(t *testing.T) {
		o := NetemOption{Bandwidth: "1mbit", Burst: "64kbit", Latency: "100ms"}
		if err := o.withDefaults(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if o.Burst != "64kbit" {
			t.Errorf("Burst 应保持用户值 64kbit，实际 %q", o.Burst)
		}
		if o.Latency != "100ms" {
			t.Errorf("Latency 应保持用户值 100ms，实际 %q", o.Latency)
		}
	})

	t.Run("非法带宽返回错误", func(t *testing.T) {
		o := NetemOption{Bandwidth: "1mbps"}
		if err := o.withDefaults(); err == nil {
			t.Error("非法带宽应返回错误")
		}
	})

	t.Run("百分比越界返回错误", func(t *testing.T) {
		cases := []NetemOption{
			{Loss: 101},
			{Loss: -1},
			{Corrupt: 150},
			{Duplicate: -5},
		}
		for _, o := range cases {
			opt := o
			if err := opt.withDefaults(); err == nil {
				t.Errorf("%+v 应返回错误", o)
			}
		}
	})
}
