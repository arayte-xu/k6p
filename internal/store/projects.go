package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const projectCols = `id, name, description, created_at, updated_at`

// Project 是一个项目（多租户的「租户」）。
//
// 它不是权限边界：没有成员、没有可见性隔离，只是把「哪套系统」这件事变成一个能查、
// 能写字、能统计的对象。真正隔离要等账号体系。
type Project struct {
	ID          string
	Name        string
	Description string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// DefaultProjectID 是所有没有指定项目的场景与执行的归属。
const DefaultProjectID = "default"

// 两个仓储层哨兵错误：API 层据此回 404 / 409。
var (
	ErrNotFound = errors.New("store: not found")
	ErrExists   = errors.New("store: already exists")
)

func scanProject(sc interface{ Scan(...any) error }) (*Project, error) {
	var (
		p              Project
		created, updAt string
	)
	if err := sc.Scan(&p.ID, &p.Name, &p.Description, &created, &updAt); err != nil {
		return nil, err
	}
	if t := parseTime(created); t != nil {
		p.CreatedAt = *t
	}
	if t := parseTime(updAt); t != nil {
		p.UpdatedAt = *t
	}
	return &p, nil
}

// EnsureProject 缺就建一条（名字先用 id）。场景与执行第一次提到某个项目时调它。
//
// 为什么自动建而不是报错：项目是被引用的标签，先有数据再有目录是常态；
// 报错会把「想起个项目」变成一道必须先做的工序，然后大家就不用项目了。
func (s *Store) EnsureProject(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	now := timeString(time.Now().UTC())
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO project (id, name, description, created_at, updated_at)
		 VALUES (?,?,?,?,?)
		 ON CONFLICT(id) DO NOTHING`, id, id, "", now, now)
	if err != nil {
		return fmt.Errorf("store: ensure project: %w", err)
	}
	return nil
}

// CreateProject 建一条，已存在时返回 ErrExists（调用方转 409）。
func (s *Store) CreateProject(ctx context.Context, p *Project) error {
	if p.ID == "" {
		return errors.New("store: create project: id is required")
	}
	if p.Name == "" {
		p.Name = p.ID
	}
	now := time.Now().UTC()
	p.CreatedAt, p.UpdatedAt = now, now
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO project (`+projectCols+`) VALUES (?,?,?,?,?)`,
		p.ID, p.Name, p.Description, timeString(now), timeString(now))
	if err != nil {
		if isUniqueViolation(err) {
			return ErrExists
		}
		return fmt.Errorf("store: create project: %w", err)
	}
	return nil
}

// UpdateProject 改名字与说明，id 不可改。
func (s *Store) UpdateProject(ctx context.Context, p *Project) error {
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx,
		`UPDATE project SET name = ?, description = ?, updated_at = ? WHERE id = ?`,
		p.Name, p.Description, timeString(now), p.ID)
	if err != nil {
		return fmt.Errorf("store: update project: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	p.UpdatedAt = now
	return nil
}

// DeleteProject 只允许删「空的」项目：还有场景或执行引用它时由调用方先查用量。
func (s *Store) DeleteProject(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM project WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete project: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetProject 按 id 取一条。
func (s *Store) GetProject(ctx context.Context, id string) (*Project, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+projectCols+` FROM project WHERE id = ?`, id)
	p, err := scanProject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get project: %w", err)
	}
	return p, nil
}

// ListProjects 按创建时间排，default 排最前——它是默认归属，不该藏在列表中间。
func (s *Store) ListProjects(ctx context.Context) ([]Project, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+projectCols+` FROM project ORDER BY (id = 'default') DESC, created_at`)
	if err != nil {
		return nil, fmt.Errorf("store: list projects: %w", err)
	}
	defer rows.Close()
	out := []Project{}
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// CountScenariosByProject 数一个项目下有多少场景：删除保护要用。
func (s *Store) CountScenariosByProject(ctx context.Context, project string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM scenario WHERE project_id = ?`, project).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count scenarios: %w", err)
	}
	return n, nil
}

// CountRunsByProject 数一个项目一共跑过多少次（含历史）：删除保护要用。
func (s *Store) CountRunsByProject(ctx context.Context, project string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM test_run WHERE project_id = ?`, project).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count runs: %w", err)
	}
	return n, nil
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	// modernc.org/sqlite 把唯一约束报成 "constraint failed: UNIQUE constraint failed: ..."。
	return strings.Contains(strings.ToLower(err.Error()), "unique constraint")
}
