package metrics

import (
	"math"
	"testing"

	"github.com/arayte-xu/k6p/pkg/model"
)

func mkSummary(reqs, failed int64, p50, p90, p95, p99, minV, maxV float64) *Summary {
	s := &Summary{Metrics: map[string]Metric{}}
	s.State.TestRunDurationMs = 60000
	s.Metrics["http_reqs"] = Metric{Type: "counter", Values: map[string]float64{
		"count": float64(reqs), "rate": float64(reqs) / 60,
	}}
	// 注意方向：k6 的 Rate 指标里 passes 是「条件为真」的次数，对 http_req_failed
	// 来说条件为真即失败，所以 passes=失败数、fails=成功数。真实 k6 就是这么导出的。
	s.Metrics["http_req_failed"] = Metric{Type: "rate", Values: map[string]float64{
		"rate": float64(failed) / math.Max(1, float64(reqs)), "passes": float64(failed), "fails": float64(reqs - failed),
	}}
	s.Metrics["http_req_duration"] = Metric{Type: "trend", Values: map[string]float64{
		"avg": (p50 + p95) / 2, "min": minV, "med": p50, "max": maxV,
		"p(90)": p90, "p(95)": p95, "p(99)": p99,
	}}
	s.Metrics["checks"] = Metric{Type: "rate", Values: map[string]float64{
		"rate": 1, "passes": float64(reqs), "fails": 0,
	}}
	s.Metrics["iterations"] = Metric{Type: "counter", Values: map[string]float64{"count": float64(reqs)}}
	s.Metrics["vus_max"] = Metric{Type: "gauge", Values: map[string]float64{"value": 10}}
	return s
}

func TestErrorRateUsesCountsNotAverage(t *testing.T) {
	// A: 100 请求 1 失败（1%）；B: 10000 请求 0 失败（0%）。
	// 正确算法是 1/10100 ≈ 0.0099%，而不是把 1% 和 0% 平均成 0.5%。
	a := mkSummary(100, 1, 100, 150, 180, 200, 50, 300)
	b := mkSummary(10000, 0, 100, 150, 180, 200, 50, 300)

	agg := Merge([]*Summary{a, b}, nil, nil)
	want := 1.0 / 10100.0
	if math.Abs(agg.ErrorRate-want) > 1e-9 {
		t.Fatalf("error rate = %v, want %v", agg.ErrorRate, want)
	}
	if agg.ErrorRate > 0.001 {
		t.Fatalf("error rate looks averaged: %v", agg.ErrorRate)
	}
	if agg.Requests != 10100 {
		t.Fatalf("requests = %d", agg.Requests)
	}
}

func TestQuantileMergeIsWeightedNotAveraged(t *testing.T) {
	// A 只有 10% 流量且很快，B 占 90% 流量且很慢。
	a := mkSummary(100, 0, 90, 100, 110, 120, 80, 130)
	b := mkSummary(900, 0, 900, 1000, 1100, 1200, 800, 1300)

	agg := Merge([]*Summary{a, b}, nil, nil)

	// 简单平均会得到 ~605，加权合并应贴近慢分片。
	if agg.Overall.P95 <= 900 {
		t.Fatalf("p95 = %v, looks averaged rather than weighted", agg.Overall.P95)
	}
	if agg.Overall.P95 >= 1100 {
		t.Fatalf("p95 = %v, should be below the slow shard's own p95", agg.Overall.P95)
	}
	// 计数必须精确相加
	if agg.Requests != 1000 || agg.Failed != 0 {
		t.Fatalf("counts wrong: %+v", agg.Overall)
	}
	// avg 是精确加权：(100×100 + 900×1000) / 1000 = 910
	wantAvg := (100*100.0 + 900*1000.0) / 1000
	if math.Abs(agg.Overall.Avg-wantAvg) > 1 {
		t.Fatalf("avg = %v, want ~%v", agg.Overall.Avg, wantAvg)
	}
}

