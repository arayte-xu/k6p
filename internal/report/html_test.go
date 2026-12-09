package report

import (
	"strings"
	"testing"
	"time"

	"github.com/arayte-xu/k6p/internal/metrics"
	"github.com/arayte-xu/k6p/internal/store"
)

func mkHTMLReport() *Report {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.Local)
	return &Report{
		RunID:      "run_test",
		Scenario:   "订单主链路",
		Status:     "completed",
		Conclusion: "fail",
		Headline:   "未达标：http_req_failed rate 实际 2.00%，要求 <= 1.00%",
		StartedAt:  &at,
		DurationMs: 60321,
		Aggregate: &metrics.Aggregate{
			Shards: 2, ShardsOK: 2, Requests: 12345, RPS: 204.7, ErrorRate: 0.02,
		},
		Thresholds: []metrics.ThresholdResult{
			{Metric: "http_req_duration", Stat: "p95", Op: "<", Value: 500, Actual: 180, Passed: true},
			{Metric: "http_req_failed", Stat: "rate", Op: "<=", Value: 0.01, Actual: 0.02, Passed: false},
		},
		Steps: []StepSummary{{Name: "a", Requests: 12345, P95: 180, P99: 240, ErrorRate: 0.02}},
		Insights: []store.Insight{
			{Type: "auto_abort", Title: "自动熔断，主动停止施压", Detail: "自动熔断：连续 2 个窗口命中"},
		},
		Soak: &SoakReport{
			Enabled: true, Points: 300, WindowMin: 10,
			FirstHalfP95: 26.3, SecondHalfP95: 38.7, DriftPct: 0.47,
			SlopeMsPerMin: 2.51, CV: 0.22, Verdict: "degrading",
			Summary: "疑似劣化：后半段 p95 中位数 38.7ms",
		},
		ChangePoint: &ChangePoint{
			Index: 120, AtSec: 240, BeforeP95: 20.1, AfterP95: 34, ShiftPct: 0.7, TStat: 149.3,
			Summary: "执行到 4.0 分钟出现拐点：p95 从 20.1ms 抬到 34.0ms（+70%）",
		},
	}
}

func mkTimeline(n int) []TimelinePoint {
	out := make([]TimelinePoint, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, TimelinePoint{T: int64(i) * 2000, RPS: 200, P95: 20 + float64(i)*0.1})
	}
	return out
}

func TestHTMLContainsCoreFacts(t *testing.T) {
	html := HTML(mkHTMLReport(), nil, mkTimeline(50))

	for _, want := range []string{
		"订单主链路", "run_test", "达标",
		"12345", "204.7", "2.00%", // KPI
		"阈值复算", "http_req_duration", "未通过", // 阈值
		"拐点", "+70%", "4.0 分钟出现拐点", // 拐点
		"长稳稳定性", "疑似劣化", "2.51 ms/min", // soak
		"<svg", "polyline", // 曲线
	} {
		if !strings.Contains(html, want) {
			t.Errorf("html missing %q", want)
		}
	}
	if strings.Contains(html, "<script") {
		t.Error("offline report should not carry scripts")
	}
}

func TestHTMLEscapesUserInput(t *testing.T) {
	rep := mkHTMLReport()
	rep.Scenario = `<script>alert(1)</script>`
	html := HTML(rep, nil, nil)
	if strings.Contains(html, "<script>alert(1)</script>") {
		t.Fatal("scenario name was not escaped")
	}
	if !strings.Contains(html, "&lt;script&gt;") {
		t.Error("expected escaped form in output")
	}
}

func TestHTMLOmitsAbsentSections(t *testing.T) {
	rep := mkHTMLReport()
	rep.Soak = nil
	rep.ChangePoint = nil
	html := HTML(rep, nil, nil)
	if strings.Contains(html, "长稳稳定性") || strings.Contains(html, "<h2>拐点</h2>") {
		t.Error("absent sections should not be rendered")
	}
	// 没有时间线时也不该出现空曲线。
	if strings.Contains(html, "<svg") {
		t.Error("empty timeline should not render a chart")
	}
}

func TestHTMLAbortNote(t *testing.T) {
	rep := mkHTMLReport()
	rep.Status = "aborted"
	html := HTML(rep, nil, nil)
	if !strings.Contains(html, "自动熔断") || !strings.Contains(html, "连续 2 个窗口命中") {
		t.Error("aborted run should explain why it stopped")
	}
}

func TestBuildTimelineMergesSeries(t *testing.T) {
	samples := []store.Sample{
		{Series: store.SeriesClientRPS, TsMs: 1000, Value: 100},
		{Series: store.SeriesClientRPS, TsMs: 3000, Value: 120},
		{Series: store.SeriesClientP95, TsMs: 1000, Value: 20},
		{Series: store.SeriesClientP95, TsMs: 3000, Value: 22},
		{Series: "server.cpu", TsMs: 3000, Value: 0.9}, // 其它序列不该混进来
	}
	pts := BuildTimeline(samples)
	if len(pts) != 2 {
		t.Fatalf("points = %d, want 2", len(pts))
	}
	if pts[0].RPS != 100 || pts[0].P95 != 20 {
		t.Errorf("first point = %+v", pts[0])
	}
	if pts[1].RPS != 120 || pts[1].P95 != 22 {
		t.Errorf("second point = %+v", pts[1])
	}
}
