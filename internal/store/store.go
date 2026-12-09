// Package store 提供 k6p 的持久化能力。
//
// 默认用 SQLite（modernc.org/sqlite，纯 Go 实现，无 CGO），开箱即跑；
// 生产环境可换 PostgreSQL，repository 方法按 SQL 标准写，只有少量方言差异。
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Store 是持久化入口。
type Store struct {
	db *sql.DB
}

// Open 打开数据库并执行迁移。dsn 为空时落在当前目录的 k6p.db。
func Open(dsn string) (*Store, error) {
	if dsn == "" {
		dsn = "k6p.db"
	}

	if !strings.HasPrefix(dsn, "file:") && dsn != ":memory:" {
		if dir := filepath.Dir(dsn); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("store: create data dir: %w", err)
			}
		}
		dsn = "file:" + dsn
	}
	if dsn != ":memory:" && !strings.Contains(dsn, "_pragma") {
		dsn += "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	// SQLite 同一时刻只允许一个写事务，连接数压到 1 反而更稳。
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("store: ping: %w", err)
	}

	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

// DB 暴露底层句柄，供测试或运维查询使用。
func (s *Store) DB() *sql.DB { return s.db }

const schema = `
CREATE TABLE IF NOT EXISTS scenario (
    id            TEXT PRIMARY KEY,
    project_id    TEXT NOT NULL DEFAULT 'default',
    name          TEXT NOT NULL,
    spec_json     TEXT NOT NULL,
    spec_version  INTEGER NOT NULL DEFAULT 1,
    mode          TEXT NOT NULL DEFAULT 'load',
    tags_json     TEXT NOT NULL DEFAULT '{}',
    created_at    TEXT NOT NULL,
    updated_at    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_scenario_project ON scenario(project_id, updated_at DESC);

CREATE TABLE IF NOT EXISTS test_run (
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
    -- actor 是「谁发起的」：与人手点、cron、CLI 无关，是人的身份。
    -- 按人配额和执行归属都靠它，老库由 migrate 补列。
    actor            TEXT NOT NULL DEFAULT 'unknown',
    -- project 是「这次执行算在哪个项目头上」：从场景继承，按项目配额靠它。
    project_id       TEXT NOT NULL DEFAULT 'default',
    -- shards 是发起时要了几个分片：排队中的执行还没建分片，重启后要靠这个数把它拉起来。
    shards           INTEGER NOT NULL DEFAULT 0,
    error            TEXT NOT NULL DEFAULT '',
    created_at       TEXT NOT NULL,
    started_at       TEXT NOT NULL DEFAULT '',
    ended_at         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_run_scenario ON test_run(scenario_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_run_status ON test_run(status);

CREATE TABLE IF NOT EXISTS test_run_shard (
    id            TEXT PRIMARY KEY,
    run_id        TEXT NOT NULL,
    seq           INTEGER NOT NULL DEFAULT 0,
    agent_id      TEXT NOT NULL DEFAULT '',
    segment       TEXT NOT NULL DEFAULT '',
    target        TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT 'pending',
    exit_code     INTEGER NOT NULL DEFAULT 0,
    summary_json  TEXT NOT NULL DEFAULT '',
    error         TEXT NOT NULL DEFAULT '',
    started_at    TEXT NOT NULL DEFAULT '',
    ended_at      TEXT NOT NULL DEFAULT '',
    -- pid / control_addr 只为崩溃恢复服务：控制面被 kill 后 k6 子进程还活着，
    -- 重启时靠这两个字段把残留进程找回来并停掉，否则它会继续打目标直到自身超时。
    pid           INTEGER NOT NULL DEFAULT 0,
    control_addr  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_shard_run ON test_run_shard(run_id, seq);

CREATE TABLE IF NOT EXISTS agent (
    id             TEXT PRIMARY KEY,
    hostname       TEXT NOT NULL DEFAULT '',
    labels_json    TEXT NOT NULL DEFAULT '{}',
    cpu_cores      INTEGER NOT NULL DEFAULT 0,
    mem_mb         INTEGER NOT NULL DEFAULT 0,
    net_mbps       INTEGER NOT NULL DEFAULT 0,
    max_vu         INTEGER NOT NULL DEFAULT 0,
    k6_versions    TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL DEFAULT 'online',
    last_heartbeat TEXT NOT NULL DEFAULT '',
    registered_at  TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS insight (
    id          TEXT PRIMARY KEY,
    run_id      TEXT NOT NULL,
    type        TEXT NOT NULL,
    severity    TEXT NOT NULL DEFAULT 'info',
    title       TEXT NOT NULL DEFAULT '',
    detail      TEXT NOT NULL DEFAULT '',
    offset_sec  INTEGER NOT NULL DEFAULT 0,
    created_at  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_insight_run ON insight(run_id);

CREATE TABLE IF NOT EXISTS audit (
    id         TEXT PRIMARY KEY,
    actor      TEXT NOT NULL DEFAULT '',
    action     TEXT NOT NULL DEFAULT '',
    target     TEXT NOT NULL DEFAULT '',
    detail     TEXT NOT NULL DEFAULT '',
    ip         TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audit_created ON audit(created_at DESC);

-- run_sample 存一整条时间线：既有客户端侧（rps/p95），也有服务端 Prometheus 采样。
-- 客户端点的 name 加 client. 前缀，便于在同一张表里按时间对齐。
CREATE TABLE IF NOT EXISTS run_sample (
    run_id     TEXT NOT NULL,
    series     TEXT NOT NULL,
    ts_ms      INTEGER NOT NULL,
    value      REAL NOT NULL,
    unit       TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (run_id, series, ts_ms)
);
CREATE INDEX IF NOT EXISTS idx_sample_run ON run_sample(run_id, ts_ms);
-- 定时执行：一条场景 + 一个 cron 表达式。next_run_at 由控制面算好写进来，
-- 调度循环只做「谁过期了」这一件事，不需要在每次心跳里重新解析表达式。
CREATE TABLE IF NOT EXISTS schedule (
    id            TEXT PRIMARY KEY,
    scenario_id   TEXT NOT NULL,
    cron          TEXT NOT NULL,
    shards        INTEGER NOT NULL DEFAULT 2,
    base_url      TEXT NOT NULL DEFAULT '',
    triggered_by  TEXT NOT NULL DEFAULT 'schedule',
    enabled       INTEGER NOT NULL DEFAULT 1,
    last_run_at   TEXT NOT NULL DEFAULT '',
    next_run_at   TEXT NOT NULL,
    created_at    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_schedule_next ON schedule(enabled, next_run_at);
-- project 是把「哪套系统」变成可查对象的目录表。场景与执行仍然只存字符串 project_id：
-- 项目改名不该改历史，项目被引用了就不许删（删除保护在 API 层查用量）。
-- 场景修订：每次保存留一份完整快照。改了什么可以两份算 diff，
-- 但「当时完整的脚本是什么样」只能靠快照。
CREATE TABLE IF NOT EXISTS scenario_revision (
    scenario_id TEXT NOT NULL,
    rev         INTEGER NOT NULL,
    name        TEXT NOT NULL DEFAULT '',
    spec_json   TEXT NOT NULL,
    actor       TEXT NOT NULL DEFAULT '',
    note        TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL,
    PRIMARY KEY (scenario_id, rev)
);

-- project_member 是「谁能在哪个项目里干活」。角色三档，包含关系：
-- owner 管人，editor 改脚本和发起执行，viewer 只能看。
CREATE TABLE IF NOT EXISTS project_member (
    project_id  TEXT NOT NULL,
    actor       TEXT NOT NULL,
    role        TEXT NOT NULL DEFAULT 'viewer',
    created_at  TEXT NOT NULL,
    PRIMARY KEY (project_id, actor)
);
CREATE INDEX IF NOT EXISTS idx_member_actor ON project_member(actor);
CREATE INDEX IF NOT EXISTS idx_member_project ON project_member(project_id, role);

CREATE TABLE IF NOT EXISTS project (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL DEFAULT '',
    description TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL,
    updated_at  TEXT NOT NULL
);

-- user 是「人」本身：密码派生值、是否管理员。actor 这个名字贯穿全库
-- （执行归属、项目成员、审计），账号名直接复用它，不为身份再造一套命名。
CREATE TABLE IF NOT EXISTS user (
    actor         TEXT PRIMARY KEY,
    pass          TEXT NOT NULL,
    admin         INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT NOT NULL,
    last_login_at TEXT NOT NULL DEFAULT ''
);

-- session 只存令牌的 SHA-256：库被拖走，里面的字符串也不能直接拿去登录。
CREATE TABLE IF NOT EXISTS session (
    token_hash   TEXT PRIMARY KEY,
    actor        TEXT NOT NULL,
    created_at   TEXT NOT NULL,
    expires_at   TEXT NOT NULL,
    last_seen_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_session_actor ON session(actor);
CREATE INDEX IF NOT EXISTS idx_session_expires ON session(expires_at);
`

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("store: migrate: %w", err)
	}
	// CREATE TABLE IF NOT EXISTS 只能覆盖新库；老库新增的列要单独补。
	// 按「缺什么补什么」做，重复启动是幂等的。
	added := map[string][]string{
		"test_run": {
			`actor TEXT NOT NULL DEFAULT 'unknown'`,
			`project_id TEXT NOT NULL DEFAULT 'default'`,
			`shards INTEGER NOT NULL DEFAULT 0`,
		},
		"test_run_shard": {
			`pid INTEGER NOT NULL DEFAULT 0`,
			`control_addr TEXT NOT NULL DEFAULT ''`,
		},
	}
	for table, cols := range added {
		have, err := s.columns(ctx, table)
		if err != nil {
			return err
		}
		for _, col := range cols {
			name := strings.Fields(col)[0]
			if have[name] {
				continue
			}
			if _, err := s.db.ExecContext(ctx, `ALTER TABLE `+table+` ADD COLUMN `+col); err != nil {
				return fmt.Errorf("store: add column %s.%s: %w", table, name, err)
			}
		}
	}
	// 建在补列之后的索引：老库还没 project_id 时先建会报「no such column」，
	// 而 schema 里的索引在同一条 Exec 里建，老库上必然失败。
	late := []string{
		`CREATE INDEX IF NOT EXISTS idx_run_project ON test_run(project_id, created_at DESC)`,
	}
	for _, stmt := range late {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: migrate: %w", err)
		}
	}
	return nil
}

// columns 返回某张表已有的列名。
func (s *Store) columns(ctx context.Context, table string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return nil, fmt.Errorf("store: table_info %s: %w", table, err)
	}
	defer rows.Close()

	out := map[string]bool{}
	for rows.Next() {
		var (
			cid       int
			name, typ string
			notnull   int
			dflt      any
			pk        int
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------- helpers

const timeLayout = time.RFC3339Nano

func nowString() string { return time.Now().UTC().Format(timeLayout) }

func timeString(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(timeLayout)
}

func timeStringPtr(t *time.Time) string {
	if t == nil {
		return ""
	}
	return timeString(*t)
}

func parseTime(s string) *time.Time {
	if s == "" {
		return nil
	}
	t, err := time.Parse(timeLayout, s)
	if err != nil {
		return nil
	}
	return &t
}

// NewID 生成短 ID，前缀便于人眼区分实体类型。
func NewID(prefix string) string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%s%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b)
}

func marshalJSON(v any, fallback string) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fallback
	}
	return string(b)
}

func unmarshalJSON(s string, v any) {
	if s == "" {
		return
	}
	_ = json.Unmarshal([]byte(s), v)
}
