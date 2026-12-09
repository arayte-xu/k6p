package api

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/arayte-xu/k6p/internal/store"
	"github.com/arayte-xu/k6p/pkg/model"
)

// 改场景这件事，平台以前什么都不留：改完只剩一个 spec_version 数字，
// 谁改的、改了什么、上一版长什么样，全都找不回来。
func TestScenarioRevisions(t *testing.T) {
	h := newTestServer(t)

	base := map[string]any{
		"version": 1,
		"name":    "修订测试",
		"target":  map[string]any{"baseUrl": "http://example.com"},
		"load":    map[string]any{"model": "constant-vus", "vus": 2, "duration": "5s"},
		"flow": []any{map[string]any{
			"id": "a", "method": "GET", "path": "/a",
			"checks": []any{map[string]any{"name": "200", "expr": "status == 200"}},
		}},
		"slo": map[string]any{"p95": 500, "errorRate": 0.01},
	}

	create := func(spec map[string]any, actor string) string {
		t.Helper()
		rec := doAs(t, h, http.MethodPost, "/api/v1/scenarios", actor,
			map[string]any{"name": "修订测试", "spec": spec})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create = %d: %s", rec.Code, rec.Body.String())
		}
		var out struct{ ID string }
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.ID
	}

	id := create(base, "alice")

	// 第二版：vus 2 → 8，路径改了，多一条断言。
	next := map[string]any{
		"version": 1,
		"name":    "修订测试",
		"target":  map[string]any{"baseUrl": "http://example.com"},
		"load":    map[string]any{"model": "constant-vus", "vus": 8, "duration": "5s"},
		"flow": []any{map[string]any{
			"id": "a", "method": "GET", "path": "/b",
			"checks": []any{
				map[string]any{"name": "200", "expr": "status == 200"},
				map[string]any{"name": "非空", "expr": "body.length > 0"},
			},
		}},
		"slo": map[string]any{"p95": 800, "errorRate": 0.01},
	}
	rec := doAs(t, h, http.MethodPut, "/api/v1/scenarios/"+id, "bob",
		map[string]any{"name": "修订测试", "spec": next, "note": "扩到 8 VU"})
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d: %s", rec.Code, rec.Body.String())
	}

	// 列表：两版，新的在前，第一版是「起点」。
	rec = do(t, h, http.MethodGet, "/api/v1/scenarios/"+id+"/revisions", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d: %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Revisions []struct {
			Rev     int    `json:"rev"`
			Actor   string `json:"actor"`
			Note    string `json:"note"`
			Summary string `json:"summary"`
			Changes []struct {
				Path string `json:"path"`
				Kind string `json:"kind"`
				Old  string `json:"old"`
				New  string `json:"new"`
			} `json:"changes"`
		} `json:"revisions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(list.Revisions) != 2 {
		t.Fatalf("应有 2 版, got %d: %s", len(list.Revisions), rec.Body.String())
	}
	cur, prev := list.Revisions[0], list.Revisions[1]
	if cur.Rev != 2 || prev.Rev != 1 {
		t.Fatalf("版本顺序不对: %d, %d", cur.Rev, prev.Rev)
	}
	if cur.Actor != "bob" || cur.Note != "扩到 8 VU" {
		t.Fatalf("第二版应记 bob 与备注, got %q %q", cur.Actor, cur.Note)
	}
	if prev.Summary != "起点" || len(prev.Changes) != 0 {
		t.Fatalf("第一版应是起点, got %q / %d 处", prev.Summary, len(prev.Changes))
	}
	want := map[string]string{
		"load.vus":               "8",
		"flow[0].path":           `"/b"`,
		"slo.p95":                "800",
		"flow[0].checks[1].name": `"非空"`,
	}
	got := map[string]string{}
	for _, c := range cur.Changes {
		got[c.Path] = c.New
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s 的新值 = %q, want %q（全部差异 %v）", k, got[k], v, got)
		}
	}

	// 详情：能拿回当时的完整脚本，而不是只有差异。
	rec = do(t, h, http.MethodGet, "/api/v1/scenarios/"+id+"/revisions/1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get rev1 = %d: %s", rec.Code, rec.Body.String())
	}
	var detail struct {
		Revision struct {
			Rev  int        `json:"rev"`
			Spec model.Spec `json:"Spec"`
		} `json:"revision"`
		Changes []any `json:"changes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.Revision.Rev != 1 {
		t.Fatalf("rev = %d", detail.Revision.Rev)
	}
	if detail.Revision.Spec.Load.VUs != 2 {
		t.Fatalf("第一版应还是 2 VU（快照不能被后来的修改影响）, got %d", detail.Revision.Spec.Load.VUs)
	}
	if len(detail.Changes) != 0 {
		t.Fatalf("第一版没有「相对上一版」的差异: %v", detail.Changes)
	}

	// 不存在的版本要 404，而不是拿最后一版糊弄。
	if rec := do(t, h, http.MethodGet, "/api/v1/scenarios/"+id+"/revisions/99", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("不存在的版本 = %d, want 404", rec.Code)
	}
	// 不存在的场景也是 404。
	if rec := do(t, h, http.MethodGet, "/api/v1/scenarios/scn_nope/revisions", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("不存在的场景 = %d, want 404", rec.Code)
	}
}

