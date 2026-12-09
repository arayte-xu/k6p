package report

import (
	"fmt"
	"math"
	"sort"

	"github.com/arayte-xu/k6p/internal/store"
)

// SoakReport 是长稳压测的稳定性判定。
//
// soak 不是「跑得久」，是「跑得久还不变差」。这里只用客户端 p95 的时间线，
// 三个量各回答一个问题：漂移（后段比前段慢多少）、斜率（每分钟涨多少）、
// 变异系数（抖动大到什么程度，大到结论不可信）。
type SoakReport struct {
	Enabled bool `json:"enabled"`
	// Points 是参与计算的采样点数，2 秒一个。
	Points int `json:"points"`
	// WindowMin 是覆盖的时长（分钟）。
	WindowMin float64 `json:"windowMin"`
	// FirstHalfP95 / SecondHalfP95 是前后半段的中位数，比平均值抗毛刺。
	FirstHalfP95  float64 `json:"firstHalfP95"`
	SecondHalfP95 float64 `json:"secondHalfP95"`
	// DriftPct 是后半段相对前半段的变化比例，0.25 表示慢了 25%。
	DriftPct float64 `json:"driftPct"`
	// SlopeMsPerMin 是 p95 对时间的线性回归斜率。
	SlopeMsPerMin float64 `json:"slopeMsPerMin"`
	// CV 是变异系数（标准差 / 均值），用来判断「抖动」而不是「劣化」。
	CV float64 `json:"cv"`
	// Verdict 取 stable / degrading / noisy。
	Verdict string `json:"verdict"`
	Summary string `json:"summary"`
}

// soak 判据常量。改判据要改代码，免得每次讨论「这次算不算泄漏」。
const (
	// soakMinPoints：至少 60 个点（2 秒一个 ≈ 2 分钟）才谈稳定性。
	soakMinPoints = 60
	// soakMinWindow：短于 5 分钟的执行不算 soak，5 分钟内本来就有启动抖动。
	soakMinWindow = 5 * 60.0
	// soakDriftLimit：后半段 p95 比前半段高 20% 判劣化。
	soakDriftLimit = 0.20
	// soakSlopeLimit：每分钟涨 1ms，一小时就是 60ms，足够判劣化。
	soakSlopeLimit = 1.0
	// soakCVLimit：变异系数超过 0.5 说明抖动本身就很大，劣化趋势不可信。
	soakCVLimit = 0.5
)

// BuildSoak 从客户端时间线里算稳定性。
//
// 返回 nil 表示这次执行不适用 soak 判据（太短或点太少），
// 报告里就不会出现这一段——短测谈稳定性没有意义。
func BuildSoak(samples []store.Sample, durationMs int64) *SoakReport {
	var pts []Point
	for _, s := range samples {
		if s.Series == store.SeriesClientP95 {
			pts = append(pts, Point{T: s.TsMs, V: s.Value})
		}
	}
	if len(pts) < soakMinPoints {
		return nil
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].T < pts[j].T })

	windowMs := float64(pts[len(pts)-1].T - pts[0].T)
	if windowMs < soakMinWindow*1000 {
		// 用执行时长兜底：采样可能比执行短（收尾时已经不再采样）。
		if float64(durationMs) < soakMinWindow*1000 {
			return nil
		}
		windowMs = float64(durationMs)
	}

	half := len(pts) / 2
	first := median(valuesOf(pts[:half]))
	second := median(valuesOf(pts[half:]))

	drift := 0.0
	if first > 0 {
		drift = (second - first) / first
	}

	out := &SoakReport{
		Enabled:       true,
		Points:        len(pts),
		WindowMin:     math.Round(windowMs/6000) / 10,
		FirstHalfP95:  round2(first),
		SecondHalfP95: round2(second),
		DriftPct:      round2(drift),
		SlopeMsPerMin: round2(slopePerMin(pts)),
		CV:            round2(cv(valuesOf(pts))),
	}
	out.Verdict, out.Summary = soakVerdict(out)
	return out
}

func soakVerdict(s *SoakReport) (string, string) {
	if s.DriftPct >= soakDriftLimit || s.SlopeMsPerMin >= soakSlopeLimit {
		return "degrading", fmt.Sprintf(
			"疑似劣化：后半段 p95 中位数 %.1fms，比前半段 %.1fms 高 %.0f%%，斜率 %+.2f ms/min",
			s.SecondHalfP95, s.FirstHalfP95, s.DriftPct*100, s.SlopeMsPerMin)
	}
	if s.CV >= soakCVLimit {
		return "noisy", fmt.Sprintf(
			"抖动过大：p95 变异系数 %.2f（超过 %.1f），趋势不可信，建议加大预热或缩短采样间隔",
			s.CV, soakCVLimit)
	}
	return "stable", fmt.Sprintf(
		"稳定：%d 个采样点、%.1f 分钟内 p95 漂移 %+.0f%%，斜率 %+.2f ms/min",
		s.Points, s.WindowMin, s.DriftPct*100, s.SlopeMsPerMin)
}

func valuesOf(pts []Point) []float64 {
	out := make([]float64, len(pts))
	for i, p := range pts {
		out[i] = p.V
	}
	return out
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	mid := len(s) / 2
	if len(s)%2 == 1 {
		return s[mid]
	}
	return (s[mid-1] + s[mid]) / 2
}

// slopePerMin 是最小二乘斜率（ms/min）。时间轴换算成分钟，斜率才好读。
func slopePerMin(pts []Point) float64 {
	n := float64(len(pts))
	if n < 2 {
		return 0
	}
	t0 := float64(pts[0].T)
	var sx, sy float64
	for _, p := range pts {
		sx += (float64(p.T) - t0) / 60000
		sy += p.V
	}
	mx, my := sx/n, sy/n
	var num, den float64
	for _, p := range pts {
		dx := (float64(p.T) - t0) / 60000
		num += (dx - mx) * (p.V - my)
		den += (dx - mx) * (dx - mx)
	}
	if den == 0 {
		return 0
	}
	return num / den
}

func cv(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	var sum float64
	for _, x := range v {
		sum += x
	}
	mean := sum / float64(len(v))
	if mean == 0 {
		return 0
	}
	var sq float64
	for _, x := range v {
		sq += (x - mean) * (x - mean)
	}
	return math.Sqrt(sq/float64(len(v))) / mean
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}
