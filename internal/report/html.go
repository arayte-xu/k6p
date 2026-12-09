package report

import (
	"fmt"
	"html"
	"strings"
	"time"
)

// HTML 生成一份可独立打开的离线报告。
//
// 存在的理由很实际：要发报告给不看这个平台的人（业务方、值班同事、评审），
// Markdown 在聊天窗口里会散架，截图又不能点开看表。单文件 HTML 双击就能开，
// 没有任何外部依赖（CSS 内联、图表用手写 SVG），邮件附件也能带走。
func HTML(rep *Report, cmp *Comparison, timeline []TimelinePoint) string {
	var b strings.Builder
	b.Grow(16 << 10)

	title := rep.Scenario
	if title == "" {
		title = rep.RunID
	}
	b.WriteString(`<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>` + esc(title) + ` · k6p 报告</title>
<style>
:root{--fg:#1f2328;--muted:#656d76;--line:#d0d7de;--bg:#fff;--soft:#f6f8fa;
--pass:#1a7f37;--fail:#cf222e;--warn:#9a6700;--accent:#0969da}
*{box-sizing:border-box}
body{margin:0;padding:32px;font:14px/1.6 -apple-system,"Segoe UI","Microsoft YaHei",sans-serif;
color:var(--fg);background:var(--bg);max-width:1080px;margin:0 auto}
h1{font-size:20px;margin:0 0 4px}
h2{font-size:15px;margin:28px 0 10px;padding-bottom:6px;border-bottom:1px solid var(--line)}
.muted{color:var(--muted);font-size:12px}
.mono{font-family:ui-monospace,Consolas,monospace;font-size:12px}
.tag{display:inline-block;padding:1px 8px;border-radius:10px;font-size:12px;border:1px solid}
.tag.pass{color:var(--pass);border-color:var(--pass);background:#dafbe1}
.tag.fail{color:var(--fail);border-color:var(--fail);background:#ffebe9}
.tag.warn{color:var(--warn);border-color:var(--warn);background:#fff8c5}
.tag.info{color:var(--accent);border-color:var(--accent);background:#ddf4ff}
.head{display:flex;justify-content:space-between;align-items:flex-start;gap:16px;
padding-bottom:16px;border-bottom:2px solid var(--line)}
.verdict{font-size:18px;font-weight:600;margin:14px 0 6px}
.kpi{display:grid;grid-template-columns:repeat(4,1fr);gap:12px;margin:16px 0}
.kpi div{border:1px solid var(--line);border-radius:8px;padding:12px 14px;background:var(--soft)}
.kpi b{display:block;font-size:22px;line-height:1.2;font-weight:600}
.kpi span{color:var(--muted);font-size:12px}
table{width:100%;border-collapse:collapse;margin:8px 0 4px}
th,td{text-align:left;padding:7px 8px;border-bottom:1px solid var(--line);font-size:13px}
th{color:var(--muted);font-weight:500;background:var(--soft)}
td.num{text-align:right;font-variant-numeric:tabular-nums}
.note{padding:10px 12px;border-left:3px solid var(--warn);background:#fff8c5;border-radius:4px;margin:10px 0}
.foot{margin-top:36px;padding-top:12px;border-top:1px solid var(--line);color:var(--muted);font-size:12px}
@media print{body{padding:0}.kpi div{background:#fff}}
</style></head><body>
`)

	// 头部
	b.WriteString(`<div class="head"><div>`)
	b.WriteString(`<h1>` + esc(title) + `</h1>`)
	b.WriteString(`<div class="muted mono">` + esc(rep.RunID) + `</div>`)
	if rep.StartedAt != nil {
		b.WriteString(`<div class="muted">` + esc(rep.StartedAt.Local().Format("2006-01-02 15:04:05")) +
			` · 时长 ` + fmt.Sprintf("%.1fs", float64(rep.DurationMs)/1000) + `</div>`)
	}
	b.WriteString(`</div><div style="text-align:right">`)
	b.WriteString(`<span class="tag ` + conclusionClass(rep.Conclusion) + `">` + esc(conclusionText(rep.Conclusion)) + `</span>`)
	b.WriteString(`<div class="muted" style="margin-top:6px">状态 ` + esc(rep.Status) + ` · ` +
		fmt.Sprintf("%d/%d 分片有数据", shardOK(rep), len(rep.Shards)) + `</div>`)
	b.WriteString(`</div></div>`)

	// 结论
	b.WriteString(`<div class="verdict">` + esc(rep.Headline) + `</div>`)
	if rep.Status == "aborted" {
		b.WriteString(`<div class="note">本次执行被平台自动熔断，指标只覆盖停止前的部分。` +
			esc(abortDetail(rep)) + `</div>`)
	}

	// KPI
	if agg := rep.Aggregate; agg != nil {
		if agg.Estimated {
			// 数字是推算的，必须在 KPI 旁边连着说，不能只在脚注里提一句。
			b.WriteString(`<div class="note">这些数字由实时采样推算，不是 k6 的原始摘要：` + esc(agg.EstimateNote) + `</div>`)
		}
		b.WriteString(`<div class="kpi">`)
		kpi := func(label, val string) {
			if agg.Estimated {
				label += "（估算）"
			}
			b.WriteString(`<div><b>` + val + `</b><span>` + label + `</span></div>`)
		}
		kpi("总请求", fmt.Sprintf("%d", agg.Requests))
		kpi("平均 RPS", fmt.Sprintf("%.1f", agg.RPS))
		kpi("p95", fmt.Sprintf("%.0f ms", agg.Overall.P95))
		kpi("错误率", fmt.Sprintf("%.2f%%", agg.ErrorRate*100))
		b.WriteString(`</div>`)
	}

	// 曲线
	if len(timeline) >= 2 {
		b.WriteString(`<h2>压力曲线</h2>`)
		b.WriteString(svgChart(timeline, rep.ChangePoint))
		b.WriteString(`<div class="muted">上：RPS（req/s）；下：p95（ms）。两条带各自铺满自身量程、共用横轴，看的是同一时刻两件事的走向。</div>`)
	}

	// 拐点
	if cp := rep.ChangePoint; cp != nil {
		b.WriteString(`<h2>拐点</h2>`)
		b.WriteString(`<div>` + esc(cp.Summary) + `</div>`)
		b.WriteString(`<table><tr><th>出现时刻</th><th>拐点前 p95</th><th>拐点后 p95</th><th>变化</th><th>t 统计量</th></tr>`)
		b.WriteString(fmt.Sprintf(`<tr><td class="num">%.0f s</td><td class="num">%.1f ms</td><td class="num">%.1f ms</td><td class="num">%+.0f%%</td><td class="num">%.1f</td></tr>`,
			cp.AtSec, cp.BeforeP95, cp.AfterP95, cp.ShiftPct*100, cp.TStat))
		b.WriteString(`</table>`)
	}

	// 长稳
	if sk := rep.Soak; sk != nil && sk.Enabled {
		b.WriteString(`<h2>长稳稳定性</h2>`)
		b.WriteString(`<div>` + esc(sk.Summary) + `</div>`)
		b.WriteString(`<table><tr><th>采样点</th><th>覆盖时长</th><th>前半段 p95</th><th>后半段 p95</th><th>漂移</th><th>斜率</th><th>变异系数</th></tr>`)
		b.WriteString(fmt.Sprintf(`<tr><td class="num">%d</td><td class="num">%.1f min</td><td class="num">%.1f ms</td><td class="num">%.1f ms</td><td class="num">%+.0f%%</td><td class="num">%+.2f ms/min</td><td class="num">%.2f</td></tr>`,
			sk.Points, sk.WindowMin, sk.FirstHalfP95, sk.SecondHalfP95, sk.DriftPct*100, sk.SlopeMsPerMin, sk.CV))
		b.WriteString(`</table>`)
	}

	// 阈值
	b.WriteString(`<h2>阈值复算</h2>`)
	if len(rep.Thresholds) == 0 {
		b.WriteString(`<div class="muted">没有配置阈值。</div>`)
	} else {
		b.WriteString(`<table><tr><th>指标</th><th>统计量</th><th>要求</th><th>实际</th><th>结果</th></tr>`)
		for _, t := range rep.Thresholds {
			mark := `<span class="tag pass">通过</span>`
			if !t.Passed {
				mark = `<span class="tag fail">未通过</span>`
			}
			// 没有样本时说「未通过」也不准确：根本没测，不是没达标。
			if strings.HasPrefix(t.Note, "no data") {
				mark = `<span class="tag">无数据</span>`
			}
			b.WriteString(fmt.Sprintf(`<tr><td class="mono">%s</td><td>%s</td><td class="num">%s %.2f</td><td class="num">%.2f</td><td>%s</td></tr>`,
				esc(t.Metric), esc(t.Stat), esc(t.Op), t.Value, t.Actual, mark))
		}
		b.WriteString(`</table>`)
	}

	// 接口维度
	if len(rep.Steps) > 0 {
		b.WriteString(`<h2>接口维度</h2>`)
		b.WriteString(`<table><tr><th>步骤</th><th>请求</th><th>p95</th><th>p99</th><th>错误率</th></tr>`)
		for _, s := range rep.Steps {
			b.WriteString(fmt.Sprintf(`<tr><td class="mono">%s</td><td class="num">%d</td><td class="num">%.0f ms</td><td class="num">%.0f ms</td><td class="num">%.2f%%</td></tr>`,
				esc(s.Name), s.Requests, s.P95, s.P99, s.ErrorRate*100))
		}
		b.WriteString(`</table>`)
	}

	// 基线对比
	if cmp != nil && cmp.BaseRunID != "" && len(cmp.Deltas) > 0 {
		b.WriteString(`<h2>与基线对比</h2>`)
		b.WriteString(`<div class="muted mono">基线 ` + esc(cmp.BaseRunID) + `</div>`)
		b.WriteString(`<table><tr><th>指标</th><th>基线</th><th>本次</th><th>变化</th><th>判定</th></tr>`)
		for _, d := range cmp.Deltas {
			pct := "-"
			if d.Pct != nil {
				pct = fmt.Sprintf("%+.1f%%", *d.Pct)
			}
			mark := `<span class="tag pass">正常</span>`
			if d.Worse {
				mark = `<span class="tag fail">回退</span>`
			}
			b.WriteString(fmt.Sprintf(`<tr><td>%s</td><td class="num">%.2f %s</td><td class="num">%.2f %s</td><td class="num">%s</td><td>%s</td></tr>`,
				esc(d.Metric), d.Base, esc(d.Unit), d.Current, esc(d.Unit), pct, mark))
		}
		b.WriteString(`</table>`)
	}

	// 观测
	if ob := rep.Observe; ob != nil && ob.Enabled && len(ob.Correlations) > 0 {
		b.WriteString(`<h2>被测系统观测</h2>`)
		b.WriteString(`<div>` + esc(ob.Summary) + `</div>`)
		b.WriteString(`<table><tr><th>服务端指标</th><th>r</th><th>配对样本</th><th>强弱</th><th>解读</th></tr>`)
		for _, c := range ob.Correlations {
			b.WriteString(fmt.Sprintf(`<tr><td class="mono">%s</td><td class="num">%+.2f</td><td class="num">%d</td><td>%s</td><td class="muted">%s</td></tr>`,
				esc(c.Series), c.R, c.Samples, esc(c.Strength), esc(c.Verdict)))
		}
		b.WriteString(`</table>`)
	}

	// 归因
	if len(rep.Insights) > 0 {
		b.WriteString(`<h2>归因</h2><ul>`)
		for _, i := range rep.Insights {
			b.WriteString(`<li><b>` + esc(i.Title) + `</b>：` + esc(i.Detail) + `</li>`)
		}
		b.WriteString(`</ul>`)
	}

	b.WriteString(`<div class="foot">由 k6p 生成 · ` + time.Now().Format("2006-01-02 15:04:05") +
		` · 判定由阈值复算得出，不受模型影响</div>`)
	b.WriteString(`</body></html>`)
	return b.String()
}

