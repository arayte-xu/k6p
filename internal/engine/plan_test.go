package engine

import (
	"encoding/json"
	"testing"

	"github.com/arayte-xu/k6p/pkg/model"
)

func TestPlanConstantVUs(t *testing.T) {
	spec := &model.Spec{Load: model.Load{Model: "constant-vus", VUs: 100, Duration: "1m"}}
	p, err := BuildPlan(spec, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Shards) != 3 {
		t.Fatalf("shards = %d", len(p.Shards))
	}
	// 100 不能整除 3，余数从前往后各加 1
	want := []string{"34", "33", "33"}
	for i, w := range want {
		if p.Shards[i].Env[EnvVUs] != w {
			t.Fatalf("shard %d vus = %s, want %s", i, p.Shards[i].Env[EnvVUs], w)
		}
	}
	if p.TotalVUs != 100 {
		t.Fatalf("total vus = %d", p.TotalVUs)
	}
	if p.Shards[0].Env[EnvDuration] != "1m" {
		t.Fatalf("duration not passed through: %+v", p.Shards[0].Env)
	}
}

func TestPlanRampingVUsKeepsCurveShape(t *testing.T) {
	spec := &model.Spec{Load: model.Load{
		Model:  "ramping-vus",
		Stages: []model.Stage{{Duration: "2m", Target: 100}, {Duration: "5m", Target: 500}},
	}}
	p, err := BuildPlan(spec, 2)
	if err != nil {
		t.Fatal(err)
	}

	for i, sh := range p.Shards {
		var stages []model.Stage
		if err := json.Unmarshal([]byte(sh.Env[EnvStages]), &stages); err != nil {
			t.Fatalf("shard %d stages not JSON: %v", i, err)
		}
		if len(stages) != 2 {
			t.Fatalf("shard %d stage count = %d", i, len(stages))
		}
		if stages[0].Duration != "2m" || stages[1].Duration != "5m" {
			t.Fatalf("durations should be preserved: %+v", stages)
		}
		if stages[1].Target != 250 {
			t.Fatalf("shard %d target = %d, want 250", i, stages[1].Target)
		}
	}
}

func TestPlanArrivalRateSplitsRateAndVUs(t *testing.T) {
	spec := &model.Spec{Load: model.Load{
		Model: "constant-arrival-rate", Rate: 300, TimeUnit: "1s", Duration: "5m",
		PreAllocatedVUs: 100, MaxVUs: 400,
	}}
	p, err := BuildPlan(spec, 3)
	if err != nil {
		t.Fatal(err)
	}
	for i, sh := range p.Shards {
		if sh.Env[EnvRate] != "100" {
			t.Fatalf("shard %d rate = %s", i, sh.Env[EnvRate])
		}
		if sh.Env[EnvPreVUs] != "34" { // ceil(100/3)
			t.Fatalf("shard %d preVUs = %s", i, sh.Env[EnvPreVUs])
		}
		if sh.Env[EnvMaxVUs] != "134" { // ceil(400/3)
			t.Fatalf("shard %d maxVUs = %s", i, sh.Env[EnvMaxVUs])
		}
	}
	if p.TotalRPS != 300 {
		t.Fatalf("total rps = %d", p.TotalRPS)
	}
}

func TestPlanIterationExecutorUsesSegments(t *testing.T) {
	spec := &model.Spec{Load: model.Load{Model: "per-vu-iterations", VUs: 50, Iterations: 500}}
	p, err := BuildPlan(spec, 4)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Exclusive {
		t.Fatal("iteration executor should be marked exclusive")
	}
	if p.Shards[0].Segment != "0:1/4" || p.Shards[3].Segment != "3:4/4" {
		t.Fatalf("segments: %+v", []string{p.Shards[0].Segment, p.Shards[3].Segment})
	}
	if got := p.Shards[0].SegmentSeq; got != "0,1/4,2/4,3/4,1" {
		t.Fatalf("segment sequence = %q", got)
	}
	// 迭代型不拆 VU，靠 segment 切分迭代空间
	if p.Shards[0].Env[EnvVUs] != "50" {
		t.Fatalf("vus should stay intact: %s", p.Shards[0].Env[EnvVUs])
	}
}

func TestPlanRejectsUnknownExecutor(t *testing.T) {
	if _, err := BuildPlan(&model.Spec{Load: model.Load{Model: "chaos"}}, 2); err == nil {
		t.Fatal("expected error")
	}
}

func TestEstimateCapacityBandwidthBound(t *testing.T) {
	spec := &model.Spec{Load: model.Load{
		Model: "constant-arrival-rate", Rate: 20000, TimeUnit: "1s", Duration: "10m",
	}}
	agents := []AgentProfile{{ID: "a1", CPUCores: 16, NetMbps: 1000}}

	c := EstimateCapacity(spec, agents, 20*1024, true)
	if c.EstimatedRPS != 20000 {
		t.Fatalf("rps = %d", c.EstimatedRPS)
	}
	if c.Bottleneck != "bandwidth" {
		t.Fatalf("bottleneck = %s", c.Bottleneck)
	}
	// 1Gbps × 60% / (20KB × 2) ≈ 1875 RPS，留 30% 水位后每台约 1300
	if c.PerAgentRPS < 1500 || c.PerAgentRPS > 2200 {
		t.Fatalf("per-agent rps = %d, unexpected", c.PerAgentRPS)
	}
	if c.RequiredAgents < 10 {
		t.Fatalf("required agents = %d, expected >= 10 for 20k rps", c.RequiredAgents)
	}
}

func TestEstimateCapacityPortsBound(t *testing.T) {
	spec := &model.Spec{Load: model.Load{
		Model: "constant-arrival-rate", Rate: 5000, TimeUnit: "1s", Duration: "5m",
	}}
	agents := []AgentProfile{{ID: "a1", CPUCores: 32, NetMbps: 10000}}

	c := EstimateCapacity(spec, agents, 1024, false)
	if c.Bottleneck != "ports" {
		t.Fatalf("bottleneck = %s, want ports", c.Bottleneck)
	}
}

func TestEstimateCapacityWithoutAgents(t *testing.T) {
	spec := &model.Spec{Load: model.Load{Model: "constant-vus", VUs: 10, Duration: "1m"}}
	c := EstimateCapacity(spec, nil, 0, true)
	if c.RequiredAgents != 0 {
		t.Fatalf("required = %d", c.RequiredAgents)
	}
	if len(c.Notes) == 0 {
		t.Fatal("should explain why it cannot estimate")
	}
}

func TestRatePerSecond(t *testing.T) {
	if got := ratePerSecond(100, "1s"); got != 100 {
		t.Fatalf("1s: %d", got)
	}
	if got := ratePerSecond(100, "1m"); got != 2 { // 100/60 ≈ 1.67，四舍五入
		t.Fatalf("1m: %d", got)
	}
	if got := ratePerSecond(100, ""); got != 100 {
		t.Fatalf("empty: %d", got)
	}
}
