package store

import (
	"context"
	"errors"
	"testing"
)

// TestProjectRepo 项目目录的仓储语义。
func TestProjectRepo(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	// 自动登记是幂等的：场景与执行都会来调，重复调不能报错。
	for i := 0; i < 3; i++ {
		if err := s.EnsureProject(ctx, "checkout"); err != nil {
			t.Fatalf("ensure #%d: %v", i, err)
		}
	}
	p, err := s.GetProject(ctx, "checkout")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if p.Name != "checkout" {
		t.Fatalf("自动登记的名字应先用 id，得到 %q", p.Name)
	}

	// 已存在时 CreateProject 报 ErrExists，而不是把名字悄悄改掉。
	if err := s.CreateProject(ctx, &Project{ID: "checkout", Name: "另一个名字"}); !errors.Is(err, ErrExists) {
		t.Fatalf("重复 create = %v，应 ErrExists", err)
	}

	if err := s.CreateProject(ctx, &Project{ID: "search", Name: "搜索", Description: "搜索服务"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	// 不填名字就用 id。
	if err := s.CreateProject(ctx, &Project{ID: "payment"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if p, _ := s.GetProject(ctx, "payment"); p.Name != "payment" {
		t.Fatalf("空名字应回落到 id，得到 %q", p.Name)
	}
	if err := s.CreateProject(ctx, &Project{}); err == nil {
		t.Fatal("空 id 应当报错")
	}

	// default 排最前：它是默认归属。
	if err := s.EnsureProject(ctx, DefaultProjectID); err != nil {
		t.Fatalf("ensure default: %v", err)
	}
	list, err := s.ListProjects(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 4 { // checkout / search / payment / default
		t.Fatalf("list 长度 = %d，应 4：%+v", len(list), list)
	}
	if list[0].ID != DefaultProjectID {
		t.Fatalf("default 应排最前，实际 %q", list[0].ID)
	}

	// 改名只动名字，id 不可改。
	sp, err := s.GetProject(ctx, "search")
	if err != nil {
		t.Fatalf("get search: %v", err)
	}
	sp.Name = "搜索服务"
	sp.Description = "从搜索页进"
	if err := s.UpdateProject(ctx, sp); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got, _ := s.GetProject(ctx, "search"); got.Name != "搜索服务" || got.Description != "从搜索页进" {
		t.Fatalf("update 没落库: %+v", got)
	}
	if err := s.UpdateProject(ctx, &Project{ID: "nope", Name: "x"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("改不存在的项目 = %v，应 ErrNotFound", err)
	}

	// 用量统计：场景数与执行数。
	sc := &Scenario{Name: "搜索压测", ProjectID: "search"}
	if err := s.CreateScenario(ctx, sc); err != nil {
		t.Fatalf("create scenario: %v", err)
	}
	if err := s.CreateRun(ctx, &Run{ID: "run_s1", ScenarioID: sc.ID, ProjectID: "search", Status: RunRunning}); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if n, _ := s.CountScenariosByProject(ctx, "search"); n != 1 {
		t.Fatalf("场景数 = %d，应 1", n)
	}
	if n, _ := s.CountRunsByProject(ctx, "search"); n != 1 {
		t.Fatalf("执行数 = %d，应 1", n)
	}

	if err := s.DeleteProject(ctx, "payment"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := s.GetProject(ctx, "payment"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删后 get = %v，应 ErrNotFound", err)
	}
	if err := s.DeleteProject(ctx, "payment"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复删 = %v，应 ErrNotFound", err)
	}
}

// TestLastCompletedRun 放置回填只认「跑完了」的那次：熔断停下的那次不能当基准。
func TestLastCompletedRun(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	sc := &Scenario{Name: "大响应", ProjectID: "default"}
	if err := s.CreateScenario(ctx, sc); err != nil {
		t.Fatalf("create scenario: %v", err)
	}

	if r, err := s.LastCompletedRun(ctx, sc.ID); err != nil || r != nil {
		t.Fatalf("没有执行时应返回 nil，得到 %+v %v", r, err)
	}

	// 先完成一次，再中止一次：返回的必须是已完成的那次，不是时间更新的那次。
	if err := s.CreateRun(ctx, &Run{ID: "run_ok", ScenarioID: sc.ID, PlannedVUs: 4, Status: RunRunning}); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if err := s.SetRunStatus(ctx, "run_ok", RunCompleted, ""); err != nil {
		t.Fatalf("set status: %v", err)
	}
	if err := s.CreateRun(ctx, &Run{ID: "run_abort", ScenarioID: sc.ID, PlannedVUs: 4, Status: RunRunning}); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if err := s.SetRunStatus(ctx, "run_abort", RunAborted, "熔断"); err != nil {
		t.Fatalf("set status: %v", err)
	}

	got, err := s.LastCompletedRun(ctx, sc.ID)
	if err != nil {
		t.Fatalf("last completed: %v", err)
	}
	if got == nil || got.ID != "run_ok" {
		t.Fatalf("应返回已完成的 run_ok，得到 %+v", got)
	}
	if got.PlannedVUs != 4 {
		t.Fatalf("VU 数 = %d，应 4", got.PlannedVUs)
	}
}
