package engine

import (
	"math"
	"strings"
	"testing"
)

// 三维放置的用例。
//
// 数字都挑得能让手算对上：带宽容量 = netMbps × 125000 × 60%，内存容量 = memMB × 80%。

func TestPlaceVUOnlyUnchanged(t *testing.T) {
	// 需求为空时必须和老的 VU 版算法逐片一致，否则「补上带宽」会悄悄改掉既有行为。
	targets := []AgentTarget{
		{ID: "weak", MaxVU: 100},
		{ID: "strong", MaxVU: 400},
	}
	vus := []int{10, 10, 10, 10}
	old := Place(vus, targets)
	got := PlaceDemand(vus, targets, Demand{})
	for i := range old {
		if old[i] != got[i] {
			t.Fatalf("分片 %d: 老算法 %d，新算法 %d", i, old[i], got[i])
		}
	}
}

// TestPlaceBandwidthDecides VU 一样多、带宽差 50 倍时，带宽才是瓶颈。
func TestPlaceBandwidthDecides(t *testing.T) {
	targets := []AgentTarget{
		{ID: "narrow", MaxVU: 8, NetMbps: 20},  // 1.5MB/s
		{ID: "wide", MaxVU: 8, NetMbps: 1000}, // 75MB/s
	}
	// 每 VU 每秒 1 次请求、响应体 200KB 双向算：一个 2VU 分片要 800KB/s。
	d := Demand{BytesPerSecPerVU: 200 * 1024 * 2}
	vus := []int{2, 2, 2, 2}
	got := PlaceDemand(vus, targets, d)

	count := map[string]int{}
	for _, idx := range got {
		count[targets[idx].ID]++
	}
	// narrow 一片就 55%、VU 再涨到 50% 就已经比 wide 紧，所以只该拿一片。
	if count["narrow"] != 1 || count["wide"] != 3 {
		t.Fatalf("带宽维度没起作用：%v (%v)", got, count)
	}
}

// TestPlaceMemoryBoundMachine 内存不够的机器，VU 再大也接不了分片。
//
// 这正是「只看 VU」最典型的误判：一台 400 VU、512MB 的机器在 VU 维度上很宽裕，
// 真跑起来 k6 会 OOM，分片莫名消失——现象是「执行少了一片」，报告上什么都不说。
func TestPlaceMemoryBoundMachine(t *testing.T) {
	targets := []AgentTarget{
		{ID: "roomy", MaxVU: 100, MemMB: 8000}, // 6.4GB 可用
		{ID: "tiny", MaxVU: 400, MemMB: 200},   // 160MB 可用
	}
	d := Demand{MemMBPerVU: 10}
	vus := []int{10, 10, 10, 10}

	// 只看 VU 时 tiny 容量最大，会拿走 3 片。
	count := map[string]int{}
	for _, idx := range Place(vus, targets) {
		count[targets[idx].ID]++
	}
	if count["tiny"] != 3 {
		t.Fatalf("前提不成立：只看 VU 时 tiny 应拿 3 片，得到 %v", count)
	}

	// 算上内存：一个 10VU 分片要 100MB，tiny 装一片就是 62%，roomy 才 1.6%。
	got := PlaceDemand(vus, targets, d)
	count = map[string]int{}
	for _, idx := range got {
		count[targets[idx].ID]++
	}
	if count["tiny"] != 0 || count["roomy"] != 4 {
		t.Fatalf("内存不够的机器不该接分片，得到 %v (%v)", got, count)
	}
}

// TestPlaceDominantResourceNotAverage 网卡满、CPU 闲的机器不能靠平均分骗到分片。
func TestPlaceDominantResourceNotAverage(t *testing.T) {
	targets := []AgentTarget{
		{ID: "netbound", MaxVU: 1000, NetMbps: 10},  // 0.75MB/s，VU 很闲
		{ID: "balanced", MaxVU: 100, NetMbps: 1000}, // 带宽很闲，VU 一般
	}
	d := Demand{BytesPerSecPerVU: 300 * 1024 * 2} // 每 VU 600KB/s
	got := PlaceDemand([]int{1, 1, 1, 1}, targets, d)

	count := map[string]int{}
	for _, idx := range got {
		count[targets[idx].ID]++
	}
	// 平均分会认为 netbound 还有 99% CPU 余量，于是把分片往里塞；按最紧一维算，它一片就 80%。
	if count["netbound"] > 1 {
		t.Fatalf("带宽紧的机器不该收超过一片，得到 %v (%v)", got, count)
	}
}

func TestPlaceOverloadByDimension(t *testing.T) {
	targets := []AgentTarget{{ID: "slownet", MaxVU: 100, NetMbps: 1}} // 75KB/s
	d := Demand{BytesPerSecPerVU: 200 * 1024 * 2}
	ov := PlacementOverloads([]int{5, 5}, targets, d)
	if len(ov) != 1 || ov[0].Dim != "net" {
		t.Fatalf("应只报带宽过载，得到 %+v", ov)
	}
	if ov[0].Want <= ov[0].Cap {
		t.Fatalf("过载判定的数字不对：%+v", ov[0])
	}

	// VU 与内存都不超时不该报。
	ok := []AgentTarget{{ID: "roomy", MaxVU: 1000, NetMbps: 10000, MemMB: 100000}}
	if ov := PlacementOverloads([]int{10}, ok, Demand{BytesPerSecPerVU: 1024, MemMBPerVU: 3}); len(ov) != 0 {
		t.Fatalf("容量充足时不该报过载：%+v", ov)
	}
}

func TestPlacementDetail(t *testing.T) {
	targets := []AgentTarget{{ID: "a", MaxVU: 100, NetMbps: 100, MemMB: 1000}}
	d := Demand{BytesPerSecPerVU: 200 * 1024 * 2, MemMBPerVU: 10}
	s := PlacementDetail(PlaceDemand([]int{20}, targets, d), []int{20}, targets, d)
	for _, want := range []string{"a=20VU", "vu=20%", "net=", "mem="} {
		if !strings.Contains(s, want) {
			t.Fatalf("明细 = %q，缺 %q", s, want)
		}
	}
	// 未知维度的机器不写那一维，免得把「不知道」显示成「0%」。
	bare := []AgentTarget{{ID: "b", MaxVU: 10}}
	s2 := PlacementDetail(PlaceDemand([]int{1}, bare, Demand{BytesPerSecPerVU: 1024, MemMBPerVU: 3}), []int{1}, bare, Demand{BytesPerSecPerVU: 1024, MemMBPerVU: 3})
	if strings.Contains(s2, "net=") || strings.Contains(s2, "mem=") {
		t.Fatalf("未知维度不该出现：%q", s2)
	}
}

func TestCapacityUnknownIsZero(t *testing.T) {
	// 没上报带宽/内存时容量是 0（不参与判定），而不是把每台机器都判成装满了。
	a := AgentTarget{ID: "x", MaxVU: 10}
	if a.CapacityBytesPerSec() != 0 || a.CapacityMemMB() != 0 {
		t.Fatalf("未知容量应为 0：%v %v", a.CapacityBytesPerSec(), a.CapacityMemMB())
	}
	b := AgentTarget{ID: "y", NetMbps: 1000, MemMB: 1000}
	if math.Abs(b.CapacityBytesPerSec()-75e6) > 1 {
		t.Fatalf("1Gbps 可用带宽 = %v", b.CapacityBytesPerSec())
	}
	if b.CapacityMemMB() != 800 {
		t.Fatalf("1GB 可用内存 = %v", b.CapacityMemMB())
	}
}