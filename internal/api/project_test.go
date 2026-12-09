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

// TestPerProjectQuota 一个团队不能把平台占满，而另一个团队不该被连累。
//
// 按人配额管不到这件事：四条执行可以来自四个不同的人，全都属于同一个项目。
func TestPerProjectQuota(t *testing.T) {
	t.Setenv("K6P_MAX_ACTIVE_RUNS", "10")
	t.Setenv("K6P_MAX_DAILY_RUNS", "")
	t.Setenv("K6P_MAX_VUS_PER_RUN", "")
	t.Setenv("K6P_MAX_ACTIVE_RUNS_PER_PROJECT", "1")
	t.Setenv("K6P_MAX_DAILY_RUNS_PER_PROJECT", "")
	t.Setenv("K6P_MAX_ACTIVE_RUNS_PER_USER", "")
	t.Setenv("K6P_MAX_DAILY_RUNS_PER_USER", "")

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "project.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := New(st, engine.New(st, "", dir, 2), "test", "0.54.0", nil).Handler()

	newScn := func(name, project string) store.Scenario {
		t.Helper()
		rec := do(t, h, http.MethodPost, "/api/v1/scenarios", map[string]any{
			"name": name, "projectId": project, "spec": json.RawMessage(sampleSpec),
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create scenario = %d: %s", rec.Code, rec.Body.String())
		}
		var scn store.Scenario
		_ = json.Unmarshal(rec.Body.Bytes(), &scn)
		return scn
	}

	checkout := newScn("结算", "checkout")
	search := newScn("搜索", "search")
	if checkout.ProjectID != "checkout" {
		t.Fatalf("场景项目没存住: %q", checkout.ProjectID)
	}

	// checkout 已经有一个在跑（别人发起的也算 —— 这是项目维度，不是人的维度）。
	if err := st.CreateRun(context.Background(), &store.Run{
		ID: "run_co_1", ScenarioID: checkout.ID, ProjectID: "checkout",
		Actor: "bob", Status: store.RunRunning,
	}); err != nil {
		t.Fatalf("seed run: %v", err)
	}

	// alice 在 checkout 再来一次：她自己没跑过，但项目已经到顶了。
	rec := doAs(t, h, http.MethodPost, "/api/v1/runs", "alice", map[string]any{"scenarioId": checkout.ID, "shards": 1})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("checkout 第二次 status = %d body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "checkout") || !strings.Contains(body, "K6P_MAX_ACTIVE_RUNS_PER_PROJECT") {
		t.Fatalf("提示要说清是哪个项目、改哪个变量，得到 %s", body)
	}

	// 别的项目照常跑：这才是按项目配额的意义，否则它只是另一个全局配额。
	rec = doAs(t, h, http.MethodPost, "/api/v1/runs", "alice", map[string]any{"scenarioId": search.ID, "shards": 1})
	if rec.Code == http.StatusTooManyRequests {
		t.Fatalf("search 项目不该被 checkout 挡住：%s", rec.Body.String())
	}

	runs, err := st.ListRuns(context.Background(), search.ID, 10)
	if err != nil || len(runs) == 0 {
		t.Fatalf("search 的执行没落库: %v %+v", err, runs)
	}
	if runs[0].ProjectID != "search" {
		t.Fatalf("执行的项目 = %q，应从场景继承", runs[0].ProjectID)
	}

	// policy 带项目头时给项目用量，前端才能显示「checkout 1/1」。
	req := httptest.NewRequest(http.MethodGet, "/api/v1/policy", nil)
	req.Header.Set("X-K6P-Project", "checkout")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req)
	var pol struct {
		Quota struct {
			PerProject   bool           `json:"perProject"`
			Project      string         `json:"project"`
			ProjectUsage map[string]int `json:"projectUsage"`
		} `json:"quota"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &pol); err != nil {
		t.Fatalf("decode policy: %v", err)
	}
	if !pol.Quota.PerProject || pol.Quota.Project != "checkout" {
		t.Fatalf("policy quota = %+v", pol.Quota)
	}
	if pol.Quota.ProjectUsage["active"] != 1 || pol.Quota.ProjectUsage["maxActive"] != 1 {
		t.Fatalf("projectUsage = %+v", pol.Quota.ProjectUsage)
	}
}

// TestProjectDefaultsToDefault 不填项目就落在 default，单团队部署不该被迫想多租户。
func TestProjectDefaultsToDefault(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "p.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := New(st, engine.New(st, "", dir, 2), "test", "0.54.0", nil).Handler()

	rec := do(t, h, http.MethodPost, "/api/v1/scenarios", map[string]any{
		"name": "不填项目", "spec": json.RawMessage(sampleSpec),
	})
	var scn store.Scenario
	_ = json.Unmarshal(rec.Body.Bytes(), &scn)
	if scn.ProjectID != "default" {
		t.Fatalf("project = %q，应为 default", scn.ProjectID)
	}
}
