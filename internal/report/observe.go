package report

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/arayte-xu/k6p/internal/store"
	"github.com/arayte-xu/k6p/pkg/model"
)

// Point 是时间线上的一个点。
type Point struct {
	T int64   `json:"t"` // 毫秒时间戳
	V float64 `json:"v"`
}

// ObserveSeries 是一条服务端指标曲线。
type ObserveSeries struct {
	Name   string  `json:"name"`
	Unit   string  `json:"unit,omitempty"`
	Query  string  `json:"query,omitempty"`
	Points []Point `json:"points"`
}

// Correlation 是一条服务端指标与客户端延迟的相关性。
type Correlation struct {
	Series  string  `json:"series"`
	R       float64 `json:"r"`
	Samples int     `json:"samples"`
	// Strength 是给人看的强弱分档：强 / 中 / 弱。
	Strength string `json:"strength"`
	Verdict  string `json:"verdict"`
}

// ObserveReport 是「两端闭合」的那一半：服务端在压测期间发生了什么。
type ObserveReport struct {
	// Enabled 表示这次执行是否采到了服务端数据。
	Enabled bool `json:"enabled"`
	// Prometheus 是数据来源，报告里要交代清楚，否则结论无法追溯。
	Prometheus  string          `json:"prometheus,omitempty"`
	IntervalSec int             `json:"intervalSec,omitempty"`
	ClientP95   []Point         `json:"clientP95,omitempty"`
	Series      []ObserveSeries `json:"series,omitempty"`
	// Correlations 按 |r| 降序，最多保留 5 条，避免一屏全是数字。
	Correlations []Correlation `json:"correlations,omitempty"`
	Summary      string        `json:"summary,omitempty"`
}

// 判定强相关的门槛。低于 0.5 的相关性在压测噪声里基本不可用，不出结论。
const (
	strongCorrelation   = 0.8
	moderateCorrelation = 0.5
	minCorrelationPairs = 5
)

// BuildObserve 把采样点整理成报告里的观测段，并算出与客户端 p95 的相关性。
//
// samples 为空或只有客户端序列时返回 nil，报告里就不会出现这一段——
// 没采到就说没采到，不留一个空壳让人误以为服务端一切正常。
func BuildObserve(samples []store.Sample, cfg *model.Observe) *ObserveReport {
	if len(samples) == 0 {
		return nil
	}

	byName := map[string]*ObserveSeries{}
	unitOf := map[string]string{}
	var clientP95 []Point

	for _, s := range samples {
		if s.Series == store.SeriesClientP95 {
			clientP95 = append(clientP95, Point{T: s.TsMs, V: s.Value})
			continue
		}
		// 其余 client.* 序列不进观测段，它们在报告主体里已经有了。
		if strings.HasPrefix(s.Series, "client.") {
			continue
		}
		ser, ok := byName[s.Series]
		if !ok {
			ser = &ObserveSeries{Name: s.Series, Unit: s.Unit}
			byName[s.Series] = ser
			unitOf[s.Series] = s.Unit
		}
		ser.Points = append(ser.Points, Point{T: s.TsMs, V: s.Value})
	}

	if len(byName) == 0 {
		return nil
	}

	out := &ObserveReport{Enabled: true}
	if cfg != nil {
		out.Prometheus = cfg.Prometheus
		out.IntervalSec = cfg.IntervalSec
		for _, q := range cfg.Queries {
			if ser, ok := byName[q.Name]; ok {
				ser.Query = q.Expr
				if ser.Unit == "" {
					ser.Unit = q.Unit
				}
			}
		}
	}

	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		ser := byName[name]
		sort.Slice(ser.Points, func(i, j int) bool { return ser.Points[i].T < ser.Points[j].T })
		out.Series = append(out.Series, *ser)
	}

	sort.Slice(clientP95, func(i, j int) bool { return clientP95[i].T < clientP95[j].T })
	out.ClientP95 = clientP95

	if len(clientP95) >= minCorrelationPairs {
		tol := int64(5000)
		if cfg != nil && cfg.IntervalSec > 0 {
			tol = int64(cfg.IntervalSec) * 1000
		}
		for _, ser := range out.Series {
			xs, ys := pair(clientP95, ser.Points, tol)
			r, ok := pearson(xs, ys)
			if !ok {
				continue
			}
			out.Correlations = append(out.Correlations, Correlation{
				Series:   ser.Name,
				R:        r,
				Samples:  len(xs),
				Strength: strength(r),
				Verdict:  verdict(ser.Name, r),
			})
		}
		sort.SliceStable(out.Correlations, func(i, j int) bool {
			return math.Abs(out.Correlations[i].R) > math.Abs(out.Correlations[j].R)
		})
		if len(out.Correlations) > 5 {
			out.Correlations = out.Correlations[:5]
		}
	}
	out.Summary = observeSummary(out)
	return out
}