// 更新一个不存在的场景不能凭空留一条修订（那会造出「幽灵脚本」）。
func TestUpdateMissingScenarioLeavesNoRevision(t *testing.T) {
	h := newTestServer(t)
	rec := doAs(t, h, http.MethodPut, "/api/v1/scenarios/scn_ghost", "alice",
		map[string]any{"name": "x", "spec": map[string]any{
			"version": 1, "name": "x",
			"target": map[string]any{"baseUrl": "http://example.com"},
			"load":   map[string]any{"model": "constant-vus", "vus": 1, "duration": "1s"},
			"flow":   []any{map[string]any{"id": "a", "method": "GET", "path": "/a"}},
			"slo":    map[string]any{"p95": 500, "errorRate": 0.01},
		}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("更新不存在的场景 = %d, want 404: %s", rec.Code, rec.Body.String())
	}
}

// 修订表能长期活下去：store 层的读写单独验一遍，避免只靠 API 层覆盖。
func TestScenarioRevisionRepo(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "rev.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()

	sc := &store.Scenario{Name: "repo", Spec: model.Spec{Version: 1, Name: "repo"},
		RevisionActor: "carol"}
	if err := st.CreateScenario(ctx, sc); err != nil {
		t.Fatalf("create: %v", err)
	}
	if n, err := st.CountScenarioRevisions(ctx, sc.ID); err != nil || n != 1 {
		t.Fatalf("新建应有 1 版: n=%d err=%v", n, err)
	}

	sc.Spec.Load.VUs = 4
	sc.RevisionActor = "dave"
	sc.RevisionNote = "加负载"
	if err := st.UpdateScenario(ctx, sc); err != nil {
		t.Fatalf("update: %v", err)
	}
	if n, _ := st.CountScenarioRevisions(ctx, sc.ID); n != 2 {
		t.Fatalf("改一次应有 2 版, got %d", n)
	}

	revs, err := st.ListScenarioRevisions(ctx, sc.ID)
	if err != nil || len(revs) != 2 {
		t.Fatalf("list: %v / %d", err, len(revs))
	}
	if revs[0].Rev != 2 || revs[0].Actor != "dave" || revs[0].Note != "加负载" {
		t.Fatalf("最新一版不对: %+v", revs[0])
	}

	// 不存在的场景改不动，也不能偷偷生成修订。
	ghost := &store.Scenario{ID: "scn_ghost", Name: "g", Spec: model.Spec{Version: 1}, RevisionActor: "eve"}
	if err := st.UpdateScenario(ctx, ghost); err != store.ErrNotFound {
		t.Fatalf("改不存在的场景应返回 ErrNotFound, got %v", err)
	}
	if n, _ := st.CountScenarioRevisions(ctx, "scn_ghost"); n != 0 {
		t.Fatalf("幽灵场景不该有修订, got %d", n)
	}
}
