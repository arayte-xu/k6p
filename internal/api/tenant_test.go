package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arayte-xu/k6p/internal/engine"
	"github.com/arayte-xu/k6p/internal/store"
)

// tenantServer 造一个严格模式的 Server：管理员只有 alice，方便验「管理员越权」。
//
// 严格模式是这一章唯一的新行为，所以测试默认打开它；
// 要验「关掉时一行不变」，单独用 looseServer。
func tenantServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	s := New(st, engine.New(st, "", dir, 2), "test", "0.54.0", nil)
	s.tenant = TenantOptions{Strict: true, Admins: map[string]bool{"alice": true}}
	s.launch = func(run *store.Run, shards int) error {
		return st.SetRunStatus(context.Background(), run.ID, store.RunProvisioning, "")
	}
	return s, st
}

func looseServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := New(st, engine.New(st, "", dir, 2), "test", "0.54.0", nil)
	s.tenant = TenantOptions{Strict: false}
	s.launch = func(run *store.Run, shards int) error { return nil }
	return s
}

// as 发一个带身份头的请求。actor 为空表示「没带 X-K6P-Actor」。
func as(t *testing.T, s *Server, actor, method, path string, body any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var buf *strings.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		buf = strings.NewReader(string(raw))
	} else {
		buf = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, buf)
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

// seedScenario 直接走 store 落一个场景，绕开 API 的权限判定——
// 这里要造的是「别人已经有的数据」，不是「我能不能建」。
func seedScenario(t *testing.T, st *store.Store, project string) *store.Scenario {
	t.Helper()
	sc := &store.Scenario{Name: "隔离用例", Spec: localSpec("5s"), Mode: "load", ProjectID: project}
	if err := st.CreateScenario(context.Background(), sc); err != nil {
		t.Fatalf("create scenario: %v", err)
	}
	return sc
}

func addMember(t *testing.T, st *store.Store, project, actor, role string) {
	t.Helper()
	if err := st.AddMember(context.Background(), &store.Member{ProjectID: project, Actor: actor, Role: role}); err != nil {
		t.Fatalf("add member: %v", err)
	}
}

func TestTenantLooseModeIgnoresMembers(t *testing.T) {
	s := looseServer(t)
	seedScenario(t, s.store, "checkout")
	seedScenario(t, s.store, "payments")

	// 宽松模式：谁都不是成员，也照样全看得见，且不需要身份头。
	rec, _ := as(t, s, "", http.MethodGet, "/api/v1/scenarios", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("loose list status = %d, want 200", rec.Code)
	}
	var list []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("loose list len = %d, want 2（宽松模式不该过滤）", len(list))
	}
}

func TestTenantStrictWithoutActor(t *testing.T) {
	s, st := tenantServer(t)
	seedScenario(t, st, "checkout")

	rec, out := as(t, s, "", http.MethodGet, "/api/v1/scenarios", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "X-K6P-Actor") {
		t.Fatalf("error = %q, want 提到 X-K6P-Actor", msg)
	}
}

func TestTenantStrictHidesOtherProjects(t *testing.T) {
	s, st := tenantServer(t)
	mine := seedScenario(t, st, "checkout")
	other := seedScenario(t, st, "payments")
	// bob 只在 checkout 里是 viewer。
	addMember(t, st, "checkout", "bob", store.RoleViewer)

	rec, _ := as(t, s, "bob", http.MethodGet, "/api/v1/scenarios", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var list []map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list) != 1 || list[0]["ID"] != mine.ID {
		t.Fatalf("list = %v, want 只有 %s", list, mine.ID)
	}

	// 直接点别人的场景：403，且话要说清楚「找 owner 加你」。
	rec, out := as(t, s, "bob", http.MethodGet, "/api/v1/scenarios/"+other.ID, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign scenario status = %d, want 403", rec.Code)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "不是项目") {
		t.Fatalf("error = %q", msg)
	}
}

