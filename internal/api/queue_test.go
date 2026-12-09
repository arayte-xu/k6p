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
	"github.com/arayte-xu/k6p/internal/quota"
	"github.com/arayte-xu/k6p/internal/store"
	"github.com/arayte-xu/k6p/pkg/model"
)

// queueServer 造一个能直接摸到内部状态的 Server，并把「怎么跑起来」换成替身：
// 队列要验的是排序、状态机、配额判定，不是 k6 进程本身。
func queueServer(t *testing.T, lim quota.Limits) (*Server, *store.Store, *[]string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	s := New(st, engine.New(st, "", dir, 2), "test", "0.54.0", nil)
	s.quota = lim
	started := &[]string{}
	s.launch = func(run *store.Run, shards int) error {
		*started = append(*started, run.ID)
		// 真编排器起来时会把状态推进到 provisioning；替身也照做，
		// 否则下一跳扫队会把同一条再起一遍，测不出「起过就不会再起」。
		return st.SetRunStatus(context.Background(), run.ID, store.RunProvisioning, "")
	}
	return s, st, started
}

func localSpec(dur string) model.Spec {
	return model.Spec{
		Version: 1,
		Name:    "排队用例",
		Target:  model.Target{BaseURL: "http://127.0.0.1:18099", Env: "local"},
		Load:    model.Load{Model: "constant-vus", VUs: 2, Duration: dur},
		Flow:    []model.Step{{ID: "s1", Method: "GET", Path: "/healthz"}},
	}
}

// occupant 代表「已经占着唯一槽位」的那次执行。
func occupant(t *testing.T, st *store.Store, project string) *store.Run {
	t.Helper()
	r := &store.Run{
		ScenarioID:   "scn_hold",
		ScenarioName: "占位",
		Spec:         localSpec("10s"),
		Status:       store.RunRunning,
		Mode:         "load",
		Env:          "local",
		PlannedVUs:   2,
		ProjectID:    project,
		Actor:        "alice",
		Shards:       1,
	}
	if err := st.CreateRun(context.Background(), r); err != nil {
		t.Fatalf("create occupant: %v", err)
	}
	return r
}

func queueScenario(t *testing.T, s *Server, project string) *store.Scenario {
	t.Helper()
	sc := &store.Scenario{Name: "排队场景", Spec: localSpec("5s"), Mode: "load", ProjectID: project}
	if err := s.store.CreateScenario(context.Background(), sc); err != nil {
		t.Fatalf("create scenario: %v", err)
	}
	return sc
}

func decodeRun(t *testing.T, rec *httptest.ResponseRecorder) store.Run {
	t.Helper()
	var run store.Run
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil {
		t.Fatalf("decode run: %v (%s)", err, rec.Body.String())
	}
	return run
}

