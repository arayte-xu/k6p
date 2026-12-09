package report

import (
	"math"
	"strings"
	"testing"

	"github.com/arayte-xu/k6p/internal/store"
	"github.com/arayte-xu/k6p/pkg/model"
)

// mkSamples 造一对同步上升的时间线：p95 与 cpu 同向，与 idle 反向。
func mkSamples(n int) []store.Sample {
	var out []store.Sample
	base := int64(1_700_000_000_000)
	for i := 0; i < n; i++ {
		ts := base + int64(i)*5000
		p95 := 100.0 + float64(i)*20
		out = append(out,
			store.Sample{RunID: "r", Series: store.SeriesClientP95, TsMs: ts, Value: p95, Unit: "ms"},
			store.Sample{RunID: "r", Series: "cpu", TsMs: ts, Value: 0.2 + float64(i)*0.05, Unit: "core"},
			store.Sample{RunID: "r", Series: "idle", TsMs: ts, Value: 90 - float64(i)*5, Unit: "%"},
		)
	}
	return out
}

func TestBuildObserveCorrelates(t *testing.T) {
	cfg := &model.Observe{
		Prometheus:  "http://prom:9090",
		IntervalSec: 5,
		Queries: []model.ObserveQuery{
			{Name: "cpu", Expr: "rate(cpu[1m])", Unit: "core"},
			{Name: "idle", Expr: "idle", Unit: "%"},
		},
	}
	o := BuildObserve(mkSamples(10), cfg)
	if o == nil || !o.Enabled {
		t.Fatal("expected enabled observe report")
	}
	if len(o.Series) != 2 {
		t.Fatalf("series = %d, want 2", len(o.Series))
	}
	if len(o.Correlations) != 2 {
		t.Fatalf("correlations = %d, want 2", len(o.Correlations))
	}
	// cpu 与 p95 完全同向 → r=1；idle 反向 → r=-1。两者 |r| 相同，看集合而不是顺序。
	found := map[string]float64{}
	for _, c := range o.Correlations {
		found[c.Series] = c.R
		if c.Strength != "强" {
			t.Errorf("%s strength = %s", c.Series, c.Strength)
		}
	}
	if math.Abs(found["cpu"]-1) > 1e-6 {
		t.Fatalf("cpu r = %v", found["cpu"])
	}
	if math.Abs(found["idle"]+1) > 1e-6 {
		t.Fatalf("idle r = %v", found["idle"])
	}
	if !strings.Contains(o.Summary, "可疑的瓶颈") {
		t.Fatalf("summary = %q", o.Summary)
	}
}

func TestBuildObserveNeedsEnoughPoints(t *testing.T) {
	o := BuildObserve(mkSamples(3), nil)
	if o == nil {
		t.Fatal("should still return series")
	}
	if len(o.Correlations) != 0 {
		t.Fatalf("3 points should not produce correlations: %+v", o.Correlations)
	}
	if !strings.Contains(o.Summary, "采样点不足") {
		t.Fatalf("summary = %q", o.Summary)
	}
}

func TestBuildObserveFlatSeriesIgnored(t *testing.T) {
	base := int64(1_700_000_000_000)
	var samples []store.Sample
	for i := 0; i < 10; i++ {
		ts := base + int64(i)*5000
		samples = append(samples,
			store.Sample{Series: store.SeriesClientP95, TsMs: ts, Value: 100 + float64(i)*10},
			store.Sample{Series: "constant", TsMs: ts, Value: 42},
		)
	}
	o := BuildObserve(samples, nil)
	for _, c := range o.Correlations {
		if c.Series == "constant" {
			t.Fatal("zero-variance series must not produce a correlation")
		}
	}
}

func TestBuildObserveNilWhenNoServerSeries(t *testing.T) {
	base := int64(1_700_000_000_000)
	samples := []store.Sample{
		{Series: store.SeriesClientP95, TsMs: base, Value: 100},
		{Series: store.SeriesClientRPS, TsMs: base, Value: 50},
	}
	if o := BuildObserve(samples, nil); o != nil {
		t.Fatalf("client-only samples should yield nil, got %+v", o)
	}
	if o := BuildObserve(nil, nil); o != nil {
		t.Fatal("empty samples should yield nil")
	}
}

func TestPairRespectsTolerance(t *testing.T) {
	client := []Point{{T: 1000, V: 1}, {T: 3000, V: 2}}
	server := []Point{{T: 1200, V: 9}, {T: 9000, V: 10}}
	xs, ys := pair(client, server, 500)
	if len(xs) != 1 || xs[0] != 1 || ys[0] != 9 {
		t.Fatalf("pair = %v %v", xs, ys)
	}
}

func TestNearest(t *testing.T) {
	pts := []Point{{T: 10}, {T: 20}, {T: 30}}
	cases := map[int64]int{0: 0, 14: 0, 16: 1, 26: 2, 100: 2}
	for ts, want := range cases {
		if got := nearest(pts, ts); got != want {
			t.Errorf("nearest(%d) = %d, want %d", ts, got, want)
		}
	}
}
