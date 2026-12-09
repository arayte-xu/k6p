package store

import (
	"context"
	"fmt"
)

// AddSamples 批量写入时间线采样点。同一个 (run, series, ts) 重复写入直接覆盖，
// 这样采集器重试不会产生重复点。
func (s *Store) AddSamples(ctx context.Context, samples []Sample) error {
	if len(samples) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin samples: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO run_sample (run_id, series, ts_ms, value, unit) VALUES (?,?,?,?,?)
		ON CONFLICT(run_id, series, ts_ms) DO UPDATE SET value=excluded.value, unit=excluded.unit`)
	if err != nil {
		return fmt.Errorf("store: prepare samples: %w", err)
	}
	defer stmt.Close()

	for _, p := range samples {
		if _, err := stmt.ExecContext(ctx, p.RunID, p.Series, p.TsMs, p.Value, p.Unit); err != nil {
			return fmt.Errorf("store: insert sample: %w", err)
		}
	}
	return tx.Commit()
}

// ListSeries 返回一次执行里出现过的所有序列名（去重）。
func (s *Store) ListSeries(ctx context.Context, runID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT series FROM run_sample WHERE run_id = ? ORDER BY series`, runID)
	if err != nil {
		return nil, fmt.Errorf("store: list series: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// ListSamples 读取一次执行的全部采样点，按序列与时间排序。
func (s *Store) ListSamples(ctx context.Context, runID string) ([]Sample, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT run_id, series, ts_ms, value, unit FROM run_sample WHERE run_id = ? ORDER BY series, ts_ms`, runID)
	if err != nil {
		return nil, fmt.Errorf("store: list samples: %w", err)
	}
	defer rows.Close()

	var out []Sample
	for rows.Next() {
		var p Sample
		if err := rows.Scan(&p.RunID, &p.Series, &p.TsMs, &p.Value, &p.Unit); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeleteSamples 清掉一次执行的采样点。重跑同一 run（理论上不会）或清理时用。
func (s *Store) DeleteSamples(ctx context.Context, runID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM run_sample WHERE run_id = ?`, runID)
	if err != nil {
		return fmt.Errorf("store: delete samples: %w", err)
	}
	return nil
}