// 槽位满了：说 queue 的进队，没说的照旧被拒。两条路都得留下能看懂的痕迹。
func TestQueueWhenSlotsFull(t *testing.T) {
	s, st, started := queueServer(t, quota.Limits{MaxActive: 1})
	h := s.Handler()
	sc := queueScenario(t, s, "default")
	hold := occupant(t, st, "default")

	rec := do(t, h, "POST", "/api/v1/runs", map[string]any{
		"scenarioId": sc.ID, "shards": 2, "queue": true,
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("排队应返回 202，得到 %d: %s", rec.Code, rec.Body.String())
	}
	run := decodeRun(t, rec)
	if run.Status != store.RunQueued {
		t.Fatalf("状态应为 queued，得到 %s", run.Status)
	}
	if !strings.Contains(run.Error, "排队中") || !strings.Contains(run.Error, "上限") {
		t.Fatalf("排队原因应写清为什么在排，得到 %q", run.Error)
	}
	if run.Shards != 2 {
		t.Fatalf("排队时要记住分片数，得到 %d", run.Shards)
	}
	if len(*started) != 0 {
		t.Fatalf("排队不该真的跑起来：%v", *started)
	}

	// 同一时刻不带 queue 的请求仍然是 429：排队是选择，不是默认。
	rec = do(t, h, "POST", "/api/v1/runs", map[string]any{"scenarioId": sc.ID, "shards": 1})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("不排队应返回 429，得到 %d: %s", rec.Code, rec.Body.String())
	}

	// 排队中的执行不占配额，否则队列会把自己锁死。
	active, err := st.ListActiveRuns(context.Background())
	if err != nil {
		t.Fatalf("list active: %v", err)
	}
	for _, r := range active {
		if r.ID == run.ID {
			t.Fatalf("排队中的执行被算进了 active：%s", run.ID)
		}
	}
	if len(active) != 1 || active[0].ID != hold.ID {
		t.Fatalf("active 应只剩占位那条，得到 %d 条", len(active))
	}

	// 排队位置与「为什么还轮不到」要能在执行详情里看到。
	rec = do(t, h, "GET", "/api/v1/runs/"+run.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get run: %d", rec.Code)
	}
	var view struct {
		Queue map[string]any `json:"queue"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode view: %v", err)
	}
	if view.Queue == nil {
		t.Fatalf("排队中的执行应带 queue 信息: %s", rec.Body.String())
	}
	if pos, _ := view.Queue["position"].(float64); pos != 1 {
		t.Fatalf("位置应为 1，得到 %v", view.Queue["position"])
	}
	if blocked, _ := view.Queue["blocked"].(string); !strings.Contains(blocked, "1/1") {
		t.Fatalf("应说明是被哪个数挡住，得到 %q", blocked)
	}
}

// 槽位一空，队头自动接上，而且是按当初要的分片数起。
func TestDispatchStartsWhenSlotFrees(t *testing.T) {
	s, st, started := queueServer(t, quota.Limits{MaxActive: 1})
	h := s.Handler()
	sc := queueScenario(t, s, "default")
	hold := occupant(t, st, "default")

	rec := do(t, h, "POST", "/api/v1/runs", map[string]any{
		"scenarioId": sc.ID, "shards": 2, "queue": true,
	})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("排队应 202，得到 %d: %s", rec.Code, rec.Body.String())
	}
	queued := decodeRun(t, rec)

	if n, aborted := s.dispatchQueue(context.Background()); n != 0 || aborted != 0 {
		t.Fatalf("槽位还占着时不该起任何执行，started=%d aborted=%d", n, aborted)
	}

	if err := st.SetRunStatus(context.Background(), hold.ID, store.RunCompleted, ""); err != nil {
		t.Fatalf("finish occupant: %v", err)
	}
	if n, aborted := s.dispatchQueue(context.Background()); n != 1 || aborted != 0 {
		t.Fatalf("槽位空出后应起 1 条，started=%d aborted=%d", n, aborted)
	}
	if len(*started) != 1 || (*started)[0] != queued.ID {
		t.Fatalf("起错了执行：%v（期望 %s）", *started, queued.ID)
	}

	run, err := st.GetRun(context.Background(), queued.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if run.Status != store.RunProvisioning {
		t.Fatalf("轮到后状态应推进，得到 %s", run.Status)
	}
	if run.Error != "" {
		t.Fatalf("轮到后不该还写着排队原因，得到 %q", run.Error)
	}

	// 再扫一遍不该重复起：队列里已经没有它了。
	if n, _ := s.dispatchQueue(context.Background()); n != 0 {
		t.Fatalf("同一条被执行了两次（started=%d）", n)
	}
}

// 等到超时还没轮到：放弃，并且说清楚当时被什么挡住。
func TestDispatchTimeoutAbandons(t *testing.T) {
	s, st, started := queueServer(t, quota.Limits{MaxActive: 1})
	s.SetQueue(QueueOptions{Tick: time.Millisecond, MaxWait: time.Millisecond})
	sc := queueScenario(t, s, "default")
	occupant(t, st, "default")

	r := &store.Run{
		ScenarioID:   sc.ID,
		ScenarioName: sc.Name,
		Spec:         sc.Spec,
		Status:       store.RunQueued,
		Mode:         "load",
		Env:          "local",
		PlannedVUs:   2,
		ProjectID:    "default",
		Actor:        "alice",
		Shards:       2,
		CreatedAt:    time.Now().Add(-time.Hour),
	}
	if err := st.CreateRun(context.Background(), r); err != nil {
		t.Fatalf("create queued: %v", err)
	}

	if n, aborted := s.dispatchQueue(context.Background()); n != 0 || aborted != 1 {
		t.Fatalf("应放弃 1 条，started=%d aborted=%d", n, aborted)
	}
	if len(*started) != 0 {
		t.Fatalf("超时的不该被跑起来：%v", *started)
	}
	got, err := st.GetRun(context.Background(), r.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.Status != store.RunAborted {
		t.Fatalf("超时应转 aborted，得到 %s", got.Status)
	}
	if !strings.Contains(got.Error, "放弃") || !strings.Contains(got.Error, "1/1") {
		t.Fatalf("超时原因应给出等了多久、被什么挡住，得到 %q", got.Error)
	}
}

// 先来先跑，但不做严格队头阻塞：一个项目占满自己的配额，不该拖住别的项目。
func TestDispatchProjectBlockedDoesNotBlockOthers(t *testing.T) {
	s, st, started := queueServer(t, quota.Limits{MaxActivePerProject: 1})
	s.SetQueue(QueueOptions{Tick: time.Second, MaxWait: time.Hour})
	scA := queueScenario(t, s, "checkout")
	scB := queueScenario(t, s, "search")
	occupant(t, st, "checkout") // checkout 已经 1/1

	early := &store.Run{
		ScenarioID: scA.ID, ScenarioName: scA.Name, Spec: scA.Spec, Status: store.RunQueued,
		Mode: "load", Env: "local", PlannedVUs: 2, ProjectID: "checkout", Actor: "alice", Shards: 2,
		CreatedAt: time.Now().Add(-2 * time.Minute),
	}
	late := &store.Run{
		ScenarioID: scB.ID, ScenarioName: scB.Name, Spec: scB.Spec, Status: store.RunQueued,
		Mode: "load", Env: "local", PlannedVUs: 2, ProjectID: "search", Actor: "bob", Shards: 2,
		CreatedAt: time.Now().Add(-time.Minute),
	}
	for _, r := range []*store.Run{early, late} {
		if err := st.CreateRun(context.Background(), r); err != nil {
			t.Fatalf("create queued: %v", err)
		}
	}

	if n, _ := s.dispatchQueue(context.Background()); n != 1 {
		t.Fatalf("应只起后面那条空的，started=%d", n)
	}
	if len(*started) != 1 || (*started)[0] != late.ID {
		t.Fatalf("起错了执行：%v", *started)
	}
	if got, _ := st.GetRun(context.Background(), early.ID); got.Status != store.RunQueued {
		t.Fatalf("被自己项目挡住的应继续排队，得到 %s", got.Status)
	}
}

// 排队中的执行可以直接取消：没有分片可停，状态一步到 aborted。
func TestCancelQueuedRun(t *testing.T) {
	s, st, started := queueServer(t, quota.Limits{MaxActive: 1})
	h := s.Handler()
	sc := queueScenario(t, s, "default")
	occupant(t, st, "default")

	rec := do(t, h, "POST", "/api/v1/runs", map[string]any{"scenarioId": sc.ID, "queue": true})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("排队应 202，得到 %d: %s", rec.Code, rec.Body.String())
	}
	run := decodeRun(t, rec)

	rec = do(t, h, "POST", "/api/v1/runs/"+run.ID+"/stop", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("取消排队应 200，得到 %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["mode"] != "dequeue" {
		t.Fatalf("应说明是退出队列，得到 %v", out["mode"])
	}
	got, err := st.GetRun(context.Background(), run.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if got.Status != store.RunAborted || !strings.Contains(got.Error, "取消") {
		t.Fatalf("取消后应为 aborted 且写明原因，得到 %s / %q", got.Status, got.Error)
	}

	// 取消掉的不该再被扫队拉起来。
	if n, _ := s.dispatchQueue(context.Background()); n != 0 {
		t.Fatalf("已取消的排队执行被拉起来了")
	}
	if len(*started) != 0 {
		t.Fatalf("不该起任何执行：%v", *started)
	}
}

// 单次 VU 超限这种「等多久都不会变好」的限制，不该给排队的机会。
func TestQueueRejectsNonTransientLimit(t *testing.T) {
	s, _, _ := queueServer(t, quota.Limits{MaxVUs: 1})
	h := s.Handler()
	sc := queueScenario(t, s, "default")

	rec := do(t, h, "POST", "/api/v1/runs", map[string]any{"scenarioId": sc.ID, "queue": true})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("VU 超限应直接拒，得到 %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "VU") {
		t.Fatalf("拒绝原因应提到 VU：%s", rec.Body.String())
	}
}

// 真编排器的 Start 是异步的：它先返回，状态由 goroutine 稍后写库。
// 之前的单测替身同步写状态，正好把这个窗口盖住了——配额 1 也能一轮起 3 条。
func TestQueueRespectsQuotaWhenStartIsAsync(t *testing.T) {
	s, st, started := queueServer(t, quota.Limits{MaxActive: 1})
	s.launch = func(run *store.Run, shards int) error {
		*started = append(*started, run.ID)
		return nil // 不写库：与真 orch.Start 一致
	}

	ctx := context.Background()
	for i := 0; i < 3; i++ {
		r := &store.Run{
			ScenarioID: "scn_q", ScenarioName: "排队", Spec: localSpec("10s"),
			Status: store.RunQueued, Mode: "load", Env: "local",
			PlannedVUs: 2, ProjectID: "default", Actor: "alice", Shards: 1,
		}
		if err := st.CreateRun(ctx, r); err != nil {
			t.Fatalf("create queued: %v", err)
		}
	}

	if n, _ := s.dispatchQueue(ctx); n != 1 {
		t.Fatalf("配额 MaxActive=1，一轮却放行了 %d 条", n)
	}
	// 再扫一遍也不该再起：占住的那条现在算「进行中」。
	if n, _ := s.dispatchQueue(ctx); n != 0 {
		t.Fatalf("第二轮又放行了 %d 条", n)
	}
	if len(*started) != 1 {
		t.Fatalf("总共起了 %d 条，应当 1 条", len(*started))
	}
}

// 占位是原子的：同一条被处理两次时，第二次必须拿不到。
func TestReserveQueuedRunIsExclusive(t *testing.T) {
	_, st, _ := queueServer(t, quota.Limits{})
	ctx := context.Background()
	r := &store.Run{
		ScenarioID: "scn_q", ScenarioName: "排队", Spec: localSpec("10s"),
		Status: store.RunQueued, Mode: "load", Env: "local",
		PlannedVUs: 1, ProjectID: "default", Actor: "alice", Shards: 1,
		Error: "排队中：槽位满了",
	}
	if err := st.CreateRun(ctx, r); err != nil {
		t.Fatalf("create: %v", err)
	}
	ok, err := st.ReserveQueuedRun(ctx, r.ID)
	if err != nil || !ok {
		t.Fatalf("第一次占位: ok=%v err=%v", ok, err)
	}
	if ok, _ := st.ReserveQueuedRun(ctx, r.ID); ok {
		t.Fatal("同一条被占了两次")
	}
	got, err := st.GetRun(ctx, r.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.Status != store.RunProvisioning || got.Error != "" {
		t.Fatalf("占位后应翻到 provisioning 且清掉排队原因，得到 %s / %q", got.Status, got.Error)
	}
}