func strength(r float64) string {
	a := math.Abs(r)
	switch {
	case a >= strongCorrelation:
		return "强"
	case a >= moderateCorrelation:
		return "中"
	default:
		return "弱"
	}
}

func verdict(name string, r float64) string {
	a := math.Abs(r)
	if a < moderateCorrelation {
		return fmt.Sprintf("%s 与客户端延迟基本无关（r=%.2f）", name, r)
	}
	dir := "同向"
	if r < 0 {
		dir = "反向"
	}
	if a >= strongCorrelation {
		return fmt.Sprintf("%s 与客户端延迟强%s变化（r=%.2f），是本次压测最可疑的瓶颈", name, dir, r)
	}
	return fmt.Sprintf("%s 与客户端延迟中等%s变化（r=%.2f），可作为次要线索", name, dir, r)
}

func observeSummary(o *ObserveReport) string {
	if !o.Enabled {
		return ""
	}
	if len(o.Correlations) == 0 {
		return fmt.Sprintf("采到 %d 条服务端指标，但采样点不足或方差为 0，暂不做相关性判断", len(o.Series))
	}
	top := o.Correlations[0]
	if math.Abs(top.R) < moderateCorrelation {
		return fmt.Sprintf("采到 %d 条服务端指标，与客户端延迟均无显著相关（最高 |r|=%.2f），瓶颈可能不在被测服务内部", len(o.Series), math.Abs(top.R))
	}
	return top.Verdict
}

// pair 把两条时间线按最近邻对齐。只有时间差在 tol 毫秒内的点才配对，
// 否则短执行的最后几个点会被拉长成虚假的相关性。
func pair(client, server []Point, tol int64) ([]float64, []float64) {
	if len(client) == 0 || len(server) == 0 {
		return nil, nil
	}
	xs := make([]float64, 0, len(server))
	ys := make([]float64, 0, len(server))
	for _, sp := range server {
		idx := nearest(client, sp.T)
		if idx < 0 {
			continue
		}
		if d := abs64(client[idx].T - sp.T); d > tol {
			continue
		}
		xs = append(xs, client[idx].V)
		ys = append(ys, sp.V)
	}
	return xs, ys
}

// nearest 二分找时间戳最接近的点。
func nearest(pts []Point, ts int64) int {
	if len(pts) == 0 {
		return -1
	}
	lo, hi := 0, len(pts)-1
	for lo < hi {
		mid := (lo + hi) / 2
		if pts[mid].T < ts {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	// lo 是第一个 >= ts 的位置，比较它与前一个。
	if lo > 0 && abs64(pts[lo-1].T-ts) <= abs64(pts[lo].T-ts) {
		return lo - 1
	}
	return lo
}

// pearson 计算皮尔逊相关系数。样本太少或某条序列方差为 0 时返回 false，
// 因为此时任何系数都是噪声。
func pearson(x, y []float64) (float64, bool) {
	n := len(x)
	if n < minCorrelationPairs || n != len(y) {
		return 0, false
	}
	var sx, sy float64
	for i := 0; i < n; i++ {
		sx += x[i]
		sy += y[i]
	}
	mx, my := sx/float64(n), sy/float64(n)

	var num, dx2, dy2 float64
	for i := 0; i < n; i++ {
		dx, dy := x[i]-mx, y[i]-my
		num += dx * dy
		dx2 += dx * dx
		dy2 += dy * dy
	}
	if dx2 == 0 || dy2 == 0 {
		return 0, false
	}
	return num / math.Sqrt(dx2*dy2), true
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
