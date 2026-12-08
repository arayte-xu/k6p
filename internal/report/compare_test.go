package report

import (
	"strings"
	"testing"

	"github.com/arayte-xu/k6p/internal/metrics"
	"github.com/arayte-xu/k6p/internal/store"
)

func fakeReport(id, scenarioID string, p95, rps, errRate float64) *Report {
	return &Report{
		RunID:      id,
		ScenarioID: scenarioID,
		Scenario:   "s",
		Conclusion: store.ConclusionPass,
		Aggregate: &metrics.Aggregate{
			Requests: 1000,
			Failed:   int64(errRate * 1000),
			ErrorRate: errRate,
			RPS:      rps,
			Overall:  metrics.Stat{P50: p95 / 2, P95: p95, P99: p95 * 1.5},
			Shards:   2,
			ShardsOK: 2,
		},
	}
}

func TestCompareNoBase(t *testing.T) {
	c := Compare(nil, fakeReport("r1", "s1", 100, 50, 0))
	if c.Summary == "" {
		t.Fatal("expected summary")
	}
	if len(c.Regressions) != 0 {
		t.Fatalf("regressions = %v", c.Regressions)
	}
}

func TestCompareLatencyRegression(t *testing.T) {
	base := fakeReport("r0", "s1", 100, 50, 0)
	cur := fakeReport("r1", "s1", 150, 50, 0)
	c := Compare(base, cur)
	// p95 与 p99 等比上升，两者都应被标记为回归。
	if !contains(c.Regressions, "p95 延迟") || !contains(c.Regressions, "p99 延迟") {
		t.Fatalf("regressions = %v", c.Regressions)
	}
	if !strings.Contains(c.Summary, "p95") {
		t.Fatalf("summary = %q", c.Summary)
	}
	// 150 相对 100 上涨 50%
	for _, d := range c.Deltas {
		if d.Metric == "p95 延迟" && (d.Pct == nil || *d.Pct < 49.9 || *d.Pct > 50.1) {
			t.Fatalf("pct = %v", d.Pct)
		}
	}
}

func TestCompareThroughputDrop(t *testing.T) {
	c := Compare(fakeReport("r0", "s1", 100, 100, 0), fakeReport("r1", "s1", 100, 80, 0))
	if len(c.Regressions) != 1 || c.Regressions[0] != "吞吐" {
		t.Fatalf("regressions = %v", c.Regressions)
	}
}

func TestCompareStable(t *testing.T) {
	c := Compare(fakeReport("r0", "s1", 100, 50, 0), fakeReport("r1", "s1", 105, 52, 0))
	if len(c.Regressions) != 0 {
		t.Fatalf("regressions = %v", c.Regressions)
	}
	if c.Summary != "与基线相比无回退" {
		t.Fatalf("summary = %q", c.Summary)
	}
}

func TestCompareZeroBase(t *testing.T) {
	c := Compare(fakeReport("r0", "s1", 0, 0, 0), fakeReport("r1", "s1", 10, 5, 0))
	for _, d := range c.Deltas {
		if d.Pct == nil {
			if !strings.Contains(d.Verdict, "无法计算") {
				t.Fatalf("verdict = %q", d.Verdict)
			}
		}
	}
}

func TestMarkdownContainsKeyParts(t *testing.T) {
	r := fakeReport("run_abcdef123456", "s1", 120, 60, 0.01)
	r.Thresholds = []metrics.ThresholdResult{{Metric: "http_req_duration", Stat: "p95", Op: "<", Value: 200, Actual: 120, Passed: true}}
	r.Headline = "达标：所有阈值通过"
	md := Markdown(r, Compare(nil, r))
	for _, want := range []string{"✅ 达标", "达标：所有阈值通过", "p95", "| 请求数 |"} {
		if !strings.Contains(md, want) {
			t.Fatalf("markdown missing %q:\n%s", want, md)
		}
	}
}