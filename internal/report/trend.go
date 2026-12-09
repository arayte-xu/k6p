package report

import (
	"fmt"
	"math"
	"sort"
	"time"
)

// TrendPoint 是同场景某一次执行的横截面数字。
type TrendPoint struct {
	RunID      string     `json:"runId"`
	At         *time.Time `json:"at,omitempty"`
	P95        float64    `json:"p95"`
	P99        float64    `json:"p99"`
	RPS        float64    `json:"rps"`
	ErrorRate  float64    `json:"errorRate"`
	Conclusion string     `json:"conclusion"`
	Status     string     `json:"status"`
}

// Trend 是同场景多次执行的走势。
//
// 单次报告回答「这次行不行」，基线对比回答「比上次差多少」，趋势回答第三个问题：
// 「一路在变差，还是就这一次抖了」。三者缺一个，判断都会偏。
type Trend struct {
	ScenarioID string       `json:"scenarioId"`
	Points     []TrendPoint `json:"points"`
	// BaselineP95 是最近若干次（不含最新一次）p95 的中位数。
	BaselineP95 float64 `json:"baselineP95"`
	LatestP95   float64 `json:"latestP95"`
	// DeltaPct 是最新一次相对基线的变化比例。
	DeltaPct float64 `json:"deltaPct"`
	// Verdict 取 insufficient / stable / rising / falling。
	Verdict string `json:"verdict"`
	Summary string `json:"summary"`
}

// 趋势判据。
const (
	// trendBaselineN：基线取最近 5 次的中位数。用中位数是因为单次毛刺不该改判基线。
	trendBaselineN = 5
	// trendMinPoints：少于 3 次执行不谈趋势。
	trendMinPoints = 3
	// trendRiseLimit / trendFallLimit：相对基线 ±20% 判升/降。
	trendRiseLimit = 0.20
	trendFallLimit = -0.20
	// trendConsecutive：连续走高/走低的判定窗口（4 次执行 = 3 个相邻变化）。
	trendConsecutive = 4
	// trendConsecutiveMin：连续走高的累计变化下限。
	//
	// 单看「最新 vs 基线」抓不到缓慢爬升：每次都只涨 9%，永远碰不到 20% 的线，
	// 但三次下来已经 +30%。这个判据就是为这种形状准备的。
	trendConsecutiveMin = 0.15
)

// BuildTrend 输入按时间升序的执行横截面，给出走势结论。
//
// 只该传 completed 的执行：aborted / failed 的 p95 只覆盖停止前的一段，
// 混进来会让趋势图出现无意义的断崖。
func BuildTrend(scenarioID string, pts []TrendPoint) *Trend {
	out := &Trend{ScenarioID: scenarioID, Points: pts}
	if len(pts) < trendMinPoints {
		out.Verdict = "insufficient"
		out.Summary = fmt.Sprintf("只有 %d 次已完成执行，还不够看趋势（至少 %d 次）", len(pts), trendMinPoints)
		return out
	}

	sort.SliceStable(out.Points, func(i, j int) bool {
		a, b := out.Points[i].At, out.Points[j].At
		if a == nil || b == nil {
			return false
		}
		return a.Before(*b)
	})

	latest := out.Points[len(out.Points)-1]
	prev := out.Points[:len(out.Points)-1]
	if len(prev) > trendBaselineN {
		prev = prev[len(prev)-trendBaselineN:]
	}

	vals := make([]float64, 0, len(prev))
	for _, p := range prev {
		if p.P95 > 0 {
			vals = append(vals, p.P95)
		}
	}
	if len(vals) == 0 {
		out.Verdict = "insufficient"
		out.Summary = "历史执行没有可用的 p95，无法建立基线"
		return out
	}

	base := median(vals)
	out.BaselineP95 = round2(base)
	out.LatestP95 = round2(latest.P95)
	if base > 0 {
		out.DeltaPct = round2((latest.P95 - base) / base)
	}

	switch {
	case out.DeltaPct >= trendRiseLimit:
		out.Verdict = "rising"
		out.Summary = fmt.Sprintf("在变慢：最新一次 p95 %.1fms，比最近 %d 次的中位数 %.1fms 高 %.0f%%",
			latest.P95, len(vals), base, out.DeltaPct*100)
	case out.DeltaPct <= trendFallLimit:
		out.Verdict = "falling"
		out.Summary = fmt.Sprintf("在变快：最新一次 p95 %.1fms，比最近 %d 次的中位数 %.1fms 低 %.0f%%",
			latest.P95, len(vals), base, math.Abs(out.DeltaPct)*100)
	default:
		// 缓慢爬升：单次变化都不大，但连着三次同向。
		if dir, span, ok := consecutiveRun(out.Points); ok {
			switch dir {
			case 1:
				out.Verdict = "rising"
				out.Summary = fmt.Sprintf("在缓慢变慢：最近 %d 次 p95 连续走高，累计 +%.0f%%（最新 %.1fms）",
					trendConsecutive, span*100, latest.P95)
			case -1:
				out.Verdict = "falling"
				out.Summary = fmt.Sprintf("在缓慢变好：最近 %d 次 p95 连续走低，累计 -%.0f%%（最新 %.1fms）",
					trendConsecutive, span*100, latest.P95)
			default:
				out.Verdict = "stable"
			}
		}
		if out.Verdict == "" {
			out.Verdict = "stable"
			out.Summary = fmt.Sprintf("平稳：最新一次 p95 %.1fms，与最近 %d 次的中位数 %.1fms 相差 %.0f%%",
				latest.P95, len(vals), base, math.Abs(out.DeltaPct)*100)
		}
	}
	return out
}

// consecutiveRun 看最后 trendConsecutive 个点是否严格单调，并返回累计变化比例。
// 返回 dir=1 上升、-1 下降、0 不单调或不显著。
func consecutiveRun(pts []TrendPoint) (dir int, span float64, ok bool) {
	if len(pts) < trendConsecutive {
		return 0, 0, false
	}
	tail := pts[len(pts)-trendConsecutive:]
	up, down := true, true
	for i := 1; i < len(tail); i++ {
		if tail[i].P95 <= tail[i-1].P95 {
			up = false
		}
		if tail[i].P95 >= tail[i-1].P95 {
			down = false
		}
	}
	if !up && !down {
		return 0, 0, false
	}
	first, last := tail[0].P95, tail[len(tail)-1].P95
	if first <= 0 {
		return 0, 0, false
	}
	span = math.Abs(last-first) / first
	if span < trendConsecutiveMin {
		return 0, 0, false
	}
	if up {
		return 1, span, true
	}
	return -1, span, true
}
