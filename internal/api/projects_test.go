package api

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arayte-xu/k6p/internal/engine"
	"github.com/arayte-xu/k6p/internal/store"
)

// TestProjectDirectory 项目从「字符串标签」变成「能查、能统计、能删」的对象。
//
// 没有目录时，拼错一个 projectId 就凭空多出一个项目，而且没有任何地方
// 能看出「checkout 有几个场景、今天跑了几次」。
func TestProjectDirectory(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "dir.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := New(st, engine.New(st, "", dir, 2), "test", "0.54.0", nil).Handler()

	// 目录一开始是空的：default 由 server 启动时登记，这里没走 main，所以先手动建。
	if rec := do(t, h, http.MethodPost, "/api/v1/projects", map[string]any{
		"id": "checkout", "name": "结算链路",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create project = %d: %s", rec.Code, rec.Body.String())
	}

	// 同名再建一次是冲突，不能静默覆盖别人的项目。
	if rec := do(t, h, http.MethodPost, "/api/v1/projects", map[string]any{"id": "checkout"}); rec.Code != http.StatusConflict {
		t.Fatalf("重复创建 = %d，应 409: %s", rec.Code, rec.Body.String())
	}

	// id 会出现在 URL、日志和告警文案里，带空格读不通。
	if rec := do(t, h, http.MethodPost, "/api/v1/projects", map[string]any{"id": "check out"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("非法 id = %d，应 400: %s", rec.Code, rec.Body.String())
	}

	// 场景第一次引用一个没建过的项目 id，自动登记进目录 —— 不能逼人先建项目。
	rec := do(t, h, http.MethodPost, "/api/v1/scenarios", map[string]any{
		"name": "结算压测", "projectId": "search", "spec": json.RawMessage(sampleSpec),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create scenario = %d: %s", rec.Code, rec.Body.String())
	}
	var scn store.Scenario
	_ = json.Unmarshal(rec.Body.Bytes(), &scn)

	_ = st.CreateRun(context.Background(), &store.Run{
		ID: "run_dir_1", ScenarioID: scn.ID, ProjectID: "search",
		Actor: "bob", Status: store.RunRunning,
	})

	rec = do(t, h, http.MethodGet, "/api/v1/projects", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d: %s", rec.Code, rec.Body.String())
	}
	var list []projectView
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v (%s)", err, rec.Body.String())
	}
	byID := map[string]projectView{}
	for _, p := range list {
		byID[p.ID] = p
	}
	if _, ok := byID["search"]; !ok {
		t.Fatalf("场景引用的项目没自动登记，list = %+v", list)
	}
	if byID["search"].Scenarios != 1 || byID["search"].Runs != 1 {
		t.Fatalf("用量 = 场景 %d 执行 %d，应为 1/1", byID["search"].Scenarios, byID["search"].Runs)
	}
	if byID["search"].Today != 1 || byID["search"].Active != 1 {
		t.Fatalf("今天/进行中 = %d/%d，应为 1/1", byID["search"].Today, byID["search"].Active)
	}

	// 单项目：看图不用翻列表。
	rec = do(t, h, http.MethodGet, "/api/v1/projects/search", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get = %d: %s", rec.Code, rec.Body.String())
	}
	var one projectView
	_ = json.Unmarshal(rec.Body.Bytes(), &one)
	if one.Name != "" && one.ID != "search" {
		t.Fatalf("get 返回了别的项目: %+v", one)
	}

	// 改名不动用量。
	if rec := do(t, h, http.MethodPut, "/api/v1/projects/search", map[string]any{"name": "搜索服务"}); rec.Code != http.StatusOK {
		t.Fatalf("update = %d: %s", rec.Code, rec.Body.String())
	}
	if p, _ := st.GetProject(context.Background(), "search"); p == nil || p.Name != "搜索服务" {
		t.Fatalf("改名没落库: %+v", p)
	}

	// 有引用就不许删：删了下次一引用又自动建回来，等于没删。
	rec = do(t, h, http.MethodDelete, "/api/v1/projects/search", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("删有引用的项目 = %d，应 409: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "1 个场景、1 条执行") {
		t.Fatalf("提示要报数量，得到 %s", rec.Body.String())
	}

	// 空项目能删。
	if rec := do(t, h, http.MethodDelete, "/api/v1/projects/checkout", nil); rec.Code != http.StatusOK {
		t.Fatalf("删空项目 = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := do(t, h, http.MethodGet, "/api/v1/projects/checkout", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("删后 get = %d，应 404", rec.Code)
	}

	// default 是兜底归属，删了所有没填项目的场景就无处安放。
	if rec := do(t, h, http.MethodPost, "/api/v1/projects", map[string]any{"id": "default"}); rec.Code != http.StatusCreated {
		t.Fatalf("建 default = %d: %s", rec.Code, rec.Body.String())
	}
	rec = do(t, h, http.MethodDelete, "/api/v1/projects/default", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("删 default = %d，应 409: %s", rec.Code, rec.Body.String())
	}
}

// TestProjectUsageQuotaFields 项目页要能直接画出「进行中 2/3」，所以视图里得带配额上限。
func TestProjectUsageQuotaFields(t *testing.T) {
	t.Setenv("K6P_MAX_ACTIVE_RUNS_PER_PROJECT", "2")
	t.Setenv("K6P_MAX_DAILY_RUNS_PER_PROJECT", "5")

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "q.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := New(st, engine.New(st, "", dir, 2), "test", "0.54.0", nil).Handler()

	if err := st.EnsureProject(context.Background(), "checkout"); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	rec := do(t, h, http.MethodGet, "/api/v1/projects/checkout", nil)
	var v projectView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if v.MaxActive != 2 || v.MaxDaily != 5 || !v.UnderQuota {
		t.Fatalf("配额字段 = %+v，应 2/5 且 underQuota", v)
	}
}