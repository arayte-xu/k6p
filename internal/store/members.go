package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Member 是项目成员：某个 actor 在某个项目里担任什么角色。
//
// 角色只有三档，且是包含关系：owner ⊃ editor ⊃ viewer。
// 不做「自定义权限」——压测平台的动作就三类（看、跑、管人），
// 再细的粒度只会变成没人看得懂的配置。
type Member struct {
	ProjectID string    `json:"projectId"`
	Actor     string    `json:"actor"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"createdAt"`
}

// 三个角色。空字符串表示「不是成员」。
const (
	RoleOwner  = "owner"
	RoleEditor = "editor"
	RoleViewer = "viewer"
)

// ValidRole 判断角色名是否合法。
func ValidRole(role string) bool {
	switch role {
	case RoleOwner, RoleEditor, RoleViewer:
		return true
	}
	return false
}

// AddMember 加成员或改角色（幂等）。
//
// 用 upsert 而不是「先删后插」：改角色不该让 created_at 归零，
// 那会让「他是什么时候加入这个项目的」变得查不出来。
func (s *Store) AddMember(ctx context.Context, m *Member) error {
	if m.ProjectID == "" || m.Actor == "" {
		return errors.New("store: add member: project and actor are required")
	}
	if !ValidRole(m.Role) {
		return fmt.Errorf("store: add member: unknown role %q", m.Role)
	}
	now := time.Now().UTC()
	if m.CreatedAt.IsZero() {
		m.CreatedAt = now
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO project_member (project_id, actor, role, created_at) VALUES (?,?,?,?)
		 ON CONFLICT(project_id, actor) DO UPDATE SET role = excluded.role`,
		m.ProjectID, m.Actor, m.Role, timeString(m.CreatedAt))
	if err != nil {
		return fmt.Errorf("store: add member: %w", err)
	}
	return nil
}

// RemoveMember 删成员；不是成员时返回 ErrNotFound。
func (s *Store) RemoveMember(ctx context.Context, project, actor string) error {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM project_member WHERE project_id = ? AND actor = ?`, project, actor)
	if err != nil {
		return fmt.Errorf("store: remove member: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// MemberRole 返回某人在某项目里的角色；不是成员返回空串（不报错）。
//
// 不返回 error 的第二层含义：调用方问的是「他是什么」，不是「这一行在不在」。
// 把「不是成员」也说成错误，会让每个调用点都多一条永远走不到的分支。
func (s *Store) MemberRole(ctx context.Context, project, actor string) (string, error) {
	if project == "" || actor == "" {
		return "", nil
	}
	var role string
	err := s.db.QueryRowContext(ctx,
		`SELECT role FROM project_member WHERE project_id = ? AND actor = ?`, project, actor).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("store: member role: %w", err)
	}
	return role, nil
}

// ListMembers 列一个项目的成员，owner 在前（列表里谁负责管人一眼看得出来）。
func (s *Store) ListMembers(ctx context.Context, project string) ([]Member, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT project_id, actor, role, created_at FROM project_member
		 WHERE project_id = ?
		 ORDER BY CASE role WHEN 'owner' THEN 0 WHEN 'editor' THEN 1 ELSE 2 END, created_at, actor`,
		project)
	if err != nil {
		return nil, fmt.Errorf("store: list members: %w", err)
	}
	defer rows.Close()

	out := []Member{}
	for rows.Next() {
		var (
			m       Member
			created string
		)
		if err := rows.Scan(&m.ProjectID, &m.Actor, &m.Role, &created); err != nil {
			return nil, err
		}
		if t := parseTime(created); t != nil {
			m.CreatedAt = *t
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ProjectsOfActor 返回某人是成员的所有项目 id。
func (s *Store) ProjectsOfActor(ctx context.Context, actor string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT project_id FROM project_member WHERE actor = ? ORDER BY project_id`, actor)
	if err != nil {
		return nil, fmt.Errorf("store: projects of actor: %w", err)
	}
	defer rows.Close()

	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// CountMembers 数一个项目的成员数：最后一个 owner 不许走，要靠它。
func (s *Store) CountMembers(ctx context.Context, project, role string) (int, error) {
	var n int
	var err error
	if role == "" {
		err = s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM project_member WHERE project_id = ?`, project).Scan(&n)
	} else {
		err = s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM project_member WHERE project_id = ? AND role = ?`, project, role).Scan(&n)
	}
	if err != nil {
		return 0, fmt.Errorf("store: count members: %w", err)
	}
	return n, nil
}
