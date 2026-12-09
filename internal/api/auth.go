package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/arayte-xu/k6p/internal/store"
)

// 账号与登录：把「我是谁」从请求头换成一次真的证明。
//
// 之前只有 X-K6P-Actor——一个谁都能写的头。它挡手滑，不挡冒充：填别人的名字，
// 执行就记在别人头上，配额也算给别人；严格模式下还能直接看别人的项目。
//
// 打开 K6P_AUTH=1 之后：
//   - 身份来自 Authorization: Bearer <会话令牌>，令牌每次请求回库查；
//   - 一旦开了账号体系，X-K6P-Actor 默认不再算数（K6P_TRUST_HEADER=1 可以放回，
//     那是给「账号还没铺开」的过渡期用的，不是常态）；
//   - 账号上的 admin 与 K6P_TENANT_ADMINS 名单合并：谁能看全部项目由两者之一决定。

// AuthOptions 是账号体系的开关、会话时长与「信不信头」。
type AuthOptions struct {
	Enabled bool
	TTL     time.Duration
	// TrustHeader 表示还认 X-K6P-Actor。没开账号体系时为 true（向后兼容），
	// 开了之后默认 false——否则等于门装了锁却一直开着。
	TrustHeader bool
}

// AuthFromEnv 读账号体系配置。
func AuthFromEnv() AuthOptions {
	opt := AuthOptions{Enabled: envBool("K6P_AUTH"), TTL: 7 * 24 * time.Hour}
	if v := strings.TrimSpace(os.Getenv("K6P_AUTH_TTL")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			opt.TTL = d
		}
	}
	if opt.Enabled {
		opt.TrustHeader = envBool("K6P_TRUST_HEADER")
	} else {
		opt.TrustHeader = true
	}
	return opt
}

// identity 是中间件解析出来的「这次请求是谁」。
type identity struct {
	Actor string
	Admin bool // 账号自己是管理员（K6P_TENANT_ADMINS 名单在 tenantOf 里合并）
	// TokenHash 非空表示这次请求是被会话令牌证明过的：改密码、退出登录都靠它。
	TokenHash string
	Source    string // session / header / ""
}

type ctxKey int

const ctxIdentity ctxKey = 0

func identityOf(r *http.Request) identity {
	if p, ok := r.Context().Value(ctxIdentity).(*identity); ok && p != nil {
		return *p
	}
	return identity{}
}

// resolved 表示「中间件已经回答过『你是谁』了」。
//
// 有它才知道「anonymous」是结论（头被忽略、令牌无效），而不是「还没问过」。
func resolved(r *http.Request) bool {
	_, ok := r.Context().Value(ctxIdentity).(*identity)
	return ok
}

// identify 解析身份，顺序是：会话令牌 → 信任头（若允许）→ 匿名。
func (s *Server) identify(r *http.Request) identity {
	tok := bearerToken(r)
	// K6P_API_TOKEN 是「机器令牌」，它证明的是「你能调 API」，不是「你是谁」。
	// 两者同时出现在 Authorization 里时，先让机器令牌走它自己的通道。
	if tok != "" && !(s.apiToken != "" && equalToken(tok, s.apiToken)) {
		hash := hashToken(tok)
		actor, err := s.store.SessionActor(r.Context(), hash)
		if err == nil {
			id := identity{Actor: actor, TokenHash: hash, Source: "session"}
			if u, err := s.store.GetUser(r.Context(), actor); err == nil {
				id.Admin = u.Admin
			}
			s.touchSession(r.Context(), hash)
			return id
		}
	}
	if s.auth.TrustHeader {
		if v := strings.TrimSpace(r.Header.Get("X-K6P-Actor")); v != "" {
			return identity{Actor: v, Source: "header"}
		}
	}
	return identity{}
}

// seenMaxKeys 是 seenAt 的兜底上限：正常量级是「活跃会话数」，不会到这里。
const seenMaxKeys = 4096

// touchSession 给 last_seen_at 限流：每个请求都写一次会把 SQLite 的唯一连接占满。
func (s *Server) touchSession(ctx context.Context, hash string) {
	s.seenMu.Lock()
	last, ok := s.seenAt[hash]
	now := time.Now()
	if ok && now.Sub(last) < 5*time.Minute {
		s.seenMu.Unlock()
		return
	}
	s.seenAt[hash] = now
	if len(s.seenAt) > seenMaxKeys {
		// 键是真令牌的哈希，量级本来就跟着会话数走；这条只是兜底，
		// 免得「过期会话没人清」时这张表也跟着一起长。
		for k, t := range s.seenAt {
			if now.Sub(t) > 10*time.Minute {
				delete(s.seenAt, k)
			}
		}
	}
	s.seenMu.Unlock()
	_ = s.store.TouchSession(ctx, hash, now)
}

