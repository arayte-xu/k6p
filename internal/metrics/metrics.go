// Package metrics 负责跨分片的指标合并与 threshold 全局复算。
//
// 这一层是「平台结论可不可信」的分水岭，三条铁律（设计文档 §5.3）：
//  1. 比率不能取平均，必须 sum(fails)/sum(total)
//  2. 分位数不能取平均，用各分片的 CDF 断点插值合并
//  3. threshold 以平台全局复算为准，k6 进程内的结果只作分片级预警
package metrics

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/arayte-xu/k6p/pkg/model"
)

// Summary 是 k6 --summary-export 的结构。
type Summary struct {
	Metrics map[string]Metric `json:"metrics"`
	State   struct {
		TestRunDurationMs float64 `json:"testRunDurationMs"`
	} `json:"state"`
}

// Metric 是 k6 summary 里的单个指标。
type Metric struct {
	Type     string             `json:"type"`
	Contains string             `json:"contains"`
	Values   map[string]float64 `json:"values"`
}

// ParseSummary 解析 summary JSON。
func ParseSummary(raw []byte) (*Summary, error) {
	var s Summary
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("metrics: parse summary: %w", err)
	}
	if s.Metrics == nil {
		return nil, fmt.Errorf("metrics: summary has no metrics section")
	}
	return &s, nil
}

// Stat 是单个接口（tag name）维度的合并结果。
type Stat struct {
	Requests int64   `json:"requests"`
	Failed   int64   `json:"failed"`
	P50      float64 `json:"p50"`
	P90      float64 `json:"p90"`
	P95      float64 `json:"p95"`
	P99      float64 `json:"p99"`
	Avg      float64 `json:"avg"`
	Min      float64 `json:"min"`
	Max      float64 `json:"max"`
}

// ErrorRate 返回该接口的错误率。
func (s Stat) ErrorRate() float64 {
	if s.Requests == 0 {
		return 0
	}
	return float64(s.Failed) / float64(s.Requests)
}

// Aggregate 是多分片合并后的总账。
type Aggregate struct {
	Shards            int              `json:"shards"`
	ShardsOK          int              `json:"shardsOk"`
	DurationMs        float64          `json:"durationMs"`
	Requests          int64            `json:"requests"`
	RPS               float64          `json:"rps"`
	Failed            int64            `json:"failed"`
	ErrorRate         float64          `json:"errorRate"`
	ChecksPassed      int64            `json:"checksPassed"`
	ChecksFailed      int64            `json:"checksFailed"`
	CheckRate         float64          `json:"checkRate"`
	Iterations        int64            `json:"iterations"`
	DroppedIterations int64            `json:"droppedIterations"`
	VUsMax            int              `json:"vusMax"`
	Overall           Stat             `json:"overall"`
	ByStep            map[string]*Stat `json:"byStep"`
	P95Method         string           `json:"p95Method"`
	Partial           bool             `json:"partial"`
	// Estimated 表示这份聚合是从实时采样推算的，而不是 k6 的原始摘要。
	// 它的用途是「别让被中止的执行显示成全 0」，不能用来判定达标。
	Estimated     bool     `json:"estimated,omitempty"`
	EstimateNote  string   `json:"estimateNote,omitempty"`
	MissingShards []string `json:"missingShards,omitempty"`
}

// shardSample 是一个分片的可合并样本。
type shardSample struct {
	DurationMs float64
	Overall    *Stat
	ByStep     map[string]*Stat
	Requests   int64
	Failed     int64
	ChecksOK   int64
	ChecksBad  int64
	Iterations int64
	Dropped    int64
	VUsMax     int
}

