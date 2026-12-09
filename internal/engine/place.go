package engine

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// 分片放置：把 n 个分片分给若干台压测机。
//
// 这件事在只有一台机器的时候不存在，一旦有第二台就必须回答「谁跑多少」。
// 轮转（i % len(agents)）看起来公平，但它假设所有机器一样强——
// 4 核和 32 核各分到同样多的 VU，弱的那台会先饱和：它的 p95 拖高全局，
// 而报告上写的是「系统变慢了」，没人知道是自己把压测机打满了。
//
// 光看 VU 还是不够：VU 一样多、响应体从 2KB 变成 2MB，瓶颈就从 CPU 挪到了网卡。
// 所以容量是一个三维预算——VU、带宽、内存——放置按「最紧的那一维」打分。

const (
	// vuPerCore 是「一个核大概能带多少 VU」的经验值，和 EstimateCapacity 里的口径保持一致。
	vuPerCore = 40
	// fallbackCapacityVUs 是啥都不知道时的兜底容量。
	fallbackCapacityVUs = 200
	// netUsablePct 是网卡能用多少：剩下的是重传、ACK、同一台机器上的别的进程。
	netUsablePct = 60
	// memUsablePct 是内存能用多少：k6 之外还有操作系统与别人。
	memUsablePct = 80
)

// CapacityVUs 估算一台压测机能扛多少 VU。
//
// 优先用 Agent 自己实测上报的上限（-max-vu），其次按核数估，最后兜底。
func (t AgentTarget) CapacityVUs() int {
	if t.MaxVU > 0 {
		return t.MaxVU
	}
	if t.CPUCores > 0 {
		return t.CPUCores * vuPerCore
	}
	return fallbackCapacityVUs
}

// CapacityBytesPerSec 是一台压测机每秒能推多少字节（上下行合计）。
//
// 没上报网卡带宽时返回 0，表示「这个维度不参与判定」，而不是「容量是 0」——
// 把未知当 0 会让每一次放置都判成过载。
func (t AgentTarget) CapacityBytesPerSec() float64 {
	if t.NetMbps <= 0 {
		return 0
	}
	return float64(t.NetMbps) * 125000 * netUsablePct / 100
}

// CapacityMemMB 是一台压测机能给 k6 用的内存。同样，没上报时返回 0（不参与判定）。
func (t AgentTarget) CapacityMemMB() float64 {
	if t.MemMB <= 0 {
		return 0
	}
	return float64(t.MemMB) * memUsablePct / 100
}

// Demand 是「一个 VU 要花掉多少非 VU 资源」。
//
// 它只能估：真实带宽取决于响应体大小与每个 VU 的迭代速度，真实内存取决于脚本。
// 估错的代价是放置偏一点，不是拒绝执行——所以这里的默认值都取保守值，并允许调用方覆盖。
type Demand struct {
	// BytesPerSecPerVU 一个 VU 每秒产生的字节数（响应体 + 请求头，双向各算一次）。
	BytesPerSecPerVU float64
	// MemMBPerVU 一个 VU 占多少内存。
	MemMBPerVU float64
}

// Empty 判断这份需求是否只关心 VU——只关心 VU 时退化成老算法。
func (d Demand) Empty() bool {
	return d.BytesPerSecPerVU <= 0 && d.MemMBPerVU <= 0
}

// dims 是三个维度的名字，日志和摘要里会用到。
var dims = [...]string{"vu", "net", "mem"}

// alloc 是一台机器已经分到的东西，单位与容量保持一致。
type alloc struct {
	shards int
	vus    int
	bytes  float64
	mem    float64
}

// Place 把分片放到压测机上，返回每个分片对应的 targets 下标；targets 为空时返回 nil。
//
// 只看 VU 的老口径，等价于 PlaceDemand(..., Demand{})。
func Place(shardVUs []int, targets []AgentTarget) []int {
	return PlaceDemand(shardVUs, targets, Demand{})
}

