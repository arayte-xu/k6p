package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// ---------------------------------------------------------------- scenario

const scenarioCols = `id, project_id, name, spec_json, spec_version, mode, tags_json, created_at, updated_at`

// CreateScenario 新建场景。
func (s *Store) CreateScenario(ctx context.Context, sc *Scenario) error {
	if sc.ID == "" {
		sc.ID = NewID("scn")
	}
	now := time.Now().UTC()
	if sc.CreatedAt.IsZero() {
		sc.CreatedAt = now
	}
	sc.UpdatedAt = now
	if sc.ProjectID == "" {
		sc.ProjectID = "default"
	}
	if sc.SpecVersion == 0 {
		sc.SpecVersion = 1
	}
	if sc.Name == "" {
		sc.Name = sc.Spec.Name
	}
	if sc.Mode == "" {
		sc.Mode = string(sc.Spec.Mode)
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO scenario (`+scenarioCols+`) VALUES (?,?,?,?,?,?,?,?,?)`,
		sc.ID, sc.ProjectID, sc.Name, marshalJSON(sc.Spec, "{}"), sc.SpecVersion, sc.Mode,
		marshalJSON(sc.Tags, "{}"), timeString(sc.CreatedAt), timeString(sc.UpdatedAt))
	if err != nil {
		return fmt.Errorf("store: create scenario: %w", err)
	}
	return nil
}

// UpdateScenario 覆盖场景内容并递增版本号。
func (s *Store) UpdateScenario(ctx context.Context, sc *Scenario) error {
	sc.SpecVersion++
	sc.UpdatedAt = time.Now().UTC()
	_, err := s.db.ExecContext(ctx,
		`UPDATE scenario SET name=?, spec_json=?, spec_version=?, mode=?, tags_json=?, updated_at=? WHERE id=?`,
		sc.Name, marshalJSON(sc.Spec, "{}"), sc.SpecVersion, sc.Mode, marshalJSON(sc.Tags, "{}"),
		timeString(sc.UpdatedAt), sc.ID)
	if err != nil {
		return fmt.Errorf("store: update scenario: %w", err)
	}
	return nil
}

// GetScenario 按 ID 取场景。
func (s *Store) GetScenario(ctx context.Context, id string) (*Scenario, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+scenarioCols+` FROM scenario WHERE id=?`, id)
	return scanScenario(row)
}

// ListScenarios 列出场景，按更新时间倒序。
func (s *Store) ListScenarios(ctx context.Context, limit int) ([]Scenario, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+scenarioCols+` FROM scenario ORDER BY updated_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list scenarios: %w", err)
	}
	defer rows.Close()

	out := make([]Scenario, 0, 16)
	for rows.Next() {
		sc, err := scanScenario(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sc)
	}
	return out, rows.Err()
}

// DeleteScenario 删除场景（历史执行保留）。
func (s *Store) DeleteScenario(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM scenario WHERE id=?`, id)
	return err
}

func scanScenario(row interface{ Scan(...any) error }) (*Scenario, error) {
	var sc Scenario
	var specJSON, tagsJSON, created, updated string
	err := row.Scan(&sc.ID, &sc.ProjectID, &sc.Name, &specJSON, &sc.SpecVersion, &sc.Mode, &tagsJSON, &created, &updated)
	if err != nil {
		return nil, err
	}
	unmarshalJSON(specJSON, &sc.Spec)
	unmarshalJSON(tagsJSON, &sc.Tags)
	if t := parseTime(created); t != nil {
		sc.CreatedAt = *t
	}
	if t := parseTime(updated); t != nil {
		sc.UpdatedAt = *t
	}
	return &sc, nil
}

// ---------------------------------------------------------------- run

const runCols = `id, scenario_id, scenario_name, spec_json, status, mode, env, planned_vus, planned_rps,
	agent_count, conclusion, baseline_run_id, triggered_by, error, created_at, started_at, ended_at`

// CreateRun 落一条执行记录。
func (s *Store) CreateRun(ctx context.Context, r *Run) error {
	if r.ID == "" {
		r.ID = NewID("run")
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	if r.Status == "" {
		r.Status = RunPending
	}
	if r.TriggeredBy == "" {
		r.TriggeredBy = "ui"
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO test_run (`+runCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.ScenarioID, r.ScenarioName, marshalJSON(r.Spec, "{}"), string(r.Status), r.Mode, r.Env,
		r.PlannedVUs, r.PlannedRPS, r.AgentCount, r.Conclusion, r.BaselineRunID, r.TriggeredBy, r.Error,
		timeString(r.CreatedAt), "", "")
	if err != nil {
		return fmt.Errorf("store: create run: %w", err)
	}
	return nil
}

