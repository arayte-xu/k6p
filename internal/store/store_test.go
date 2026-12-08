package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/arayte-xu/k6p/pkg/model"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	db := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(db)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestScenarioCRUD(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	sc := &Scenario{
		Name: "order-flow",
		Spec: model.Spec{
			Version: 1,
			Name:    "order-flow",
			Target:  model.Target{BaseURL: "${env.BASE_URL}"},
			Load:    model.Load{Model: "constant-vus", VUs: 10, Duration: "30s"},
			Flow:    []model.Step{{ID: "login", Method: "GET", Path: "/login"}},
		},
		Tags: map[string]string{"team": "trade"},
	}
	if err := s.CreateScenario(ctx, sc); err != nil {
		t.Fatalf("create: %v", err)
	}
	if sc.ID == "" || sc.SpecVersion != 1 {
		t.Fatalf("unexpected scenario: %+v", sc)
	}

	got, err := s.GetScenario(ctx, sc.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Spec.Load.VUs != 10 || got.Tags["team"] != "trade" {
		t.Fatalf("round trip mismatch: %+v", got)
	}

	got.Spec.Load.VUs = 50
	if err := s.UpdateScenario(ctx, got); err != nil {
		t.Fatalf("update: %v", err)
	}
	again, _ := s.GetScenario(ctx, sc.ID)
	if again.SpecVersion != 2 || again.Spec.Load.VUs != 50 {
		t.Fatalf("update not applied: %+v", again)
	}

	list, err := s.ListScenarios(ctx, 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %v %d", err, len(list))
	}

	if err := s.DeleteScenario(ctx, sc.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.GetScenario(ctx, sc.ID); err == nil {
		t.Fatal("expected error after delete")
	}
}

func TestRunLifecycle(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	r := &Run{
		ScenarioID:   "scn_x",
		ScenarioName: "order-flow",
		Spec:         model.Spec{Name: "order-flow", Load: model.Load{Model: "constant-vus"}},
		Mode:         "load",
		Env:          "staging",
		PlannedVUs:   100,
	}
	if err := s.CreateRun(ctx, r); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if r.Status != RunPending {
		t.Fatalf("default status: %s", r.Status)
	}

	if err := s.SetRunStatus(ctx, r.ID, RunRunning, ""); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetRun(ctx, r.ID)
	if got.Status != RunRunning || got.StartedAt == nil {
		t.Fatalf("running state: %+v", got)
	}

	if err := s.SetRunConclusion(ctx, r.ID, ConclusionPass, 4); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRunStatus(ctx, r.ID, RunCompleted, ""); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetRun(ctx, r.ID)
	if got.Status != RunCompleted || got.Conclusion != ConclusionPass || got.AgentCount != 4 {
		t.Fatalf("completed state: %+v", got)
	}
	if !got.Status.Terminal() {
		t.Fatal("completed should be terminal")
	}

	active, err := s.ListActiveRuns(ctx)
	if err != nil || len(active) != 0 {
		t.Fatalf("active runs: %v %d", err, len(active))
	}
}

func TestShardsBatchInsert(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	shards := []Shard{
		{RunID: "run_1", Seq: 0, Segment: "0:1/2", Target: "vus=50"},
		{RunID: "run_1", Seq: 1, Segment: "1:2/2", Target: "vus=50"},
	}
	if err := s.CreateShards(ctx, shards); err != nil {
		t.Fatalf("create shards: %v", err)
	}
	got, err := s.ListShards(ctx, "run_1")
	if err != nil || len(got) != 2 {
		t.Fatalf("list shards: %v %d", err, len(got))
	}
	if got[0].ID == got[1].ID {
		t.Fatal("shard ids should be unique")
	}

	now := time.Now().UTC()
	got[0].Status = "passed"
	got[0].ExitCode = 0
	got[0].SummaryJSON = `{"ok":true}`
	got[0].EndedAt = &now
	if err := s.UpdateShard(ctx, &got[0]); err != nil {
		t.Fatal(err)
	}
	again, _ := s.ListShards(ctx, "run_1")
	if again[0].Status != "passed" || again[0].EndedAt == nil {
		t.Fatalf("shard update: %+v", again[0])
	}
}

func TestAgentUpsertAndOnline(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	a := &Agent{ID: "agt_1", Hostname: "load-01", CPUCores: 16, MaxVU: 2400,
		Labels: map[string]string{"region": "sz"}, K6Versions: []string{"0.54.0"}}
	if err := s.UpsertAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertAgent(ctx, a); err != nil {
		t.Fatalf("second upsert should not fail: %v", err)
	}
	got, err := s.GetAgent(ctx, "agt_1")
	if err != nil {
		t.Fatal(err)
	}
	if got.CPUCores != 16 || got.Labels["region"] != "sz" || len(got.K6Versions) != 1 {
		t.Fatalf("agent round trip: %+v", got)
	}
	if !got.Online(time.Now()) {
		t.Fatal("fresh heartbeat should be online")
	}
	if (Agent{LastHeartbeat: time.Now().Add(-time.Minute)}).Online(time.Now()) {
		t.Fatal("stale heartbeat should be offline")
	}

	list, _ := s.ListAgents(ctx)
	if len(list) != 1 {
		t.Fatalf("list agents: %d", len(list))
	}
}

func TestInsightAndAuditAndStats(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if err := s.AddInsight(ctx, &Insight{RunID: "run_1", Type: InsightCapacityBreak,
		Severity: "warn", Title: "拐点", OffsetSec: 252}); err != nil {
		t.Fatal(err)
	}
	in, err := s.ListInsights(ctx, "run_1")
	if err != nil || len(in) != 1 || in[0].OffsetSec != 252 {
		t.Fatalf("insights: %v %+v", err, in)
	}

	if err := s.AddAudit(ctx, &Audit{Actor: "eddie", Action: "run.start", Target: "run_1"}); err != nil {
		t.Fatal(err)
	}
	au, err := s.ListAudit(ctx, 10)
	if err != nil || len(au) != 1 || au[0].Actor != "eddie" {
		t.Fatalf("audit: %v %+v", err, au)
	}

	stats, err := s.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats["scenarios"] != 0 {
		t.Fatalf("stats: %+v", stats)
	}
}
