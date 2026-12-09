package dryrun

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/arayte-xu/k6p/internal/engine"
	"github.com/arayte-xu/k6p/pkg/model"
)

func smokeSpec() *model.Spec {
	return &model.Spec{
		Version: 1,
		Name:    "试跑用例",
		Target:  model.Target{BaseURL: "http://127.0.0.1:9", Env: "local"},
		Load:    model.Load{Model: "constant-vus", VUs: 2, Duration: "30s"},
		Flow: []model.Step{
			{ID: "root", Method: "GET", Path: "/"},
			{ID: "detail", Method: "GET", Path: "/orders/1"},
		},
	}
}

// 试跑的意义：编译通过不等于跑得起来。这里真起 k6，对着假目标跑几次迭代，
// 两个步骤都必须被请求到。
func TestRunAgainstMockTarget(t *testing.T) {
	k6, err := engine.LocateK6()
	if err != nil {
		t.Skip("本机没有 k6，跳过（CI 的 e2e 有）")
	}
	res, err := Run(context.Background(), smokeSpec(), Options{
		K6Path:     k6,
		WorkDir:    t.TempDir(),
		Iterations: 2,
		Timeout:    60 * time.Second,
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !res.OK {
		t.Fatalf("dry run failed: exit=%d stderr=%s missing=%v", res.ExitCode, res.Stderr, res.Missing)
	}
	for _, s := range res.Steps {
		if s.Hits == 0 {
			t.Errorf("step %s (%s) never reached", s.ID, s.Path)
		}
	}
	if !res.Summary {
		t.Error("summary missing: handleSummary is broken")
	}
	// 场景里原本是 30s / 2VU，试跑必须自己压到几次迭代，不能真跑 30 秒。
	if res.DurationMS > 30000 {
		t.Errorf("dry run took %dms, should be seconds", res.DurationMS)
	}
}

// 没有 k6 时要说清楚是环境问题，而不是「场景有问题」。
func TestRunWithoutK6(t *testing.T) {
	if os.Getenv("K6_BIN") != "" {
		t.Skip("K6_BIN 已设置")
	}
	_, err := Run(context.Background(), smokeSpec(), Options{K6Path: "/nonexistent/k6"})
	if err == nil {
		t.Fatal("want error for a missing k6 binary")
	}
}

func TestLiteralPrefix(t *testing.T) {
	cases := map[string]string{
		"/orders":            "/orders",
		"/orders/${id}":      "/orders/",
		"/":                  "/",
		"/users/{{.id}}/pay": "/users/",
		"/orders?page=1":     "/orders",
		"":                   "/",
	}
	for in, want := range cases {
		if got := literalPrefix(in); got != want {
			t.Errorf("literalPrefix(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMatchByPrefix(t *testing.T) {
	r := &recorder{}
	r.add("GET", "/orders/123")
	r.add("GET", "/orders")
	r.add("POST", "/pay")

	flow := []model.Step{
		{ID: "list", Method: "GET", Path: "/orders"},
		{ID: "detail", Method: "GET", Path: "/orders/${id}"},
		{ID: "pay", Method: "POST", Path: "/pay"},
		{ID: "never", Method: "GET", Path: "/nope"},
	}
	got := r.match(flow)
	if len(got) != 4 {
		t.Fatalf("got %d hits", len(got))
	}
	// 每个请求只算给最长匹配的步骤：/orders/123 归 detail，/orders 归 list。
	if got[0].Hits != 1 || got[1].Hits != 1 {
		t.Errorf("list=%d detail=%d, want 1/1", got[0].Hits, got[1].Hits)
	}
	if got[1].Sample != "GET /orders/123" {
		t.Errorf("detail sample = %q", got[1].Sample)
	}
	if got[3].Hits != 0 {
		t.Errorf("never hits = %d, want 0", got[3].Hits)
	}
}

// 编译期最大的盲区：checks 里的 JS 表达式写错了，编译器只是把它原样嵌进脚本。
// 只有真正让 k6 的解析器看一眼才能发现，试跑必须抓住这类问题。
func TestRunDetectsScriptLoadFailure(t *testing.T) {
	k6, err := engine.LocateK6()
	if err != nil {
		t.Skip("本机没有 k6")
	}
	spec := smokeSpec()
	spec.Flow = []model.Step{{
		ID: "a", Method: "GET", Path: "/",
		Checks: []model.Check{{Name: "坏断言", Expr: "r.status ==="}},
	}}
	res, err := Run(context.Background(), spec, Options{
		K6Path: k6, WorkDir: t.TempDir(), Iterations: 1, Timeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.OK {
		t.Fatal("a broken check expression must not pass the dry run")
	}
	if res.Summary {
		t.Error("summary should be missing when the script cannot load")
	}
	found := false
	for _, n := range res.Notes {
		if strings.Contains(n, "脚本加载失败") {
			found = true
		}
	}
	if !found {
		t.Errorf("notes = %v, want a load-failure hint", res.Notes)
	}
	if !strings.Contains(res.Stderr, "could not") {
		t.Errorf("stderr should carry k6's own words: %q", res.Stderr)
	}
}

// 同一个路径模板被三个方法复用时（PUT/DELETE /items/${id}），只靠前缀会把三次请求
// 全记给同一个步骤，另外两个永远「没走到」。方法必须参与匹配。
func TestMatchByMethodWhenPrefixTies(t *testing.T) {
	r := &recorder{}
	r.add("GET", "/items/1")
	r.add("PUT", "/items/1")
	r.add("DELETE", "/items/1")

	flow := []model.Step{
		{ID: "read", Method: "GET", Path: "/items/${id}"},
		{ID: "update", Method: "PUT", Path: "/items/${id}"},
		{ID: "delete", Method: "DELETE", Path: "/items/${id}"},
	}
	got := r.match(flow)
	for i, want := range []string{"read", "update", "delete"} {
		if got[i].Hits != 1 {
			t.Errorf("%s hits = %d, want 1", want, got[i].Hits)
		}
	}
}

// 步骤路径里写查询串是常态，但假目标收到的是 URL.Path（没有 ?page=1）。
// 前缀连查询串一起比，就会得出「这一步一次都没走到」的错误结论。
func TestMatchIgnoresQueryString(t *testing.T) {
	r := &recorder{}
	r.add("GET", "/orders")

	flow := []model.Step{
		{ID: "list", Method: "GET", Path: "/orders?page=1&size=20"},
		{ID: "create", Method: "POST", Path: "/orders"},
	}
	got := r.match(flow)
	if got[0].Hits != 1 {
		t.Errorf("带查询串的步骤 hits = %d, want 1", got[0].Hits)
	}
	if got[1].Hits != 0 {
		t.Errorf("POST 步骤 hits = %d, want 0", got[1].Hits)
	}
}