// Merge 合并多个分片的 summary。空的或解析失败的 summary 会被跳过并计入缺失。
//
// 分位数用分段 CDF 插值合并：每个分片给出 (0,min)(0.5,med)(0.9,p90)(0.95,p95)(0.99,p99)(1,max)
// 六个断点，按请求数加权后二分求全局分位。这是近似解，报告里会标注 p95Method。
func Merge(summaries []*Summary, missing []string, stepIDs []string) *Aggregate {
	agg := &Aggregate{
		ByStep:        map[string]*Stat{},
		P95Method:     "cdf_interpolation",
		MissingShards: missing,
		Partial:       len(missing) > 0,
	}

	samples := make([]*shardSample, 0, len(summaries))
	var maxDuration float64
	for _, s := range summaries {
		if s == nil {
			continue
		}
		smp := extract(s, stepIDs)
		if smp == nil {
			continue
		}
		samples = append(samples, smp)
		if smp.DurationMs > maxDuration {
			maxDuration = smp.DurationMs
		}
	}

	agg.Shards = len(summaries) + len(missing)
	agg.ShardsOK = len(samples)
	agg.DurationMs = maxDuration
	if maxDuration > 0 {
		agg.RPS = float64(sumInt(samples, func(s *shardSample) int64 { return s.Requests })) / (maxDuration / 1000)
	}

	if len(samples) == 0 {
		return agg
	}

	agg.Requests = sumInt(samples, func(s *shardSample) int64 { return s.Requests })
	agg.Failed = sumInt(samples, func(s *shardSample) int64 { return s.Failed })
	agg.ChecksPassed = sumInt(samples, func(s *shardSample) int64 { return s.ChecksOK })
	agg.ChecksFailed = sumInt(samples, func(s *shardSample) int64 { return s.ChecksBad })
	agg.Iterations = sumInt(samples, func(s *shardSample) int64 { return s.Iterations })
	agg.DroppedIterations = sumInt(samples, func(s *shardSample) int64 { return s.Dropped })
	for _, s := range samples {
		if s.VUsMax > agg.VUsMax {
			agg.VUsMax = s.VUsMax
		}
	}
	if agg.Requests > 0 {
		agg.ErrorRate = float64(agg.Failed) / float64(agg.Requests)
	}
	if total := agg.ChecksPassed + agg.ChecksFailed; total > 0 {
		agg.CheckRate = float64(agg.ChecksPassed) / float64(total)
	}

	// 总体分位：按请求数加权合并 CDF。
	agg.Overall = mergeStats(collect(samples, func(s *shardSample) *Stat { return s.Overall }))

	// 按接口维度合并。
	names := map[string]struct{}{}
	for _, s := range samples {
		for name := range s.ByStep {
			names[name] = struct{}{}
		}
	}
	for name := range names {
		var stats []*Stat
		for _, s := range samples {
			if st, ok := s.ByStep[name]; ok && st != nil {
				stats = append(stats, st)
			}
		}
		if len(stats) == 0 {
			continue
		}
		merged := mergeStats(stats)
		agg.ByStep[name] = &merged
	}
	return agg
}

func sumInt(samples []*shardSample, f func(*shardSample) int64) int64 {
	var out int64
	for _, s := range samples {
		out += f(s)
	}
	return out
}

func collect(samples []*shardSample, f func(*shardSample) *Stat) []*Stat {
	out := make([]*Stat, 0, len(samples))
	for _, s := range samples {
		if st := f(s); st != nil && st.Requests > 0 {
			out = append(out, st)
		}
	}
	return out
}

