package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/arayte-xu/k6p/pkg/model"
)

// 场景修订：每一次保存都留一份完整快照。
//
// 为什么快照而不是「记录改了什么」：改了什么可以从两份快照算出来（§42 的 diff），
// 反过来不行——只知道「vus 从 50 改成 80」，永远回不到当时完整的脚本。
// 快照也顺手解决了「上周三那次执行用的到底是哪版脚本」：执行上记的 spec_version
// 能直接对到这一行。

// ScenarioRevision 是场景的一次修订。
type ScenarioRevision struct {
	ScenarioID string
	Rev        int
	Name       string
	Spec       model.Spec
	Actor      string
	Note       string
	CreatedAt  time.Time
}

// ErrRevisionNotFound 表示这个场景没有这一版。
var ErrRevisionNotFound = errors.New("revision not found")

// recordRevisionTx 在写场景的同一个事务里留快照。
//
// 必须在事务里：如果快照写失败而场景写成功，就会出现「改过的脚本没有历史」，
// 而这正是这一章要消灭的状态。
func recordRevisionTx(ctx context.Context, tx *sql.Tx, sc *Scenario, actor, note string) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO scenario_revision (scenario_id, rev, name, spec_json, actor, note, created_at)
		 VALUES (?,?,?,?,?,?,?)
		 ON CONFLICT(scenario_id, rev) DO UPDATE SET
		   name=excluded.name, spec_json=excluded.spec_json, actor=excluded.actor,
		   note=excluded.note, created_at=excluded.created_at`,
		sc.ID, sc.SpecVersion, sc.Name, marshalJSON(sc.Spec, "{}"), actor, note,
		timeString(sc.UpdatedAt))
	if err != nil {
		return fmt.Errorf("store: record scenario revision: %w", err)
	}
	return nil
}

// ListScenarioRevisions 按版本倒序列出修订，不带 spec 正文。
//
// 列表页只关心「谁、什么时候、改了几处」，正文按需用 Get 取——
// 一个被改过 200 次的场景，列表里塞 200 份脚本没人看。
func (s *Store) ListScenarioRevisions(ctx context.Context, scenarioID string) ([]ScenarioRevision, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT scenario_id, rev, name, actor, note, created_at
		 FROM scenario_revision WHERE scenario_id=? ORDER BY rev DESC`, scenarioID)
	if err != nil {
		return nil, fmt.Errorf("store: list scenario revisions: %w", err)
	}
	defer rows.Close()

	var out []ScenarioRevision
	for rows.Next() {
		var r ScenarioRevision
		var created string
		if err := rows.Scan(&r.ScenarioID, &r.Rev, &r.Name, &r.Actor, &r.Note, &created); err != nil {
			return nil, err
		}
		r.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetScenarioRevision 取某一版，带完整 spec。
func (s *Store) GetScenarioRevision(ctx context.Context, scenarioID string, rev int) (*ScenarioRevision, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT scenario_id, rev, name, spec_json, actor, note, created_at
		 FROM scenario_revision WHERE scenario_id=? AND rev=?`, scenarioID, rev)
	var r ScenarioRevision
	var specJSON, created string
	err := row.Scan(&r.ScenarioID, &r.Rev, &r.Name, &specJSON, &r.Actor, &r.Note, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRevisionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get scenario revision: %w", err)
	}
	_ = json.Unmarshal([]byte(specJSON), &r.Spec)
	r.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	return &r, nil
}

// CountScenarioRevisions 给用量视图用：改得越多，说明这个场景越不稳定。
func (s *Store) CountScenarioRevisions(ctx context.Context, scenarioID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM scenario_revision WHERE scenario_id=?`, scenarioID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count scenario revisions: %w", err)
	}
	return n, nil
}
