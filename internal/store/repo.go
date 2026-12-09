package store

import (
	"context"
	"database/sql"
	"errors"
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
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin create scenario: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO scenario (`+scenarioCols+`) VALUES (?,?,?,?,?,?,?,?,?)`,
		sc.ID, sc.ProjectID, sc.Name, marshalJSON(sc.Spec, "{}"), sc.SpecVersion, sc.Mode,
		marshalJSON(sc.Tags, "{}"), timeString(sc.CreatedAt), timeString(sc.UpdatedAt)); err != nil {
		return fmt.Errorf("store: create scenario: %w", err)
	}
	// 新建也记一版：否则第一次修改就没有可比的基线。
	if err := recordRevisionTx(ctx, tx, sc, sc.RevisionActor, sc.RevisionNote); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateScenario 覆盖场景内容并递增版本号。
func (s *Store) UpdateScenario(ctx context.Context, sc *Scenario) error {
	sc.SpecVersion++
	sc.UpdatedAt = time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin update scenario: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE scenario SET name=?, spec_json=?, spec_version=?, mode=?, tags_json=?, updated_at=? WHERE id=?`,
		sc.Name, marshalJSON(sc.Spec, "{}"), sc.SpecVersion, sc.Mode, marshalJSON(sc.Tags, "{}"),
		timeString(sc.UpdatedAt), sc.ID)
	if err != nil {
		return fmt.Errorf("store: update scenario: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// 不存在的场景不能留下孤儿修订（那是「改了一个不存在的东西」的痕迹）。
		return ErrNotFound
	}
	if err := recordRevisionTx(ctx, tx, sc, sc.RevisionActor, sc.RevisionNote); err != nil {
		return err
	}
	return tx.Commit()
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
	agent_count, conclusion, baseline_run_id, triggered_by, actor, error, created_at, started_at, ended_at,
	project_id, shards`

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
	if r.Actor == "" {
		r.Actor = "unknown"
	}
	if r.ProjectID == "" {
		r.ProjectID = "default"
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO test_run (`+runCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.ScenarioID, r.ScenarioName, marshalJSON(r.Spec, "{}"), string(r.Status), r.Mode, r.Env,
		r.PlannedVUs, r.PlannedRPS, r.AgentCount, r.Conclusion, r.BaselineRunID, r.TriggeredBy, r.Actor, r.Error,
		timeString(r.CreatedAt), "", "", r.ProjectID, r.Shards)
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

// LastCompletedRun 取某场景最近一次「跑完了」的执行。
//
// 放置回填用它：有一次完整的实测，就能把「一个请求多大」从猜变成量。
// 只看 completed——aborted 是熔断停下的，那次跑的是逐渐变坏的负载，
// 拿它回填会把下一次的带宽需求高估成异常值。
func (s *Store) LastCompletedRun(ctx context.Context, scenarioID string) (*Run, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+runCols+` FROM test_run
		 WHERE scenario_id = ? AND status = ?
		 ORDER BY created_at DESC LIMIT 1`, scenarioID, string(RunCompleted))
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: last completed run: %w", err)
	}
	return r, nil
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

