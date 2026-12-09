package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arayte-xu/k6p/internal/engine"
	"github.com/arayte-xu/k6p/internal/store"
)

// authServer 造一个开了账号体系的 Server。
//
// 刻意把 TrustHeader 关掉：这一章要证明的就是「开了账号体系之后，头不再算数」。
func authServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	s := New(st, engine.New(st, "", dir, 2), "test", "0.54.0", nil)
	s.auth = AuthOptions{Enabled: true, TTL: time.Hour, TrustHeader: false}
	s.launch = func(run *store.Run, shards int) error {
		return st.SetRunStatus(context.Background(), run.ID, store.RunProvisioning, "")
	}
	return s, st
}

// doTok 发请求，令牌与身份头都由调用方决定。tok 为空表示不带 Authorization。
func doTok(t *testing.T, s *Server, tok, actor, method, path string, body any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var rd *strings.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rd = strings.NewReader(string(raw))
	} else {
		rd = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rd)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if actor != "" {
		req.Header.Set("X-K6P-Actor", actor)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	var out map[string]any
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
	}
	return rec, out
}

// setupAdmin 建第一个账号（自动是管理员）并返回它的令牌。
func setupAdmin(t *testing.T, s *Server, actor, pass string) string {
	t.Helper()
	rec, out := doTok(t, s, "", "", "POST", "/api/v1/auth/setup", authRequest{Actor: actor, Password: pass})
	if rec.Code != http.StatusOK {
		t.Fatalf("setup: %d %s", rec.Code, rec.Body.String())
	}
	tok, _ := out["token"].(string)
	if tok == "" {
		t.Fatal("setup 没返回令牌")
	}
	return tok
}

func login(t *testing.T, s *Server, actor, pass string) (int, string, map[string]any) {
	t.Helper()
	rec, out := doTok(t, s, "", "", "POST", "/api/v1/auth/login", authRequest{Actor: actor, Password: pass})
	tok, _ := out["token"].(string)
	return rec.Code, tok, out
}

// TestAuthDisabled 没开账号体系时，登录接口不该假装能登录。
func TestAuthDisabled(t *testing.T) {
	s := looseServer(t)
	rec, out := doTok(t, s, "", "", "POST", "/api/v1/auth/login", authRequest{Actor: "alice", Password: "12345678"})
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("code = %d，应为 501", rec.Code)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "K6P_AUTH") {
		t.Fatalf("error = %q，应提示 K6P_AUTH", msg)
	}
	_, st := doTok(t, s, "", "", "GET", "/api/v1/auth/status", nil)
	if st["enabled"] != false {
		t.Fatalf("status.enabled = %v，应为 false", st["enabled"])
	}
}