func extract(s *Summary, stepIDs []string) *shardSample {
	dur := s.State.TestRunDurationMs
	reqs, ok := s.Metrics["http_reqs"]
	if !ok {
		return nil
	}
	smp := &shardSample{
		DurationMs: dur,
		Requests:   int64(reqs.Values["count"]),
		ByStep:     map[string]*Stat{},
	}
	if reqs.Values["rate"] > 0 && dur == 0 {
		smp.DurationMs = float64(smp.Requests) / reqs.Values["rate"] * 1000
	}

	if m, ok := s.Metrics["http_req_failed"]; ok {
		// k6 的 Rate 指标里 passes 是「条件为真」的次数。对 http_req_failed 而言，
		// 条件为真就等于这次请求失败，所以失败数要取 passes 而不是 fails。
		// （fails 是成功请求数，两者都为零时才退回 rate 反推。）
		passes, hasPasses := m.Values["passes"]
		fails := m.Values["fails"]
		switch {
		case hasPasses && passes+fails > 0:
			smp.Failed = int64(passes)
		case m.Values["rate"] > 0:
			smp.Failed = int64(math.Round(m.Values["rate"] * float64(smp.Requests)))
		}
	}
	if m, ok := s.Metrics["checks"]; ok {
		smp.ChecksOK = int64(m.Values["passes"])
		smp.ChecksBad = int64(m.Values["fails"])
	}
	if m, ok := s.Metrics["iterations"]; ok {
		smp.Iterations = int64(m.Values["count"])
	}
	if m, ok := s.Metrics["dropped_iterations"]; ok {
		smp.Dropped = int64(m.Values["count"])
	}
	if m, ok := s.Metrics["vus_max"]; ok {
		smp.VUsMax = int(m.Values["value"])
		if smp.VUsMax == 0 {
			smp.VUsMax = int(m.Values["max"])
		}
	}

	if d, ok := s.Metrics["http_req_duration"]; ok {
		smp.Overall = statFromValues(smp.Requests, smp.Failed, d.Values)
	}
	// 首选编译器埋的自定义指标：summary 不导出 name tag 维度，
	// 接口级分位只能靠 step_<id>_duration 这一组指标。
	for _, id := range stepIDs {
		suffix := model.MetricSuffix(id)
		m, ok := s.Metrics["step_"+suffix+"_duration"]
		if !ok {
			continue
		}
		var count, failed int64
		if rm, ok := s.Metrics["step_"+suffix+"_reqs"]; ok {
			count = int64(rm.Values["count"])
		}
		if fm, ok := s.Metrics["step_"+suffix+"_failed"]; ok {
			failed = int64(fm.Values["count"])
		}
		if count == 0 {
			count = smp.Requests
		}
		smp.ByStep[id] = statFromValues(count, failed, m.Values)
	}

	// 兜底：部分 k6 构建会把 tag 维度写进 summary，形如 http_req_duration{name:login}
	for key, m := range s.Metrics {
		if !strings.HasPrefix(key, "http_req_duration{") || !strings.HasSuffix(key, "}") {
			continue
		}
		inner := key[len("http_req_duration{") : len(key)-1]
		if !strings.HasPrefix(inner, "name:") {
			continue
		}
		name := inner[len("name:"):]
		if _, exists := smp.ByStep[name]; exists {
			continue
		}
		var failed int64
		if fm, ok := s.Metrics["http_req_failed{name:"+name+"}"]; ok {
			// 同 http_req_failed 全局口径：passes 才是失败数。
			if _, has := fm.Values["passes"]; has {
				failed = int64(fm.Values["passes"])
			} else {
				failed = int64(fm.Values["fails"])
			}
		}
		var count int64
		if rm, ok := s.Metrics["http_reqs{name:"+name+"}"]; ok {
			count = int64(rm.Values["count"])
		}
		if count == 0 {
			count = smp.Requests
		}
		smp.ByStep[name] = statFromValues(count, failed, m.Values)
	}
	return smp
}

func statFromValues(count, failed int64, v map[string]float64) *Stat {
	return &Stat{
		Requests: count,
		Failed:   failed,
		P50:      v["med"],
		P90:      v["p(90)"],
		P95:      v["p(95)"],
		P99:      v["p(99)"],
		Avg:      v["avg"],
		Min:      v["min"],
		Max:      v["max"],
	}
}

// mergeStats 按请求数加权合并多个分片的统计量，分位数走 CDF 插值。
func mergeStats(stats []*Stat) Stat {
	var out Stat
	if len(stats) == 0 {
		return out
	}
	var total int64
	for _, s := range stats {
		total += s.Requests
		out.Failed += s.Failed
		out.Min = minNonZero(out.Min, s.Min)
		if s.Max > out.Max {
			out.Max = s.Max
		}
	}
	out.Requests = total
	if total == 0 {
		return out
	}

	// avg 可以精确加权。
	var weighted float64
	for _, s := range stats {
		weighted += s.Avg * float64(s.Requests)
	}
	out.Avg = weighted / float64(total)

	out.P50 = mergeQuantile(stats, total, 0.50)
	out.P90 = mergeQuantile(stats, total, 0.90)
	out.P95 = mergeQuantile(stats, total, 0.95)
	out.P99 = mergeQuantile(stats, total, 0.99)
	return out
}