func TestSingleShardQuantileIsPreserved(t *testing.T) {
	a := mkSummary(500, 0, 120, 300, 420, 800, 40, 1200)
	agg := Merge([]*Summary{a}, nil, nil)

	if math.Abs(agg.Overall.P95-420) > 20 {
		t.Fatalf("single shard p95 drifted: %v", agg.Overall.P95)
	}
	if math.Abs(agg.Overall.P50-120) > 20 {
		t.Fatalf("single shard p50 drifted: %v", agg.Overall.P50)
	}
}

func TestByStepFromCustomMetrics(t *testing.T) {
	s := mkSummary(1000, 10, 100, 150, 180, 200, 50, 300)
	s.Metrics["step_login_duration"] = Metric{Type: "trend", Values: map[string]float64{
		"avg": 80, "min": 40, "med": 75, "max": 200, "p(90)": 120, "p(95)": 150, "p(99)": 190,
	}}
	s.Metrics["step_login_reqs"] = Metric{Type: "counter", Values: map[string]float64{"count": 1000}}
	s.Metrics["step_login_failed"] = Metric{Type: "counter", Values: map[string]float64{"count": 10}}

	agg := Merge([]*Summary{s}, nil, []string{"login"})
	step, ok := agg.ByStep["login"]
	if !ok {
		t.Fatalf("step not aggregated: %+v", agg.ByStep)
	}
	if step.Requests != 1000 || step.Failed != 10 {
		t.Fatalf("step counts: %+v", step)
	}
	if math.Abs(step.P95-150) > 5 {
		t.Fatalf("step p95: %v", step.P95)
	}
	if math.Abs(step.ErrorRate()-0.01) > 1e-9 {
		t.Fatalf("step error rate: %v", step.ErrorRate())
	}
}

func TestThresholdsRecomputedGlobally(t *testing.T) {
	s := mkSummary(1000, 20, 100, 200, 250, 400, 50, 600)
	agg := Merge([]*Summary{s}, nil, nil)

	res := EvaluateThresholds([]model.Threshold{
		{Metric: "http_req_duration", Stat: "p95", Op: "<", Value: 200},
		{Metric: "http_req_duration", Stat: "p99", Op: "<", Value: 500},
		{Metric: "http_req_failed", Stat: "rate", Op: "<", Value: 0.01},
		{Metric: "http_req_failed", Stat: "rate", Op: "<", Value: 0.05},
	}, agg)

	want := []bool{false, true, false, true}
	for i, w := range want {
		if res[i].Passed != w {
			t.Fatalf("threshold %d (%s %s %v): actual=%v passed=%v, want %v",
				i, res[i].Metric, res[i].Stat, res[i].Value, res[i].Actual, res[i].Passed, w)
		}
	}

	if got := Conclusion(res, agg); got != ConclusionFail {
		t.Fatalf("conclusion = %s, want fail", got)
	}
}

func TestConclusionDowngradesOnMissingShards(t *testing.T) {
	s := mkSummary(1000, 5, 100, 200, 250, 400, 50, 600)
	agg := Merge([]*Summary{s}, []string{"shard-3"}, nil)
	agg.Partial = true

	res := EvaluateThresholds([]model.Threshold{
		{Metric: "http_req_failed", Stat: "rate", Op: "<", Value: 0.05},
	}, agg)

	if got := Conclusion(res, agg); got != ConclusionDoubtful {
		t.Fatalf("conclusion = %s, want doubtful when shards are missing", got)
	}
}

func TestDroppedIterationsForceDoubtful(t *testing.T) {
	s := mkSummary(1000, 0, 100, 200, 250, 400, 50, 600)
	s.Metrics["dropped_iterations"] = Metric{Type: "counter", Values: map[string]float64{"count": 42}}

	agg := Merge([]*Summary{s}, nil, nil)
	if agg.DroppedIterations != 42 {
		t.Fatalf("dropped = %d", agg.DroppedIterations)
	}
	if got := Conclusion(nil, agg); got != ConclusionDoubtful {
		t.Fatalf("conclusion = %s, want doubtful", got)
	}
}

