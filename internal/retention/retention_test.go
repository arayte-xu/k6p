package retention

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeStore struct {
	runs, runSamples int64
	samples, audit   int64
	errRuns          error
	cutoffs          map[string]time.Time
}

func (f *fakeStore) DeleteRunsEndedBefore(_ context.Context, cutoff time.Time) (int64, int64, error) {
	if f.cutoffs == nil {
		f.cutoffs = map[string]time.Time{}
	}
	f.cutoffs["runs"] = cutoff
	return f.runs, f.runSamples, f.errRuns
}

func (f *fakeStore) DeleteSamplesBefore(_ context.Context, cutoff time.Time) (int64, error) {
	if f.cutoffs == nil {
		f.cutoffs = map[string]time.Time{}
	}
	f.cutoffs["samples"] = cutoff
	return f.samples, nil
}

func (f *fakeStore) DeleteAuditBefore(_ context.Context, cutoff time.Time) (int64, error) {
	if f.cutoffs == nil {
		f.cutoffs = map[string]time.Time{}
	}
	f.cutoffs["audit"] = cutoff
	return f.audit, nil
}

func TestZeroPolicyDoesNothing(t *testing.T) {
	f := &fakeStore{runs: 5, samples: 5, audit: 5}
	res, err := Policy{}.Clean(context.Background(), f, time.Now())
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !res.Empty() {
		t.Fatalf("默认不该删任何东西，得到 %+v", res)
	}
	if len(f.cutoffs) != 0 {
		t.Fatal("默认不该碰存储")
	}
}

func TestCleanUsesSeparateCutoffs(t *testing.T) {
	f := &fakeStore{runs: 2, runSamples: 4, samples: 300, audit: 7}
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	p := Policy{Runs: 30 * 24 * time.Hour, Samples: 7 * 24 * time.Hour, Audit: 180 * 24 * time.Hour}
	res, err := p.Clean(context.Background(), f, now)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	// 整条执行被删时它的时间线是一起走的，采样数要合进去，否则日志会显示「采样 0 个」。
	if res.Runs != 2 || res.Samples != 300+4 || res.Audit != 7 {
		t.Fatalf("res = %+v", res)
	}
	// 三条保留期各自独立：采样只留 7 天，执行记录留 30 天，不能共用一个 cutoff。
	if got := f.cutoffs["samples"]; !got.Equal(now.AddDate(0, 0, -7)) {
		t.Fatalf("采样 cutoff = %v", got)
	}
	if got := f.cutoffs["runs"]; !got.Equal(now.AddDate(0, 0, -30)) {
		t.Fatalf("执行 cutoff = %v", got)
	}
	if got := f.cutoffs["audit"]; !got.Equal(now.AddDate(0, 0, -180)) {
		t.Fatalf("审计 cutoff = %v", got)
	}
}

func TestCleanReportsError(t *testing.T) {
	f := &fakeStore{errRuns: errors.New("db locked")}
	_, err := Policy{Runs: 24 * time.Hour, Samples: 24 * time.Hour}.Clean(context.Background(), f, time.Now())
	if err == nil {
		t.Fatal("应把错误传出去，而不是静默继续")
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv("K6P_RETAIN_RUN_DAYS", "30")
	t.Setenv("K6P_RETAIN_SAMPLE_DAYS", "7")
	t.Setenv("K6P_RETAIN_AUDIT_DAYS", "abc") // 非法值＝永久保留，别因为手滑删数据
	p := FromEnv()
	if p.Runs != 30*24*time.Hour || p.Samples != 7*24*time.Hour || p.Audit != 0 {
		t.Fatalf("FromEnv = %+v", p)
	}
	t.Setenv("K6P_RETAIN_RUN_DAYS", "0")
	if FromEnv().Runs != 0 {
		t.Fatal("0 应当表示永久保留")
	}
}

func TestResultString(t *testing.T) {
	r := Result{Runs: 1, Samples: 2, Audit: 3}
	if got := r.String(); got != "执行 1 条 / 采样 2 个 / 审计 3 条" {
		t.Fatalf("String() = %q", got)
	}
}