// ListQueuedRuns 按进队顺序返回排队中的执行（先来先跑）。
//
// 用 created_at 排序而不是单独存一个入队时间：排队就是「这条执行从建出来到现在还没开始」，
// 入队时刻本来就等于创建时刻，多存一列只多一处能对不上的地方。
func (s *Store) ListQueuedRuns(ctx context.Context, limit int) ([]Run, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runCols+` FROM test_run WHERE status = ? ORDER BY created_at ASC, id ASC LIMIT ?`,
		string(RunQueued), limit)
	if err != nil {
		return nil, fmt.Errorf("store: list queued runs: %w", err)
	}
	defer rows.Close()

	out := make([]Run, 0, 8)
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// ReserveQueuedRun 把一条还在排队的执行原子地占下来。
//
// 为什么要这一步：排队中的执行按设计不占「进行中」额度，而配额检查读的就是库里的
// 状态。检查完到真正开跑之间，如果库里还写着 queued，下一轮（甚至同一轮的下一条）
// 会再看到「空位」——一次扫队就能把 N 条一起放行。
//
// 占位是把状态从 queued 直接翻到 provisioning：谁翻成功谁负责起它，翻不到
// （false）说明这条已经被别处处理过（同轮重复、被取消），调用方跳过即可。
// 顺带把「排队中：…」那句原因清掉，状态不该停在「已开始但还写着排队」。
func (s *Store) ReserveQueuedRun(ctx context.Context, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE test_run SET status = ?, error = '' WHERE id = ? AND status = ?`,
		string(RunProvisioning), id, string(RunQueued))
	if err != nil {
		return false, fmt.Errorf("store: reserve queued run: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("store: reserve queued run: %w", err)
	}
	return n == 1, nil
}

// CountQueuedAhead 返回某条排队中的执行前面还有多少个在排队。
//
// 只数队列本身，不数正在跑的执行：正在跑的要等多久是估算，排队位置是可数的。
// 位置给 0 表示它不在队列里（已经开始或不存在）。
func (s *Store) CountQueuedAhead(ctx context.Context, runID string) (int, error) {
	var created, id string
	err := s.db.QueryRowContext(ctx,
		`SELECT created_at, id FROM test_run WHERE id = ? AND status = ?`, runID, string(RunQueued)).Scan(&created, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("store: count queued ahead: %w", err)
	}
	var n int
	err = s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM test_run WHERE status = ? AND (created_at < ? OR (created_at = ? AND id < ?))`,
		string(RunQueued), created, created, id).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count queued ahead: %w", err)
	}
	return n, nil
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

// ListActiveRuns 返回所有「在算力上占着槽位」的执行，用于配额计数和控制面重启后的接管。
//
// queued 不在其中：排队的执行一分负载都没发出去，占着配额会让队列自己把自己锁死；
// 重启接管也不该把它当残留进程清理——它连分片都还没建。队列另有 ListQueuedRuns。
func (s *Store) ListActiveRuns(ctx context.Context) ([]Run, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runCols+` FROM test_run
		 WHERE status NOT IN ('completed','failed','sync_failed','aborted','orphaned','queued')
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

// CountActiveRunsByActor 数某个人当前有几个执行在跑。
//
// 按人的配额要用它：全局上限回答「平台能不能再吃下一次」，
// 这个回答「这个人是不是已经把平台占住了」。
func (s *Store) CountActiveRunsByActor(ctx context.Context, actor string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM test_run
		 WHERE actor=? AND status NOT IN ('completed','failed','sync_failed','aborted','orphaned','queued')`,
		actor).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count active runs by actor: %w", err)
	}
	return n, nil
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
		&r.PlannedVUs, &r.PlannedRPS, &r.AgentCount, &r.Conclusion, &r.BaselineRunID, &r.TriggeredBy, &r.Actor,
		&r.Error, &created, &started, &ended, &r.ProjectID, &r.Shards)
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
//
// 故意不在 SQL 里比字符串：created_at 是 RFC3339Nano，小数位会被裁掉尾零，
// 于是 "…00Z" 和 "…00.5Z" 的字典序和时间序是反的，跨零点那半秒会算错。
// 执行表最多几千行，读出来在 Go 里比时间既准确又好读。
func (s *Store) CountRunsSince(ctx context.Context, since time.Time) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT created_at FROM test_run`)
	if err != nil {
		return 0, fmt.Errorf("store: count runs since: %w", err)
	}
	defer rows.Close()

	n := 0
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return 0, fmt.Errorf("store: count runs since: %w", err)
		}
		if t := parseTime(s); t != nil && !t.Before(since) {
			n++
		}
	}
	return n, rows.Err()
}

// CountActiveRunsByProject 数一个项目当前有几个执行在跑。
func (s *Store) CountActiveRunsByProject(ctx context.Context, project string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM test_run WHERE project_id=? AND status NOT IN ('completed','failed','sync_failed','aborted','orphaned','queued')`,
		project).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count active runs by project: %w", err)
	}
	return n, nil
}

