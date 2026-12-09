// Package report 把一次执行的原始数据组装成「结论先行」的报告。
package report

import (
	"strconv"
	"time"

	"github.com/arayte-xu/k6p/internal/metrics"
	"github.com/arayte-xu/k6p/internal/store"
)

// StepSummary 是报告里的单接口一行。
type StepSummary struct {
	Name      string  `json:"name"`
	Requests  int64   `json:"requests"`
	Failed    int64   `json:"failed"`
	ErrorRate float64 `json:"errorRate"`
	P50       float64 `json:"p50"`
	P95       float64 `json:"p95"`
	P99       float64 `json:"p99"`
}

// Report 是一次执行的完整结论。
type Report struct {
	RunID      string `json:"runId"`
	ScenarioID string `json:"scenarioId"`
	Scenario   string `json:"scenario"`
	Mode       string `json:"mode"`
	Status     string `json:"status"`
	// Error 是执行级失败原因（密钥没配、全部分片起不来、Agent 丢了分片…）。
	// 没有它，报告只能说「失败了」，说不清为什么——这是 CLI 用户最常问的一句。
	Error      string                    `json:"error,omitempty"`
	Conclusion string                    `json:"conclusion"`
	Headline   string                    `json:"headline"`
	StartedAt  *time.Time                `json:"startedAt,omitempty"`
	EndedAt    *time.Time                `json:"endedAt,omitempty"`
	DurationMs int64                     `json:"durationMs"`
	Aggregate  *metrics.Aggregate        `json:"aggregate"`
	Thresholds []metrics.ThresholdResult `json:"thresholds"`
	Steps      []StepSummary             `json:"steps"`
	Shards     []store.Shard             `json:"shards"`
	Insights   []store.Insight           `json:"insights"`
	// Observe 是被测系统侧的观测段，没配置或没采到数据时为 nil。
	Observe *ObserveReport `json:"observe,omitempty"`
	// Soak 只在执行足够长（≥5 分钟且有足够采样点）时出现。
	Soak *SoakReport `json:"soak,omitempty"`
	// ChangePoint 是 p95 时间线上最显著的拐点，没有显著拐点时不出现。
	ChangePoint *ChangePoint `json:"changePoint,omitempty"`
	GeneratedAt time.Time    `json:"generatedAt"`
}

// Build 汇总分片摘要并复算阈值。
//
// 判定逻辑放在代码里而不是交给模型：归因结论会进技术决策，必须可复现、可审计。
func Build(run *store.Run, shards []store.Shard, insights []store.Insight) *Report {
	summaries := make([]*metrics.Summary, 0, len(shards))
	missing := make([]string, 0)

	for _, sh := range shards {
		if sh.SummaryJSON == "" {
			missing = append(missing, sh.ID)
			continue
		}
		s, err := metrics.ParseSummary([]byte(sh.SummaryJSON))
		if err != nil {
			missing = append(missing, sh.ID)
			continue
		}
		summaries = append(summaries, s)
	}

	stepIDs := make([]string, 0, len(run.Spec.Flow))
	for _, s := range run.Spec.Flow {
		stepIDs = append(stepIDs, s.ID)
	}

	agg := metrics.Merge(summaries, missing, stepIDs)
	ths := metrics.EvaluateThresholds(run.Spec.EffectiveThresholds(), agg)
	conclusion := metrics.Conclusion(ths, agg)

	rep := &Report{
		RunID:       run.ID,
		ScenarioID:  run.ScenarioID,
		Scenario:    run.ScenarioName,
		Mode:        run.Mode,
		Status:      string(run.Status),
		Error:       run.Error,
		Conclusion:  conclusion,
		StartedAt:   run.StartedAt,
		EndedAt:     run.EndedAt,
		DurationMs:  int64(agg.DurationMs),
		Aggregate:   agg,
		Thresholds:  ths,
		Shards:      shards,
		Insights:    insights,
		GeneratedAt: time.Now().UTC(),
	}

	for _, name := range metrics.SortedSteps(agg.ByStep) {
		st := agg.ByStep[name]
		rep.Steps = append(rep.Steps, StepSummary{
			Name:      name,
			Requests:  st.Requests,
			Failed:    st.Failed,
			ErrorRate: st.ErrorRate(),
			P50:       st.P50,
			P95:       st.P95,
			P99:       st.P99,
		})
	}

	rep.Headline = headline(rep)
	return rep
}

// headline 是一句话结论。未达标时精确指出是哪条阈值、实际多少、要求多少。
func headline(r *Report) string {
	switch r.Conclusion {
	case store.ConclusionPass:
		return "达标：所有阈值通过"
	case store.ConclusionFail:
		for _, t := range r.Thresholds {
			if !t.Passed {
				return "未达标：" + t.Metric + " " + t.Stat + " 实际 " + fmtMetric(t.Metric, t.Actual) + "，要求 " + t.Op + " " + fmtMetric(t.Metric, t.Value)
			}
		}
		return "未达标"
	default:
		// 执行级失败优先：这时候说「部分分片未产出摘要」等于把原因咽回去了。
		if r.Status == string(store.RunFailed) && r.Error != "" {
			return "执行失败：" + trimWords(r.Error, 120)
		}
		if r.Aggregate != nil && r.Aggregate.Partial {
			return "结论存疑：部分分片未产出摘要，数据不完整"
		}
		if r.Aggregate != nil && r.Aggregate.DroppedIterations > 0 {
			return "结论存疑：压测机未能打满目标速率"
		}
		return "结论存疑：数据不足以判定"
	}
}

// fmtMetric 按指标类型给数字配单位。
//
// 比率类指标（http_req_failed / errors）是 0~1 的小数，直接加 ms 会写出
// 「错误率 0.98ms」这种一眼假的话，所以单独按百分比格式化。
func fmtMetric(metric string, v float64) string {
	switch metric {
	case "http_req_failed", "errors":
		return strconv.FormatFloat(v*100, 'f', 2, 64) + "%"
	case "http_reqs":
		return strconv.FormatFloat(v, 'f', 1, 64) + " req"
	default:
		return fmtNum(v)
	}
}

func fmtNum(v float64) string {
	if v == float64(int64(v)) {
		return strconv.FormatInt(int64(v), 10) + "ms"
	}
	return strconv.FormatFloat(v, 'f', 2, 64) + "ms"
}

// trimWords 截断长文案，用于 headline 这类一句话位置。超长时用省略号收尾，
// 不硬切在字符中间（中文按 rune 切）。
func trimWords(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