func TestTenantViewerCannotEditOrRun(t *testing.T) {
	s, st := tenantServer(t)
	sc := seedScenario(t, st, "checkout")
	addMember(t, st, "checkout", "bob", store.RoleViewer)

	// 能看
	if rec, _ := as(t, s, "bob", http.MethodGet, "/api/v1/scenarios/"+sc.ID, nil); rec.Code != http.StatusOK {
		t.Fatalf("viewer get status = %d, want 200", rec.Code)
	}
	// 能看修订
	if rec, _ := as(t, s, "bob", http.MethodGet, "/api/v1/scenarios/"+sc.ID+"/revisions", nil); rec.Code != http.StatusOK {
		t.Fatalf("viewer revisions status = %d, want 200", rec.Code)
	}
	// 不能改
	rec, out := as(t, s, "bob", http.MethodPut, "/api/v1/scenarios/"+sc.ID,
		map[string]any{"name": "改个名", "spec": localSpec("5s")})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer update status = %d, want 403", rec.Code)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "viewer") || !strings.Contains(msg, "edit") {
		t.Fatalf("error = %q, want 说明是 viewer 且需要 edit", msg)
	}
	// 不能跑
	rec, out = as(t, s, "bob", http.MethodPost, "/api/v1/runs", map[string]any{"scenarioId": sc.ID})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer run status = %d, want 403", rec.Code)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "不能在这个项目里发起执行") {
		t.Fatalf("error = %q", msg)
	}
}

