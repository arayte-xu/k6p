package engine

import (
	"strings"
	"testing"
)

func TestPlaceProportionalToCapacity(t *testing.T) {
	targets := []AgentTarget{
		{ID: "weak", MaxVU: 100},
		{ID: "strong", MaxVU: 400},
	}
	shardVUs := []int{10, 10, 10, 10}
	got := Place(shardVUs, targets)

	count := map[string]int{}
	for _, idx := range got {
		count[targets[idx].ID]++
	}
	// 容量 1:4，四个等大分片只能是 1:3（分配是整数）。
	if count["weak"] != 1 || count["strong"] != 3 {
		t.Fatalf("放置 = %v (%v)，期望 weak=1 strong=3", got, count)
	}
}

func TestPlaceCoversEveryShard(t *testing.T) {
	targets := []AgentTarget{{ID: "only", MaxVU: 1000}}
	got := Place([]int{5, 7, 9}, targets)
	if len(got) != 3 {
		t.Fatalf("每个分片都要有落点，得到 %v", got)
	}
	for _, idx := range got {
		if idx != 0 {
			t.Fatalf("只有一台机器时分片必须都落上去，得到 %v", got)
		}
	}
}

// TestPlaceBigShardFirst 大的分片先放，避免最后剩下一个塞不进任何一台的碎分片。
func TestPlaceBigShardFirst(t *testing.T) {
	targets := []AgentTarget{
		{ID: "a", MaxVU: 100},
		{ID: "b", MaxVU: 250},
	}
	// 分片 0 特别大：应该落在容量最大的 b 上，而不是因为「轮转」被塞进 a。
	got := Place([]int{200, 50}, targets)
	if got[0] != 1 {
		t.Fatalf("最大分片应落在容量最大的机器上，得到 %v", got)
	}
}

func TestPlaceWithoutCapacityFallsBackToCores(t *testing.T) {
	targets := []AgentTarget{
		{ID: "small", CPUCores: 2}, // 80
		{ID: "big", CPUCores: 16},  // 640
	}
	got := Place([]int{10, 10, 10, 10, 10}, targets)
	count := map[string]int{}
	for _, idx := range got {
		count[targets[idx].ID]++
	}
	if count["big"] < 4 {
		t.Fatalf("按核数估容量时大机器应拿绝大多数分片，得到 %v", count)
	}
}

// TestPlaceUnknownCapacityIsFair 什么都不知道时按兜底容量平分，而不是把东西全塞给第一台。
func TestPlaceUnknownCapacityIsFair(t *testing.T) {
	targets := []AgentTarget{{ID: "x"}, {ID: "y"}}
	got := Place([]int{1, 1, 1, 1}, targets)
	count := map[string]int{}
	for _, idx := range got {
		count[targets[idx].ID]++
	}
	if count["x"] != 2 || count["y"] != 2 {
		t.Fatalf("未知容量应平分，得到 %v", count)
	}
}

func TestPlaceEmpty(t *testing.T) {
	if got := Place(nil, []AgentTarget{{ID: "a"}}); got != nil {
		t.Fatalf("没有分片应返回 nil，得到 %v", got)
	}
	// 没有远程机器时返回 nil，调用方据此走本机多进程。
	if got := Place([]int{1, 2}, nil); got != nil {
		t.Fatalf("没有机器应返回 nil，得到 %v", got)
	}
}

func TestPlacementSummary(t *testing.T) {
	targets := []AgentTarget{
		{ID: "weak", MaxVU: 10},
		{ID: "strong", MaxVU: 40},
	}
	vus := []int{10, 10, 10, 10}
	got := PlacementSummary(Place(vus, targets), vus, targets)
	if !strings.Contains(got, "weak=1/10VU") || !strings.Contains(got, "strong=3/30VU") {
		t.Fatalf("摘要 = %q", got)
	}

	// 超过容量的那台要带一个感叹号，扫一眼就知道谁吃紧了。
	over := []AgentTarget{{ID: "tiny", MaxVU: 5}}
	s := PlacementSummary(Place([]int{50}, over), []int{50}, over)
	if !strings.Contains(s, "!") {
		t.Fatalf("过载标记缺失：%q", s)
	}
}
