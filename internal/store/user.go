package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 账号与会话：把「我是谁」从请求头换成库里的一行。
//
// 之前的身份是 X-K6P-Actor——一个谁都能写的头。它能把执行算到别人头上，
// 也能冒充别人去看别人的项目。这一层补的是「证明你是你」：密码换令牌，
// 令牌每次请求都回库查。
//
// 两条原则：
//   1. 密码只存派生值（PBKDF2-HMAC-SHA256），迭代数与盐写在同一个字符串里，
//      以后要调参数，老密码照样能验。
//   2. 会话只存令牌的 SHA-256。库被拖走，里面的东西也不能直接拿来登录。

// User 是平台上的一个人。
type User struct {
	Actor       string     `json:"actor"`
	Pass        string     `json:"-"` // pbkdf2$<iter>$<salt hex>$<hash hex>
	Admin       bool       `json:"admin"`
	CreatedAt   time.Time  `json:"createdAt"`
	LastLoginAt *time.Time `json:"lastLoginAt,omitempty"`
}

// Session 是一次登录。令牌本体只在登录响应里出现一次，库里存的是它的散列。
type Session struct {
	TokenHash  string
	Actor      string
	CreatedAt  time.Time
	ExpiresAt  time.Time
	LastSeenAt time.Time
}

// CreateUser 新建账号；同名已存在返回 ErrExists。
func (s *Store) CreateUser(ctx context.Context, u *User) error {
	if u.Actor == "" {
		return errors.New("store: user actor is empty")
	}
	if u.CreatedAt.IsZero() {
		u.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO user (actor, pass, admin, created_at) VALUES (?,?,?,?)`,
		u.Actor, u.Pass, boolInt(u.Admin), timeString(u.CreatedAt))
	if err != nil {
		if isUnique(err) {
			return ErrExists
		}
		return fmt.Errorf("store: create user: %w", err)
	}
	return nil
}

const userCols = `actor, pass, admin, created_at, last_login_at`

// GetUser 按名字取账号。
func (s *Store) GetUser(ctx context.Context, actor string) (*User, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM user WHERE actor=?`, actor)
	u, err := scanUser(row)
	if err != nil {
		return nil, err
	}
	return u, nil
}

// ListUsers 按创建时间列出所有账号。
func (s *Store) ListUsers(ctx context.Context) ([]*User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userCols+` FROM user ORDER BY created_at`)
	if err != nil {
		return nil, fmt.Errorf("store: list users: %w", err)
	}
	defer rows.Close()
	out := []*User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// CountUsers 用来判断「是不是还没初始化」。
func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user`).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count users: %w", err)
	}
	return n, nil
}

// SetUserPassword 换密码；账号不存在返回 ErrNotFound。
func (s *Store) SetUserPassword(ctx context.Context, actor, pass string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE user SET pass=? WHERE actor=?`, pass, actor)
	if err != nil {
		return fmt.Errorf("store: set password: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteUser 删账号并回收它的所有会话——删人却不失效令牌，等于没删。
func (s *Store) DeleteUser(ctx context.Context, actor string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin delete user: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM user WHERE actor=?`, actor)
	if err != nil {
		return fmt.Errorf("store: delete user: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session WHERE actor=?`, actor); err != nil {
		return fmt.Errorf("store: delete sessions: %w", err)
	}
	return tx.Commit()
}

// TouchLogin 记最后一次登录时间，登录成功时调用。
func (s *Store) TouchLogin(ctx context.Context, actor string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE user SET last_login_at=? WHERE actor=?`, timeString(at), actor)
	return err
}

// ---------------------------------------------------------------- session

// CreateSession 落一条会话。
func (s *Store) CreateSession(ctx context.Context, ss *Session) error {
	now := time.Now().UTC()
	if ss.CreatedAt.IsZero() {
		ss.CreatedAt = now
	}
	if ss.LastSeenAt.IsZero() {
		ss.LastSeenAt = ss.CreatedAt
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO session (token_hash, actor, created_at, expires_at, last_seen_at) VALUES (?,?,?,?,?)`,
		ss.TokenHash, ss.Actor, timeString(ss.CreatedAt), timeString(ss.ExpiresAt), timeString(ss.LastSeenAt))
	if err != nil {
		return fmt.Errorf("store: create session: %w", err)
	}
	return nil
}

// SessionActor 用令牌散列换回「这是谁」。过期即删，返回 ErrNotFound。
func (s *Store) SessionActor(ctx context.Context, tokenHash string) (string, error) {
	var (
		actor   string
		expires string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT actor, expires_at FROM session WHERE token_hash=?`, tokenHash).Scan(&actor, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: session actor: %w", err)
	}
	exp := parseTime(expires)
	if exp == nil || exp.Before(time.Now().UTC()) {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM session WHERE token_hash=?`, tokenHash)
		return "", ErrNotFound
	}
	return actor, nil
}

// TouchSession 刷新 last_seen_at；调用方自己控制频率，别每个请求都写一次。
func (s *Store) TouchSession(ctx context.Context, tokenHash string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE session SET last_seen_at=? WHERE token_hash=?`, timeString(at), tokenHash)
	return err
}

// DeleteSession 退出登录。
func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM session WHERE token_hash=?`, tokenHash)
	return err
}

// DeleteSessionsOf 让某人的所有令牌失效（改密码、删账号时用）。
func (s *Store) DeleteSessionsOf(ctx context.Context, actor string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM session WHERE actor=?`, actor)
	return err
}

// PruneSessions 清过期会话，返回删掉几条。
func (s *Store) PruneSessions(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM session WHERE expires_at < ?`, timeString(before))
	if err != nil {
		return 0, fmt.Errorf("store: prune sessions: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func scanUser(sc interface {
	Scan(...any) error
}) (*User, error) {
	var (
		u       User
		admin   int
		created string
		last    string
	)
	if err := sc.Scan(&u.Actor, &u.Pass, &admin, &created, &last); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	u.Admin = admin != 0
	if t := parseTime(created); t != nil {
		u.CreatedAt = *t
	}
	u.LastLoginAt = parseTime(last)
	return &u, nil
}

func isUnique(err error) bool {
	// modernc 的驱动把 UNIQUE 约束报成错误文本，没有稳定的错误码可判。
	return err != nil && strings.Contains(strings.ToUpper(err.Error()), "UNIQUE")
}
