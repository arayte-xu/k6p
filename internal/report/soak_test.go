package report

import (
	"strings"
	"testing"

	"github.com/arayte-xu/k6p/internal/store"
)

// mkP95 按给定函数造 n 个 2 秒间隔的 p95 点。
func mkP95(n int, f func(i int) float64) []store.Sample {
	out := make([]store.Sample, 0, n)
	base := int64(1_700_000_000_000)
	for i := 0; i < n; i++ {
		out = append(out, store.Sample{
			Series: store.SeriesClientP95,
			TsMs:   base + int64(i)*2000,
			Value:  f(i),
		})
	}
	return out
}

func TestSoakStable(t *testing.T) {
	// 10 分钟、300 个点，p95 基本不动。
	samples := mkP95(300, func(i int) float64 {
		return 100 + float64(i%5)*0.4
	})
	s := BuildSoak(samples, 600_000)
	if s == nil {
		t.Fatal("should produce soak report")
	}
	if s.Verdict != "stable" {
		t.Fatalf("verdict = %s (%s)", s.Verdict, s.Summary)
	}
	if s.Points != 300 {
		t.Errorf("points = %d", s.Points)
	}
	if !strings.Contains(s.Summary, "稳定") {
		t.Errorf("summary = %s", s.Summary)
	}
}

func TestSoakDegrading(t *testing.T) {
	// 从 100ms 线性涨到 200ms：后半段中位数明显高，斜率也在涨。
	samples := mkP95(200, func(i int) float64 {
		return 100 + float64(i)*0.5
	})
	s := BuildSoak(samples, 400_000)
	if s == nil {
		t.Fatal("should produce soak report")
	}
	if s.Verdict != "degrading" {
		t.Fatalf("verdict = %s (%s)", s.Verdict, s.Summary)
	}
	if s.DriftPct < soakDriftLimit {
		t.Errorf("drift = %v", s.DriftPct)
	}
	if !strings.Contains(s.Summary, "疑似劣化") {
		t.Errorf("summary = %s", s.Summary)
	}
}

func TestSoakNoisy(t *testing.T) {
	// 均值稳定但抖动极大：每两点在 10 和 200 之间跳。
	samples := mkP95(200, func(i int) float64 {
		if i%2 == 0 {
			return 10
		}
		return 400
	})
	s := BuildSoak(samples, 400_000)
	if s == nil {
		t.Fatal("should produce soak report")
	}
	if s.Verdict != "noisy" {
		t.Fatalf("verdict = %s (cv=%.2f, %s)", s.Verdict, s.CV, s.Summary)
	}
}

func TestSoakSkippedForShortRun(t *testing.T) {
	// 30 秒的执行不谈稳定性。
	samples := mkP95(15, func(i int) float64 { return 100 })
	if s := BuildSoak(samples, 30_000); s != nil {
		t.Fatalf("short run should skip soak, got %+v", s)
	}
	if s := BuildSoak(nil, 600_000); s != nil {
		t.Fatal("no samples should skip soak")
	}
}

func TestSlopePerMin(t *testing.T) {
	// 每分钟涨 2ms。
	pts := []Point{
		{T: 0, V: 100},
		{T: 60_000, V: 102},
		{T: 120_000, V: 104},
		{T: 180_000, V: 106},
	}
	if got := slopePerMin(pts); got < 1.99 || got > 2.01 {
		t.Fatalf("slope = %v, want 2", got)
	}
}

func TestMedian(t *testing.T) {
	if got := median([]float64{3, 1, 2}); got != 2 {
		t.Errorf("odd median = %v", got)
	}
	if got := median([]float64{4, 1, 3, 2}); got != 2.5 {
		t.Errorf("even median = %v", got)
	}
	if got := median(nil); got != 0 {
		t.Errorf("empty median = %v", got)
	}
}
