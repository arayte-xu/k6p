package report

import (
	"sort"

	"github.com/arayte-xu/k6p/internal/store"
)

// TimelinePoint 是压力曲线上的一点：同一次采样里的 RPS 与 p95。
type TimelinePoint struct {
	T   int64   `json:"t"`
	RPS float64 `json:"rps"`
	P95 float64 `json:"p95"`
}

// BuildTimeline 把采样表里的客户端序列合并成可直接画图的点。
//
// 同一次采样落多行（rps / p95 / error_rate / vus 各一行），按时间戳合成一个点，
// 前端和离线 HTML 报告共用这一份数据，避免两处各写一遍合并逻辑。
func BuildTimeline(samples []store.Sample) []TimelinePoint {
	idx := map[int64]*TimelinePoint{}
	order := make([]int64, 0, len(samples))
	for _, sm := range samples {
		switch sm.Series {
		case store.SeriesClientRPS, store.SeriesClientP95:
		default:
			continue
		}
		p, ok := idx[sm.TsMs]
		if !ok {
			p = &TimelinePoint{T: sm.TsMs}
			idx[sm.TsMs] = p
			order = append(order, sm.TsMs)
		}
		if sm.Series == store.SeriesClientRPS {
			p.RPS = sm.Value
		} else {
			p.P95 = sm.Value
		}
	}
	sort.Slice(order, func(i, j int) bool { return order[i] < order[j] })

	out := make([]TimelinePoint, 0, len(order))
	for _, ts := range order {
		out = append(out, *idx[ts])
	}
	return out
}