// CountRunsSinceByProject 数一个项目从某时刻起发起过几次。
//
// 和按人那条一样读出来在 Go 侧比时间：created_at 是 RFC3339 字符串，
// 库里直接比字符串会被时区偏移坑到（+08:00 的 "2026-12-09T09:00" 排在 Z 的后面）。
func (s *Store) CountRunsSinceByProject(ctx context.Context, project string, since time.Time) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT created_at FROM test_run WHERE project_id=?`, project)
	if err != nil {
		return 0, fmt.Errorf("store: count runs since by project: %w", err)
	}
	defer rows.Close()

	n := 0
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return 0, fmt.Errorf("store: count runs since by project: %w", err)
		}
		if parsed := parseTime(t); parsed != nil && !parsed.Before(since) {
			n++
		}
	}
	return n, rows.Err()
}

// CountRunsSinceByActor 数某个人从 since 起发起了几次（按人配额的「今天第几次」）。
// 时间比较同 CountRunsSince：读出来在 Go 里比，不在 SQL 里比字符串。
func (s *Store) CountRunsSinceByActor(ctx context.Context, actor string, since time.Time) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT created_at FROM test_run WHERE actor=?`, actor)
	if err != nil {
		return 0, fmt.Errorf("store: count runs since by actor: %w", err)
	}
	defer rows.Close()

	n := 0
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return 0, fmt.Errorf("store: count runs since by actor: %w", err)
		}
		if t := parseTime(s); t != nil && !t.Before(since) {
			n++
		}
	}
	return n, rows.Err()
}

// DeleteRunsEndedBefore 删掉 cutoff 之前结束的终态执行，连带分片、洞察与时间线。
//
// 为什么要连时间线一起删：run_sample 没有外键，删了 test_run 而留下采样，
// 就是一批永远不会被读到的死数据——比不删更糟，因为没人知道它在。
// 返回「删掉几条执行 + 顺带删了几个采样点」：整条删除时时间线是一起走的，
// 如果只在结果里报执行数，日志会显示「采样 0 个」，看起来像没生效。
func (s *Store) DeleteRunsEndedBefore(ctx context.Context, cutoff time.Time) (runs, samples int64, err error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, ended_at FROM test_run WHERE status IN ('completed','failed','sync_failed','aborted','orphaned')`)
	if err != nil {
		return 0, 0, fmt.Errorf("store: list expired runs: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id, ended string
		if err := rows.Scan(&id, &ended); err != nil {
			rows.Close()
			return 0, 0, fmt.Errorf("store: scan expired run: %w", err)
		}
		if t := parseTime(ended); t != nil && t.Before(cutoff) {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("store: list expired runs: %w", err)
	}
	if len(ids) == 0 {
		return 0, 0, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("store: prune runs: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var n, samp int64
	for _, id := range ids {
		res, err := tx.ExecContext(ctx, `DELETE FROM run_sample WHERE run_id = ?`, id)
		if err != nil {
			return 0, 0, fmt.Errorf("store: prune samples of %s: %w", id, err)
		}
		if c, err := res.RowsAffected(); err == nil {
			samp += c
		}
		for _, q := range []string{
			`DELETE FROM test_run_shard WHERE run_id = ?`,
			`DELETE FROM insight WHERE run_id = ?`,
			`DELETE FROM test_run WHERE id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, id); err != nil {
				return 0, 0, fmt.Errorf("store: prune run %s: %w", id, err)
			}
		}
		n++
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("store: prune runs: %w", err)
	}
	return n, samp, nil
}

// DeleteSamplesBefore 只删过期的采样点，执行记录与结论保留。
//
// ts_ms 是整数毫秒，这里可以直接在 SQL 里比，不存在字符串格式问题。
func (s *Store) DeleteSamplesBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM run_sample WHERE ts_ms < ?`, cutoff.UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("store: prune samples: %w", err)
	}
	return res.RowsAffected()
}

// DeleteAuditBefore 删掉过期的审计记录。
// 审计的 created_at 同样是 RFC3339Nano，所以按 Go 侧解析挑选，再批量删。
func (s *Store) DeleteAuditBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, created_at FROM audit`)
	if err != nil {
		return 0, fmt.Errorf("store: list expired audit: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id, created string
		if err := rows.Scan(&id, &created); err != nil {
			rows.Close()
			return 0, fmt.Errorf("store: scan expired audit: %w", err)
		}
		if t := parseTime(created); t != nil && t.Before(cutoff) {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("store: list expired audit: %w", err)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("store: prune audit: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM audit WHERE id = ?`, id); err != nil {
			return 0, fmt.Errorf("store: prune audit %s: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: prune audit: %w", err)
	}
	return int64(len(ids)), nil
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
