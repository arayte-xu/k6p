package report

import (
	"fmt"
	"math"
	"sort"

	"github.com/arayte-xu/k6p/internal/store"
)

// ChangePoint 是 p95 时间线上的一个显著拐点。
//
// soak 只回答「跑完比开始慢了吗」，但它说不清「什么时候开始慢的」。
// 拐点把一次长稳执行切成两段：拐点之前是基线，之后是新的稳态。
type ChangePoint struct {
	// Index 是拐点在采样序列里的下标（拐点后的第一个点）。
	Index int `json:"index"`
	// AtSec 是拐点距首个采样点的秒数。
	AtSec float64 `json:"atSec"`
	// BeforeP95 / AfterP95 是拐点前后两段的均值。
	BeforeP95 float64 `json:"beforeP95"`
	AfterP95  float64 `json:"afterP95"`
	// ShiftPct 是后段相对前段的变化比例，0.63 表示慢了 63%。
	ShiftPct float64 `json:"shiftPct"`
	// TStat 是两段均值差的标准化统计量，越大越不像噪声。
	TStat   float64 `json:"tStat"`
	Summary string  `json:"summary"`
}

// 拐点判据。两个条件同时满足才算显著：变化够大，且不像噪声。
const (
	// cpMinPoints：少于 30 个点不做拐点分析，切两段后每段太少。
	cpMinPoints = 30
	// cpMinSeg：每段至少 10 个点。
	cpMinSeg = 10
	// cpMinShift：均值变化至少 15%，小步漂移交给 soak 的斜率去描述。
	cpMinShift = 0.15
	// cpMinT：两段均值差的 t 统计量下限。300 点量级下 3.0 已经很难是巧合。
	cpMinT = 3.0
	// cpStepFit：两段均值模型的残差必须小于直线模型的一半，否则认定是渐变。
	cpStepFit = 0.5
)

// BuildChangePoint 在客户端 p95 时间线上找最显著的一个拐点。
//
// 用单变点二分（binary segmentation）：枚举切点，取「两段均值差 / 标准误」最大的那个。
// 不做多拐点递归——长稳执行里第二个拐点通常已经是噪声，报出来只会让人去追不存在的坡。
// 没有显著拐点时返回 nil，报告里不出现这一段。
func BuildChangePoint(samples []store.Sample) *ChangePoint {
	pts := make([]Point, 0, len(samples))
	for _, s := range samples {
		if s.Series == store.SeriesClientP95 {
			pts = append(pts, Point{T: s.TsMs, V: s.Value})
		}
	}
	if len(pts) < cpMinPoints {
		return nil
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].T < pts[j].T })

	n := len(pts)
	best := 0
	bestT := 0.0
	var bestBefore, bestAfter, bestV1, bestV2 float64

	// 预计算前缀和，避免 O(n²) 里再套一层求和。
	prefix := make([]float64, n+1)
	for i, p := range pts {
		prefix[i+1] = prefix[i] + p.V
	}
	mean := func(a, b int) float64 { // [a, b)
		return (prefix[b] - prefix[a]) / float64(b-a)
	}

	for k := cpMinSeg; k <= n-cpMinSeg; k++ {
		m1, m2 := mean(0, k), mean(k, n)
		v1 := pointVariance(pts[:k], m1)
		v2 := pointVariance(pts[k:], m2)
		// 标准误：sqrt(v1/n1 + v2/n2)，等价于 Welch 的分母。
		se := math.Sqrt(v1/float64(k) + v2/float64(n-k))
		if se == 0 {
			continue
		}
		t := math.Abs(m2-m1) / se
		if t > bestT {
			bestT, best, bestBefore, bestAfter = t, k, m1, m2
			bestV1, bestV2 = v1, v2
		}
	}
	if best == 0 {
		return nil
	}

	shift := 0.0
	if bestBefore > 0 {
		shift = (bestAfter - bestBefore) / bestBefore
	}
	if bestT < cpMinT || math.Abs(shift) < cpMinShift {
		return nil
	}

	// 单调漂移不是拐点。纯线性爬升在二分法下也会切出一个「最优点」，但那里并没有
	// 突变，只有一条斜坡——报出来会让人去追一个不存在的时刻。
	//
	// 判据用模型比较而不是看回归斜率：阶跃数据的线性回归同样有斜率（回归把阶跃摊成斜坡），
	// 所以比「两段均值模型」和「一条直线」的残差平方和才分得开。
	// 阶跃：SSE_step ≈ 噪声，SSE_line 很大；线性：反过来。
	var sseStep float64
	sseStep += bestV1 * float64(best-1)
	sseStep += bestV2 * float64(n-best-1)
	if sseLine := linearSSE(pts); sseLine > 0 && sseStep > cpStepFit*sseLine {
		return nil
	}

	atSec := float64(pts[best].T-pts[0].T) / 1000
	out := &ChangePoint{
		Index:     best,
		AtSec:     round2(atSec),
		BeforeP95: round2(bestBefore),
		AfterP95:  round2(bestAfter),
		ShiftPct:  round2(shift),
		TStat:     round2(bestT),
	}
	if shift > 0 {
		out.Summary = fmt.Sprintf("执行到 %s出现拐点：p95 从 %.1fms 抬到 %.1fms（+%.0f%%）",
			clock(atSec), bestBefore, bestAfter, shift*100)
	} else {
		out.Summary = fmt.Sprintf("执行到 %s p95 从 %.1fms 回落到 %.1fms（%.0f%%）",
			clock(atSec), bestBefore, bestAfter, shift*100)
	}
	return out
}

// pointVariance 是 p95 段的样本方差。soak.go 里的 variance 走 []float64，签名不同。
func pointVariance(pts []Point, mean float64) float64 {
	if len(pts) < 2 {
		return 0
	}
	var sq float64
	for _, p := range pts {
		sq += (p.V - mean) * (p.V - mean)
	}
	return sq / float64(len(pts)-1)
}

// linearSSE 是一条直线拟合整段时的残差平方和。x 用采样序号，等间隔下与时间等价。
func linearSSE(pts []Point) float64 {
	n := float64(len(pts))
	if n < 3 {
		return 0
	}
	var sx, sy float64
	for i, p := range pts {
		sx += float64(i)
		sy += p.V
	}
	mx, my := sx/n, sy/n

	var sxy, sxx, syy float64
	for i, p := range pts {
		dx, dy := float64(i)-mx, p.V-my
		sxy += dx * dy
		sxx += dx * dx
		syy += dy * dy
	}
	if sxx == 0 {
		return syy
	}
	// SSE = SST - (Sxy²/Sxx)，即扣掉被直线解释掉的那部分。
	sse := syy - sxy*sxy/sxx
	if sse < 0 {
		return 0
	}
	return sse
}

// clock 把秒数写成「4.2 分钟」或「48 秒」，人读起来比 252s 直观。
func clock(sec float64) string {
	if sec >= 120 {
		return fmt.Sprintf("%.1f 分钟", sec/60)
	}
	return fmt.Sprintf("%.0f 秒", sec)
}
