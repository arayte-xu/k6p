package report

import (
	"strings"
	"testing"

	"github.com/arayte-xu/k6p/internal/store"
	"github.com/arayte-xu/k6p/pkg/model"
)

// orphanedRun 造一次「被中止、没有摘要、只剩采样」的执行。
func orphanedRun() *store.Run {
	return &store.Run{
		ID:           "run_orphan",
		ScenarioID:   "scn_1",
		ScenarioName: "orphan-demo",
		Status:       "orphaned",
		Spec: model.Spec{
			Name: "orphan-demo",
			Flow: []model.Step{{ID: "home", Method: "GET", Path: "/"}},
			Thresholds: []model.Threshold{
				{Metric: "http_req_duration", Stat: "p(95)", Op: "<", Value: 500},
			},
		},
	}
}

func samplesFor(n int) []store.Sample {
	var out []store.Sample
	for i := 0; i < n; i++ {
		ts := int64(i) * 5000
		out = append(out,
			store.Sample{RunID: "run_orphan", Series: store.SeriesClientRPS, TsMs: ts, Value: 80},
			store.Sample{RunID: "run_orphan", Series: store.SeriesClientP95, TsMs: ts, Value: 25},
			store.Sample{RunID: "run_orphan", Series: store.SeriesClientErrorRate, TsMs: ts, Value: 0.5},
			store.Sample{RunID: "run_orphan", Series: store.SeriesClientVUs, TsMs: ts, Value: 4},
		)
	}
	return out
}

func TestBuildRebuildsFromSamplesWhenNoSummary(t *testing.T) {
	run := orphanedRun()
	shards := []store.Shard{{ID: "s1"}, {ID: "s2"}} // 两个分片都没有摘要

	rep := Build(run, shards, nil, WithSamples(samplesFor(6)))

	agg := rep.Aggregate
	if agg == nil {
		t.Fatal("有采样就不该给出空报告")
	}
	if !agg.Estimated {
		t.Fatal("必须标成估算：这些数字不是 k6 的摘要")
	}
	if agg.Requests == 0 {
		t.Fatal("这是被修掉的核心问题：KPI 不能全是 0")
	}
	if rep.Conclusion != store.ConclusionDoubtful {
		t.Fatalf("估算的数据不能判达标，得到 %q", rep.Conclusion)
	}
	if !strings.Contains(rep.Headline, "采样") {
		t.Fatalf("headline 应说明数字来自采样，得到 %q", rep.Headline)
	}
	if agg.Shards != 2 || len(agg.MissingShards) != 2 {
		t.Fatalf("分片口径应保持原样（2 个都没有摘要），得到 shards=%d missing=%v", agg.Shards, agg.MissingShards)
	}
	for _, th := range rep.Thresholds {
		if th.Note != "估算，不参与判定" {
			t.Fatalf("阈值应标成不参与判定，得到 %q", th.Note)
		}
	}
}

func TestBuildWithoutSamplesStaysEmpty(t *testing.T) {
	// 连采样都没有：老老实实说没有数据，不要编。
	rep := Build(orphanedRun(), []store.Shard{{ID: "s1"}}, nil)
	if rep.Aggregate == nil {
		t.Fatal("聚合结构仍应存在")
	}
	if rep.Aggregate.Estimated {
		t.Fatal("没有采样就不该说估算")
	}
	if rep.Conclusion != store.ConclusionDoubtful {
		t.Fatalf("没有数据应判存疑，得到 %q", rep.Conclusion)
	}
}

func TestBuildIgnoresSamplesWhenSummaryExists(t *testing.T) {
	// 摘要才是权威。采样只用来补缺，不能拿它覆盖真数据。
	run := orphanedRun()
	shard := store.Shard{ID: "s1", SummaryJSON: `{"metrics":{"http_reqs":{"type":"counter","values":{"count":1000,"rate":100}},"http_req_failed":{"type":"rate","values":{"rate":0,"passes":0,"fails":1000}}},"state":{"testRunDurationMs":10000}}`}

	rep := Build(run, []store.Shard{shard}, nil, WithSamples(samplesFor(6)))
	if rep.Aggregate.Estimated {
		t.Fatal("有摘要时不该走估算")
	}
	if rep.Aggregate.Requests != 1000 {
		t.Fatalf("应以摘要为准（1000），得到 %d", rep.Aggregate.Requests)
	}
}

func TestClientPointsMergesSeriesByTimestamp(t *testing.T) {
	pts := clientPoints(samplesFor(3))
	if len(pts) != 3 {
		t.Fatalf("三条采样应归并成 3 个点，得到 %d", len(pts))
	}
	if pts[0].RPS != 80 || pts[0].P95 != 25 || pts[0].ErrorRate != 0.5 || pts[0].VUs != 4 {
		t.Fatalf("归并后字段不全: %+v", pts[0])
	}
	for _, p := range pts {
		if p.TsMs != 0 && p.TsMs != 5000 && p.TsMs != 10000 {
			t.Fatalf("时间戳应保持原值，得到 %d", p.TsMs)
		}
	}
}

func TestClientPointsSkipsServerSeries(t *testing.T) {
	// 服务端 Prometheus 序列说的是「服务端忙不忙」，不能拿来算「打了多少」。
	in := []store.Sample{
		{RunID: "r", Series: store.SeriesClientRPS, TsMs: 0, Value: 50},
		{RunID: "r", Series: "prom.cpu", TsMs: 0, Value: 0.9},
	}
	if got := clientPoints(in); len(got) != 1 || got[0].RPS != 50 {
		t.Fatalf("应只保留客户端序列，得到 %+v", got)
	}
}