func minNonZero(a, b float64) float64 {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	return math.Min(a, b)
}

// mergeQuantile 求加权合并后的分位值：解 Σ w_i·F_i(v) = q。
func mergeQuantile(stats []*Stat, total int64, q float64) float64 {
	// 全局上下界
	lo, hi := math.Inf(1), math.Inf(-1)
	type curve struct {
		w      float64
		points []quantilePoint
	}
	curves := make([]curve, 0, len(stats))
	for _, s := range stats {
		pts := normalizePoints(s)
		if len(pts) == 0 {
			continue
		}
		curves = append(curves, curve{w: float64(s.Requests) / float64(total), points: pts})
		lo = math.Min(lo, pts[0].v)
		hi = math.Max(hi, pts[len(pts)-1].v)
	}
	if len(curves) == 0 || math.IsInf(lo, 0) || math.IsInf(hi, 0) {
		return 0
	}
	if hi-lo < 1e-9 {
		return lo
	}

	for i := 0; i < 64; i++ {
		mid := (lo + hi) / 2
		var cdf float64
		for _, c := range curves {
			cdf += c.w * interp(c.points, mid)
		}
		if cdf < q {
			lo = mid
		} else {
			hi = mid
		}
	}
	return (lo + hi) / 2
}

type quantilePoint struct {
	q float64
	v float64
}

func normalizePoints(s *Stat) []quantilePoint {
	raw := []quantilePoint{
		{0, s.Min}, {0.5, s.P50}, {0.9, s.P90}, {0.95, s.P95}, {0.99, s.P99}, {1, s.Max},
	}
	out := make([]quantilePoint, 0, len(raw))
	for _, p := range raw {
		if p.v <= 0 && p.q > 0 && p.q < 1 {
			continue // 缺失分位点
		}
		if len(out) > 0 {
			if p.v < out[len(out)-1].v {
				p.v = out[len(out)-1].v // 修正非单调
			}
			if p.q <= out[len(out)-1].q {
				continue
			}
		}
		out = append(out, p)
	}
	if len(out) < 2 {
		return nil
	}
	return out
}

// interp 返回分片在 v 处的近似分位（0~1）。
func interp(pts []quantilePoint, v float64) float64 {
	if v <= pts[0].v {
		return 0
	}
	last := pts[len(pts)-1]
	if v >= last.v {
		return 1
	}
	for i := 1; i < len(pts); i++ {
		if v <= pts[i].v {
			a, b := pts[i-1], pts[i]
			if b.v-a.v < 1e-12 {
				return b.q
			}
			ratio := (v - a.v) / (b.v - a.v)
			return a.q + ratio*(b.q-a.q)
		}
	}
	return 1
}

// ---------------------------------------------------------------- thresholds

// ThresholdResult 是单个 threshold 的复算结果。
type ThresholdResult struct {
	Metric   string  `json:"metric"`
	Selector string  `json:"selector,omitempty"`
	Stat     string  `json:"stat"`
	Op       string  `json:"op"`
	Value    float64 `json:"value"`
	Actual   float64 `json:"actual"`
	Passed   bool    `json:"passed"`
	Note     string  `json:"note,omitempty"`
}