// GetRun 按 ID 取执行。
func (s *Store) GetRun(ctx context.Context, id string) (*Run, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+runCols+` FROM test_run WHERE id=?`, id)
	return scanRun(row)
}

// ListRuns 列出执行，可按场景过滤。
func (s *Store) ListRuns(ctx context.Context, scenarioID string, limit int) ([]Run, error) {
	if limit <= 0 {
		limit = 100
	}
	var (
		rows *sql.Rows
		err  error
	)
	if scenarioID == "" {
		rows, err = s.db.QueryContext(ctx, `SELECT `+runCols+` FROM test_run ORDER BY created_at DESC LIMIT ?`, limit)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT `+runCols+` FROM test_run WHERE scenario_id=? ORDER BY created_at DESC LIMIT ?`, scenarioID, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("store: list runs: %w", err)
	}
	defer rows.Close()

	out := make([]Run, 0, 16)
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// SetRunStatus 迁移状态并记录时间与错误。
func (s *Store) SetRunStatus(ctx context.Context, id string, status RunStatus, errMsg string) error {
	now := timeString(time.Now().UTC())
	switch status {
	case RunRunning:
		_, err := s.db.ExecContext(ctx,
			`UPDATE test_run SET status=?, error=?, started_at=CASE WHEN started_at='' THEN ? ELSE started_at END WHERE id=?`,
			string(status), errMsg, now, id)
		return err
	case RunCompleted, RunFailed, RunSyncFailed, RunAborted, RunOrphaned:
		_, err := s.db.ExecContext(ctx,
			`UPDATE test_run SET status=?, error=?, ended_at=? WHERE id=?`, string(status), errMsg, now, id)
		return err
	default:
		_, err := s.db.ExecContext(ctx, `UPDATE test_run SET status=?, error=? WHERE id=?`, string(status), errMsg, id)
		return err
	}
}

// SetRunConclusion 写入结论与分片信息。
func (s *Store) SetRunConclusion(ctx context.Context, id, conclusion string, agentCount int) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE test_run SET conclusion=?, agent_count=? WHERE id=?`, conclusion, agentCount, id)
	return err
}

// SetRunBaseline 记录对比基线。
func (s *Store) SetRunBaseline(ctx context.Context, id, baselineID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE test_run SET baseline_run_id=? WHERE id=?`, baselineID, id)
	return err
}

// ListActiveRuns 返回所有非终态执行，用于控制面重启后的接管。
func (s *Store) ListActiveRuns(ctx context.Context) ([]Run, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runCols+` FROM test_run WHERE status NOT IN ('completed','failed','sync_failed','aborted','orphaned')
		 ORDER BY created_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("store: list active runs: %w", err)
	}
	defer rows.Close()

	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func scanRun(row interface{ Scan(...any) error }) (*Run, error) {
	var (
		r        Run
		specJSON string
		status   string
		created  string
		started  string
		ended    string
	)
	err := row.Scan(&r.ID, &r.ScenarioID, &r.ScenarioName, &specJSON, &status, &r.Mode, &r.Env,
		&r.PlannedVUs, &r.PlannedRPS, &r.AgentCount, &r.Conclusion, &r.BaselineRunID, &r.TriggeredBy,
		&r.Error, &created, &started, &ended)
	if err != nil {
		return nil, err
	}
	unmarshalJSON(specJSON, &r.Spec)
	r.Status = RunStatus(status)
	if t := parseTime(created); t != nil {
		r.CreatedAt = *t
	}
	r.StartedAt = parseTime(started)
	r.EndedAt = parseTime(ended)
	return &r, nil
}

// ---------------------------------------------------------------- shard

const shardCols = `id, run_id, seq, agent_id, segment, target, status, exit_code, summary_json, error, started_at, ended_at, pid, control_addr`

