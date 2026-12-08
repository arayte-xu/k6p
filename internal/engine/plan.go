// Package engine 把「一次执行」拆成可下发的分片，并驱动 k6 进程跑完。
package engine

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/arayte-xu/k6p/pkg/model"
)

// ShardEnv 是一类分片专用的环境变量名。编译器生成的脚本会读这些值，
// 因此脚本本体保持稳定，分片差异全部通过 env 表达。
const (
	EnvVUs        = "SHARD_VUS"
	EnvStartVUs   = "SHARD_START_VUS"
	EnvRate       = "SHARD_RATE"
	EnvStartRate  = "SHARD_START_RATE"
	EnvStages     = "SHARD_STAGES"
	EnvDuration   = "SHARD_DURATION"
	EnvPreVUs     = "SHARD_PRE_VUS"
	EnvMaxVUs     = "SHARD_MAX_VUS"
	EnvIterations = "SHARD_ITERATIONS"
	EnvTimeUnit   = "SHARD_TIME_UNIT"
)

// Shard 是一个分片的执行计划。
type Shard struct {
	Index      int
	Segment    string            // 仅迭代型 executor 使用，交给 k6 --execution-segment
	SegmentSeq string            // execution-segment-sequence，形如 0,1/3,2/3,1
	Env        map[string]string // 分片专用负载参数
	Goal       string            // 人类可读的目标，写进报告
}

// Plan 是一次执行的完整分片计划。
type Plan struct {
	Shards     []Shard
	TotalVUs   int
	TotalRPS   int
	DurationMs int64
	Exclusive  bool // 迭代型 executor：靠 execution-segment 切分，不能再按 vus 拆
}

// BuildPlan 按 k6 executor 语义把负载均摊到 n 个分片。
//
// 每种 executor 的切法不同（设计文档 §5.1）：
//   - constant-vus / ramping-vus：切 VU 数，曲线形状不变、纵轴压缩
//   - constant-arrival-rate / ramping-arrival-rate：切 rate，preAllocatedVUs 同步切
//   - per-vu-iterations / shared-iterations：切迭代空间，用 execution-segment
func BuildPlan(spec *model.Spec, n int) (*Plan, error) {
	if spec == nil {
		return nil, fmt.Errorf("engine: nil spec")
	}
	if n < 1 {
		n = 1
	}
	l := spec.Load

	plan := &Plan{DurationMs: l.TotalDuration().Milliseconds()}

	switch l.Model {
	case "constant-vus":
		plan.TotalVUs = l.VUs
		for i, v := range split(l.VUs, n) {
			plan.Shards = append(plan.Shards, Shard{
				Index: i,
				Env:   map[string]string{EnvVUs: itoa(v), EnvDuration: l.Duration},
				Goal:  fmt.Sprintf("%d VUs", v),
			})
		}

	case "ramping-vus":
		plan.TotalVUs = maxStage(l.Stages)
		stages := scaleStages(l.Stages, n)
		for i, st := range stages {
			env := map[string]string{
				EnvStartVUs: itoa(l.StartVUs / n),
				EnvStages:   mustJSON(st),
			}
			plan.Shards = append(plan.Shards, Shard{
				Index: i,
				Env:   env,
				Goal:  fmt.Sprintf("ramp to %d VUs", maxStage(st)),
			})
		}

	case "constant-arrival-rate":
		plan.TotalRPS = ratePerSecond(l.Rate, l.TimeUnit)
		for i, r := range split(l.Rate, n) {
			env := map[string]string{
				EnvRate:     itoa(r),
				EnvTimeUnit: l.TimeUnit,
				EnvDuration: l.Duration,
			}
			if l.PreAllocatedVUs > 0 {
				env[EnvPreVUs] = itoa(int(math.Ceil(float64(l.PreAllocatedVUs) / float64(n))))
			}
			if l.MaxVUs > 0 {
				env[EnvMaxVUs] = itoa(int(math.Ceil(float64(l.MaxVUs) / float64(n))))
			}
			plan.Shards = append(plan.Shards, Shard{
				Index: i,
				Env:   env,
				Goal:  fmt.Sprintf("%d iters/s", r),
			})
		}

	case "ramping-arrival-rate":
		plan.TotalRPS = ratePerSecond(maxStage(l.Stages), l.TimeUnit)
		stages := scaleStages(l.Stages, n)
		for i, st := range stages {
			env := map[string]string{
				EnvStartRate: itoa(l.StartRate / n),
				EnvStages:    mustJSON(st),
				EnvTimeUnit:  l.TimeUnit,
			}
			if l.PreAllocatedVUs > 0 {
				env[EnvPreVUs] = itoa(int(math.Ceil(float64(l.PreAllocatedVUs) / float64(n))))
			}
			if l.MaxVUs > 0 {
				env[EnvMaxVUs] = itoa(int(math.Ceil(float64(l.MaxVUs) / float64(n))))
			}
			plan.Shards = append(plan.Shards, Shard{
				Index: i,
				Env:   env,
				Goal:  fmt.Sprintf("ramp to %d iters/s", maxStage(st)),
			})
		}

	case "per-vu-iterations", "shared-iterations":
		plan.TotalVUs = l.VUs
		plan.Exclusive = true
		seq := segmentSequence(n)
		for i := 0; i < n; i++ {
			env := map[string]string{
				EnvVUs:        itoa(l.VUs),
				EnvIterations: itoa(l.Iterations),
			}
			plan.Shards = append(plan.Shards, Shard{
				Index:      i,
				Segment:    fmt.Sprintf("%d:%d/%d", i, i+1, n),
				SegmentSeq: seq,
				Env:        env,
				Goal:       fmt.Sprintf("segment %d/%d of %d iterations", i+1, n, l.Iterations),
			})
		}

	default:
		return nil, fmt.Errorf("engine: unsupported executor %q", l.Model)
	}

	return plan, nil
}