// EvaluateThresholds 用全局聚合值复算 threshold，替代各分片进程内的独立判定。
func EvaluateThresholds(list []model.Threshold, agg *Aggregate) []ThresholdResult {
	out := make([]ThresholdResult, 0, len(list))
	for _, t := range list {
		stat, note := pickStat(t.Selector, agg)
		if stat == nil {
			out = append(out, ThresholdResult{
				Metric: t.Metric, Selector: t.Selector, Stat: t.Stat, Op: t.Op, Value: t.Value,
				Passed: false, Note: "no data for selector",
			})
			continue
		}
		actual, ok := statValue(t.Metric, t.Stat, stat)
		if !ok {
			out = append(out, ThresholdResult{
				Metric: t.Metric, Selector: t.Selector, Stat: t.Stat, Op: t.Op, Value: t.Value,
				Passed: false, Note: "unsupported metric/stat",
			})
			continue
		}
		// 一个请求都没有时，实际值必然是 0：「0 < 1000」会算成通过，
		// 于是整次压根没跑起来的压测在报告里显示「阈值全过」——比报错更误导人。
		// 没有样本就等于没验过，标成未通过并注明无数据。
		if stat.Requests == 0 {
			out = append(out, ThresholdResult{
				Metric: t.Metric, Selector: t.Selector, Stat: t.Stat, Op: t.Op, Value: t.Value,
				Passed: false, Note: "no data",
			})
			continue
		}
		out = append(out, ThresholdResult{
			Metric: t.Metric, Selector: t.Selector, Stat: t.Stat, Op: t.Op, Value: t.Value,
			Actual: actual, Passed: compare(actual, t.Op, t.Value), Note: note,
		})
	}
	return out
}

func pickStat(selector string, agg *Aggregate) (*Stat, string) {
	if selector == "" {
		return &agg.Overall, ""
	}
	if strings.HasPrefix(selector, "name:") {
		name := strings.TrimPrefix(selector, "name:")
		if st, ok := agg.ByStep[name]; ok {
			return st, ""
		}
		return nil, ""
	}
	return &agg.Overall, "unsupported selector, fell back to overall"
}

func statValue(metric, stat string, s *Stat) (float64, bool) {
	switch metric {
	case "http_req_duration":
		switch stat {
		case "p50":
			return s.P50, true
		case "p90":
			return s.P90, true
		case "p95":
			return s.P95, true
		case "p99":
			return s.P99, true
		case "avg":
			return s.Avg, true
		case "max":
			return s.Max, true
		}
	case "http_req_failed", "errors":
		if stat == "rate" {
			return s.ErrorRate(), true
		}
	case "http_reqs":
		if stat == "rate" || stat == "count" {
			return float64(s.Requests), true
		}
	}
	return 0, false
}

func compare(actual float64, op string, want float64) bool {
	const eps = 1e-9
	switch op {
	case "<":
		return actual < want
	case "<=":
		return actual <= want+eps
	case ">":
		return actual > want
	case ">=":
		return actual >= want-eps
	case "!=":
		return math.Abs(actual-want) > eps
	}
	return false
}

// 结论取值。与 store 包保持一致（store 不依赖本包，故各自定义）。
const (
	ConclusionPass     = "pass"
	ConclusionFail     = "fail"
	ConclusionDoubtful = "doubtful"
)

// Conclusion 依据 threshold 结果与数据完整度给出结论。
//
// 数据缺失（分片丢摘要、压测机自身瓶颈）时不轻易判 pass，
// 而是降级为 doubtful —— 这就是「结论可信度优先」的落点。
func Conclusion(results []ThresholdResult, agg *Aggregate) string {
	if agg == nil || agg.Requests == 0 {
		return ConclusionDoubtful
	}
	// 估算出来的数字不许用来判定达标：它连「一共打了多少请求」都是乘出来的。
	if agg.Estimated {
		return ConclusionDoubtful
	}
	failed := 0
	for _, r := range results {
		if !r.Passed {
			failed++
		}
	}
	if failed > 0 {
		if agg.Partial {
			return ConclusionDoubtful
		}
		return ConclusionFail
	}
	if agg.Partial || agg.DroppedIterations > 0 {
		return ConclusionDoubtful
	}
	return ConclusionPass
}

// SortedSteps 返回按请求数倒序的接口名，便于报告稳定输出。
func SortedSteps(byStep map[string]*Stat) []string {
	names := make([]string, 0, len(byStep))
	for k := range byStep {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool {
		return byStep[names[i]].Requests > byStep[names[j]].Requests
	})
	return names
}