// CreateShards 批量写入分片计划。
func (s *Store) CreateShards(ctx context.Context, shards []Shard) error {
	if len(shards) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `INSERT INTO test_run_shard (`+shardCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, sh := range shards {
		if sh.ID == "" {
			sh.ID = NewID("shd")
		}
		if sh.Status == "" {
			sh.Status = "pending"
		}
		if _, err := stmt.ExecContext(ctx, sh.ID, sh.RunID, sh.Seq, sh.AgentID, sh.Segment, sh.Target,
			sh.Status, sh.ExitCode, sh.SummaryJSON, sh.Error, timeStringPtr(sh.StartedAt), timeStringPtr(sh.EndedAt),
			sh.PID, sh.ControlAddr); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListShards 取某次执行的全部分片。
func (s *Store) ListShards(ctx context.Context, runID string) ([]Shard, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+shardCols+` FROM test_run_shard WHERE run_id=? ORDER BY seq`, runID)
	if err != nil {
		return nil, fmt.Errorf("store: list shards: %w", err)
	}
	defer rows.Close()

	var out []Shard
	for rows.Next() {
		var (
			sh             Shard
			started, ended string
		)
		if err := rows.Scan(&sh.ID, &sh.RunID, &sh.Seq, &sh.AgentID, &sh.Segment, &sh.Target,
			&sh.Status, &sh.ExitCode, &sh.SummaryJSON, &sh.Error, &started, &ended,
			&sh.PID, &sh.ControlAddr); err != nil {
			return nil, err
		}
		sh.StartedAt = parseTime(started)
		sh.EndedAt = parseTime(ended)
		out = append(out, sh)
	}
	return out, rows.Err()
}

// UpdateShard 更新分片结果。
func (s *Store) UpdateShard(ctx context.Context, sh *Shard) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE test_run_shard SET agent_id=?, status=?, exit_code=?, summary_json=?, error=?, started_at=?, ended_at=?,
		   pid=?, control_addr=? WHERE id=?`,
		sh.AgentID, sh.Status, sh.ExitCode, sh.SummaryJSON, sh.Error, timeStringPtr(sh.StartedAt), timeStringPtr(sh.EndedAt),
		sh.PID, sh.ControlAddr, sh.ID)
	if err != nil {
		return fmt.Errorf("store: update shard: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------- agent

const agentCols = `id, hostname, labels_json, cpu_cores, mem_mb, net_mbps, max_vu, k6_versions, status, last_heartbeat, registered_at`

// UpsertAgent 注册或更新 Agent 心跳。
func (s *Store) UpsertAgent(ctx context.Context, a *Agent) error {
	if a.ID == "" {
		a.ID = NewID("agt")
	}
	now := time.Now().UTC()
	if a.RegisteredAt.IsZero() {
		a.RegisteredAt = now
	}
	a.LastHeartbeat = now
	if a.Status == "" {
		a.Status = "online"
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO agent (`+agentCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(id) DO UPDATE SET hostname=excluded.hostname, labels_json=excluded.labels_json,
		   cpu_cores=excluded.cpu_cores, mem_mb=excluded.mem_mb, net_mbps=excluded.net_mbps,
		   max_vu=excluded.max_vu, k6_versions=excluded.k6_versions, status=excluded.status,
		   last_heartbeat=excluded.last_heartbeat`,
		a.ID, a.Hostname, marshalJSON(a.Labels, "{}"), a.CPUCores, a.MemMB, a.NetMbps, a.MaxVU,
		strings.Join(a.K6Versions, ","), a.Status, timeString(a.LastHeartbeat), timeString(a.RegisteredAt))
	if err != nil {
		return fmt.Errorf("store: upsert agent: %w", err)
	}
	return nil
}

// GetAgent 按 ID 取 Agent。
func (s *Store) GetAgent(ctx context.Context, id string) (*Agent, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+agentCols+` FROM agent WHERE id=?`, id)
	return scanAgent(row)
}

// ListAgents 列出全部 Agent。
func (s *Store) ListAgents(ctx context.Context) ([]Agent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+agentCols+` FROM agent ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("store: list agents: %w", err)
	}
	defer rows.Close()

	var out []Agent
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