// PlaceDemand 按三维容量放大分片：每片落到「放上去之后最紧那一维的占用率最低」的机器。
//
// 为什么是「最紧那一维」（dominant resource）而不是三维加权平均：
// 加权平均会让「网卡早就满了但 CPU 很闲」的机器看起来还有余量，
// 结果它继续收分片，然后 p95 上去了、报告说是被测系统的问题。
// 一台机器能承受多少，由它最缺的那样东西决定，这是木桶效应，不是平均数。
//
// 算法：
//   - 大的先放（分片之间的 VU 不一定相等）；
//   - 每片比较「放上去之后」三个维度里的最大占用率，取最小者；
//   - 平手时选已分配 VU 更少的，再平手按顺序；
//   - 容量不够不拒绝，照跑，只把过载写进摘要与日志。
func PlaceDemand(shardVUs []int, targets []AgentTarget, d Demand) []int {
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

	capsVU := make([]float64, len(targets))
	capsBytes := make([]float64, len(targets))
	capsMem := make([]float64, len(targets))
	used := make([]alloc, len(targets))
	for i, t := range targets {
		capsVU[i] = float64(t.CapacityVUs())
		capsBytes[i] = t.CapacityBytesPerSec()
		capsMem[i] = t.CapacityMemMB()
	}

	out := make([]int, len(shardVUs))
	for _, si := range order {
		v := float64(shardVUs[si])
		needBytes := v * d.BytesPerSecPerVU
		needMem := v * d.MemMBPerVU

		best := 0
		bestShare := share(used[0], capsVU[0], capsBytes[0], capsMem[0], v, needBytes, needMem)
		for i := 1; i < len(targets); i++ {
			s := share(used[i], capsVU[i], capsBytes[i], capsMem[i], v, needBytes, needMem)
			if s < bestShare-1e-12 ||
				(math.Abs(s-bestShare) <= 1e-12 && used[i].vus < used[best].vus) {
				best = i
				bestShare = s
			}
		}
		out[si] = best
		used[best].shards++
		used[best].vus += shardVUs[si]
		used[best].bytes += needBytes
		used[best].mem += needMem
	}
	return out
}

// share 是「把 (v, bytes, mem) 放到这台机器之后，最紧那一维的占用率」。
//
// 容量为 0 的维度不参与（未知不等于 0）——除非三个维度都未知，那时只能退回 VU。
func share(a alloc, capVU, capBytes, capMem, v, bytes, mem float64) float64 {
	s := (float64(a.vus) + v) / capVU
	if capBytes > 0 {
		s = math.Max(s, (a.bytes+bytes)/capBytes)
	}
	if capMem > 0 {
		s = math.Max(s, (a.mem+mem)/capMem)
	}
	return s
}

// PlacementSummary 生成一句话，写日志和报告用：「weak=1/100VU strong=3/300VU」。
//
// 分片落点必须能查到：报告上 p95 偏高时，第一件事就是看是不是某台机器被塞满了。
// 任一维度超过容量就在数字后面打一个「!」，不区分是哪一维——明细在 PlacementDetail 里。
func PlacementSummary(assign []int, shardVUs []int, targets []AgentTarget) string {
	return PlacementSummaryDemand(assign, shardVUs, targets, Demand{})
}

// PlacementSummaryDemand 是带三维判定的版本。
func PlacementSummaryDemand(assign []int, shardVUs []int, targets []AgentTarget, d Demand) string {
	if len(targets) == 0 {
		return ""
	}
	used := tally(assign, shardVUs, targets, d)
	parts := make([]string, 0, len(targets))
	for i, a := range used {
		if a.shards == 0 {
			continue
		}
		over := ""
		if overloaded(a, targets[i], d) {
			over = "!"
		}
		parts = append(parts, fmt.Sprintf("%s=%d/%dVU%s", targets[i].ID, a.shards, a.vus, over))
	}
	return strings.Join(parts, " ")
}

