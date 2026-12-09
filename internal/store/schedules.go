package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const scheduleCols = `id, scenario_id, cron, shards, base_url, triggered_by, enabled, last_run_at, next_run_at, created_at`

func scanSchedule(sc interface{ Scan(...any) error }) (*Schedule, error) {
	var (
		s                   Schedule
		enabled             int
		last, next, created string
		project             string
	)
	if err := sc.Scan(&s.ID, &s.ScenarioID, &s.Cron, &s.Shards, &s.BaseURL, &s.TriggeredBy,
		&enabled, &last, &next, &created, &project); err != nil {
		return nil, err
	}
	s.Enabled = enabled != 0
	s.ProjectID = project
	s.LastRunAt = parseTime(last)
	s.NextRunAt = parseTime(next)
	if t := parseTime(created); t != nil {
		s.CreatedAt = *t
	}
	return &s, nil
}

// CreateSchedule 落一条定时规则。调用方负责算好 NextRunAt（表达式解析在 API 层做）。
func (s *Store) CreateSchedule(ctx context.Context, sc *Schedule) error {
	if sc.ID == "" {
		sc.ID = NewID("sch")
	}
	if sc.CreatedAt.IsZero() {
		sc.CreatedAt = time.Now().UTC()
	}
	if sc.Shards <= 0 {
		sc.Shards = 2
	}
	if sc.TriggeredBy == "" {
		sc.TriggeredBy = "schedule"
	}
	if sc.NextRunAt == nil {
		return fmt.Errorf("store: create schedule: next_run_at is required")
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO schedule (`+scheduleCols+`) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		sc.ID, sc.ScenarioID, sc.Cron, sc.Shards, sc.BaseURL, sc.TriggeredBy,
		boolInt(sc.Enabled), timeStringPtr(sc.LastRunAt), timeString(*sc.NextRunAt), timeString(sc.CreatedAt))
	if err != nil {
		return fmt.Errorf("store: create schedule: %w", err)
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ListSchedules 列出全部定时规则，附带场景名（场景被删了就留空）。
func (s *Store) ListSchedules(ctx context.Context) ([]Schedule, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT s.id, s.scenario_id, s.cron, s.shards, s.base_url, s.triggered_by,
		        s.enabled, s.last_run_at, s.next_run_at, s.created_at, COALESCE(sc.name, ''),
		        COALESCE(sc.project_id, 'default')
		   FROM schedule s LEFT JOIN scenario sc ON sc.id = s.scenario_id
		  ORDER BY s.enabled DESC, s.next_run_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("store: list schedules: %w", err)
	}
	defer rows.Close()

	var out []Schedule
	for rows.Next() {
		var (
			sc                        Schedule
			enabled                   int
			last, next, created, name string
		)
		if err := rows.Scan(&sc.ID, &sc.ScenarioID, &sc.Cron, &sc.Shards, &sc.BaseURL, &sc.TriggeredBy,
			&enabled, &last, &next, &created, &name, &sc.ProjectID); err != nil {
			return nil, fmt.Errorf("store: scan schedule: %w", err)
		}
		sc.Enabled = enabled != 0
		sc.LastRunAt = parseTime(last)
		sc.NextRunAt = parseTime(next)
		if t := parseTime(created); t != nil {
			sc.CreatedAt = *t
		}
		sc.ScenarioName = name
		out = append(out, sc)
	}
	return out, rows.Err()
}

// GetSchedule 按 ID 取一条。
func (s *Store) GetSchedule(ctx context.Context, id string) (*Schedule, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT s.id, s.scenario_id, s.cron, s.shards, s.base_url, s.triggered_by,
		        s.enabled, s.last_run_at, s.next_run_at, s.created_at,
		        COALESCE(sc.project_id, 'default')
		   FROM schedule s LEFT JOIN scenario sc ON sc.id = s.scenario_id
		  WHERE s.id = ?`, id)
	sc, err := scanSchedule(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("store: schedule %s not found", id)
	}
	if err != nil {
		return nil, fmt.Errorf("store: get schedule: %w", err)
	}
	return sc, nil
}

// UpdateSchedule 更新一条规则的表达式、分片、目标覆盖与开关，NextRunAt 一起换。
func (s *Store) UpdateSchedule(ctx context.Context, sc *Schedule) error {
	if sc.NextRunAt == nil {
		return fmt.Errorf("store: update schedule: next_run_at is required")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE schedule SET scenario_id=?, cron=?, shards=?, base_url=?, triggered_by=?,
		        enabled=?, last_run_at=?, next_run_at=?
		  WHERE id=?`,
		sc.ScenarioID, sc.Cron, sc.Shards, sc.BaseURL, sc.TriggeredBy,
		boolInt(sc.Enabled), timeStringPtr(sc.LastRunAt), timeString(*sc.NextRunAt), sc.ID)
	if err != nil {
		return fmt.Errorf("store: update schedule: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("store: schedule %s not found", sc.ID)
	}
	return nil
}

// DeleteSchedule 删掉一条规则。已经在跑的执行不受影响。
func (s *Store) DeleteSchedule(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM schedule WHERE id = ?`, id); err != nil {
		return fmt.Errorf("store: delete schedule: %w", err)
	}
	return nil
}

// DueSchedules 返回该触发但还没触发的规则。
//
// 和 CountRunsSince 一样的道理：next_run_at 是 RFC3339Nano，字符串比较在整秒处会错序，
// 所以读出来在 Go 里比。定时任务本来就没几条，扫全表没有负担。
func (s *Store) DueSchedules(ctx context.Context, now time.Time) ([]Schedule, error) {
	all, err := s.ListSchedules(ctx)
	if err != nil {
		return nil, err
	}
	var out []Schedule
	for _, sc := range all {
		if !sc.Enabled || sc.NextRunAt == nil {
			continue
		}
		if !sc.NextRunAt.After(now) {
			out = append(out, sc)
		}
	}
	return out, nil
}

// MarkScheduleRan 记下这次触发的时间，并写下一次。
//
// 即使这次执行没起起来也要推进 next_run_at：否则一个总是失败的任务会变成
// 「每 30 秒重试一次」，把日志和审计刷满。
func (s *Store) MarkScheduleRan(ctx context.Context, id string, ranAt, next time.Time) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE schedule SET last_run_at = ?, next_run_at = ? WHERE id = ?`,
		timeString(ranAt), timeString(next), id); err != nil {
		return fmt.Errorf("store: mark schedule ran: %w", err)
	}
	return nil
}