func scanAgent(row interface{ Scan(...any) error }) (*Agent, error) {
	var (
		a              Agent
		labels, vers   string
		hb, registered string
	)
	err := row.Scan(&a.ID, &a.Hostname, &labels, &a.CPUCores, &a.MemMB, &a.NetMbps, &a.MaxVU,
		&vers, &a.Status, &hb, &registered)
	if err != nil {
		return nil, err
	}
	unmarshalJSON(labels, &a.Labels)
	if vers != "" {
		a.K6Versions = strings.Split(vers, ",")
	}
	if t := parseTime(hb); t != nil {
		a.LastHeartbeat = *t
	}
	if t := parseTime(registered); t != nil {
		a.RegisteredAt = *t
	}
	return &a, nil
}

// ---------------------------------------------------------------- insight & audit

// AddInsight 记录一条运行时洞察。
func (s *Store) AddInsight(ctx context.Context, in *Insight) error {
	if in.ID == "" {
		in.ID = NewID("ins")
	}
	if in.CreatedAt.IsZero() {
		in.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO insight (id, run_id, type, severity, title, detail, offset_sec, created_at) VALUES (?,?,?,?,?,?,?,?)`,
		in.ID, in.RunID, in.Type, in.Severity, in.Title, in.Detail, in.OffsetSec, timeString(in.CreatedAt))
	return err
}

// ListInsights 取某次执行的洞察，按时间偏移排序。
func (s *Store) ListInsights(ctx context.Context, runID string) ([]Insight, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, run_id, type, severity, title, detail, offset_sec, created_at FROM insight
		 WHERE run_id=? ORDER BY offset_sec`, runID)
	if err != nil {
		return nil, fmt.Errorf("store: list insights: %w", err)
	}
	defer rows.Close()

	var out []Insight
	for rows.Next() {
		var in Insight
		var created string
		if err := rows.Scan(&in.ID, &in.RunID, &in.Type, &in.Severity, &in.Title, &in.Detail, &in.OffsetSec, &created); err != nil {
			return nil, err
		}
		if t := parseTime(created); t != nil {
			in.CreatedAt = *t
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// AddAudit 记录一条审计。
func (s *Store) AddAudit(ctx context.Context, a *Audit) error {
	if a.ID == "" {
		a.ID = NewID("aud")
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO audit (id, actor, action, target, detail, ip, created_at) VALUES (?,?,?,?,?,?,?)`,
		a.ID, a.Actor, a.Action, a.Target, a.Detail, a.IP, timeString(a.CreatedAt))
	return err
}

// ListAudit 取最近的审计记录。
func (s *Store) ListAudit(ctx context.Context, limit int) ([]Audit, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, actor, action, target, detail, ip, created_at FROM audit ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list audit: %w", err)
	}
	defer rows.Close()

	var out []Audit
	for rows.Next() {
		var a Audit
		var created string
		if err := rows.Scan(&a.ID, &a.Actor, &a.Action, &a.Target, &a.Detail, &a.IP, &created); err != nil {
			return nil, err
		}
		if t := parseTime(created); t != nil {
			a.CreatedAt = *t
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CountRunsSince 统计 since 之后创建的执行数（配额用「今天第几次」）。
func (s *Store) CountRunsSince(ctx context.Context, since time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM test_run WHERE created_at >= ?`, since.UTC().Format(time.RFC3339Nano)).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count runs since: %w", err)
	}
	return n, nil
}

// Stats 返回首页需要的几个计数。
func (s *Store) Stats(ctx context.Context) (map[string]int, error) {
	out := map[string]int{}
	queries := map[string]string{
		"scenarios": `SELECT COUNT(*) FROM scenario`,
		"runs":      `SELECT COUNT(*) FROM test_run`,
		"agents":    `SELECT COUNT(*) FROM agent`,
	}
	for k, q := range queries {
		var n int
		if err := s.db.QueryRowContext(ctx, q).Scan(&n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	var passed, failed int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM test_run WHERE conclusion='pass'`).Scan(&passed); err == nil {
		out["passed"] = passed
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM test_run WHERE conclusion='fail'`).Scan(&failed); err == nil {
		out["failed"] = failed
	}
	return out, nil
}
