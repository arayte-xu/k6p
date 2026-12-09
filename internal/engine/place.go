package engine

import (
	"fmt"
	"sort"
	"strings"
)

// 分片放置：把 n 个分片分给若干台压测机。
//
// 这件事在只有一台机器的时候不存在，一旦有第二台就必须回答「谁跑多少」。
// 轮转（i % len(agents)）看起来公平，但它假设所有机器一样强——
// 4 核和 32 核各分到同样多的 VU，弱的那台会先饱和：它的 p95 拖高全局，
// 而报告上写的是「系统变慢了」，没人知道是自己把压测机打满了。

const (
	// vuPerCore 是「一个核大概能带多少 VU」的经验值，和 EstimateCapacity 里的口径保持一致。
	vuPerCore = 40
	// fallbackCapacityVUs 是啥都不知道时的兜底容量。
	fallbackCapacityVUs = 200
)

// CapacityVUs 估算一台压测机能扛多少 VU。
//
// 优先用 Agent 自己实测上报的上限（-max-vu），其次按核数估，最后兜底。
// 带宽不参与：VU 与带宽的关系取决于响应体大小，放在放置阶段只会变成猜。
func (t AgentTarget) CapacityVUs() int {
	if t.MaxVU > 0 {
		return t.MaxVU
	}
	if t.CPUCores > 0 {
		return t.CPUCores * vuPerCore
	}
	return fallbackCapacityVUs
}

// Place 把分片放到压测机上，返回每个分片对应的 targets 下标；targets 为空时返回 nil。
//
// 算法是「大的先放，放到负载率最低的那台」：
//   - 分片之间的 VU 不一定相等（ramping 切分、arrival-rate 切 rate），大的先放才不会剩一堆碎分片塞不进；
//   - 「负载率」= 已分配 VU / 容量。按绝对量比会把东西全塞给最大的那台（它永远「还剩最多」），
//     按比例比才是真正的按容量分配：100 与 400 容量的两台，四个等大分片最后是 1:3。
//
// 比较用交叉相乘而不是浮点：整数比较没有精度问题，也不会有 0.1+0.2 那种让人怀疑结果的边界。
//
// 容量不够时不拒绝，只是把最后几台压过载：拒绝一次执行比压得不准更糟，
// 调用方要的是「跑起来 + 数据里知道哪台吃紧了」。
func Place(shardVUs []int, targets []AgentTarget) []int {
	if len(targets) == 0 || len(shardVUs) == 0 {
		return nil
	}
	order := make([]int, len(shardVUs))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return shardVUs[order[a]] > shardVUs[order[b]]
	})

	caps := make([]int, len(targets))
	assigned := make([]int, len(targets))
	for i, t := range targets {
		caps[i] = t.CapacityVUs()
	}

	out := make([]int, len(shardVUs))
	for _, si := range order {
		v := shardVUs[si]
		best := 0
		for i := 1; i < len(targets); i++ {
			// 比较「放上去之后」的负载率：(assigned[i]+v)/caps[i] < (assigned[best]+v)/caps[best]。
			// 用「放上去之后」而不是「当前剩余」，是因为一开始所有机器都是 0：
			// 只比当前值会全部平手，第一个分片就被塞进第一台，哪怕它是最弱的那台。
			left := (assigned[i] + v) * caps[best]
			right := (assigned[best] + v) * caps[i]
			if left < right || (left == right && assigned[i] < assigned[best]) {
				best = i
			}
		}
		out[si] = best
		assigned[best] += v
	}
	return out
}

// PlacementSummary 生成一句话，写日志和报告用：「weak=1/100VU strong=3/300VU」。
//
// 分片落点必须能查到：报告上 p95 偏高时，第一件事就是看是不是某台机器被塞满了。
func PlacementSummary(assign []int, shardVUs []int, targets []AgentTarget) string {
	if len(targets) == 0 {
		return ""
	}
	type agg struct{ shards, vus, cap int }
	byAgent := make([]agg, len(targets))
	for i := range targets {
		byAgent[i].cap = targets[i].CapacityVUs()
	}
	for si, ti := range assign {
		if ti < 0 || ti >= len(byAgent) {
			continue
		}
		byAgent[ti].shards++
		byAgent[ti].vus += shardVUs[si]
	}
	parts := make([]string, 0, len(targets))
	for i, a := range byAgent {
		if a.shards == 0 {
			continue
		}
		over := ""
		if a.vus > a.cap {
			over = "!"
		}
		parts = append(parts, fmt.Sprintf("%s=%d/%dVU%s", targets[i].ID, a.shards, a.vus, over))
	}
	return strings.Join(parts, " ")
}
