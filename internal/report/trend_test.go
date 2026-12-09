package report

import (
	"strings"
	"testing"
	"time"
)

func mkTrend(vals ...float64) []TrendPoint {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	out := make([]TrendPoint, 0, len(vals))
	for i, v := range vals {
		at := base.Add(time.Duration(i) * time.Hour)
		out = append(out, TrendPoint{RunID: "r", At: &at, P95: v, Conclusion: "pass", Status: "completed"})
	}
	return out
}

func TestTrendRising(t *testing.T) {
	// 前五次 20ms 左右，最新一次 30ms：一路变慢。
	tr := BuildTrend("scn", mkTrend(20, 21, 19, 20.5, 20.2, 30))
	if tr.Verdict != "rising" {
		t.Fatalf("verdict = %s (%s)", tr.Verdict, tr.Summary)
	}
	if tr.BaselineP95 < 19.9 || tr.BaselineP95 > 20.6 {
		t.Errorf("baseline = %.2f", tr.BaselineP95)
	}
	if tr.DeltaPct < 0.45 || tr.DeltaPct > 0.51 {
		t.Errorf("delta = %.2f", tr.DeltaPct)
	}
	if !strings.Contains(tr.Summary, "在变慢") {
		t.Errorf("summary = %s", tr.Summary)
	}
}

func TestTrendStable(t *testing.T) {
	tr := BuildTrend("scn", mkTrend(20, 21, 19, 20.5, 20.2, 21))
	if tr.Verdict != "stable" {
		t.Fatalf("verdict = %s (%s)", tr.Verdict, tr.Summary)
	}
}

func TestTrendFalling(t *testing.T) {
	tr := BuildTrend("scn", mkTrend(40, 39, 41, 40, 39.5, 30))
	if tr.Verdict != "falling" {
		t.Fatalf("verdict = %s (%s)", tr.Verdict, tr.Summary)
	}
}

func TestTrendInsufficient(t *testing.T) {
	tr := BuildTrend("scn", mkTrend(20, 30))
	if tr.Verdict != "insufficient" {
		t.Fatalf("verdict = %s", tr.Verdict)
	}
	if tr.Points == nil {
		t.Error("points should still be returned for the chart")
	}
}

func TestTrendBaselineExcludesLatestAndUsesMedian(t *testing.T) {
	// 基线只取最近 5 次且不含最新一次；加一次离谱的旧值不该影响基线。
	tr := BuildTrend("scn", mkTrend(999, 20, 21, 19, 20.5, 20.2, 21))
	if tr.Verdict != "stable" {
		t.Fatalf("verdict = %s (%s)", tr.Verdict, tr.Summary)
	}
	if tr.BaselineP95 > 25 {
		t.Errorf("baseline polluted by outlier: %.2f", tr.BaselineP95)
	}
	if tr.LatestP95 != 21 {
		t.Errorf("latest = %.2f", tr.LatestP95)
	}
}

func TestTrendSlowRise(t *testing.T) {
	// 每次都只涨 9%，永远碰不到 20% 的基线线，但三次下来已经 +30%。
	// 真实场景里这就是「每次都说还行，回头一看已经慢了一截」。
	tr := BuildTrend("scn", mkTrend(15.5, 17.5, 17.6, 19.1))
	if tr.Verdict != "rising" {
		t.Fatalf("verdict = %s (%s)", tr.Verdict, tr.Summary)
	}
	if !strings.Contains(tr.Summary, "缓慢") {
		t.Errorf("summary = %s", tr.Summary)
	}
}

func TestTrendOneOffSpikeIsStable(t *testing.T) {
	// 只有最新一次高、前几次不单调：不该判成缓慢上升。
	tr := BuildTrend("scn", mkTrend(20, 22, 19, 23))
	if tr.Verdict == "rising" {
		t.Fatalf("single spike should not read as a rise trend: %s", tr.Summary)
	}
}
