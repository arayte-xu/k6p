package quota

import (
	"strings"
	"testing"
)

// 一个团队把平台占满：全局还有额度，但「你们项目」已经到顶。
// 被挡的人应该看到的是项目名，而不是「平台满了」——前者能找自己团队协调。
func TestPerProjectActive(t *testing.T) {
	l := Limits{MaxActive: 4, MaxActivePerProject: 1}
	ok := Usage{Active: 1, VUs: 1, Project: "checkout", ProjectActive: 0}
	if err := l.Check(ok); err != nil {
		t.Fatalf("项目 0/1 应放行: %v", err)
	}
	// 另一个项目不受影响。
	other := Usage{Active: 1, VUs: 1, Project: "search", ProjectActive: 0}
	if err := l.Check(other); err != nil {
		t.Fatalf("别的项目不该被挡住: %v", err)
	}
	err := l.Check(Usage{Active: 1, VUs: 1, Project: "checkout", ProjectActive: 1})
	if err == nil {
		t.Fatal("项目 1/1 应拦下")
	}
	msg := err.Error()
	if !strings.Contains(msg, "checkout") {
		t.Errorf("提示应说明是哪个项目，得到 %q", msg)
	}
	if !strings.Contains(msg, "K6P_MAX_ACTIVE_RUNS_PER_PROJECT") {
		t.Errorf("提示应给出变量名，得到 %q", msg)
	}
	var ex *Exceeded
	if !asExceeded(err, &ex) || ex.Kind != "project_active" {
		t.Fatalf("应为 project_active，得到 %v", err)
	}
}

func TestPerProjectDaily(t *testing.T) {
	l := Limits{MaxDailyPerProject: 2}
	if err := l.Check(Usage{Project: "checkout", ProjectToday: 1}); err != nil {
		t.Fatalf("1/2 应放行: %v", err)
	}
	err := l.Check(Usage{Project: "checkout", ProjectToday: 2})
	if err == nil || !strings.Contains(err.Error(), "K6P_MAX_DAILY_RUNS_PER_PROJECT") {
		t.Fatalf("2/2 应拦下并提示变量名，得到 %v", err)
	}
}

// 没声明项目（老数据、单团队部署）时，按项目那两条不生效。
func TestPerProjectIgnoresEmptyProject(t *testing.T) {
	l := Limits{MaxActivePerProject: 1, MaxDailyPerProject: 1}
	if err := l.Check(Usage{Project: "", ProjectActive: 99, ProjectToday: 99}); err != nil {
		t.Fatalf("空项目不该被项目配额挡住: %v", err)
	}
}

// 顺序：全局 → 项目 → 按人。alice 在 checkout 里已经占了两个，
// 全局还有额度时，先报的必须是项目那条（她一个人把项目的额度用完了）。
func TestProjectCheckedBeforeActor(t *testing.T) {
	l := Limits{MaxActive: 10, MaxActivePerProject: 2, MaxActivePerActor: 1}
	err := l.Check(Usage{
		Active: 2, VUs: 1,
		Project: "checkout", ProjectActive: 2,
		Actor: "alice", ActorActive: 2,
	})
	if err == nil {
		t.Fatal("应拦下")
	}
	var ex *Exceeded
	if !asExceeded(err, &ex) || ex.Kind != "project_active" {
		t.Fatalf("应先报项目那条，得到 %v", err)
	}
}

// 全局满了要报全局：别让人以为是项目的问题。
func TestGlobalCheckedBeforeProject(t *testing.T) {
	l := Limits{MaxActive: 2, MaxActivePerProject: 5}
	err := l.Check(Usage{Active: 2, VUs: 1, Project: "checkout", ProjectActive: 0})
	var ex *Exceeded
	if !asExceeded(err, &ex) || ex.Kind != "active" {
		t.Fatalf("应先报全局，得到 %v", err)
	}
}

func TestProjectScoped(t *testing.T) {
	if (&Limits{}).ProjectScoped() {
		t.Error("没配时不该说自己管项目")
	}
	if !(&Limits{MaxDailyPerProject: 3}).ProjectScoped() {
		t.Error("配了就该报 true")
	}
}
