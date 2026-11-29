package diff

import (
	"faultlab/fl/internal/collect"
	"fmt"
	"strings"
)

type Report struct {
	PodsAdded    []collect.PodInfo
	PodsRemoved  []collect.PodInfo
	RestartsDiff map[string]int32 // PodName -> 增加的重启次数
	NewEvents    []collect.EventInfo
}

func Compare(before, after *collect.Output) string {
	report := &Report{
		RestartsDiff: make(map[string]int32),
	}

	// 建立before的UID索引
	beforeMap := make(map[string]collect.PodInfo)
	for _, p := range before.Pods {
		beforeMap[p.UID] = p
	}

	// 对比Pod和重启次数
	afterUIDs := make(map[string]bool)
	for _, pAfter := range after.Pods {
		afterUIDs[pAfter.UID] = true

		pBefore, exists := beforeMap[pAfter.UID]
		if !exists {
			report.PodsAdded = append(report.PodsAdded, pAfter)
		} else {
			// UID相同时看重启次数
			if pAfter.RestartCount > pBefore.RestartCount {
				report.RestartsDiff[pAfter.Name] = pAfter.RestartCount - pBefore.RestartCount
			}
		}
	}

	// 找出挂掉的Pod
	for _, pBefore := range before.Pods {
		if !afterUIDs[pBefore.UID] {
			report.PodsRemoved = append(report.PodsRemoved, pBefore)
		}
	}

	// 处理新Event
	beforeTime := before.CollectAt
	for _, e := range after.Events {
		if e.Time.After(beforeTime) {
			report.NewEvents = append(report.NewEvents, e)
		}
	}

	return makeReport(report)
}

func makeReport(r *Report) string {
	var b strings.Builder

	b.WriteString("# 差异报告")

	if len(r.PodsAdded) > 0 {
		b.WriteString("\n## 一、 新增Pod：")
		for _, p := range r.PodsAdded {
			fmt.Fprintf(&b, "\n   + %s (UID: %s)", p.Name, p.UID)
		}
		b.WriteString("\n")
	}

	if len(r.PodsRemoved) > 0 {
		b.WriteString("\n## 二、 消失的Pod：")
		for _, p := range r.PodsRemoved {
			fmt.Fprintf(&b, "\n   - %s (UID: %s)", p.Name, p.UID)
		}
		b.WriteString("\n")
	}

	if len(r.RestartsDiff) > 0 {
		b.WriteString("\n## 三、 重启次数增加：")
		for name, count := range r.RestartsDiff {
			fmt.Fprintf(&b, "\n %s 增加了 %d 次重启", name, count)
		}
		b.WriteString("\n")
	}

	if len(r.NewEvents) > 0 {
		b.WriteString("\n## 四、 产生新Event：")
		for _, e := range r.NewEvents {
			fmt.Fprintf(&b, "\n   [%s] %s: %s", e.Type, e.Reason, e.Note)
		}
		b.WriteString("\n")
	}

	b.WriteString("\n=================\n")
	return b.String()
}