// ---------------------------------------------------------------- 密码

// 迭代次数写进存储格式里：以后调大，老密码仍然能验。
const pbkdf2Iter = 120000

// hashPassword 生成 pbkdf2$iter$salt$hash。
func hashPassword(pass string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	sum := pbkdf2SHA256([]byte(pass), salt, pbkdf2Iter, 32)
	return fmt.Sprintf("pbkdf2$%d$%s$%s", pbkdf2Iter,
		hex.EncodeToString(salt), hex.EncodeToString(sum)), nil
}

// verifyPassword 按存储里自带的参数重算，常量时间比较。
func verifyPassword(stored, pass string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter <= 0 {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil {
		return false
	}
	want, err := hex.DecodeString(parts[3])
	if err != nil || len(want) == 0 {
		return false
	}
	got := pbkdf2SHA256([]byte(pass), salt, iter, len(want))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// pbkdf2SHA256 是 RFC 8018 的实现。标准库没有 PBKDF2（在 x/crypto 里），
// 为了一个函数不引一个模块，这里按规范手写 30 行。
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	h := prf.Size()
	blocks := (keyLen + h - 1) / h
	out := make([]byte, 0, blocks*h)
	u := make([]byte, h)
	t := make([]byte, h)
	for block := 1; block <= blocks; block++ {
		prf.Reset()
		prf.Write(salt)
		prf.Write([]byte{byte(block >> 24), byte(block >> 16), byte(block >> 8), byte(block)})
		u = prf.Sum(u[:0])
		copy(t, u)
		for n := 2; n <= iter; n++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for i := range t {
				t[i] ^= u[i]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func newSessionToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// ---------------------------------------------------------------- 失败节流

// 同一账号连错 5 次锁 60 秒。挡的是在线暴力猜密码，也顺手把「500 次/秒的
// PBKDF2」这种把服务器跑满的打法变成一次 429。
const (
	loginMaxFail = 5
	loginLockFor = 60 * time.Second
	// 下面三个是给「随机账号名」准备的闸门：键来自请求体，谁都能一直换名字，
	// 不设上限就是一张可以被匿名者写满的内存表。
	failEntryTTL   = 10 * time.Minute
	failMaxKeys    = 4096
	failAuditEvery = time.Minute
)

type loginFail struct {
	n     int
	until time.Time
	seen  time.Time // 最近一次失败尝试：用来判断这条还有没有留着的价值
	audit time.Time // 最近一次为这个账号写过失败审计：审计按账号节流
}

// checkLock 返回还要等多久；0 表示可以试。
func (s *Server) checkLock(actor string) time.Duration {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	f := s.fails[actor]
	if f == nil || f.until.IsZero() {
		return 0
	}
	if left := time.Until(f.until); left > 0 {
		return left
	}
	delete(s.fails, actor)
	return 0
}

// noteFail 记一次失败，返回「还要错几次锁定」和「这次要不要写审计」。
//
// 审计按账号每分钟一条：每错一次写一行，等于让匿名者拿登录接口当写库入口——
// 既撑大审计表，又去抢 SQLite 那唯一的写连接。
func (s *Server) noteFail(actor string) (left int, audit bool) {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	now := time.Now()
	f := s.fails[actor]
	if f == nil {
		f = &loginFail{}
		s.fails[actor] = f
	}
	f.n++
	f.seen = now
	if now.Sub(f.audit) >= failAuditEvery {
		f.audit = now
		audit = true
	}
	if f.n >= loginMaxFail {
		f.until = now.Add(loginLockFor)
		f.n = 0
	}
	s.sweepFailsLocked(now)
	return f.n, audit
}

// sweepFailsLocked 在表超限时瘦身。只在超限时扫，不为每次失败付一遍全表的代价。
//
// 清的顺序是「过期且没锁」→「没锁的」，锁着的名额永远留着：否则攻击者换 4096 个
// 假名字就能把受害者的锁定挤掉，再回头慢慢猜。
func (s *Server) sweepFailsLocked(now time.Time) {
	if len(s.fails) <= failMaxKeys {
		return
	}
	for k, f := range s.fails {
		if now.Sub(f.seen) > failEntryTTL && !now.Before(f.until) {
			delete(s.fails, k)
		}
	}
	for k, f := range s.fails {
		if len(s.fails) <= failMaxKeys {
			break
		}
		if !now.Before(f.until) {
			delete(s.fails, k)
		}
	}
}

func (s *Server) clearFail(actor string) {
	s.failMu.Lock()
	delete(s.fails, actor)
	s.failMu.Unlock()
}

// ---------------------------------------------------------------- handlers

type authRequest struct {
	Actor    string `json:"actor"`
	Password string `json:"password"`
}

type passwordRequest struct {
	OldPassword string `json:"oldPassword"`
	NewPassword string `json:"newPassword"`
}

type userRequest struct {
	Actor    string `json:"actor"`
	Password string `json:"password"`
	Admin    bool   `json:"admin"`
}

type sessionResponse struct {
	Token     string `json:"token"`
	Actor     string `json:"actor"`
	Admin     bool   `json:"admin"`
	ExpiresAt string `json:"expiresAt"`
	TTLSecond int64  `json:"ttlSeconds"`
}

// requireAuth 是 /auth/* 与 /users 的共同前置：账号体系没开就直接说清楚，
// 而不是回一个「账号或密码不对」让人怀疑自己记错了密码。
func (s *Server) requireAuth(w http.ResponseWriter) bool {
	if !s.auth.Enabled {
		writeErr(w, http.StatusNotImplemented, "没有开启账号体系：需要 K6P_AUTH=1 并且至少建一个账号")
		return false
	}
	return true
}

// authStatus 让控制台在启动时知道「要不要登录」。
func (s *Server) authStatus(w http.ResponseWriter, r *http.Request) {
	id := identityOf(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":     s.auth.Enabled,
		"trustHeader": s.auth.TrustHeader,
		"strict":      s.tenant.Strict,
		"actor":       defaultStr(id.Actor, "anonymous"),
		"admin":       id.Admin || s.tenant.Admins[id.Actor],
		"source":      id.Source,
	})
}

// authSetup 建第一个账号。库里有账号之后永远 409——它不是注册接口，
// 是「空库怎么进得去」的出口。
func (s *Server) authSetup(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuth(w) {
		return
	}
	var req authRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	req.Actor = strings.TrimSpace(req.Actor)
	if !validActor(req.Actor) {
		writeErr(w, http.StatusBadRequest, "账号名只能是字母、数字、点、下划线和减号，2–32 位")
		return
	}
	if len(req.Password) < 8 {
		writeErr(w, http.StatusBadRequest, "密码至少 8 位")
		return
	}
	// 先算密码哈希（120k 次迭代，慢），再进锁做「查空 + 建号」这两步，
	// 别让一把锁罩着 CPU 密集的活。
	pass, err := hashPassword(req.Password)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 「空库才能初始化」是查-再-写，两个并发 setup 会各建一个管理员。
	// 锁只在这个进程里有效，而 k6p-server 本来就是单实例进程，够了。
	s.setupMu.Lock()
	n, err := s.store.CountUsers(r.Context())
	if err != nil {
		s.setupMu.Unlock()
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if n > 0 {
		s.setupMu.Unlock()
		writeErr(w, http.StatusConflict, "已经有账号了：初始化只能做一次，请直接登录或用管理员加人")
		return
	}
	u := &store.User{Actor: req.Actor, Pass: pass, Admin: true}
	err = s.store.CreateUser(r.Context(), u)
	s.setupMu.Unlock()
	if err != nil {
		if errors.Is(err, store.ErrExists) {
			writeErr(w, http.StatusConflict, "已经有账号了")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditAs(r.Context(), req.Actor, clientIP(r), "auth.setup", req.Actor, "第一个账号，自动成为管理员")
	s.issueSession(w, r, req.Actor, u.Admin, "auth.setup")
}

// authLogin 用密码换会话令牌。
func (s *Server) authLogin(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuth(w) {
		return
	}
	var req authRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	req.Actor = strings.TrimSpace(req.Actor)
	if left := s.checkLock(req.Actor); left > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(left.Seconds())+1))
		writeErr(w, http.StatusTooManyRequests,
			fmt.Sprintf("密码错了太多次：再等 %d 秒", int(left.Seconds())+1))
		return
	}
	u, gerr := s.store.GetUser(r.Context(), req.Actor)
	if gerr != nil || !verifyPassword(u.Pass, req.Password) {
		// 账号不存在与密码不对给同一句话：不然这个接口就成了账号枚举器。
		_, audit := s.noteFail(req.Actor)
		// 只给「真实存在的账号」写审计，且每个账号一分钟最多一条。
		// 否则随机名字就是一个匿名的写库入口：每打一次多一行，SQLite 只有一个
		// 写连接，撑大表的同时还在跟心跳、状态更新抢锁。
		if audit && gerr == nil {
			s.auditAs(r.Context(), defaultStr(req.Actor, "anonymous"), clientIP(r), "auth.login_fail", req.Actor, "")
		}
		writeErr(w, http.StatusUnauthorized, "账号或密码不对")
		return
	}
	s.clearFail(req.Actor)
	_ = s.store.TouchLogin(r.Context(), u.Actor, time.Now().UTC())
	s.issueSession(w, r, u.Actor, u.Admin, "auth.login")
}

// issueSession 造一个令牌、落库、返回。令牌本体只在这里出现一次。
func (s *Server) issueSession(w http.ResponseWriter, r *http.Request, actor string, admin bool, action string) {
	tok, err := newSessionToken()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := time.Now().UTC()
	ss := &store.Session{
		TokenHash: hashToken(tok),
		Actor:     actor,
		CreatedAt: now,
		ExpiresAt: now.Add(s.auth.TTL),
	}
	if err := s.store.CreateSession(r.Context(), ss); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditAs(r.Context(), actor, clientIP(r), action, actor, "ttl="+s.auth.TTL.String())
	writeJSON(w, http.StatusOK, sessionResponse{
		Token:     tok,
		Actor:     actor,
		Admin:     admin,
		ExpiresAt: ss.ExpiresAt.Format(time.RFC3339),
		TTLSecond: int64(s.auth.TTL.Seconds()),
	})
}

// authLogout 让当前令牌立刻失效。
func (s *Server) authLogout(w http.ResponseWriter, r *http.Request) {
	id := identityOf(r)
	if id.TokenHash == "" {
		writeErr(w, http.StatusBadRequest, "这次请求不是用会话令牌登录的，没有可退出的会话")
		return
	}
	if err := s.store.DeleteSession(r.Context(), id.TokenHash); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditAs(r.Context(), id.Actor, clientIP(r), "auth.logout", id.Actor, "")
	w.WriteHeader(http.StatusNoContent)
}

// authPassword 改密码：验旧密码，换掉，并把该账号的所有会话作废。
// 改密码却留着旧令牌，等于密码泄露之后改了个寂寞。
func (s *Server) authPassword(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuth(w) {
		return
	}
	id := identityOf(r)
	if id.Actor == "" {
		writeErr(w, http.StatusUnauthorized, "先登录再改密码")
		return
	}
	var req passwordRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	u, err := s.store.GetUser(r.Context(), id.Actor)
	if err != nil {
		writeErr(w, http.StatusNotFound, "账号不存在")
		return
	}
	if !verifyPassword(u.Pass, req.OldPassword) {
		writeErr(w, http.StatusUnauthorized, "旧密码不对")
		return
	}
	if len(req.NewPassword) < 8 {
		writeErr(w, http.StatusBadRequest, "新密码至少 8 位")
		return
	}
	if req.NewPassword == req.OldPassword {
		writeErr(w, http.StatusBadRequest, "新密码和旧密码一样")
		return
	}
	pass, err := hashPassword(req.NewPassword)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.store.SetUserPassword(r.Context(), id.Actor, pass); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.store.DeleteSessionsOf(r.Context(), id.Actor); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditAs(r.Context(), id.Actor, clientIP(r), "auth.password_change", id.Actor, "所有会话已作废")
	w.WriteHeader(http.StatusNoContent)
}

// listUsers 只有管理员能看：账号清单本身就是信息。
func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	users, err := s.store.ListUsers(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": users})
}

func (s *Server) createUser(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	var req userRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	req.Actor = strings.TrimSpace(req.Actor)
	if !validActor(req.Actor) {
		writeErr(w, http.StatusBadRequest, "账号名只能是字母、数字、点、下划线和减号，2–32 位")
		return
	}
	if len(req.Password) < 8 {
		writeErr(w, http.StatusBadRequest, "密码至少 8 位")
		return
	}
	pass, err := hashPassword(req.Password)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	u := &store.User{Actor: req.Actor, Pass: pass, Admin: req.Admin}
	if err := s.store.CreateUser(r.Context(), u); err != nil {
		if errors.Is(err, store.ErrExists) {
			writeErr(w, http.StatusConflict, "账号 "+req.Actor+" 已经有了")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	role := "member"
	if req.Admin {
		role = "admin"
	}
	s.audit(r, "user.create", req.Actor, role)
	writeJSON(w, http.StatusCreated, map[string]any{"actor": u.Actor, "admin": u.Admin})
}

// deleteUser 删账号。两条自锁各给一条明确的话：删自己、删掉最后一个管理员。
func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	actor := strings.TrimSpace(r.PathValue("actor"))
	id := identityOf(r)
	if actor == id.Actor {
		writeErr(w, http.StatusConflict, "不能删掉自己：先让另一个管理员删你，或者让别人先登录再动手")
		return
	}
	u, err := s.store.GetUser(r.Context(), actor)
	if err != nil {
		writeErr(w, http.StatusNotFound, "账号 "+actor+" 不存在")
		return
	}
	if u.Admin {
		users, err := s.store.ListUsers(r.Context())
		if err == nil {
			admins := 0
			for _, x := range users {
				if x.Admin {
					admins++
				}
			}
			if admins <= 1 {
				writeErr(w, http.StatusConflict, "这是最后一个管理员：删了就没人能加人了")
				return
			}
		}
	}
	if err := s.store.DeleteUser(r.Context(), actor); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "user.delete", actor, "会话一并作废")
	w.WriteHeader(http.StatusNoContent)
}

// requireAdmin 判断「管账号」这件事的资格。
func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	if !s.requireAuth(w) {
		return false
	}
	id := identityOf(r)
	if id.Admin || s.tenant.Admins[id.Actor] {
		return true
	}
	if id.Actor == "" {
		writeErr(w, http.StatusUnauthorized, "先登录：管账号这件事不接受匿名")
		return false
	}
	writeErr(w, http.StatusForbidden, "只有管理员能管账号")
	return false
}

// ---------------------------------------------------------------- SSE 票据

// streamTicket 是「看某条执行的事件流」的短期通行证。
//
// EventSource 不能自定义请求头，长期令牌只能塞进 query——那会落进访问日志、
// 浏览器历史和 Referer。票据把这件事拆成两步：先带正常身份换一张 60 秒、
// 只对一条执行有效的票，再把票写进 URL。泄露一张票最多让人看一分钟事件流。
type streamTicket struct {
	RunID string
	Actor string
	Until time.Time
}

// streamTicketTTL 够 EventSource 建连（含一次重试），又不至于被人拿去转发。
const streamTicketTTL = 60 * time.Second

func (s *Server) issueStreamTicket(runID, actor string) (string, time.Duration, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", 0, err
	}
	tok := base64.RawURLEncoding.EncodeToString(b)
	now := time.Now()
	s.streamMu.Lock()
	// 出票时顺手清过期票：票据只在内存里，没人清就会跟着执行数一起长。
	for k, t := range s.tickets {
		if now.After(t.Until) {
			delete(s.tickets, k)
		}
	}
	s.tickets[tok] = streamTicket{RunID: runID, Actor: actor, Until: now.Add(streamTicketTTL)}
	s.streamMu.Unlock()
	return tok, streamTicketTTL, nil
}

// redeemStreamTicket 验票，返回它绑定的执行 ID。
func (s *Server) redeemStreamTicket(tok string) (string, bool) {
	if tok == "" {
		return "", false
	}
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	t, ok := s.tickets[tok]
	if !ok {
		return "", false
	}
	if time.Now().After(t.Until) {
		delete(s.tickets, tok)
		return "", false
	}
	return t.RunID, true
}

func (s *Server) hasStreamTicket(tok string) bool {
	_, ok := s.redeemStreamTicket(tok)
	return ok
}

// streamTicketHandler 发一张票。先过 guard：看不了这条执行的人拿不到票。
func (s *Server) streamTicketHandler(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "run not found")
		return
	}
	if _, ok := s.guard(w, r, run.ProjectID, "view"); !ok {
		return
	}
	tok, ttl, err := s.issueStreamTicket(run.ID, actorOf(r))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ticket": tok, "expiresIn": int(ttl.Seconds())})
}

func validActor(a string) bool {
	if len(a) < 2 || len(a) > 32 {
		return false
	}
	for _, c := range a {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}