// PlacementDetail 给出每个维度各自的占用率，形如：
//
//	weak=2VU vu=25% net=87% mem=3%; strong=6VU vu=75% net=8% mem=2%
//
// 摘要只回答「哪些机器吃紧了」，明细回答「紧在哪」——这两件事在调参时完全不同。
func PlacementDetail(assign []int, shardVUs []int, targets []AgentTarget, d Demand) string {
	if len(targets) == 0 {
		return ""
	}
	used := tally(assign, shardVUs, targets, d)
	parts := make([]string, 0, len(targets))
	for i, a := range used {
		if a.shards == 0 {
			continue
		}
		ps := []string{
			fmt.Sprintf("%s=%dVU", targets[i].ID, a.vus),
			"vu=" + pct(float64(a.vus), float64(targets[i].CapacityVUs())),
		}
		if cap := targets[i].CapacityBytesPerSec(); cap > 0 && d.BytesPerSecPerVU > 0 {
			ps = append(ps, "net="+pct(a.bytes, cap))
		}
		if cap := targets[i].CapacityMemMB(); cap > 0 && d.MemMBPerVU > 0 {
			ps = append(ps, "mem="+pct(a.mem, cap))
		}
		parts = append(parts, strings.Join(ps, " "))
	}
	return strings.Join(parts, "; ")
}

// Overload 描述某一维在所有机器上加起来装不下。
type Overload struct {
	Dim  string  // vu | net | mem
	Want float64 // 总需求
	Cap  float64 // 总容量
}

// PlacementOverloads 按维度汇总，返回装不下的那些维度（按 vu → net → mem 顺序）。
func PlacementOverloads(shardVUs []int, targets []AgentTarget, d Demand) []Overload {
	var out []Overload
	if len(targets) == 0 {
		return nil
	}
	var wantVU, capVU, capBytes, capMem float64
	var wantBytes, wantMem float64
	for _, v := range shardVUs {
		wantVU += float64(v)
		wantBytes += float64(v) * d.BytesPerSecPerVU
		wantMem += float64(v) * d.MemMBPerVU
	}
	for _, t := range targets {
		capVU += float64(t.CapacityVUs())
		capBytes += t.CapacityBytesPerSec()
		capMem += t.CapacityMemMB()
	}
	if capVU > 0 && wantVU > capVU {
		out = append(out, Overload{Dim: dims[0], Want: wantVU, Cap: capVU})
	}
	if capBytes > 0 && wantBytes > capBytes {
		out = append(out, Overload{Dim: dims[1], Want: wantBytes, Cap: capBytes})
	}
	if capMem > 0 && wantMem > capMem {
		out = append(out, Overload{Dim: dims[2], Want: wantMem, Cap: capMem})
	}
	return out
}

func tally(assign []int, shardVUs []int, targets []AgentTarget, d Demand) []alloc {
	used := make([]alloc, len(targets))
	for si, ti := range assign {
		if ti < 0 || ti >= len(used) || si >= len(shardVUs) {
			continue
		}
		v := float64(shardVUs[si])
		used[ti].shards++
		used[ti].vus += shardVUs[si]
		used[ti].bytes += v * d.BytesPerSecPerVU
		used[ti].mem += v * d.MemMBPerVU
	}
	return used
}

func overloaded(a alloc, t AgentTarget, d Demand) bool {
	if float64(a.vus) > float64(t.CapacityVUs()) {
		return true
	}
	if cap := t.CapacityBytesPerSec(); cap > 0 && d.BytesPerSecPerVU > 0 && a.bytes > cap {
		return true
	}
	if cap := t.CapacityMemMB(); cap > 0 && d.MemMBPerVU > 0 && a.mem > cap {
		return true
	}
	return false
}

func pct(used, cap float64) string {
	if cap <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.0f%%", used/cap*100)
}