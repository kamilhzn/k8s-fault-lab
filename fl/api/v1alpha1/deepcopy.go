// 本文件是 ResilienceTest 的深拷贝实现。
//
// 正常情况下这个文件由 `make generate`（controller-gen）生成，文件名
// 是 zz_generated.deepcopy.go。这里手写的原因：
//   1. 阶段 1 还没引入 controller-gen，先保证能编译
//   2. 手写一遍能让你看清「深拷贝到底拷贝了什么」
//
// 为什么必须有 DeepCopy？
//
//	K8s 对象在 informer 缓存里是共享的。Controller 拿到的对象
//	和缓存里的是同一份内存。如果你直接改它，会污染所有人的视图。
//	runtime.Object 接口强制要求 DeepCopyObject()，所以没有它根本编译不过。
//
// 深拷贝的关键判断：指针、slice、map 必须新分配，值类型直接赋值即可。

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// DeepCopyInto 把 in 的内容深拷贝到 out。
// out 必须是非 nil 的已分配对象。
func (in *ResilienceTest) DeepCopyInto(out *ResilienceTest) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	in.Spec.DeepCopyInto(&out.Spec)
	in.Status.DeepCopyInto(&out.Status)
}

// DeepCopy 返回一个新的深拷贝。
func (in *ResilienceTest) DeepCopy() *ResilienceTest {
	if in == nil {
		return nil
	}
	out := new(ResilienceTest)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject 实现 runtime.Object 接口。
//
// 注意返回类型是 runtime.Object（接口），不是 *ResilienceTest。
// 这是接口约定，写错了编译不过。
func (in *ResilienceTest) DeepCopyObject() runtime.Object {
	if in == nil {
		return nil
	}
	return in.DeepCopy()
}

func (in *ResilienceTestList) DeepCopyInto(out *ResilienceTestList) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	if in.Items != nil {
		// 必须新分配 slice，否则两个 List 共享底层数组
		out.Items = make([]ResilienceTest, len(in.Items))
		for i := range in.Items {
			in.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
}

func (in *ResilienceTestList) DeepCopy() *ResilienceTestList {
	if in == nil {
		return nil
	}
	out := new(ResilienceTestList)
	in.DeepCopyInto(out)
	return out
}

func (in *ResilienceTestList) DeepCopyObject() runtime.Object {
	if in == nil {
		return nil
	}
	return in.DeepCopy()
}

func (in *ResilienceTestSpec) DeepCopyInto(out *ResilienceTestSpec) {
	*out = *in
	// Target 和 Fault 都是纯值类型（string/float64/int64），直接赋值即可
	out.Target = in.Target
	out.Fault = in.Fault

	if in.Hypothesis != nil {
		out.Hypothesis = make([]HypothesisRule, len(in.Hypothesis))
		// HypothesisRule 只有 string 字段，copy 就够，不需要逐个 DeepCopyInto
		copy(out.Hypothesis, in.Hypothesis)
	}
}

func (in *ResilienceTestSpec) DeepCopy() *ResilienceTestSpec {
	if in == nil {
		return nil
	}
	out := new(ResilienceTestSpec)
	in.DeepCopyInto(out)
	return out
}

func (in *ResilienceTestStatus) DeepCopyInto(out *ResilienceTestStatus) {
	*out = *in

	// 指针字段：必须 new 一个再赋值，否则两个 status 指向同一份数据
	if in.Baseline != nil {
		out.Baseline = in.Baseline.DeepCopy()
	}
	if in.DuringFault != nil {
		out.DuringFault = in.DuringFault.DeepCopy()
	}
	if in.StartedAt != nil {
		t := *in.StartedAt
		out.StartedAt = &t
	}
	if in.BreachSince != nil {
		t := *in.BreachSince
		out.BreachSince = &t
	}
	if in.CompletedAt != nil {
		t := *in.CompletedAt
		out.CompletedAt = &t
	}

	if in.HypothesisResults != nil {
		out.HypothesisResults = make([]HypothesisResult, len(in.HypothesisResults))
		for i := range in.HypothesisResults {
			in.HypothesisResults[i].DeepCopyInto(&out.HypothesisResults[i])
		}
	}

	if in.InjectedPods != nil {
		out.InjectedPods = make([]string, len(in.InjectedPods))
		copy(out.InjectedPods, in.InjectedPods)
	}

	// Conditions 来自 metav1，自己带 DeepCopyInto
	if in.Conditions != nil {
		out.Conditions = make([]metav1.Condition, len(in.Conditions))
		for i := range in.Conditions {
			in.Conditions[i].DeepCopyInto(&out.Conditions[i])
		}
	}
}

func (in *ResilienceTestStatus) DeepCopy() *ResilienceTestStatus {
	if in == nil {
		return nil
	}
	out := new(ResilienceTestStatus)
	in.DeepCopyInto(out)
	return out
}

func (in *MetricsSnapshot) DeepCopyInto(out *MetricsSnapshot) {
	*out = *in
	if in.At != nil {
		t := *in.At
		out.At = &t
	}
}

func (in *MetricsSnapshot) DeepCopy() *MetricsSnapshot {
	if in == nil {
		return nil
	}
	out := new(MetricsSnapshot)
	in.DeepCopyInto(out)
	return out
}

func (in *HypothesisResult) DeepCopyInto(out *HypothesisResult) {
	*out = *in
	// map 必须新建，否则两个 result 共享同一个 map
	if in.Actual != nil {
		out.Actual = make(map[string]string, len(in.Actual))
		for k, v := range in.Actual {
			out.Actual[k] = v
		}
	}
}

func (in *HypothesisResult) DeepCopy() *HypothesisResult {
	if in == nil {
		return nil
	}
	out := new(HypothesisResult)
	in.DeepCopyInto(out)
	return out
}
