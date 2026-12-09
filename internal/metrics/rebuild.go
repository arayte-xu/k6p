package metrics

import "sort"

// ClientPoint 是引擎周期性落库的一条客户端采样。
//
// 它原本只用于画实时曲线；当一次执行被中止、控制面被杀、或 k6 的摘要文件没写出来时，
// 它是唯一还活着的证据——所以也用来重建一份「估算」的报告。
type ClientPoint struct {
	TsMs      int64   `json:"tsMs"`
	RPS       float64 `json:"rps"`
	P95       float64 `json:"p95"`
	ErrorRate float64 `json:"errorRate"`
	VUs       int     `json:"vus"`
}

// maxGapMs 是两次采样之间允许计入的最长时间。
//
// 采样间隔通常 5 秒；如果中间停了 10 分钟（比如控制面被 kill），
// 把这段空档按最后一个 RPS 乘进去会凭空造出几万个请求。宁可少算。
const maxGapMs = 15_000

// Rebuild 用客户端采样重建一份聚合。第二个返回值表示有没有足够的数据。
//
// 这里所有的数都是**估算**：RPS 是采样点的瞬时值，用它乘时间得到请求数；
// p95 取采样 p95 的中位数（采样点本身已经是被 k6 聚合过的分位数）。
// 所以它只适合回答「大概打了多少、大概多快」，不适合用来判定达标。
func Rebuild(points []ClientPoint, stepIDs []string) (*Aggregate, bool) {
	if len(points) == 0 {
		return nil, false
	}
	pts := make([]ClientPoint, len(points))
	copy(pts, points)
	sort.Slice(pts, func(i, j int) bool { return pts[i].TsMs < pts[j].TsMs })

	if len(pts) == 1 {
		// 只有一个点，说明执行刚起步就被打断。请求数按一次采样间隔估。
		p := pts[0]
		span := float64(maxGapMs) / 1000
		req := p.RPS * span
		agg := &Aggregate{
			Requests:      int64(req),
			RPS:           p.RPS,
			ErrorRate:     p.ErrorRate,
			Failed:        int64(req * p.ErrorRate),
			DurationMs:    maxGapMs,
			VUsMax:        p.VUs,
			Overall:       Stat{Requests: int64(req), P95: p.P95, Avg: p.P95},
			ByStep:        map[string]*Stat{},
			P95Method:     "sampled_median",
			Partial:       true,
			Estimated:     true,
			EstimateNote:  "只有一条采样点，数字极不可靠",
			MissingShards: nil,
		}
		for _, id := range stepIDs {
			agg.ByStep[id] = &Stat{}
		}
		return agg, true
	}

	var (
		reqs   float64
		failed float64
		vusMax int
		p95s   []float64
	)
	for i := 0; i < len(pts); i++ {
		p := pts[i]
		if p.VUs > vusMax {
			vusMax = p.VUs
		}
		if p.P95 > 0 {
			p95s = append(p95s, p.P95)
		}
		if i == len(pts)-1 {
			break
		}
		gap := pts[i+1].TsMs - p.TsMs
		if gap <= 0 {
			continue
		}
		if gap > maxGapMs {
			gap = maxGapMs
		}
		sec := float64(gap) / 1000
		n := p.RPS * sec
		reqs += n
		failed += n * p.ErrorRate
	}

	durationMs := float64(pts[len(pts)-1].TsMs - pts[0].TsMs)
	if durationMs <= 0 {
		durationMs = maxGapMs
	}
	rps := 0.0
	if durationMs > 0 {
		rps = reqs / (durationMs / 1000)
	}
	errRate := 0.0
	if reqs > 0 {
		errRate = failed / reqs
	}
	p95 := median(p95s)

	agg := &Aggregate{
		Shards:       0,
		ShardsOK:     0,
		DurationMs:   durationMs,
		Requests:     int64(reqs),
		RPS:          rps,
		Failed:       int64(failed),
		ErrorRate:    errRate,
		VUsMax:       vusMax,
		Overall:      Stat{Requests: int64(reqs), Failed: int64(failed), P95: p95, Avg: p95, Max: maxFloat(p95s)},
		ByStep:       map[string]*Stat{},
		P95Method:    "sampled_median",
		Partial:      true,
		Estimated:    true,
		EstimateNote: "没有原始摘要，数字由实时采样推算（请求数与分位均为估算）",
	}
	for _, id := range stepIDs {
		agg.ByStep[id] = &Stat{}
	}
	return agg, true
}

func median(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	sort.Float64s(xs)
	mid := len(xs) / 2
	if len(xs)%2 == 0 {
		return (xs[mid-1] + xs[mid]) / 2
	}
	return xs[mid]
}

func maxFloat(xs []float64) float64 {
	m := 0.0
	for _, v := range xs {
		if v > m {
			m = v
		}
	}
	return m
}