func TestTenantEditorCanRunButNotManageMembers(t *testing.T) {
	s, st := tenantServer(t)
	sc := seedScenario(t, st, "checkout")
	addMember(t, st, "checkout", "bob", store.RoleEditor)

	if rec, _ := as(t, s, "bob", http.MethodPost, "/api/v1/runs", map[string]any{"scenarioId": sc.ID}); rec.Code != http.StatusCreated {
		t.Fatalf("editor run status = %d, want 201", rec.Code)
	}
	// editor 能删场景
	if rec, _ := as(t, s, "bob", http.MethodDelete, "/api/v1/scenarios/"+sc.ID, nil); rec.Code != http.StatusOK {
		t.Fatalf("editor delete status = %d, want 200", rec.Code)
	}
	// 但不能加人：管人是 owner 的事。
	rec, out := as(t, s, "bob", http.MethodPost, "/api/v1/projects/checkout/members",
		map[string]any{"actor": "carol", "role": "viewer"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("editor add member status = %d, want 403", rec.Code)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "admin") {
		t.Fatalf("error = %q", msg)
	}
}

func TestTenantOwnerManagesMembers(t *testing.T) {
	s, st := tenantServer(t)
	p := &store.Project{ID: "checkout", Name: "结算"}
	if err := st.CreateProject(context.Background(), p); err != nil {
		t.Fatalf("create project: %v", err)
	}
	addMember(t, st, "checkout", "dave", store.RoleOwner)

	// 加人时不给 role 默认 viewer：多数人只是来看曲线的。
	rec, out := as(t, s, "dave", http.MethodPost, "/api/v1/projects/checkout/members",
		map[string]any{"actor": "bob"})
	if rec.Code != http.StatusOK {
		t.Fatalf("add member status = %d body=%v", rec.Code, out)
	}
	if role, _ := out["role"].(string); role != store.RoleViewer {
		t.Fatalf("default role = %q, want viewer", role)
	}
	// 非法角色
	if rec, _ := as(t, s, "dave", http.MethodPost, "/api/v1/projects/checkout/members",
		map[string]any{"actor": "eve", "role": "god"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad role status = %d, want 400", rec.Code)
	}
	// 成员列表
	rec, _ = as(t, s, "dave", http.MethodGet, "/api/v1/projects/checkout/members", nil)
	var members []map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &members)
	if len(members) != 2 || members[0]["actor"] != "dave" {
		t.Fatalf("members = %v, want owner 在前且共 2 人", members)
	}
}

func TestTenantOwnerCannotLockItselfOut(t *testing.T) {
	s, st := tenantServer(t)
	if err := st.CreateProject(context.Background(), &store.Project{ID: "checkout"}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	addMember(t, st, "checkout", "dave", store.RoleOwner)

	// 删自己
	rec, out := as(t, s, "dave", http.MethodDelete, "/api/v1/projects/checkout/members/dave", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("remove self status = %d, want 409", rec.Code)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "不能删掉自己") {
		t.Fatalf("error = %q", msg)
	}
	// 删最后一个 owner（别人删他）
	addMember(t, st, "checkout", "erin", store.RoleOwner)
	if err := st.AddMember(context.Background(), &store.Member{ProjectID: "checkout", Actor: "erin", Role: store.RoleViewer}); err != nil {
		t.Fatalf("demote erin: %v", err)
	}
	// 现在 owner 只有 dave；alice 是管理员，可以替他操作
	rec, out = as(t, s, "alice", http.MethodDelete, "/api/v1/projects/checkout/members/dave", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("remove last owner status = %d, want 409", rec.Code)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "至少") {
		t.Fatalf("error = %q", msg)
	}
}

// 新项目的第一个写者就是它的 owner：否则严格模式下没人有资格加第一个成员。
func TestTenantFirstWriterClaimsProject(t *testing.T) {
	s, _ := tenantServer(t)

	rec, _ := as(t, s, "bob", http.MethodPost, "/api/v1/scenarios",
		map[string]any{"name": "新项目", "spec": localSpec("5s"), "projectId": "fresh"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201", rec.Code)
	}
	role, err := s.store.MemberRole(context.Background(), "fresh", "bob")
	if err != nil {
		t.Fatalf("member role: %v", err)
	}
	if role != store.RoleOwner {
		t.Fatalf("bob role in fresh = %q, want owner", role)
	}
	// 第二个来的人没有这种待遇：已经被认领了，得找 owner 加。
	rec, out := as(t, s, "carol", http.MethodPost, "/api/v1/scenarios",
		map[string]any{"name": "挤进来", "spec": localSpec("5s"), "projectId": "fresh"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("second writer status = %d, want 403", rec.Code)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "不是项目 fresh 的成员") {
		t.Fatalf("error = %q", msg)
	}
}

// 管理员全可见：不查成员表，也不用被加进任何项目。
func TestTenantAdminSeesEverything(t *testing.T) {
	s, st := tenantServer(t)
	seedScenario(t, st, "checkout")
	seedScenario(t, st, "payments")

	rec, _ := as(t, s, "alice", http.MethodGet, "/api/v1/scenarios", nil)
	var list []map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list) != 2 {
		t.Fatalf("admin list len = %d, want 2", len(list))
	}
	// 管理员也能管任意项目的成员
	if err := st.CreateProject(context.Background(), &store.Project{ID: "payments"}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	rec, _ = as(t, s, "alice", http.MethodPost, "/api/v1/projects/payments/members",
		map[string]any{"actor": "bob", "role": "editor"})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin add member status = %d", rec.Code)
	}
}

// 严格模式但没有管理员 → 自动退回宽松：否则连第一个人都加不进去。
func TestTenantStrictWithoutAdminsFallsBack(t *testing.T) {
	t.Setenv("K6P_TENANT_STRICT", "1")
	t.Setenv("K6P_TENANT_ADMINS", "")
	if opt := TenantFromEnv(); opt.Strict {
		t.Fatalf("strict without admins should fall back to loose")
	}
	t.Setenv("K6P_TENANT_ADMINS", "alice, bob")
	opt := TenantFromEnv()
	if !opt.Strict || !opt.Admins["alice"] || !opt.Admins["bob"] {
		t.Fatalf("opt = %+v, want strict with alice+bob", opt)
	}
}
