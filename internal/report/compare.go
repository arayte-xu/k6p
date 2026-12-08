package report

import (
	"fmt"
	"math"
)

// Delta 是一个指标相对基线的变化。
type Delta struct {
	Metric  string  `json:"metric"`
	Unit    string  `json:"unit"`
	Base    float64 `json:"base"`
	Current float64 `json:"current"`
	Diff    float64 `json:"diff"`
	// Pct 是相对变化百分比。基线为 0 时留空，避免出现 +Inf。
	Pct *float64 `json:"pct,omitempty"`
	// Worse 为 true 表示这个变化对性能是坏事（p95 涨、RPS 跌都算）。
	Worse bool `json:"worse"`
	// Verdict 是给人看的一句话，例如「p95 上升 12%，需关注」。
	Verdict string `json:"verdict"`
}

// Comparison 是当前执行与基线执行的对比结果。
type Comparison struct {
	BaseRunID      string  `json:"baseRunId,omitempty"`
	BaseScenario   string  `json:"baseScenario,omitempty"`
	BaseEndedAt    string  `json:"baseEndedAt,omitempty"`
	BaseConclusion string  `json:"baseConclusion,omitempty"`
	SameSpec       bool    `json:"sameSpec"`
	Deltas         []Delta `json:"deltas"`
	// Regressions 只列变差的项，方便直接当回归门禁的输入。
	Regressions []string `json:"regressions"`
	Summary     string   `json:"summary"`
}

// 判定「明显变差」的阈值：吞吐跌 10%、延迟涨 20%、错误率涨 1 个百分点。
const (
	rpsDropPct      = -10
	latencyRisePct  = 20
	errorRateRisePP = 0.01
)

// Compare 计算 current 相对 base 的变化。
//
// 只比较能在两台机器上稳定复现的量：p95/p99 延迟、吞吐、错误率。
// p50 与 avg 波动大，不作为回归信号。
func Compare(base, current *Report) *Comparison {
	c := &Comparison{}
	if base != nil {
		c.BaseRunID = base.RunID
		c.BaseScenario = base.Scenario
		c.BaseConclusion = base.Conclusion
		if base.EndedAt != nil {
			c.BaseEndedAt = base.EndedAt.Format("2006-01-02T15:04:05Z07:00")
		}
		c.SameSpec = base.ScenarioID == current.ScenarioID
	}
	if base == nil || base.Aggregate == nil || current == nil || current.Aggregate == nil {
		c.Summary = "没有可对比的基线执行"
		return c
	}

	b, cur := base.Aggregate, current.Aggregate
	c.Deltas = []Delta{
		makeDelta("p95 延迟", "ms", b.Overall.P95, cur.Overall.P95, true),
		makeDelta("p99 延迟", "ms", b.Overall.P99, cur.Overall.P99, true),
		makeDelta("吞吐", "req/s", b.RPS, cur.RPS, false),
		makeDelta("错误率", "%", b.ErrorRate*100, cur.ErrorRate*100, true),
	}

	for _, d := range c.Deltas {
		bad := false
		switch d.Metric {
		case "吞吐":
			if d.Pct != nil && *d.Pct <= rpsDropPct {
				bad = true
			}
		case "错误率":
			if d.Diff >= errorRateRisePP*100 {
				bad = true
			}
		default:
			if d.Pct != nil && *d.Pct >= latencyRisePct {
				bad = true
			}
		}
		d.Worse = bad
		if bad {
			c.Regressions = append(c.Regressions, d.Metric)
		}
	}
	// 上面的循环改的是副本，回写判定结果。
	for i := range c.Deltas {
		c.Deltas[i].Worse = contains(c.Regressions, c.Deltas[i].Metric)
		c.Deltas[i].Verdict = verdictOf(c.Deltas[i])
	}

	switch len(c.Regressions) {
	case 0:
		c.Summary = "与基线相比无回退"
	case 1:
		c.Summary = fmt.Sprintf("与基线相比 %s 变差，需确认是否由本次改动引入", c.Regressions[0])
	default:
		c.Summary = fmt.Sprintf("与基线相比 %d 项变差：%s", len(c.Regressions), joinCN(c.Regressions))
	}
	return c
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func joinCN(list []string) string {
	out := ""
	for i, v := range list {
		if i > 0 {
			out += "、"
		}
		out += v
	}
	return out
}

func makeDelta(metric, unit string, base, cur float64, higherIsWorse bool) Delta {
	d := Delta{Metric: metric, Unit: unit, Base: base, Current: cur, Diff: cur - base}
	if base != 0 {
		pct := (cur - base) / math.Abs(base) * 100
		d.Pct = &pct
	}
	_ = higherIsWorse // 方向由指标名决定，保留参数以便调用处可读
	return d
}

func verdictOf(d Delta) string {
	if d.Pct == nil {
		return "基线为 0，无法计算相对变化"
	}
	dir := "上升"
	if d.Diff < 0 {
		dir = "下降"
	}
	s := fmt.Sprintf("%s%s %.1f%%", d.Metric, dir, math.Abs(*d.Pct))
	if d.Worse {
		return s + "，已超出回归阈值"
	}
	return s
}