// svgChart 画两张上下堆叠的折线（RPS 在上、p95 在下），共用时间轴。
//
// 不引入图表库：离线报告要能单文件打开。两条线量纲差得远（req/s 对 ms），
// 放在同一个坐标系里无论怎么归一化都会互相压住，所以拆成两条带，各自按自身
// 量程铺满，只共享横轴——看的是「同一时刻两件事怎么变」，不是绝对值对比。
func svgChart(pts []TimelinePoint, cp *ChangePoint) string {
	const (
		w    = 1000
		h    = 280
		padL = 56
		padR = 16
		band = 96.0
		topA = 10.0             // RPS 带顶部
		topB = topA + band + 44 // p95 带顶部，中间留出标签
	)

	x := func(i int) float64 {
		return padL + float64(i)/float64(len(pts)-1)*float64(w-padL-padR)
	}

	series := func(get func(TimelinePoint) float64) (min, max float64) {
		min, max = get(pts[0]), get(pts[0])
		for _, p := range pts {
			v := get(p)
			if v < min {
				min = v
			}
			if v > max {
				max = v
			}
		}
		if max-min < 1e-9 { // 常数序列给一点上下留白，否则线贴死在边上
			min, max = min*0.9, max*1.1
			if max-min < 1e-9 {
				min, max = 0, 1
			}
		}
		return min, max
	}

	yIn := func(v, min, max, top float64) float64 {
		return top + band - (v-min)/(max-min)*band
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<svg viewBox="0 0 %d %d" width="100%%" style="max-width:%dpx;background:#fbfcfd;border:1px solid #d0d7de;border-radius:8px;font-family:ui-monospace,Consolas,monospace">`, w, h, w)

	drawLine := func(get func(TimelinePoint) float64, top float64, color, name, unit string) {
		min, max := series(get)
		fmt.Fprintf(&b, `<rect x="%d" y="%.0f" width="%d" height="%.0f" fill="none" stroke="#e4e8ec"/>`,
			padL, top, w-padL-padR, band)
		var ptsAttr strings.Builder
		for i, p := range pts {
			fmt.Fprintf(&ptsAttr, "%.1f,%.1f ", x(i), yIn(get(p), min, max, top))
		}
		fmt.Fprintf(&b, `<polyline fill="none" stroke="%s" stroke-width="1.5" points="%s"/>`,
			color, ptsAttr.String())
		// 左上角标名称与量程，省掉图例
		fmt.Fprintf(&b, `<text x="8" y="%.0f" font-size="11" fill="%s">%s</text>`, top+12, color, name)
		fmt.Fprintf(&b, `<text x="8" y="%.0f" font-size="10" fill="#8b949e">%s</text>`, top+band+14, unit)
		fmt.Fprintf(&b, `<text x="%d" y="%.0f" font-size="10" fill="#8b949e" text-anchor="end">%.0f</text>`,
			padL-6, top+12, max)
		fmt.Fprintf(&b, `<text x="%d" y="%.0f" font-size="10" fill="#8b949e" text-anchor="end">%.0f</text>`,
			padL-6, top+band, min)
	}

	drawLine(func(p TimelinePoint) float64 { return p.RPS }, topA, "#4f9cf9", "RPS", "req/s")
	drawLine(func(p TimelinePoint) float64 { return p.P95 }, topB, "#cf222e", "p95", "ms")

	// 时间刻度：起、中、止
	span := float64(pts[len(pts)-1].T-pts[0].T) / 1000
	for _, f := range []float64{0, 0.25, 0.5, 0.75, 1} {
		idx := int(f * float64(len(pts)-1))
		gx := x(idx)
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.0f" x2="%.1f" y2="%.0f" stroke="#eef1f4"/>`,
			gx, topA, gx, topB+band)
		anchor := "middle"
		if f == 0 {
			anchor = "start"
		} else if f == 1 {
			anchor = "end"
		}
		fmt.Fprintf(&b, `<text x="%.1f" y="%d" font-size="10" fill="#8b949e" text-anchor="%s">%s</text>`,
			gx, h-2, anchor, durLabel(span*f))
	}

	if cp != nil && cp.Index > 0 && cp.Index < len(pts) {
		cx := x(cp.Index)
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.0f" x2="%.1f" y2="%.0f" stroke="#9a6700" stroke-dasharray="2 3"/>`,
			cx, topA, cx, topB+band)
		label := fmt.Sprintf("%+.0f%%", cp.ShiftPct*100)
		fmt.Fprintf(&b, `<rect x="%.1f" y="%.0f" width="42" height="15" fill="#fff" fill-opacity="0.9"/>`,
			cx+3, topA)
		fmt.Fprintf(&b, `<text x="%.1f" y="%.0f" font-size="11" fill="#9a6700">%s</text>`,
			cx+6, topA+11, label)
	}

	b.WriteString(`</svg>`)
	return b.String()
}

// durLabel 把秒数写成人读的形式：不足 1 分钟用秒，否则用分。
func durLabel(sec float64) string {
	if sec < 60 {
		return fmt.Sprintf("%.0fs", sec)
	}
	return fmt.Sprintf("%.1fmin", sec/60)
}

func esc(s string) string { return html.EscapeString(s) }

func conclusionClass(c string) string {
	switch c {
	case "pass":
		return "pass"
	case "fail":
		return "fail"
	default:
		return "warn"
	}
}

func conclusionText(c string) string {
	switch c {
	case "pass":
		return "达标"
	case "fail":
		return "未达标"
	default:
		return "存疑"
	}
}

func shardOK(rep *Report) int {
	if rep.Aggregate == nil {
		return 0
	}
	return rep.Aggregate.ShardsOK
}

// abortDetail 从洞察里取出熔断原因，报告顶部要用。
func abortDetail(rep *Report) string {
	for _, i := range rep.Insights {
		if i.Type == "auto_abort" {
			return i.Detail
		}
	}
	return ""
}