func TestEmptySummaryIsDoubtful(t *testing.T) {
	agg := Merge(nil, nil, nil)
	if got := Conclusion(nil, agg); got != ConclusionDoubtful {
		t.Fatalf("conclusion = %s", got)
	}
}

// 一个请求都没打出去时，阈值不能算「通过」：0 < 1000 恒真，
// 报告会显示「阈值全过」，而实际上什么都没验。
func TestThresholdsWithNoSamplesAreNotPassed(t *testing.T) {
	agg := Merge(nil, nil, nil)
	res := EvaluateThresholds([]model.Threshold{
		{Metric: "http_req_duration", Stat: "p95", Op: "<", Value: 1000},
		{Metric: "http_req_failed", Stat: "rate", Op: "<", Value: 0.01},
	}, agg)

	for i, r := range res {
		if r.Passed {
			t.Errorf("threshold %d passed without any sample", i)
		}
		if r.Note != "no data" {
			t.Errorf("threshold %d note = %q, want no data", i, r.Note)
		}
	}
	if got := Conclusion(res, agg); got != ConclusionDoubtful {
		t.Errorf("conclusion = %s, want doubtful", got)
	}
}

func TestParseSummary(t *testing.T) {
	raw := []byte(`{"metrics":{"http_reqs":{"type":"counter","values":{"count":10,"rate":1}}},"state":{"testRunDurationMs":10000}}`)
	s, err := ParseSummary(raw)
	if err != nil {
		t.Fatal(err)
	}
	if s.Metrics["http_reqs"].Values["count"] != 10 {
		t.Fatalf("parsed: %+v", s)
	}
	if _, err := ParseSummary([]byte(`{}`)); err == nil {
		t.Fatal("expected error for summary without metrics")
	}
}

// k6 的 Rate 指标里 passes 是「条件为真」的次数。对 http_req_failed 来说条件为真
// 即请求失败，所以真实 k6 导出的全成功场景是 {"rate":0,"passes":0,"fails":882}。
// 早前把 fails 当失败数，导致 0% 错误率被读成 100%。
func TestParseSummaryFailedRateUsesPasses(t *testing.T) {
	raw := []byte(`{"metrics":{
		"http_reqs":{"type":"counter","values":{"count":882,"rate":176.19}},
		"http_req_failed":{"type":"rate","values":{"rate":0,"passes":0,"fails":882}},
		"checks":{"type":"rate","values":{"rate":1,"passes":882,"fails":0}},
		"http_req_duration":{"type":"trend","values":{"p(95)":10.47,"avg":5.64,"max":13.63,"min":0,"med":5.51}}
	},"state":{"testRunDurationMs":5006}}`)
	s, err := ParseSummary(raw)
	if err != nil {
		t.Fatal(err)
	}
	smp := extract(s, nil)
	if smp.Failed != 0 {
		t.Fatalf("failed = %d, want 0", smp.Failed)
	}
	agg := Merge([]*Summary{s}, nil, nil)
	if agg.ErrorRate != 0 || agg.Requests != 882 {
		t.Fatalf("agg = %+v", agg)
	}
}

func TestParseSummaryFailedRateCountsFailures(t *testing.T) {
	raw := []byte(`{"metrics":{
		"http_reqs":{"type":"counter","values":{"count":100,"rate":10}},
		"http_req_failed":{"type":"rate","values":{"rate":0.25,"passes":25,"fails":75}},
		"http_req_duration":{"type":"trend","values":{"p(95)":10}}
	},"state":{"testRunDurationMs":10000}}`)
	s, err := ParseSummary(raw)
	if err != nil {
		t.Fatal(err)
	}
	smp := extract(s, nil)
	if smp.Failed != 25 {
		t.Fatalf("failed = %d, want 25", smp.Failed)
	}
}
