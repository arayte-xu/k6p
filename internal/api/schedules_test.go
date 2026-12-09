package api

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arayte-xu/k6p/internal/engine"
	"github.com/arayte-xu/k6p/internal/store"
)

func newScheduleServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "sch.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(st, engine.New(st, "", dir, 2), "test", "0.54.0", nil)
	return srv, srv.Handler()
}

func createScenario(t *testing.T, h http.Handler, name string) store.Scenario {
	t.Helper()
	rec := do(t, h, http.MethodPost, "/api/v1/scenarios", map[string]any{
		"name": name, "spec": json.RawMessage(sampleSpec),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create scenario = %d: %s", rec.Code, rec.Body.String())
	}
	var sc store.Scenario
	if err := json.Unmarshal(rec.Body.Bytes(), &sc); err != nil {
		t.Fatalf("decode scenario: %v", err)
	}
	return sc
}

func TestScheduleCRUD(t *testing.T) {
	_, h := newScheduleServer(t)
	sc := createScenario(t, h, "定时场景")

	rec := do(t, h, http.MethodPost, "/api/v1/schedules", map[string]any{
		"scenarioId": sc.ID, "cron": "*/5 * * * *", "shards": 1,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create schedule = %d: %s", rec.Code, rec.Body.String())
	}
	var sch store.Schedule
	if err := json.Unmarshal(rec.Body.Bytes(), &sch); err != nil {
		t.Fatalf("decode schedule: %v", err)
	}
	if sch.ID == "" || sch.Cron != "*/5 * * * *" || !sch.Enabled {
		t.Fatalf("schedule = %+v", sch)
	}
	if sch.NextRunAt == nil || !sch.NextRunAt.After(time.Now().Add(-time.Minute)) {
		t.Fatalf("nextRunAt 没算出来: %+v", sch.NextRunAt)
	}

	// 表达式写错要当场 400，别等触发那一刻才发现。
	rec = do(t, h, http.MethodPost, "/api/v1/schedules", map[string]any{
		"scenarioId": sc.ID, "cron": "*/0 * * * *",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法表达式 = %d: %s", rec.Code, rec.Body.String())
	}

	// 关掉它。
	rec = do(t, h, http.MethodPut, "/api/v1/schedules/"+sch.ID, map[string]any{"enabled": false})
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d: %s", rec.Code, rec.Body.String())
	}
	var updated store.Schedule
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if updated.Enabled {
		t.Fatal("应该已经停用")
	}

	rec = do(t, h, http.MethodGet, "/api/v1/schedules", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d", rec.Code)
	}
	var list []store.Schedule
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list) != 1 || list[0].ScenarioName != "定时场景" {
		t.Fatalf("list = %+v", list)
	}

	rec = do(t, h, http.MethodDelete, "/api/v1/schedules/"+sch.ID, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d", rec.Code)
	}
	rec = do(t, h, http.MethodGet, "/api/v1/schedules", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list) != 0 {
		t.Fatalf("删完还有 %d 条", len(list))
	}
}

// 定时任务没有人当场审批，所以生产目标必须在建规则时就拒掉。
func TestScheduleRejectsProdTarget(t *testing.T) {
	t.Setenv("K6P_PROD_HOSTS", "api.prod.example.com")
	_, h := newScheduleServer(t)

	spec := strings.Replace(sampleSpec, `"baseUrl": "http://127.0.0.1:9"`,
		`"baseUrl": "https://api.prod.example.com"`, 1)
	spec = strings.Replace(spec, `"env": "local"`, `"env": "prod"`, 1)
	spec = strings.Replace(spec, "{", `{"allowProdTest": true,`, 1)
	rec := do(t, h, http.MethodPost, "/api/v1/scenarios", map[string]any{
		"name": "生产场景", "spec": json.RawMessage(spec),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", rec.Code, rec.Body.String())
	}
	var sc store.Scenario
	_ = json.Unmarshal(rec.Body.Bytes(), &sc)

	rec = do(t, h, http.MethodPost, "/api/v1/schedules", map[string]any{
		"scenarioId": sc.ID, "cron": "0 9 * * *",
	})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "生产目标") {
		t.Fatalf("生产目标应当被拒，得到 %d: %s", rec.Code, rec.Body.String())
	}
}

// tickSchedules 是定时执行的心脏：到点就发起，并把下一次推后。
func TestTickSchedulesStartsRun(t *testing.T) {
	srv, h := newScheduleServer(t)
	sc := createScenario(t, h, "定时触发")

	rec := do(t, h, http.MethodPost, "/api/v1/schedules", map[string]any{
		"scenarioId": sc.ID, "cron": "*/5 * * * *",
	})
	var sch store.Schedule
	_ = json.Unmarshal(rec.Body.Bytes(), &sch)

	// 手工把它挪到过去，模拟「时间到了」。
	past := time.Now().Add(-time.Minute)
	if err := srv.store.MarkScheduleRan(context.Background(), sch.ID, past, past); err != nil {
		t.Fatalf("backdate: %v", err)
	}

	started, failed := srv.tickSchedules(context.Background(), time.Now())
	if started != 1 || failed != 0 {
		t.Fatalf("started=%d failed=%d，应当触发 1 次", started, failed)
	}

	runs, err := srv.store.ListRuns(context.Background(), sc.ID, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("应当留下 1 条执行，得到 %v (%v)", runs, err)
	}
	if runs[0].TriggeredBy != "schedule" {
		t.Fatalf("发起人应为 schedule，得到 %q", runs[0].TriggeredBy)
	}

	after, err := srv.store.GetSchedule(context.Background(), sch.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if after.LastRunAt == nil || after.NextRunAt == nil {
		t.Fatalf("时间戳没更新: %+v", after)
	}
	if !after.NextRunAt.After(time.Now()) {
		t.Fatalf("nextRunAt 应该被推到未来，得到 %v", *after.NextRunAt)
	}

	// 再跳一次不该重复触发：next_run_at 已经在未来了。
	if started, _ := srv.tickSchedules(context.Background(), time.Now()); started != 0 {
		t.Fatalf("同一个规则被触发了两次")
	}
}

// 触发失败（这里用配额挡住）也要推进 next_run_at，否则会每 20 秒重试一次。
func TestTickSchedulesAdvancesEvenWhenBlocked(t *testing.T) {
	t.Setenv("K6P_MAX_VUS_PER_RUN", "1") // sampleSpec 是 1 VU，配额改成 0 才挡得住
	t.Setenv("K6P_MAX_ACTIVE_RUNS", "")
	t.Setenv("K6P_MAX_DAILY_RUNS", "")
	srv, h := newScheduleServer(t)
	sc := createScenario(t, h, "被挡住的定时")

	// 用 2 VU 的场景，配额上限 1：触发时必然 429。
	spec2 := strings.Replace(sampleSpec, `"vus": 1`, `"vus": 2`, 1)
	rec := do(t, h, http.MethodPost, "/api/v1/scenarios", map[string]any{
		"name": "两 VU", "spec": json.RawMessage(spec2),
	})
	var sc2 store.Scenario
	_ = json.Unmarshal(rec.Body.Bytes(), &sc2)

	rec = do(t, h, http.MethodPost, "/api/v1/schedules", map[string]any{
		"scenarioId": sc2.ID, "cron": "*/5 * * * *",
	})
	var sch store.Schedule
	_ = json.Unmarshal(rec.Body.Bytes(), &sch)

	past := time.Now().Add(-time.Minute)
	_ = srv.store.MarkScheduleRan(context.Background(), sch.ID, past, past)

	started, failed := srv.tickSchedules(context.Background(), time.Now())
	if started != 0 || failed != 1 {
		t.Fatalf("started=%d failed=%d，配额应当挡下这一次", started, failed)
	}
	after, _ := srv.store.GetSchedule(context.Background(), sch.ID)
	if !after.NextRunAt.After(time.Now()) {
		t.Fatalf("失败也要推进下一次，得到 %v", *after.NextRunAt)
	}
	// 被挡下的触发不该留下执行记录。
	if runs, _ := srv.store.ListRuns(context.Background(), sc2.ID, 10); len(runs) != 0 {
		t.Fatalf("被挡下的触发留下了 %d 条执行", len(runs))
	}
	_ = sc
}
