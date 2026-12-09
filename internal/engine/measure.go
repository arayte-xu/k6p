package engine

import (
	"context"
	"fmt"

	"github.com/arayte-xu/k6p/internal/metrics"
	"github.com/arayte-xu/k6p/internal/store"
	"github.com/arayte-xu/k6p/pkg/model"
)

// Measured 是同场景上一次已完成执行里量出来的两件事：
// 一个请求回来多少字节、一个 VU 一秒发出多少请求。
//
// 放置看的是「一个 VU 一秒吃掉多少带宽」，= 每 VU 的 RPS × 每请求字节数 × 2。
// 这三个数里最不可知的是「每请求字节数」——发起前谁也不知道接口返回多大。
// 但**跑过一次之后就知道**了：k6 的 summary 里有 data_received（收到的字节）
// 和 http_reqs（发了多少请求），两者相除就是实测的响应体大小。
type Measured struct {
	RunID     string
	VUs       int
	RPSPerVU  float64 // 一个 VU 一秒发出多少请求
	RespBytes float64 // 一个请求回来多少字节（响应体 + 头部）
	Requests  int64
	Bytes     int64
}

// MeasureSummaries 从一组分片摘要里量出需求侧的两个数。
//
// 拿不到就返回 false：宁可退回估算，也不要拿半份数据算出一个看起来很精确的错数。
func MeasureSummaries(summaries []*metrics.Summary, vus int) (Measured, bool) {
	if len(summaries) == 0 || vus <= 0 {
		return Measured{}, false
	}
	var reqs, bytes float64
	var durMs float64

	for _, s := range summaries {
		if s == nil || s.Metrics == nil {
			continue
		}
		if m, ok := s.Metrics["http_reqs"]; ok {
			reqs += m.Values["count"]
		}
		if m, ok := s.Metrics["data_received"]; ok {
			bytes += m.Values["count"]
		}
		// 分片是同时跑的，取最长的那片当整体时长，不是求和。
		if s.State.TestRunDurationMs > durMs {
			durMs = s.State.TestRunDurationMs
		}
	}

	// 只有 http_reqs、没有 data_received 的场景（老版 k6 关掉了这个指标）不参与：
	// 缺字节数时「实测」只剩一半，用它反而把带宽需求算成 0。
	if reqs <= 0 || bytes <= 0 || durMs <= 0 {
		return Measured{}, false
	}

	m := Measured{
		VUs:       vus,
		RespBytes: bytes / reqs,
		RPSPerVU:  (reqs / (durMs / 1000)) / float64(vus),
		Requests:  int64(reqs),
		Bytes:     int64(bytes),
	}
	return m, true
}

// lastMeasure 查同场景上一次完成的执行，量出它的需求侧实测值。
//
// 只看 completed：被中止（熔断）的那次跑的是「越来越坏的负载」，
// 用它回填会把下一次的带宽需求高估成异常值。
func (o *Orchestrator) lastMeasure(ctx context.Context, scenarioID string) *Measured {
	if o.store == nil || scenarioID == "" {
		return nil
	}
	run, err := o.store.LastCompletedRun(ctx, scenarioID)
	if err != nil || run == nil {
		return nil
	}
	shards, err := o.store.ListShards(ctx, run.ID)
	if err != nil || len(shards) == 0 {
		return nil
	}
	summaries := make([]*metrics.Summary, 0, len(shards))
	for _, sh := range shards {
		if sh.SummaryJSON == "" {
			continue
		}
		s, err := metrics.ParseSummary([]byte(sh.SummaryJSON))
		if err != nil {
			continue
		}
		summaries = append(summaries, s)
	}
	// VU 数用计划值：分片摘要里的 vus_max 是「最多同时几个」，
	// 而需求要除以的是这次实际铺开在几台机器上的 VU。
	m, ok := MeasureSummaries(summaries, run.PlannedVUs)
	if !ok {
		return nil
	}
	m.RunID = run.ID
	return &m
}

// demandInput 是 resolveDemand 的输入。单独拆出来是为了能脱离 store 测优先级。
type demandInput struct {
	Spec       *model.Spec
	Plan       *Plan
	Measured   *Measured
	EnvRespKB  float64 // 0 表示没配
	MemMBPerVU float64
}

// resolveDemand 决定需求侧的两个数，并说明它们是从哪来的。
//
// 优先级是有道理的：「显式配置 > 实测 > 默认值」。
// 有人把 K6P_PLACE_RESP_KB 写上，就是明确表态「我知道这个场景多大」，
// 自动推断不该盖掉它——那会让人无法覆盖一个估错的历史执行。
func resolveDemand(in demandInput) (Demand, string) {
	d := Demand{}
	note := ""

	// 每 VU 的 RPS：场景写了 rate 就用它（这是意图，不是猜测）。
	rpsPerVU := 0.0
	if in.Plan != nil && in.Plan.TotalRPS > 0 && in.Plan.TotalVUs > 0 {
		rpsPerVU = float64(in.Plan.TotalRPS) / float64(in.Plan.TotalVUs)
		note = fmt.Sprintf("rps=%.2f/VU(rate)", rpsPerVU)
	} else if in.Measured != nil && in.Measured.RPSPerVU > 0 {
		rpsPerVU = in.Measured.RPSPerVU
		note = fmt.Sprintf("rps=%.2f/VU(measured %s)", rpsPerVU, in.Measured.RunID)
	} else if in.Spec != nil && in.Spec.Load.ThinkTime != nil {
		think := float64(in.Spec.Load.ThinkTime.Min)
		if think <= 0 {
			think = 1
		}
		rpsPerVU = 1 / (think + 0.2)
		note = fmt.Sprintf("rps=%.2f/VU(thinkTime)", rpsPerVU)
	} else {
		rpsPerVU = 1.0
		note = "rps=1.00/VU(default)"
	}

	// 每请求字节数：显式配置 > 实测 > 默认 10KB。
	respBytes := 0.0
	switch {
	case in.EnvRespKB > 0:
		respBytes = in.EnvRespKB * 1024
		note += fmt.Sprintf(" resp=%.0fB(env)", respBytes)
	case in.Measured != nil && in.Measured.RespBytes > 0:
		respBytes = in.Measured.RespBytes
		note += fmt.Sprintf(" resp=%.0fB(measured %s)", respBytes, in.Measured.RunID)
	default:
		respBytes = 10 * 1024
		note += fmt.Sprintf(" resp=%.0fB(default)", respBytes)
	}

	mem := in.MemMBPerVU
	if mem <= 0 {
		mem = 3
	}

	// 乘 2：请求头出去、响应体回来，两个方向都占带宽。
	d.BytesPerSecPerVU = rpsPerVU * respBytes * 2
	d.MemMBPerVU = mem
	note += fmt.Sprintf(" mem=%.1fMB/VU", mem)
	return d, note
}

// 编译期确认 store 的方法签名没变（避免实测那条路悄悄断掉）。
var _ = func(s *store.Store, ctx context.Context) { _, _ = s.LastCompletedRun(ctx, "") }