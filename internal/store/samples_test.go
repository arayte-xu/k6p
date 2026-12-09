package store

import (
	"context"
	"testing"
	"time"
)

func TestSampleRoundTrip(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	base := time.Now().UnixMilli()

	// 同一 (run, series, ts) 写两次，应覆盖而不是重复。
	err := st.AddSamples(ctx, []Sample{
		{RunID: "run_1", Series: "cpu", TsMs: base, Value: 0.5, Unit: "core"},
		{RunID: "run_1", Series: "cpu", TsMs: base + 5000, Value: 0.9, Unit: "core"},
		{RunID: "run_1", Series: SeriesClientP95, TsMs: base, Value: 120},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddSamples(ctx, []Sample{
		{RunID: "run_1", Series: "cpu", TsMs: base, Value: 0.7, Unit: "core"},
	}); err != nil {
		t.Fatal(err)
	}

	got, err := st.ListSamples(ctx, "run_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("samples = %d, want 3", len(got))
	}
	// 按序列名找，不依赖排序细节。
	var firstCPU *Sample
	for i := range got {
		if got[i].Series == "cpu" {
			firstCPU = &got[i]
			break
		}
	}
	if firstCPU == nil || firstCPU.Value != 0.7 {
		t.Fatalf("upsert failed: %+v", got)
	}

	series, err := st.ListSeries(ctx, "run_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(series) != 2 {
		t.Fatalf("series = %v", series)
	}

	if err := st.DeleteSamples(ctx, "run_1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.ListSamples(ctx, "run_1"); len(got) != 0 {
		t.Fatalf("delete left %d samples", len(got))
	}
}

func TestSamplesEmptyRun(t *testing.T) {
	st := newTestStore(t)
	got, err := st.ListSamples(context.Background(), "nope")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("want empty, got %d", len(got))
	}
}