// split 把 total 均摊成 n 份，余数从前往后各加 1。
func split(total, n int) []int {
	if n <= 0 {
		return []int{total}
	}
	out := make([]int, n)
	base, rem := total/n, total%n
	for i := range out {
		out[i] = base
		if i < rem {
			out[i]++
		}
	}
	return out
}

// scaleStages 把每个 stage 的 target 均摊到 n 个分片，曲线形状保持不变。
func scaleStages(stages []model.Stage, n int) [][]model.Stage {
	out := make([][]model.Stage, n)
	for i := 0; i < n; i++ {
		scaled := make([]model.Stage, len(stages))
		for j, st := range stages {
			scaled[j] = model.Stage{Duration: st.Duration, Target: split(st.Target, n)[i]}
		}
		out[i] = scaled
	}
	return out
}

func maxStage(stages []model.Stage) int {
	m := 0
	for _, s := range stages {
		if s.Target > m {
			m = s.Target
		}
	}
	return m
}

// ratePerSecond 把 rate + timeUnit 归一到每秒迭代数。
func ratePerSecond(rate int, unit string) int {
	d, err := model.ParseDuration(unit)
	if err != nil || d <= 0 {
		return rate
	}
	return int(math.Round(float64(rate) * 1000 / float64(d.Milliseconds())))
}

func itoa(i int) string { return fmt.Sprintf("%d", i) }

