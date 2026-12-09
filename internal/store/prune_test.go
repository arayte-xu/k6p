package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// seedOldRun 造一条「已经跑完 N 天」的执行，连分片、洞察、采样一起。
func seedOldRun(t *testing.T, s *Store, id string, endedDaysAgo int, status RunStatus) {
	t.Helper()
	ctx := context.Background()
	if err := s.CreateRun(ctx, &Run{
		ID:           id,
		ScenarioID:   "scn_x",
		ScenarioName: "老场景",
		Status:       RunPending,
		CreatedAt:    time.Now().UTC().AddDate(0, 0, -endedDaysAgo),
	}); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if err := s.SetRunStatus(ctx, id, status, ""); err != nil {
		t.Fatalf("set status: %v", err)
	}
	// SetRunStatus 用的是「现在」，测试需要的是「N 天前结束」，直接改回去。
	ended := time.Now().UTC().AddDate(0, 0, -endedDaysAgo).Format(timeLayout)
	if _, err := s.db.ExecContext(ctx, `UPDATE test_run SET ended_at=? WHERE id=?`, ended, id); err != nil {
		t.Fatalf("backdate ended_at: %v", err)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO test_run_shard (id, run_id, seq, status) VALUES (?,?,?,?)`,
		id+"_s0", id, 0, "completed"); err != nil {
		t.Fatalf("seed shard: %v", err)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO insight (id, run_id, type, title, created_at) VALUES (?,?,?,?,?)`,
		id+"_i0", id, "note", "老洞察", ended); err != nil {
		t.Fatalf("seed insight: %v", err)
	}
	ts := time.Now().AddDate(0, 0, -endedDaysAgo).UnixMilli()
	if err := s.AddSamples(ctx, []Sample{
		{RunID: id, Series: SeriesClientRPS, TsMs: ts, Value: 100},
		{RunID: id, Series: SeriesClientP95, TsMs: ts, Value: 30, Unit: "ms"},
	}); err != nil {
		t.Fatalf("seed samples: %v", err)
	}
}

func TestDeleteRunsEndedBefore(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	seedOldRun(t, s, "run_old", 30, RunCompleted)
	seedOldRun(t, s, "run_new", 1, RunCompleted)
	seedOldRun(t, s, "run_running", 30, RunRunning) // 还在跑：即使很老也不许删

	n, samp, err := s.DeleteRunsEndedBefore(ctx, time.Now().UTC().AddDate(0, 0, -7))
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n != 1 {
		t.Fatalf("应只删掉 1 条，实际 %d", n)
	}
	if samp != 2 {
		t.Fatalf("连带删掉的采样点应为 2，实际 %d", samp)
	}
	if _, err := s.GetRun(ctx, "run_old"); err == nil {
		t.Fatal("老执行还在")
	}
	if _, err := s.GetRun(ctx, "run_new"); err != nil {
		t.Fatalf("新执行被误删: %v", err)
	}
	if _, err := s.GetRun(ctx, "run_running"); err != nil {
		t.Fatalf("进行中的执行被误删: %v", err)
	}

	// 连带：分片、洞察、采样都不能留在库里当死数据。
	for _, q := range []string{
		`SELECT COUNT(*) FROM test_run_shard WHERE run_id='run_old'`,
		`SELECT COUNT(*) FROM insight WHERE run_id='run_old'`,
		`SELECT COUNT(*) FROM run_sample WHERE run_id='run_old'`,
	} {
		var c int
		if err := s.db.QueryRowContext(ctx, q).Scan(&c); err != nil {
			t.Fatalf("count: %v", err)
		}
		if c != 0 {
			t.Fatalf("%s 还剩 %d 行", q, c)
		}
	}
	// 进行中那条的采样不能被顺手删掉。
	var left int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM run_sample WHERE run_id='run_running'`).Scan(&left); err != nil {
		t.Fatalf("count: %v", err)
	}
	if left == 0 {
		t.Fatal("进行中执行的采样被删了")
	}
}

func TestDeleteSamplesBefore(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	old := time.Now().Add(-48 * time.Hour).UnixMilli()
	fresh := time.Now().Add(-1 * time.Hour).UnixMilli()
	if err := s.AddSamples(ctx, []Sample{
		{RunID: "run_a", Series: SeriesClientRPS, TsMs: old, Value: 1},
		{RunID: "run_a", Series: SeriesClientRPS, TsMs: fresh, Value: 2},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	n, err := s.DeleteSamplesBefore(ctx, time.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n != 1 {
		t.Fatalf("应删 1 个点，实际 %d", n)
	}
	pts, err := s.ListSamples(ctx, "run_a")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(pts) != 1 || pts[0].TsMs != fresh {
		t.Fatalf("留下的点不对: %+v", pts)
	}
}

func TestDeleteAuditBefore(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	// AddAudit 用「现在」，为了造老记录直接写库。
	for _, row := range []struct{ id, ts string }{
		{"aud_old", time.Now().AddDate(0, 0, -200).UTC().Format(timeLayout)},
		{"aud_new", time.Now().UTC().Format(timeLayout)},
	} {
		if _, err := s.db.ExecContext(ctx,
			`INSERT INTO audit (id, actor, action, created_at) VALUES (?,?,?,?)`,
			row.id, "tester", "run.start", row.ts); err != nil {
			t.Fatalf("seed audit: %v", err)
		}
	}
	n, err := s.DeleteAuditBefore(ctx, time.Now().UTC().AddDate(0, 0, -180))
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n != 1 {
		t.Fatalf("应删 1 条，实际 %d", n)
	}
	var c int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit`).Scan(&c); err != nil {
		t.Fatalf("count: %v", err)
	}
	if c != 1 {
		t.Fatalf("应剩 1 条，实际 %d", c)
	}
}

// CountRunsSince 的边界：跨零点的那半秒也要算进新的一天。
func TestCountRunsSinceBoundary(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	for i, at := range []time.Time{
		base.Add(-time.Second),
		base,                             // 正好 0 点：算今天
		base.Add(500 * time.Millisecond), // 0 点 0.5 秒：RFC3339Nano 尾零被裁，字符串比较会漏
	} {
		if err := s.CreateRun(ctx, &Run{
			ID: fmt.Sprintf("run_b%d", i), ScenarioID: "scn_x", ScenarioName: "x", CreatedAt: at,
		}); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	n, err := s.CountRunsSince(ctx, base)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 2 {
		t.Fatalf("应算 2 条（0 点与 0.5 秒），实际 %d", n)
	}
}
