package engine

import (
	"fmt"
	"testing"

	"github.com/arayte-xu/k6p/internal/metrics"
	"github.com/arayte-xu/k6p/pkg/model"
)

func summaryJSON(reqs, bytes, durMs float64) string {
	return fmt.Sprintf(`{"metrics":{
		"http_reqs":{"type":"counter","contains":"default","values":{"count":%g,"rate":0}},
		"data_received":{"type":"counter","contains":"data","values":{"count":%g,"rate":0}}},
		"state":{"testRunDurationMs":%g}}`, reqs, bytes, durMs)
}

func parse(t *testing.T, raw string) *metrics.Summary {
	t.Helper()
	s, err := metrics.ParseSummary([]byte(raw))
	if err != nil {
		t.Fatalf("parse summary: %v", err)
	}
	return s
}

// TestMeasureSummaries 一次跑完的执行就是一杆秤：字节数除以请求数，就是「一个请求多大」。
func TestMeasureSummaries(t *testing.T) {
	// 两个分片同时跑 10 秒，各 10 个请求、各 2,048,000 字节 → 每个响应 204,800 字节。
	sums := []*metrics.Summary{
		parse(t, summaryJSON(10, 2048000, 10000)),
		parse(t, summaryJSON(10, 2048000, 10000)),
	}
	m, ok := MeasureSummaries(sums, 2)
	if !ok {
		t.Fatal("有完整数据时应能量出来")
	}
	if m.RespBytes != 204800 {
		t.Fatalf("每请求字节 = %g，应 204800", m.RespBytes)
	}
	// 20 个请求 / 10 秒 / 2 个 VU = 1 次/秒/VU
	if diff := m.RPSPerVU - 1.0; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("每 VU RPS = %g，应 1.0", m.RPSPerVU)
	}

	// 时长取最长的那片，不是求和：分片是并行的，求和会把 RPS 除以分片数。
	sums = []*metrics.Summary{
		parse(t, summaryJSON(10, 2048000, 10000)),
		parse(t, summaryJSON(10, 2048000, 5000)),
	}
	if m, _ := MeasureSummaries(sums, 2); m.RPSPerVU != 1.0 {
		t.Fatalf("并行分片的时长应取 max，得到 RPS=%g", m.RPSPerVU)
	}

	// 缺 data_received 时不量：只有一半数据的「实测」比估算更糟。
	onlyReqs := []*metrics.Summary{parse(t, `{"metrics":{"http_reqs":{"type":"counter","values":{"count":10}}},
		"state":{"testRunDurationMs":10000}}`)}
	if _, ok := MeasureSummaries(onlyReqs, 2); ok {
		t.Fatal("没有 data_received 时应拒绝测量")
	}
	if _, ok := MeasureSummaries(nil, 2); ok {
		t.Fatal("没有摘要时应拒绝测量")
	}
	if _, ok := MeasureSummaries(sums, 0); ok {
		t.Fatal("VU 数为 0 时应拒绝测量")
	}
}

// TestResolveDemandPrecedence 优先级：显式配置 > 实测 > 默认值。
func TestResolveDemandPrecedence(t *testing.T) {
	measured := &Measured{RunID: "run_prev", RespBytes: 204800, RPSPerVU: 2.5}

	// 1) 什么都没配、也没有历史：默认 10KB、1 次/秒/VU。
	d, note := resolveDemand(demandInput{MemMBPerVU: 3})
	if d.BytesPerSecPerVU != 10*1024*2 {
		t.Fatalf("默认带宽需求 = %g，应 %d", d.BytesPerSecPerVU, 10*1024*2)
	}
	if d.MemMBPerVU != 3 {
		t.Fatalf("内存 = %g，应 3", d.MemMBPerVU)
	}
	if note == "" {
		t.Fatal("需求来源要能写进日志，否则出了问题无法复现")
	}

	// 2) 有实测：用实测的 200KB 与 2.5 次/秒/VU。
	d, _ = resolveDemand(demandInput{Measured: measured, MemMBPerVU: 3})
	if d.BytesPerSecPerVU != 204800*2.5*2 {
		t.Fatalf("实测带宽需求 = %g，应 %g", d.BytesPerSecPerVU, 204800*2.5*2)
	}

	// 3) 显式配了 K6P_PLACE_RESP_KB：配的人更懂这个场景，盖掉实测的字节数，
	//    但每 VU 的 RPS 仍可取实测（那是量出来的请求速率，不是猜的）。
	d, _ = resolveDemand(demandInput{Measured: measured, EnvRespKB: 10, MemMBPerVU: 3})
	if d.BytesPerSecPerVU != 10*1024*2.5*2 {
		t.Fatalf("显式配置应盖掉实测字节数，得到 %g", d.BytesPerSecPerVU)
	}

	// 4) 场景写了 rate：每 VU 的 RPS 以场景为准（那是意图），字节数仍用实测。
	plan := &Plan{TotalRPS: 100, TotalVUs: 50}
	d, _ = resolveDemand(demandInput{Plan: plan, Measured: measured, MemMBPerVU: 3})
	if d.BytesPerSecPerVU != 204800*2*2 {
		t.Fatalf("rate 场景 = %g，应 %g", d.BytesPerSecPerVU, float64(204800*2*2))
	}

	// 5) 没有实测、只有 thinkTime：1/(t+0.2)。
	spec := &model.Spec{}
	spec.Load.ThinkTime = &model.ThinkTime{Min: 1, Max: 1}
	d, _ = resolveDemand(demandInput{Spec: spec, MemMBPerVU: 3})
	want := (1.0 / 1.2) * 10 * 1024 * 2
	if diff := d.BytesPerSecPerVU - want; diff > 1e-6 || diff < -1e-6 {
		t.Fatalf("thinkTime 场景 = %g，应 %g", d.BytesPerSecPerVU, want)
	}
}