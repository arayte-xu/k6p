package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// 老库没有 pid / control_addr 两列，Open 时必须补上，否则读写分片直接报错。
func TestMigrateAddsShardRuntimeColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")

	// 按上一版的 schema 手工建库。
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := raw.Exec(`
CREATE TABLE test_run_shard (
    id TEXT PRIMARY KEY, run_id TEXT NOT NULL, seq INTEGER NOT NULL DEFAULT 0,
    agent_id TEXT NOT NULL DEFAULT '', segment TEXT NOT NULL DEFAULT '',
    target TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'pending',
    exit_code INTEGER NOT NULL DEFAULT 0, summary_json TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '', started_at TEXT NOT NULL DEFAULT '',
    ended_at TEXT NOT NULL DEFAULT ''
);
INSERT INTO test_run_shard (id, run_id, seq, status) VALUES ('shd_old','run_old',0,'running');`); err != nil {
		t.Fatalf("create old schema: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("open store on old db: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	shards, err := st.ListShards(ctx, "run_old")
	if err != nil {
		t.Fatalf("list shards: %v", err)
	}
	if len(shards) != 1 {
		t.Fatalf("shards = %d, want 1", len(shards))
	}
	if shards[0].PID != 0 || shards[0].ControlAddr != "" {
		t.Errorf("old row should default to zero values, got pid=%d addr=%q", shards[0].PID, shards[0].ControlAddr)
	}

	// 补出来的列要能正常写。
	shards[0].PID = 4321
	shards[0].ControlAddr = "http://127.0.0.1:6565"
	if err := st.UpdateShard(ctx, &shards[0]); err != nil {
		t.Fatalf("update shard: %v", err)
	}
	back, _ := st.ListShards(ctx, "run_old")
	if back[0].PID != 4321 || back[0].ControlAddr != "http://127.0.0.1:6565" {
		t.Errorf("roundtrip = pid %d addr %q", back[0].PID, back[0].ControlAddr)
	}

	// 重复 Open 必须幂等，不能因为列已存在而失败。
	st2, err := Open(path)
	if err != nil {
		t.Fatalf("re-open: %v", err)
	}
	_ = st2.Close()
}
