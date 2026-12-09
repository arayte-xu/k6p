package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// TestActorColumnOnOldDB 老库没有 actor 列，migrate 要能补上，而且补完之后读写都对。
//
// 这条测试用的是「手写一份旧 schema」而不是「先跑新版再删列」：前者才是真实的升级现场。
func TestActorColumnOnOldDB(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.db")

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	// 这就是上一版（第 25 章）的 test_run：没有 actor。
	_, err = raw.Exec(`
CREATE TABLE test_run (
    id               TEXT PRIMARY KEY,
    scenario_id      TEXT NOT NULL,
    scenario_name    TEXT NOT NULL,
    spec_json        TEXT NOT NULL,
    status           TEXT NOT NULL,
    mode             TEXT NOT NULL DEFAULT 'load',
    env              TEXT NOT NULL DEFAULT '',
    planned_vus      INTEGER NOT NULL DEFAULT 0,
    planned_rps      INTEGER NOT NULL DEFAULT 0,
    agent_count      INTEGER NOT NULL DEFAULT 0,
    conclusion       TEXT NOT NULL DEFAULT '',
    baseline_run_id  TEXT NOT NULL DEFAULT '',
    triggered_by     TEXT NOT NULL DEFAULT 'ui',
    error            TEXT NOT NULL DEFAULT '',
    created_at       TEXT NOT NULL,
    started_at       TEXT NOT NULL DEFAULT '',
    ended_at         TEXT NOT NULL DEFAULT ''
);
INSERT INTO test_run (id, scenario_id, scenario_name, spec_json, status, created_at)
VALUES ('run_old', 'scn_old', '老执行', '{}', 'completed', '2026-12-01T00:00:00Z');
`)
	if err != nil {
		t.Fatalf("create old table: %v", err)
	}
	_ = raw.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	ctx := context.Background()
	old, err := s.GetRun(ctx, "run_old")
	if err != nil {
		t.Fatalf("读出老执行: %v", err)
	}
	// 老数据没有归属人，只能是 unknown——不能是空串，否则按人统计会把它算进「空 actor」。
	if old.Actor != "unknown" {
		t.Fatalf("老执行的 actor = %q，应为 unknown", old.Actor)
	}

	if err := s.CreateRun(ctx, &Run{ID: "run_new", ScenarioID: "scn_old", Actor: "alice"}); err != nil {
		t.Fatalf("新执行落库: %v", err)
	}
	got, err := s.GetRun(ctx, "run_new")
	if err != nil {
		t.Fatalf("读出新执行: %v", err)
	}
	if got.Actor != "alice" {
		t.Fatalf("actor 没存住: %q", got.Actor)
	}
}

// TestCountRunsByActor 按人统计只数自己的人。
func TestCountRunsByActor(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	mk := func(id, actor string, status RunStatus, created string) {
		r := &Run{ID: id, ScenarioID: "scn_a", Actor: actor, Status: status}
		if err := s.CreateRun(ctx, r); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		// created_at 由 CreateRun 填当前时间，这里需要固定值，直接改回去。
		if _, err := s.DB().ExecContext(ctx, `UPDATE test_run SET created_at=? WHERE id=?`, created, id); err != nil {
			t.Fatalf("backdate %s: %v", id, err)
		}
	}

	mk("run_1", "alice", RunRunning, "2026-12-09T01:00:00Z")
	mk("run_2", "alice", RunCompleted, "2026-12-08T01:00:00Z") // 昨天，不算今天
	mk("run_3", "bob", RunRunning, "2026-12-09T02:00:00Z")

	activeAlice, err := s.CountActiveRunsByActor(ctx, "alice")
	if err != nil || activeAlice != 1 {
		t.Fatalf("alice 进行中 = %d err = %v", activeAlice, err)
	}
	activeBob, _ := s.CountActiveRunsByActor(ctx, "bob")
	if activeBob != 1 {
		t.Fatalf("bob 进行中 = %d", activeBob)
	}
	if n, _ := s.CountActiveRunsByActor(ctx, "carol"); n != 0 {
		t.Fatalf("没跑过的人应为 0，得到 %d", n)
	}

	since := mustParse(t, "2026-12-09T00:00:00Z")
	if n, _ := s.CountRunsSinceByActor(ctx, "alice", since); n != 1 {
		t.Fatalf("alice 今天 = %d，应为 1（昨天那次不算）", n)
	}
	if n, _ := s.CountRunsSinceByActor(ctx, "bob", since); n != 1 {
		t.Fatalf("bob 今天 = %d", n)
	}
}

func mustParse(t *testing.T, s string) (out time.Time) {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("parse %s: %v", s, err)
	}
	return v
}
