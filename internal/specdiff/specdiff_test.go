package specdiff

import "testing"

// 一次真实形状的改动：vus 32→64、路径改了、断言加了一条、slo 放宽。
func TestDiffSpec(t *testing.T) {
	before := map[string]any{
		"version": float64(1),
		"load":    map[string]any{"model": "constant-vus", "vus": float64(32), "duration": "5m"},
		"flow": []any{
			map[string]any{"id": "orders", "method": "GET", "path": "/api/orders",
				"checks": []any{map[string]any{"name": "200", "expr": "status == 200"}}},
		},
		"slo": map[string]any{"p95": float64(500), "errorRate": 0.01},
	}
	after := map[string]any{
		"version": float64(1),
		"load":    map[string]any{"model": "constant-vus", "vus": float64(64), "duration": "5m"},
		"flow": []any{
			map[string]any{"id": "orders", "method": "GET", "path": "/api/v2/orders",
				"checks": []any{
					map[string]any{"name": "200", "expr": "status == 200"},
					map[string]any{"name": "有内容", "expr": "body.length > 0"},
				}},
		},
		"slo": map[string]any{"p95": float64(800), "errorRate": 0.01},
	}

	ch := Diff(before, after)
	want := map[string]string{
		"load.vus":               "changed",
		"flow[0].path":           "changed",
		"flow[0].checks[1].name": "added",
		"flow[0].checks[1].expr": "added",
		"slo.p95":                "changed",
	}
	if len(ch) != len(want) {
		t.Fatalf("差异条数 = %d, want %d: %+v", len(ch), len(want), ch)
	}
	for _, c := range ch {
		k, ok := want[c.Path]
		if !ok {
			t.Fatalf("多出来的差异: %+v", c)
		}
		if c.Kind != k {
			t.Fatalf("%s 的类型 = %s, want %s", c.Path, c.Kind, k)
		}
	}

	// 值的原文要能直接给人看，不能是 %v 出来的 Go 语法。
	for _, c := range ch {
		if c.Path == "load.vus" && (c.Old != "32" || c.New != "64") {
			t.Fatalf("vus 的值不对: %+v", c)
		}
	}
}

// 空数组 / 空对象被清空也要算变化，否则「把流程删了」会显示成什么都没改。
func TestDiffEmptyCollections(t *testing.T) {
	before := map[string]any{"flow": []any{map[string]any{"id": "a"}}}
	after := map[string]any{"flow": []any{}}
	ch := Diff(before, after)
	if len(ch) == 0 {
		t.Fatal("清空 flow 应该算变化")
	}
	// 空数组留一个 `flow: []` 的叶子，清空前那一条 flow[0].id 记为 removed。
	// 「变成空数组」本身是 added 还是 changed 不重要，重要的是别显示成「什么都没改」。
	var hasEmpty, hasRemoved bool
	for _, c := range ch {
		if c.Path == "flow" && c.New == "[]" {
			hasEmpty = true
		}
		if c.Path == "flow[0].id" && c.Kind == "removed" {
			hasRemoved = true
		}
	}
	if !hasEmpty || !hasRemoved {
		t.Fatalf("清空 flow 应同时留下空数组与删除项: %+v", ch)
	}
}

func TestDiffIdentical(t *testing.T) {
	spec := map[string]any{"load": map[string]any{"vus": float64(1)}}
	if ch := Diff(spec, spec); len(ch) != 0 {
		t.Fatalf("同一份快照不该有差异: %+v", ch)
	}
	if s := Summary(nil); s != "无变化" {
		t.Fatalf("Summary(nil) = %q", s)
	}
}

func TestSummaryGroupsByTopLevel(t *testing.T) {
	ch := []Change{
		{Path: "load.vus"}, {Path: "load.duration"},
		{Path: "flow[0].path"}, {Path: "slo.p95"},
	}
	got := Summary(ch)
	want := "改了 4 处（flow 1、load 2、slo 1）"
	if got != want {
		t.Fatalf("Summary = %q, want %q", got, want)
	}
}

// 排序必须稳定：同一对快照比两次，顺序要一样（UI 上不能跳）。
func TestDiffOrderIsStable(t *testing.T) {
	a := map[string]any{"b": float64(1), "a": float64(1), "c": float64(1)}
	b := map[string]any{"b": float64(2), "a": float64(2), "c": float64(2)}
	first := Diff(a, b)
	for i := 0; i < 20; i++ {
		again := Diff(a, b)
		for j := range first {
			if first[j] != again[j] {
				t.Fatalf("第 %d 次顺序变了: %+v vs %+v", i, first, again)
			}
		}
	}
	if first[0].Path != "a" {
		t.Fatalf("应按路径字典序: %+v", first)
	}
}
