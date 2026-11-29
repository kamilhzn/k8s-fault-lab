package controller

import (
	"fmt"
	"strings"

	resiliencev1alpha1 "faultlab/fl/api/v1alpha1"
	"faultlab/fl/internal/probe"
)

// 本文件收【不碰集群就能查出来的错误】。
//
// 边界很清楚：这里只判断「配置能不能用」。
// 「Pod 存不存在」「服务通不通」属于运行状态，留给业务逻辑 ——
// 把它们混进来的后果是：一次 selector 写错会被报成「YAML 非法」，
// 而用户改对了 selector 之后问题依旧，反而更困惑。
//
// 另一个约定：一次报出【所有】问题，不是发现第一个就返回。
// 用户改了 3 条表达式却要走 3 轮 apply，是没必要的心智负担。

// validateResilienceTest 在采样之前校验 CR 本身是否可用。
//
// 设计原则：一次报出【所有】问题，而不是发现第一个就返回。
//
//	用户改了 3 条表达式，只告诉他第 1 条错了，他改完再 apply
//	又被告诉第 2 条错了 —— 这是没必要的心智负担。
//
// 只检查「不碰集群就能查出来的东西」：表达式能不能编译、是否返回 bool、
// 故障类型是否已知、是否至少有 1 条假设。至于「Pod 存不存在」这类
// 需要 List 的问题，留给后面的实际逻辑 —— 那是运行状态，不是配置错误。
func validateResilienceTest(rt *resiliencev1alpha1.ResilienceTest) error {
	var problems []string

	if len(rt.Spec.Hypothesis) == 0 {
		problems = append(problems, "spec.hypothesis 不能为空（至少要有 1 条假设）")
	}

	for i, h := range rt.Spec.Hypothesis {
		// 名字只用于展示，但空名字会让错误信息无法定位到具体是哪条
		if h.Name == "" {
			problems = append(problems,
				fmt.Sprintf("hypothesis[%d].name 不能为空", i))
		}
		expr := strings.TrimSpace(h.Expression)
		if expr == "" {
			problems = append(problems,
				fmt.Sprintf("hypothesis[%d]（%s）.expression 不能为空", i, h.Name))
			continue
		}
		if err := probe.ValidateExpression(expr); err != nil {
			problems = append(problems,
				fmt.Sprintf("hypothesis[%d]（%s）表达式非法: %v", i, h.Name, err))
		}
	}

	if err := validateFaultType(rt.Spec.Fault.Type); err != nil {
		problems = append(problems, err.Error())
	}

	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("CR 配置有误，实验未开始（Verdict=Invalid）: %s",
		strings.Join(problems, "；"))
}

// supportedFaultTypes 是全部支持的故障类型，用于统一报错文案。
//
// 放在这里而不是散在各处的 fmt.Sprintf 里：之前 stepInject 和 stepRecover
// 各写了一份「未知故障类型 %q（支持：netem、podkill）」，改支持列表时
// 必须记得改两处 —— 而漏掉一处不会报错，只会让用户在一条路径上
// 看到过期提示。
var supportedFaultTypes = []string{
	string(resiliencev1alpha1.FaultNetem),
	string(resiliencev1alpha1.FaultPodKill),
}

// validateFaultType 校验 fault.type 是否是已知类型。
//
// CRD 上有 enum 约束（netem / podkill），正常路径进不来非法值。
// 但三种情况会绕过它：
//
//  1. informer 缓存里有旧版本 CRD 写入的对象（升级后 type 被删）
//  2. 对象是 --validate=false 或直接改 etcd 写进去的
//  3. 测试里手工构造的对象不经过 API Server
//
// 所以必须显式校验，不能假设「CRD 拦住了」。
func validateFaultType(t resiliencev1alpha1.FaultType) error {
	for _, s := range supportedFaultTypes {
		if string(t) == s {
			return nil
		}
	}
	return fmt.Errorf("未知故障类型 %q（支持：%s）",
		t, strings.Join(supportedFaultTypes, "、"))
}
