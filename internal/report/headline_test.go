package report

import (
	"strings"
	"testing"

	"github.com/arayte-xu/k6p/internal/metrics"
	"github.com/arayte-xu/k6p/internal/store"
)

// 错误率是 0~1 的比率，结论里必须写成百分比；早期版本一律加 ms，
// 会把 98% 的错误率写成「0.98ms」，看起来像延迟。
func TestHeadlineFormatsErrorRateAsPercent(t *testing.T) {
	r := &Report{
		Conclusion: store.ConclusionFail,
		Thresholds: []metrics.ThresholdResult{
			{Metric: "http_req_failed", Stat: "rate", Op: "<", Value: 0.1, Actual: 0.98, Passed: false},
		},
	}
	r.Headline = headline(r)
	if !strings.Contains(r.Headline, "98.00%") || strings.Contains(r.Headline, "ms") {
		t.Fatalf("headline = %q", r.Headline)
	}
	if !strings.Contains(r.Headline, "10.00%") {
		t.Fatalf("threshold value should be a percent: %q", r.Headline)
	}
}

func TestHeadlineFormatsLatencyAsMs(t *testing.T) {
	r := &Report{
		Conclusion: store.ConclusionFail,
		Thresholds: []metrics.ThresholdResult{
			{Metric: "http_req_duration", Stat: "p95", Op: "<", Value: 300, Actual: 812.5, Passed: false},
		},
	}
	r.Headline = headline(r)
	if !strings.Contains(r.Headline, "812.50ms") || !strings.Contains(r.Headline, "300ms") {
		t.Fatalf("headline = %q", r.Headline)
	}
}
