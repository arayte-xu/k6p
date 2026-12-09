package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// TestProjectColumnOnOldDB 老库（第 35 章那一版，有 actor 没有 project_id）升级之后，
// 老执行要落在 default 项目里，新执行的项目要存得住。
func TestProjectColumnOnOldDB(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.db")

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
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
    actor            TEXT NOT NULL DEFAULT 'unknown',
    error            TEXT NOT NULL DEFAULT '',
    created_at       TEXT NOT NULL,
    started_at       TEXT NOT NULL DEFAULT '',
    ended_at         TEXT NOT NULL DEFAULT ''
);
INSERT INTO test_run (id, scenario_id, scenario_name, spec_json, status, actor, created_at)
VALUES ('run_old', 'scn_old', '老执行', '{}', 'completed', 'alice', '2026-12-01T00:00:00Z');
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
	// 老执行当时没有项目这个概念，落在 default 比落在空串好：
	// 空串会让「按项目统计」漏掉它们，而它们确实来自那个不区分项目的年代。
	if old.ProjectID != "default" {
		t.Fatalf("老执行的 project = %q，应为 default", old.ProjectID)
	}

	if err := s.CreateRun(ctx, &Run{ID: "run_new", ScenarioID: "scn_old", ProjectID: "checkout"}); err != nil {
		t.Fatalf("新执行落库: %v", err)
	}
	got, err := s.GetRun(ctx, "run_new")
	if err != nil {
		t.Fatalf("读出新执行: %v", err)
	}
	if got.ProjectID != "checkout" {
		t.Fatalf("project 没存住: %q", got.ProjectID)
	}
}

// TestCountRunsByProject 按项目统计只数这个项目的。
func TestCountRunsByProject(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	mk := func(id, project string, status RunStatus, created string) {
		if err := s.CreateRun(ctx, &Run{ID: id, ScenarioID: "scn_a", ProjectID: project, Status: status}); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		if _, err := s.DB().ExecContext(ctx, `UPDATE test_run SET created_at=? WHERE id=?`, created, id); err != nil {
			t.Fatalf("backdate %s: %v", id, err)
		}
	}

	mk("run_1", "checkout", RunRunning, "2026-12-09T01:00:00Z")
	mk("run_2", "checkout", RunCompleted, "2026-12-08T01:00:00Z") // 昨天
	mk("run_3", "search", RunRunning, "2026-12-09T02:00:00Z")

	if n, err := s.CountActiveRunsByProject(ctx, "checkout"); err != nil || n != 1 {
		t.Fatalf("checkout 进行中 = %d err = %v", n, err)
	}
	if n, _ := s.CountActiveRunsByProject(ctx, "search"); n != 1 {
		t.Fatalf("search 进行中 = %d", n)
	}
	if n, _ := s.CountActiveRunsByProject(ctx, "pay"); n != 0 {
		t.Fatalf("没跑过的项目应为 0，得到 %d", n)
	}

	since := mustParse(t, "2026-12-09T00:00:00Z")
	if n, _ := s.CountRunsSinceByProject(ctx, "checkout", since); n != 1 {
		t.Fatalf("checkout 今天 = %d，应为 1", n)
	}
}
