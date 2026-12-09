package recover

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/arayte-xu/k6p/internal/store"
)

// fakeK6 模拟 k6 的 HTTP 控制端口，只关心收到什么停止请求。
type fakeK6 struct {
	mu       sync.Mutex
	hits     int
	payloads []string
	srv      *httptest.Server
}

func newFakeK6(t *testing.T, status int) *fakeK6 {
	t.Helper()
	f := &fakeK6{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch && r.URL.Path == "/v1/status" {
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.hits++
			f.payloads = append(f.payloads, string(body))
			f.mu.Unlock()
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "k6p.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// seed 造一条「正在跑」的执行。
func seed(t *testing.T, st *store.Store, status store.RunStatus, shards []store.Shard) string {
	t.Helper()
	ctx := context.Background()
	run := &store.Run{ScenarioID: "scn_1", ScenarioName: "订单主链路", Mode: "load", TriggeredBy: "ui"}
	if err := st.CreateRun(ctx, run); err != nil {
		t.Fatalf("create run: %v", err)
	}
	for i := range shards {
		shards[i].RunID = run.ID
		if shards[i].Status == "" {
			shards[i].Status = "running"
		}
	}
	if err := st.CreateShards(ctx, shards); err != nil {
		t.Fatalf("create shards: %v", err)
	}
	if err := st.SetRunStatus(ctx, run.ID, status, ""); err != nil {
		t.Fatalf("set status: %v", err)
	}
	return run.ID
}

func TestRunStopsLocalShardsAndMarksOrphaned(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	k1 := newFakeK6(t, 200)
	k2 := newFakeK6(t, 200)
	runID := seed(t, st, store.RunRunning, []store.Shard{
		{Seq: 0, PID: 1234, ControlAddr: k1.srv.URL, Status: "running"},
		{Seq: 1, PID: 1235, ControlAddr: k2.srv.URL, Status: "running"},
	})

	got, err := Run(ctx, st, Options{})
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("results = %d, want 1", len(got))
	}
	if got[0].Stopped != 2 || got[0].Unreachable != 0 {
		t.Errorf("stopped/unreachable = %d/%d, want 2/0", got[0].Stopped, got[0].Unreachable)
	}
	if k1.hits != 1 || k2.hits != 1 {
		t.Errorf("k6 hits = %d/%d, want 1/1", k1.hits, k2.hits)
	}

	// 停止请求必须是 k6 的 JSON:API 结构，顶层 {"stopped":true} 会被静默忽略。
	var body map[string]any
	if err := json.Unmarshal([]byte(k1.payloads[0]), &body); err != nil {
		t.Fatalf("payload not json: %v", err)
	}
	data, _ := body["data"].(map[string]any)
	attrs, _ := data["attributes"].(map[string]any)
	if attrs["stopped"] != true {
		t.Errorf("payload = %s, want data.attributes.stopped=true", k1.payloads[0])
	}

	run, err := st.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if run.Status != store.RunOrphaned {
		t.Errorf("status = %s, want orphaned", run.Status)
	}
	if run.EndedAt == nil {
		t.Error("ended_at should be set so the UI stops showing 运行中")
	}
	if !strings.Contains(run.Error, "2 个残留进程已停止") {
		t.Errorf("error = %q", run.Error)
	}

	shards, _ := st.ListShards(ctx, runID)
	for _, sh := range shards {
		if sh.Status != "orphaned" {
			t.Errorf("shard %d status = %s, want orphaned", sh.Seq, sh.Status)
		}
	}

	insights, _ := st.ListInsights(ctx, runID)
	if len(insights) != 1 || insights[0].Type != store.InsightRecovered {
		t.Fatalf("insights = %+v, want one recovered", insights)
	}
	if insights[0].Severity != "warn" {
		t.Errorf("severity = %s, want warn", insights[0].Severity)
	}
}

func TestRunTolerantToDeadProcess(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	// 分片已经自己退了：控制地址连不上，也要照样把 run 收尾。
	runID := seed(t, st, store.RunRunning, []store.Shard{
		{Seq: 0, PID: 999999, ControlAddr: "http://127.0.0.1:1", Status: "running"},
	})

	got, err := Run(ctx, st, Options{Timeout: 300 * 1e6})
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if got[0].Stopped != 0 || got[0].Unreachable != 1 {
		t.Errorf("stopped/unreachable = %d/%d, want 0/1", got[0].Stopped, got[0].Unreachable)
	}
	run, _ := st.GetRun(ctx, runID)
	if run.Status != store.RunOrphaned {
		t.Errorf("status = %s, want orphaned", run.Status)
	}
}

func TestRunIgnoresFinishedShards(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	k := newFakeK6(t, 200)
	runID := seed(t, st, store.RunRunning, []store.Shard{
		{Seq: 0, PID: 1, ControlAddr: k.srv.URL, Status: "passed"},
		{Seq: 1, PID: 0, ControlAddr: "", Status: "running"}, // 没记控制地址的老数据
	})

	got, err := Run(ctx, st, Options{})
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if k.hits != 0 {
		t.Errorf("finished shard should not be stopped, hits=%d", k.hits)
	}
	if got[0].Stopped != 0 {
		t.Errorf("stopped = %d, want 0", got[0].Stopped)
	}
	shards, _ := st.ListShards(ctx, runID)
	if shards[1].Status != "orphaned" || !strings.Contains(shards[1].Error, "未记录控制地址") {
		t.Errorf("shard without control addr = %+v", shards[1])
	}
}

func TestRunLeavesTerminalRunsAlone(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	k := newFakeK6(t, 200)
	seed(t, st, store.RunCompleted, []store.Shard{
		{Seq: 0, PID: 42, ControlAddr: k.srv.URL, Status: "running"},
	})

	got, err := Run(ctx, st, Options{})
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("results = %d, want 0 for completed run", len(got))
	}
	if k.hits != 0 {
		t.Errorf("completed run's shard must not be touched, hits=%d", k.hits)
	}
}

func TestRunStopsRemoteShardViaAgent(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()

	var (
		mu   sync.Mutex
		path string
		body string
		tok  string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		path, body, tok = r.URL.Path, string(b), r.Header.Get("X-K6P-Agent-Token")
		mu.Unlock()
		w.WriteHeader(200)
	}))
	defer srv.Close()

	t.Setenv("K6P_AGENT_TOKEN", "secret")
	seed(t, st, store.RunRunning, []store.Shard{
		{Seq: 0, PID: 7, AgentID: "10.0.0.11:9090", ControlAddr: srv.URL + "/v1/jobs/job_abc", Status: "running"},
	})

	if _, err := Run(ctx, st, Options{}); err != nil {
		t.Fatalf("recover: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if path != "/v1/jobs/job_abc/stop" {
		t.Errorf("path = %s, want /v1/jobs/job_abc/stop", path)
	}
	if body != "" {
		t.Errorf("remote stop should send no body, got %q", body)
	}
	if tok != "secret" {
		t.Errorf("agent token header = %q", tok)
	}
}