// TestAuthSetupOnce 初始化只做一次，且第一个账号是管理员。
func TestAuthSetupOnce(t *testing.T) {
	s, _ := authServer(t)

	// 太短的密码、非法账号名都要在建号之前挡下。
	if rec, _ := doTok(t, s, "", "", "POST", "/api/v1/auth/setup", authRequest{Actor: "alice", Password: "short"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("弱密码 code = %d，应为 400", rec.Code)
	}
	if rec, _ := doTok(t, s, "", "", "POST", "/api/v1/auth/setup", authRequest{Actor: "a", Password: "12345678"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("短账号名 code = %d，应为 400", rec.Code)
	}

	tok := setupAdmin(t, s, "alice", "s3cret-pass")

	// 拿这个令牌调 status：应认出是谁、且是管理员。
	_, st := doTok(t, s, tok, "", "GET", "/api/v1/auth/status", nil)
	if st["actor"] != "alice" || st["admin"] != true || st["source"] != "session" {
		t.Fatalf("status = %v", st)
	}

	rec, out := doTok(t, s, "", "", "POST", "/api/v1/auth/setup", authRequest{Actor: "bob", Password: "12345678"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("第二次 setup code = %d，应为 409", rec.Code)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "只能做一次") {
		t.Fatalf("error = %q", msg)
	}
}

// TestAuthLoginWrongPassword 账号不存在与密码不对必须是同一句话。
func TestAuthLoginWrongPassword(t *testing.T) {
	s, _ := authServer(t)
	setupAdmin(t, s, "alice", "s3cret-pass")

	code, _, out := login(t, s, "alice", "wrong-pass")
	if code != http.StatusUnauthorized {
		t.Fatalf("code = %d，应为 401", code)
	}
	msg1, _ := out["error"].(string)

	code2, _, out2 := login(t, s, "nobody", "wrong-pass")
	if code2 != http.StatusUnauthorized {
		t.Fatalf("不存在的账号 code = %d，应为 401", code2)
	}
	msg2, _ := out2["error"].(string)
	if msg1 != msg2 {
		t.Fatalf("两种失败回答不同（%q vs %q），等于告诉别人账号存不存在", msg1, msg2)
	}
}

// TestAuthHeaderIgnored 开了账号体系，X-K6P-Actor 不再算数。
func TestAuthHeaderIgnored(t *testing.T) {
	s, _ := authServer(t)
	s.tenant = TenantOptions{Strict: true, Admins: map[string]bool{}}
	tok := setupAdmin(t, s, "alice", "s3cret-pass")

	if rec, _ := doTok(t, s, "", "alice", "GET", "/api/v1/scenarios", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("只用身份头 code = %d，应为 401（头不该再算数）", rec.Code)
	}
	if rec, _ := doTok(t, s, tok, "", "GET", "/api/v1/scenarios", nil); rec.Code != http.StatusOK {
		t.Fatalf("带令牌 code = %d，应为 200", rec.Code)
	}
	// 令牌优先于头：头里写 bob，身份仍然是 alice。
	_, st := doTok(t, s, tok, "bob", "GET", "/api/v1/auth/status", nil)
	if st["actor"] != "alice" {
		t.Fatalf("actor = %v，令牌应压过身份头", st["actor"])
	}
}

// TestAuthTrustHeaderMigration K6P_TRUST_HEADER=1 是过渡期开关，打开后头仍然能用。
func TestAuthTrustHeaderMigration(t *testing.T) {
	s, _ := authServer(t)
	s.auth.TrustHeader = true
	setupAdmin(t, s, "alice", "s3cret-pass")
	_, st := doTok(t, s, "", "bob", "GET", "/api/v1/auth/status", nil)
	if st["actor"] != "bob" || st["source"] != "header" {
		t.Fatalf("status = %v，过渡期应认头", st)
	}
}

// TestAuthRunActorFromToken 登录之后，执行归属由令牌决定，body 里改不了。
func TestAuthRunActorFromToken(t *testing.T) {
	s, st := authServer(t)
	tok := setupAdmin(t, s, "alice", "s3cret-pass")
	sc := seedScenario(t, st, "default")

	rec, out := doTok(t, s, tok, "", "POST", "/api/v1/runs", startRunRequest{
		ScenarioID: sc.ID, Shards: 1, Actor: "bob",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("冒充别人 code = %d，应为 403", rec.Code)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "alice") {
		t.Fatalf("error = %q，应点出当前登录的是 alice", msg)
	}

	rec, out = doTok(t, s, tok, "", "POST", "/api/v1/runs", startRunRequest{ScenarioID: sc.ID, Shards: 1})
	if rec.Code != http.StatusCreated {
		t.Fatalf("发起 code = %d %s", rec.Code, rec.Body.String())
	}
	if out["Actor"] != "alice" && out["actor"] != "alice" {
		t.Fatalf("run.Actor = %v，应为 alice", out["Actor"])
	}
}

// TestAuthLogout 退出之后令牌立刻作废。
func TestAuthLogout(t *testing.T) {
	s, _ := authServer(t)
	tok := setupAdmin(t, s, "alice", "s3cret-pass")

	if rec, _ := doTok(t, s, tok, "", "POST", "/api/v1/auth/logout", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("logout code = %d，应为 204", rec.Code)
	}
	// /auth/status 是公开的（控制台要用它判断「要不要显示登录框」），
	// 所以这里看的是「还认不认得你」，不是状态码。
	if _, st := doTok(t, s, tok, "", "GET", "/api/v1/auth/status", nil); st["actor"] != "anonymous" {
		t.Fatalf("退出后仍认成 %v", st["actor"])
	}
	// 没有会话令牌的请求调 logout，要说清楚「没得退」。
	if rec, _ := doTok(t, s, "", "", "POST", "/api/v1/auth/logout", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("匿名 logout code = %d，应为 400", rec.Code)
	}
}

// TestAuthPasswordChange 改密码要验旧密码，并把所有旧令牌作废。
func TestAuthPasswordChange(t *testing.T) {
	s, _ := authServer(t)
	tok := setupAdmin(t, s, "alice", "s3cret-pass")

	rec, _ := doTok(t, s, tok, "", "POST", "/api/v1/auth/password", passwordRequest{
		OldPassword: "nope", NewPassword: "brand-new-pass",
	})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("旧密码错 code = %d，应为 401", rec.Code)
	}

	rec, _ = doTok(t, s, tok, "", "POST", "/api/v1/auth/password", passwordRequest{
		OldPassword: "s3cret-pass", NewPassword: "brand-new-pass",
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("改密码 code = %d %s", rec.Code, rec.Body.String())
	}
	if _, st := doTok(t, s, tok, "", "GET", "/api/v1/auth/status", nil); st["actor"] != "anonymous" {
		t.Fatalf("改密码后旧令牌仍认成 %v", st["actor"])
	}
	code, newTok, _ := login(t, s, "alice", "brand-new-pass")
	if code != http.StatusOK || newTok == "" {
		t.Fatalf("新密码登录 code = %d", code)
	}
	if code, _, _ := login(t, s, "alice", "s3cret-pass"); code != http.StatusUnauthorized {
		t.Fatalf("旧密码登录 code = %d，应为 401", code)
	}
}

// TestAuthLoginLockout 连错 5 次锁 60 秒：正确密码在锁定期也别放进来。
func TestAuthLoginLockout(t *testing.T) {
	s, _ := authServer(t)
	setupAdmin(t, s, "alice", "s3cret-pass")

	for i := 0; i < loginMaxFail; i++ {
		if code, _, _ := login(t, s, "alice", "bad-pass"); code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次失败 code = %d，应为 401", i+1, code)
		}
	}
	rec, _, _ := login(t, s, "alice", "bad-pass")
	if rec != http.StatusTooManyRequests {
		t.Fatalf("锁定期 code = %d，应为 429", rec)
	}
	code, _, out := login(t, s, "alice", "s3cret-pass")
	if code != http.StatusTooManyRequests {
		t.Fatalf("锁定期用对的密码 code = %d，应仍是 429", code)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "等") {
		t.Fatalf("error = %q，应告诉人还要等多久", msg)
	}
}

// TestAuthSessionExpiry 过期的会话按不存在处理，且顺手删掉。
func TestAuthSessionExpiry(t *testing.T) {
	s, st := authServer(t)
	tok := setupAdmin(t, s, "alice", "s3cret-pass")

	// 直接把这条会话改成已过期，比等一小时现实。
	if _, err := st.DB().Exec(`UPDATE session SET expires_at=?`, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("过期会话: %v", err)
	}
	if _, st := doTok(t, s, tok, "", "GET", "/api/v1/auth/status", nil); st["actor"] != "anonymous" {
		t.Fatalf("过期令牌仍认成 %v", st["actor"])
	}
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM session`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("过期会话还剩 %d 条，应当场删掉", n)
	}
}

// TestAuthUserAdmin 管账号这件事只归管理员，且不能把自己或最后一个管理员删掉。
func TestAuthUserAdmin(t *testing.T) {
	s, _ := authServer(t)
	aliceTok := setupAdmin(t, s, "alice", "s3cret-pass")

	// alice 是管理员，建 bob（普通成员）。
	rec, _ := doTok(t, s, aliceTok, "", "POST", "/api/v1/users", userRequest{Actor: "bob", Password: "bob-pass-1"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("建 bob code = %d %s", rec.Code, rec.Body.String())
	}
	if rec, _ := doTok(t, s, aliceTok, "", "POST", "/api/v1/users", userRequest{Actor: "bob", Password: "bob-pass-1"}); rec.Code != http.StatusConflict {
		t.Fatalf("重名 code = %d，应为 409", rec.Code)
	}

	_, bobTok, _ := login(t, s, "bob", "bob-pass-1")
	if rec, out := doTok(t, s, bobTok, "", "GET", "/api/v1/users", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("普通成员看账号列表 code = %d（%v），应为 403", rec.Code, out)
	}
	if rec, _ := doTok(t, s, bobTok, "", "POST", "/api/v1/users", userRequest{Actor: "carol", Password: "carol-pass"}); rec.Code != http.StatusForbidden {
		t.Fatalf("普通成员加人 code = %d，应为 403", rec.Code)
	}

	// 管理员列表里两个人都在，且不带密码散列。
	_, out := doTok(t, s, aliceTok, "", "GET", "/api/v1/users", nil)
	users, _ := out["users"].([]any)
	if len(users) != 2 {
		t.Fatalf("users = %v，应为 2 个", users)
	}
	for _, u := range users {
		if m, ok := u.(map[string]any); ok {
			if _, has := m["pass"]; has {
				t.Fatal("账号列表把密码散列也返回了")
			}
		}
	}

	// 删自己。
	if rec, out := doTok(t, s, aliceTok, "", "DELETE", "/api/v1/users/alice", nil); rec.Code != http.StatusConflict {
		t.Fatalf("删自己 code = %d（%v），应为 409", rec.Code, out)
	}

	// 最后一个管理员：建 carol 为管理员，把 alice 降级，此时 carol 是唯一的管理员账号。
	// 这个守卫只能由「名单里的管理员」（不是账号）触发：账号形式的最后一个管理员
	// 想删自己时，先撞上的是「不能删自己」。
	if rec, _ := doTok(t, s, aliceTok, "", "POST", "/api/v1/users", userRequest{Actor: "carol", Password: "carol-pass", Admin: true}); rec.Code != http.StatusCreated {
		t.Fatalf("建 carol code = %d", rec.Code)
	}
	if _, err := s.store.DB().Exec(`UPDATE user SET admin=0 WHERE actor='alice'`); err != nil {
		t.Fatal(err)
	}
	s.tenant.Admins = map[string]bool{"ops": true}
	s.auth.TrustHeader = true
	if rec, out := doTok(t, s, "", "ops", "DELETE", "/api/v1/users/carol", nil); rec.Code != http.StatusConflict {
		t.Fatalf("删最后一个管理员 code = %d（%v），应为 409", rec.Code, out)
	}

	// 再提一个管理员，删 bob 就成功了，且 bob 已经拿到的令牌立即失效。
	if rec, _ := doTok(t, s, "", "ops", "POST", "/api/v1/users", userRequest{Actor: "dave", Password: "dave-pass", Admin: true}); rec.Code != http.StatusCreated {
		t.Fatalf("建 dave code = %d", rec.Code)
	}
	if rec, _ := doTok(t, s, "", "ops", "DELETE", "/api/v1/users/bob", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("删 bob code = %d", rec.Code)
	}
	if _, st := doTok(t, s, bobTok, "", "GET", "/api/v1/auth/status", nil); st["actor"] != "anonymous" {
		t.Fatalf("账号被删后旧令牌仍认成 %v", st["actor"])
	}
}

// TestPasswordHash 同一个密码两次散列不同（盐不同），都能验过；错一个字就过不了。
func TestPasswordHash(t *testing.T) {
	h1, err := hashPassword("hello-world")
	if err != nil {
		t.Fatal(err)
	}
	h2, _ := hashPassword("hello-world")
	if h1 == h2 {
		t.Fatal("两次散列相同：盐没起作用")
	}
	if !strings.HasPrefix(h1, "pbkdf2$") {
		t.Fatalf("格式 = %q，应带参数前缀", h1)
	}
	if !verifyPassword(h1, "hello-world") {
		t.Fatal("正确密码验不过")
	}
	if verifyPassword(h1, "hello-worlD") {
		t.Fatal("错一个字符却验过了")
	}
	if verifyPassword("garbage", "hello-world") {
		t.Fatal("坏格式应当验不过")
	}
	// 迭代数写在存储里：换成 1000 次的老密码也得能验。
	salt := make([]byte, 16)
	sum := pbkdf2SHA256([]byte("old-pass"), salt, 1000, 32)
	legacy := "pbkdf2$1000$" + hexStr(salt) + "$" + hexStr(sum)
	if !verifyPassword(legacy, "old-pass") {
		t.Fatal("老参数的密码验不过：参数应当随存储走")
	}
}

func hexStr(b []byte) string {
	const hexdigits = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2)
	for _, c := range b {
		out = append(out, hexdigits[c>>4], hexdigits[c&0x0f])
	}
	return string(out)
}