// segmentSequence 生成 k6 的 execution-segment-sequence，形如 0,1/3,2/3,1。
func segmentSequence(n int) string {
	parts := make([]string, 0, n+1)
	parts = append(parts, "0")
	for i := 1; i < n; i++ {
		parts = append(parts, fmt.Sprintf("%d/%d", i, n))
	}
	parts = append(parts, "1")
	return strings.Join(parts, ",")
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// ---------------------------------------------------------------- capacity

// Capacity 是发起前的容量评估结果（设计文档 §5.6）。
type Capacity struct {
	RequiredAgents int      `json:"requiredAgents"`
	PerAgentRPS    int      `json:"perAgentRps"`
	EstimatedRPS   int      `json:"estimatedRps"`
	TotalVUs       int      `json:"totalVus"`
	DurationSec    int      `json:"durationSec"`
	Bottleneck     string   `json:"bottleneck"`
	Notes          []string `json:"notes"`
}

// AgentProfile 是一台压测机的规格。
type AgentProfile struct {
	ID       string
	CPUCores int
	NetMbps  int
	MaxVU    int // 历史实测单机上限，0 表示未知
}

// EstimateCapacity 反算「要几台」。三项约束取最紧的那个：
// 带宽 RPS×响应体×8×2、端口 RPS×连接存活秒数、CPU 每核可承载 VU 数。
//
// 没有响应体大小时按 10KB 估，结果里会注明这是经验值。
func EstimateCapacity(spec *model.Spec, agents []AgentProfile, avgRespBytes float64, keepAlive bool) *Capacity {
	c := &Capacity{Notes: []string{}}
	if avgRespBytes <= 0 {
		avgRespBytes = 10 * 1024
		c.Notes = append(c.Notes, "响应体大小未知，按 10KB 估算")
	}

	plan, err := BuildPlan(spec, 1)
	if err != nil {
		return c
	}
	c.TotalVUs = plan.TotalVUs
	c.DurationSec = int(plan.DurationMs / 1000)
	c.EstimatedRPS = plan.TotalRPS

	// constant-vus 场景没有显式 rate，用 VU 数 / 单次迭代耗时估一个
	if c.EstimatedRPS == 0 && spec.Load.ThinkTime != nil {
		think := spec.Load.ThinkTime.Min
		if think <= 0 {
			think = 1
		}
		c.EstimatedRPS = int(float64(spec.Load.VUs)/(think+0.2)) * 1
		c.Notes = append(c.Notes, "由 VU 数与 thinkTime 推算 RPS，实际值取决于响应时间")
	}

	perAgent := 0
	limitBy := ""
	for _, a := range agents {
		if a.CPUCores <= 0 {
			continue
		}
		netMbps := a.NetMbps
		if netMbps <= 0 {
			netMbps = 1000
		}
		// 带宽：1Gbps 按 60% 可用，双向计
		netRPS := int((float64(netMbps) * 0.6 * 125000) / (avgRespBytes * 2))
		// CPU：每核 300 VU（简单链路），复杂链路下探到 100
		cpuVU := a.CPUCores * 300
		if a.MaxVU > 0 && a.MaxVU < cpuVU {
			cpuVU = a.MaxVU
		}
		cpuRPS := cpuVU * 10 // 单 VU 约 10 次/秒
		// 端口：短连接最紧，keep-alive 时不构成约束
		portRPS := 1 << 30
		if !keepAlive {
			lifetime := float64(c.DurationSec)
			if lifetime < 60 {
				lifetime = 60
			}
			portRPS = int(28000 / lifetime)
		}

		v := min(netRPS, cpuRPS, portRPS)
		if v > perAgent {
			perAgent = v
		}
		switch v {
		case netRPS:
			limitBy = "bandwidth"
		case cpuRPS:
			limitBy = "cpu"
		default:
			limitBy = "ports"
		}
	}

	c.PerAgentRPS = perAgent
	c.Bottleneck = limitBy
	if perAgent <= 0 {
		c.RequiredAgents = 0
		c.Notes = append(c.Notes, "没有可用的压测机规格，无法反算")
		return c
	}
	// 留 30% 水位：压测机跑满时 RT 曲线本身不可信
	usable := int(float64(perAgent) * 0.7)
	if usable < 1 {
		usable = 1
	}
	if c.EstimatedRPS > 0 {
		c.RequiredAgents = int(math.Ceil(float64(c.EstimatedRPS) / float64(usable)))
	}
	if len(agents) > 0 && c.RequiredAgents > len(agents) {
		c.Notes = append(c.Notes, fmt.Sprintf("需要 %d 台，当前池里只有 %d 台", c.RequiredAgents, len(agents)))
	}
	return c
}

func min(vals ...int) int {
	m := vals[0]
	for _, v := range vals[1:] {
		if v < m {
			m = v
		}
	}
	return m
}
