package report

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Markdown 把报告渲染成一段可直接贴进 PR、工单或群聊的文字。
//
// 顺序刻意做成「结论 → 关键数字 → 未达标项 → 与基线对比 → 接口明细」，
// 让人看前五行就知道这次该不该拦。
func Markdown(r *Report, cmp *Comparison) string {
	if r == nil {
		return "没有报告数据\n"
	}
	var b strings.Builder

	icon := map[string]string{
		"pass":     "✅ 达标",
		"fail":     "❌ 未达标",
		"doubtful": "⚠️ 结论存疑",
	}[r.Conclusion]
	if icon == "" {
		icon = r.Conclusion
	}

	fmt.Fprintf(&b, "## %s · %s\n\n", r.Scenario, icon)
	fmt.Fprintf(&b, "> %s\n\n", r.Headline)

	if r.Aggregate != nil {
		a := r.Aggregate
		fmt.Fprintf(&b, "| 指标 | 数值 |\n|---|---|\n")
		fmt.Fprintf(&b, "| 请求数 | %d |\n", a.Requests)
		fmt.Fprintf(&b, "| 失败数 | %d |\n", a.Failed)
		fmt.Fprintf(&b, "| 错误率 | %.2f%% |\n", a.ErrorRate*100)
		fmt.Fprintf(&b, "| 平均 RPS | %.1f |\n", a.RPS)
		fmt.Fprintf(&b, "| p50 / p95 / p99 | %.1f / %.1f / %.1f ms |\n", a.Overall.P50, a.Overall.P95, a.Overall.P99)
		fmt.Fprintf(&b, "| 分片 | %d / %d 有数据 |\n", a.ShardsOK, a.Shards)
		if a.Estimated {
			fmt.Fprintf(&b, "| 数据来源 | 实时采样推算（估算，不参与判定）：%s |\n", a.EstimateNote)
		}
		if a.DroppedIterations > 0 {
			fmt.Fprintf(&b, "| 未发起的迭代 | %d（压测机未打满，结论可信度下降） |\n", a.DroppedIterations)
		}
		if a.Partial {
			fmt.Fprintf(&b, "\n**注意**：缺失分片 %s，聚合数据不完整。\n", strings.Join(a.MissingShards, ", "))
		}
		b.WriteString("\n")
	}

	if len(r.Thresholds) > 0 {
		b.WriteString("### 阈值\n\n| 指标 | 实际 | 要求 | 结果 |\n|---|---|---|---|\n")
		for _, t := range r.Thresholds {
			mark := "通过"
			if !t.Passed {
				mark = "**未通过**"
			}
			if strings.HasPrefix(t.Note, "no data") {
				mark = "无数据"
			}
			if strings.Contains(t.Note, "估算") {
				mark = "估算"
			}
			fmt.Fprintf(&b, "| %s.%s | %.2f | %s %.2f | %s |\n", t.Metric, t.Stat, t.Actual, t.Op, t.Value, mark)
		}
		b.WriteString("\n")
	}

	if cmp != nil && cmp.BaseRunID != "" {
		fmt.Fprintf(&b, "### 与基线对比（%s，结论 %s）\n\n", short(cmp.BaseRunID), cmp.BaseConclusion)
		fmt.Fprintf(&b, "%s\n\n", cmp.Summary)
		b.WriteString("| 指标 | 基线 | 本次 | 变化 |\n|---|---|---|---|\n")
		for _, d := range cmp.Deltas {
			pct := "-"
			if d.Pct != nil {
				pct = fmt.Sprintf("%+.1f%%", *d.Pct)
			}
			fmt.Fprintf(&b, "| %s | %.2f %s | %.2f %s | %s |\n", d.Metric, d.Base, d.Unit, d.Current, d.Unit, pct)
		}
		b.WriteString("\n")
	}

	if len(r.Steps) > 0 {
		b.WriteString("### 接口维度\n\n| 接口 | 请求 | 失败 | 错误率 | p95 | p99 |\n|---|---|---|---|---|---|\n")
		steps := append([]StepSummary(nil), r.Steps...)
		sort.SliceStable(steps, func(i, j int) bool { return steps[i].P95 > steps[j].P95 })
		for _, s := range steps {
			fmt.Fprintf(&b, "| %s | %d | %d | %.2f%% | %.1f ms | %.1f ms |\n",
				s.Name, s.Requests, s.Failed, s.ErrorRate*100, s.P95, s.P99)
		}
		b.WriteString("\n")
	}

	if len(r.Insights) > 0 {
		b.WriteString("### 归因\n\n")
		for _, i := range r.Insights {
			fmt.Fprintf(&b, "- [%s] **%s**：%s\n", i.Severity, i.Title, i.Detail)
		}
		b.WriteString("\n")
	}

	// soak：只有长测才有，短测写出来反而误导。
	if sk := r.Soak; sk != nil && sk.Enabled {
		b.WriteString("### 长稳稳定性\n\n")
		fmt.Fprintf(&b, "%s\n\n", sk.Summary)
		b.WriteString("| 采样点 | 覆盖时长 | 前半段 p95 | 后半段 p95 | 漂移 | 斜率 | 变异系数 |\n|---|---|---|---|---|---|---|\n")
		fmt.Fprintf(&b, "| %d | %.1f min | %.1f ms | %.1f ms | %+.0f%% | %+.2f ms/min | %.2f |\n\n",
			sk.Points, sk.WindowMin, sk.FirstHalfP95, sk.SecondHalfP95,
			sk.DriftPct*100, sk.SlopeMsPerMin, sk.CV)
	}

	// 拐点：soak 说「变差了」，拐点说「从什么时候开始变差」。
	if cp := r.ChangePoint; cp != nil {
		fmt.Fprintf(&b, "**拐点**：%s（拐点前 %.1f ms / 后 %.1f ms，t=%.1f）\n\n",
			cp.Summary, cp.BeforeP95, cp.AfterP95, cp.TStat)
	}

	// 服务端观测：有数据才写，没采到就不占篇幅。
	if o := r.Observe; o != nil && o.Enabled {
		b.WriteString("### 被测系统观测\n\n")
		fmt.Fprintf(&b, "%s\n\n", o.Summary)
		if len(o.Correlations) > 0 {
			b.WriteString("| 指标 | 相关系数 r | 样本 | 强弱 |\n|---|---|---|---|\n")
			for _, c := range o.Correlations {
				fmt.Fprintf(&b, "| %s | %+.2f | %d | %s |\n", c.Series, c.R, c.Samples, c.Strength)
			}
			b.WriteString("\n")
		}
		if len(o.Series) > 0 {
			b.WriteString("| 指标 | 采样点 | 最小 | 最大 | 平均 |\n|---|---|---|---|---|\n")
			for _, s := range o.Series {
				if len(s.Points) == 0 {
					continue
				}
				mn, mx, sum := s.Points[0].V, s.Points[0].V, 0.0
				for _, p := range s.Points {
					mn = math.Min(mn, p.V)
					mx = math.Max(mx, p.V)
					sum += p.V
				}
				fmt.Fprintf(&b, "| %s | %d | %.3f | %.3f | %.3f |\n",
					s.Name, len(s.Points), mn, mx, sum/float64(len(s.Points)))
			}
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "_服务端数据来自 %s，采样间隔 %ds_\n\n", o.Prometheus, o.IntervalSec)
	}

	fmt.Fprintf(&b, "_执行 %s，生成于 %s_\n", short(r.RunID), time.Now().Format("2006-01-02 15:04:05"))
	return b.String()
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
