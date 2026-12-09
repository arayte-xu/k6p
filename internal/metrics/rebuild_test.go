package metrics

import (
	"math"
	"testing"
)

func near(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

func TestRebuildFromSamples(t *testing.T) {
	// 每 5 秒一个点，RPS 恒定 100，错误率 1%：10 个点之间共 45 秒，约 4500 个请求。
	var pts []ClientPoint
	for i := 0; i < 10; i++ {
		pts = append(pts, ClientPoint{TsMs: int64(i) * 5000, RPS: 100, P95: 20, ErrorRate: 0.01, VUs: 4})
	}
	agg, ok := Rebuild(pts, []string{"s1", "s2"})
	if !ok {
		t.Fatal("有采样点就应该能重建")
	}
	if !agg.Estimated || agg.EstimateNote == "" {
		t.Fatal("重建结果必须自报估算，否则会被当成真数据")
	}
	if agg.DurationMs != 45000 {
		t.Fatalf("时长应为 45000ms，得到 %.0f", agg.DurationMs)
	}
	if !near(float64(agg.Requests), 4500, 1) {
		t.Fatalf("请求数应约 4500，得到 %d", agg.Requests)
	}
	if !near(agg.RPS, 100, 0.01) {
		t.Fatalf("推算 RPS 应约 100，得到 %.2f", agg.RPS)
	}
	if !near(agg.ErrorRate, 0.01, 1e-9) {
		t.Fatalf("错误率应约 1%%，得到 %.4f", agg.ErrorRate)
	}
	if !near(float64(agg.Failed), 45, 1) {
		t.Fatalf("失败数应约 45，得到 %d", agg.Failed)
	}
	if agg.Overall.P95 != 20 {
		t.Fatalf("p95 应取采样中位数 20，得到 %.1f", agg.Overall.P95)
	}
	if agg.P95Method != "sampled_median" {
		t.Fatalf("p95 算法标记应可追溯，得到 %q", agg.P95Method)
	}
	// 步骤维度只知道名字，不知道分布，必须留空占位而不是编一个数。
	if len(agg.ByStep) != 2 {
		t.Fatalf("应有 2 个占位步骤，得到 %d", len(agg.ByStep))
	}
	if agg.ByStep["s1"].Requests != 0 {
		t.Fatal("按步骤的数字不参与重建，必须是 0 而不是猜的")
	}
}

func TestRebuildCapsGapOnOutage(t *testing.T) {
	// 中间断了 10 分钟（控制面被 kill）。按 15 秒封顶，而不是把 600 秒都按 100 RPS 乘进去。
	pts := []ClientPoint{
		{TsMs: 0, RPS: 100, P95: 20},
		{TsMs: 600_000, RPS: 100, P95: 20},
	}
	agg, ok := Rebuild(pts, nil)
	if !ok {
		t.Fatal("应当能重建")
	}
	if !near(float64(agg.Requests), 1500, 1) {
		t.Fatalf("空档应按 15s 封顶（约 1500 请求），得到 %d", agg.Requests)
	}
}

func TestRebuildSinglePoint(t *testing.T) {
	agg, ok := Rebuild([]ClientPoint{{TsMs: 1000, RPS: 50, P95: 30, ErrorRate: 0, VUs: 2}}, nil)
	if !ok || agg == nil {
		t.Fatal("单点也要给出一个保守估算")
	}
	if !agg.Estimated || agg.DurationMs != maxGapMs {
		t.Fatalf("单点应按一个采样间隔估，得到 duration=%.0f", agg.DurationMs)
	}
	if agg.EstimateNote == "" {
		t.Fatal("单点更不可靠，必须说明")
	}
}

func TestRebuildEmpty(t *testing.T) {
	if _, ok := Rebuild(nil, []string{"s1"}); ok {
		t.Fatal("没有采样就不该重建，让上层退回「没有数据」")
	}
}

func TestConclusionEstimatedIsDoubtful(t *testing.T) {
	// 全过的阈值 + 估算数据：也不能说达标。
	ths := []ThresholdResult{{Metric: "http_req_duration", Stat: "p(95)", Op: "<", Value: 1000, Actual: 20, Passed: true}}
	agg := &Aggregate{Requests: 4500, Estimated: true}
	if got := Conclusion(ths, agg); got != ConclusionDoubtful {
		t.Fatalf("估算数据不能判达标，得到 %q", got)
	}
	// 同样的数字，不是估算就能判。
	agg.Estimated = false
	if got := Conclusion(ths, agg); got != ConclusionPass {
		t.Fatalf("非估算且全过应判达标，得到 %q", got)
	}
}

func TestMedian(t *testing.T) {
	if got := median([]float64{3, 1, 2}); got != 2 {
		t.Fatalf("奇数个取中间，得到 %.1f", got)
	}
	if got := median([]float64{4, 1, 3, 2}); got != 2.5 {
		t.Fatalf("偶数个取平均，得到 %.1f", got)
	}
	if got := median(nil); got != 0 {
		t.Fatalf("空取 0，得到 %.1f", got)
	}
}
