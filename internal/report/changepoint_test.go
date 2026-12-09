package report

import (
	"strings"
	"testing"

	"github.com/arayte-xu/k6p/internal/store"
)

func TestChangePointStepUp(t *testing.T) {
	// 前 100 点 20ms，后 100 点 32ms：典型的内存泄漏式阶梯。
	samples := mkP95(200, func(i int) float64 {
		if i < 100 {
			return 20
		}
		return 32
	})
	cp := BuildChangePoint(samples)
	if cp == nil {
		t.Fatal("should detect a change point")
	}
	if cp.Index < 95 || cp.Index > 105 {
		t.Errorf("index = %d, want ~100", cp.Index)
	}
	if cp.ShiftPct < 0.5 || cp.ShiftPct > 0.7 {
		t.Errorf("shift = %.2f, want ~0.6", cp.ShiftPct)
	}
	if !strings.Contains(cp.Summary, "拐点") {
		t.Errorf("summary = %s", cp.Summary)
	}
	if cp.AtSec < 190 || cp.AtSec > 210 {
		t.Errorf("atSec = %.1f, want ~200", cp.AtSec)
	}
}

func TestChangePointRecovery(t *testing.T) {
	// 先慢后快：恢复也是拐点，措辞要区分开。
	samples := mkP95(120, func(i int) float64 {
		if i < 60 {
			return 40
		}
		return 20
	})
	cp := BuildChangePoint(samples)
	if cp == nil {
		t.Fatal("should detect recovery")
	}
	if cp.ShiftPct >= 0 {
		t.Errorf("shift = %.2f, want negative", cp.ShiftPct)
	}
	if !strings.Contains(cp.Summary, "回落") {
		t.Errorf("summary = %s", cp.Summary)
	}
}

func TestChangePointStable(t *testing.T) {
	// 同样幅度的抖动，但全段是同一种抖动：不能报拐点。
	samples := mkP95(200, func(i int) float64 {
		if i%2 == 0 {
			return 22
		}
		return 24
	})
	if cp := BuildChangePoint(samples); cp != nil {
		t.Fatalf("flat series should not have a change point, got %s", cp.Summary)
	}
}

func TestChangePointTooShort(t *testing.T) {
	samples := mkP95(20, func(i int) float64 {
		if i < 10 {
			return 10
		}
		return 80
	})
	if cp := BuildChangePoint(samples); cp != nil {
		t.Fatalf("20 points is too few, got %+v", cp)
	}
}

func TestChangePointIgnoresOtherSeries(t *testing.T) {
	samples := mkP95(200, func(i int) float64 {
		if i < 100 {
			return 20
		}
		return 32
	})
	for i := range samples {
		// 混进来的 rps 不该影响 p95 的拐点位置。
		samples[i].Series = store.SeriesClientP95
	}
	samples = append(samples, store.Sample{
		Series: store.SeriesClientRPS, TsMs: 1_700_000_000_000, Value: 9999,
	})
	if cp := BuildChangePoint(samples); cp == nil || cp.Index < 95 || cp.Index > 105 {
		t.Fatalf("rps should not shift the p95 change point: %+v", cp)
	}
}
func TestChangePointIgnoresLinearDrift(t *testing.T) {
	// 线性爬升（典型的内存缓慢增长）不是拐点：没有哪个时刻突然变差。
	samples := mkP95(200, func(i int) float64 {
		return 20 + float64(i)*0.1
	})
	if cp := BuildChangePoint(samples); cp != nil {
		t.Fatalf("linear drift is not a change point, got %s", cp.Summary)
	}
}
