package api

import (
	"bytes"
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

// doAs 与 do 一样，只是带上 X-K6P-Actor：控制台和 CLI 都是这么标身份。
func doAs(t *testing.T, h http.Handler, method, path, actor string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if actor != "" {
		req.Header.Set("X-K6P-Actor", actor)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestPerActorQuota 一个人不能把全局额度全占掉。
//
// 这是按人配额存在的唯一理由：全局上限 10 时，alice 连开十个就把三个同事的额度用完了，
// 而他们看到的是「平台满了」——规则写着 10，实际体验是 1。
func TestPerActorQuota(t *testing.T) {
	t.Setenv("K6P_MAX_ACTIVE_RUNS", "10")
	t.Setenv("K6P_MAX_DAILY_RUNS", "")
	t.Setenv("K6P_MAX_VUS_PER_RUN", "")
	t.Setenv("K6P_MAX_ACTIVE_RUNS_PER_USER", "1")
	t.Setenv("K6P_MAX_DAILY_RUNS_PER_USER", "")

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "actor.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := New(st, engine.New(st, "", dir, 2), "test", "0.54.0", nil).Handler()

	rec := do(t, h, http.MethodPost, "/api/v1/scenarios", map[string]any{
		"name": "按人配额", "spec": json.RawMessage(sampleSpec),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create scenario = %d: %s", rec.Code, rec.Body.String())
	}
	var scn store.Scenario
	_ = json.Unmarshal(rec.Body.Bytes(), &scn)

	// alice 已经有一个在跑（直接落库，模拟她刚发起的那次）。
	if err := st.CreateRun(context.Background(), &store.Run{
		ID: "run_alice_1", ScenarioID: scn.ID, Actor: "alice", Status: store.RunRunning,
	}); err != nil {
		t.Fatalf("seed alice run: %v", err)
	}

	// alice 再来一次：全局还有 9 个额度，但她自己被挡。
	rec = doAs(t, h, http.MethodPost, "/api/v1/runs", "alice", map[string]any{"scenarioId": scn.ID, "shards": 1})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("alice 第二次 status = %d body = %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "alice") || !strings.Contains(body, "K6P_MAX_ACTIVE_RUNS_PER_USER") {
		t.Fatalf("提示要说清是谁、改哪个变量，得到 %s", body)
	}
	// 被挡下的请求不许落库——那不是执行失败，是没开始。
	if n, _ := st.CountRunsSinceByActor(context.Background(), "alice", time.Now().Add(-24*time.Hour)); n != 1 {
		t.Fatalf("alice 库里应有 1 条，实际 %d", n)
	}

	// bob 发起同样的东西：不该被 alice 的用量挡住。
	rec = doAs(t, h, http.MethodPost, "/api/v1/runs", "bob", map[string]any{"scenarioId": scn.ID, "shards": 1})
	if rec.Code == http.StatusTooManyRequests {
		t.Fatalf("bob 被按人配额挡住了：%s", rec.Body.String())
	}
	// 本机没有 k6 时启动会 409，但执行记录已经落库，归属人要正确。
	runs, err := st.ListRuns(context.Background(), scn.ID, 10)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	var bobRun *store.Run
	for i := range runs {
		if runs[i].Actor == "bob" {
			bobRun = &runs[i]
		}
	}
	if bobRun == nil {
		t.Fatalf("bob 的执行没落库: %+v", runs)
	}
	if bobRun.TriggeredBy != "ui" {
		t.Fatalf("triggeredBy = %q，应保持 ui（身份在 Actor 上，不混在流程里）", bobRun.TriggeredBy)
	}

	// policy 带身份时要给「我的」用量，前端才能显示「我 1/1」。
	rec = doAs(t, h, http.MethodGet, "/api/v1/policy", "alice", nil)
	var pol struct {
		Quota struct {
			PerUser bool           `json:"perUser"`
			Actor   string         `json:"actor"`
			Mine    map[string]int `json:"mine"`
		} `json:"quota"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pol); err != nil {
		t.Fatalf("decode policy: %v", err)
	}
	if !pol.Quota.PerUser || pol.Quota.Actor != "alice" {
		t.Fatalf("policy quota = %+v", pol.Quota)
	}
	if pol.Quota.Mine["active"] != 1 || pol.Quota.Mine["maxActive"] != 1 {
		t.Fatalf("mine = %+v", pol.Quota.Mine)
	}
}

// TestActorFromTriggeredByFallback 老调用方把发起人写在 triggeredBy 里，也要认得出来。
//
// 不认的话，升级后「自己批自己」这条检查会因为 actor 变成 anonymous 而静默失效。
func TestActorFromTriggeredByFallback(t *testing.T) {
	cases := map[string]string{
		"alice":     "alice",     // 人名：当成身份
		"ui":        "anonymous", // 流程名：不是人
		"console":   "anonymous",
		"web":       "anonymous",
		"cli":       "anonymous",
		"schedule":  "anonymous",
		"":          "anonymous",
		"  carol  ": "carol",
	}
	for in, want := range cases {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil)
		if got := resolveActor(req, in); got != want {
			t.Errorf("resolveActor(%q) = %q, want %q", in, got, want)
		}
	}
	// 带了 header 就以 header 为准。
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil)
	req.Header.Set("X-K6P-Actor", "dave")
	if got := resolveActor(req, "alice"); got != "dave" {
		t.Errorf("header 应优先，得到 %q", got)
	}
}
