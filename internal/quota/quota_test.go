package quota

import (
	"strings"
	"testing"
)

func TestUnlimitedByDefault(t *testing.T) {
	l := Limits{}
	for _, c := range []Usage{
		{Active: 1000, Today: 1000, VUs: 100000, Actor: "alice", ActorActive: 1000, ActorToday: 1000},
		{},
	} {
		if err := l.Check(c); err != nil {
			t.Fatalf("没配额时不该拦，得到 %v", err)
		}
	}
}

func TestActiveRunsLimit(t *testing.T) {
	l := Limits{MaxActive: 2}
	if err := l.Check(Usage{Active: 1, VUs: 1}); err != nil {
		t.Fatalf("1/2 应放行: %v", err)
	}
	err := l.Check(Usage{Active: 2, VUs: 1})
	if err == nil {
		t.Fatal("2/2 应拦下")
	}
	if !strings.Contains(err.Error(), "K6P_MAX_ACTIVE_RUNS") {
		t.Fatalf("提示应给出可执行动作，得到 %q", err.Error())
	}
	var ex *Exceeded
	if !asExceeded(err, &ex) || ex.Kind != "active" {
		t.Fatalf("应返回 active 类型，得到 %v", err)
	}
}

func TestDailyLimit(t *testing.T) {
	l := Limits{MaxDaily: 3}
	if err := l.Check(Usage{Today: 2}); err != nil {
		t.Fatalf("2/3 应放行: %v", err)
	}
	if err := l.Check(Usage{Today: 3}); err == nil || !strings.Contains(err.Error(), "K6P_MAX_DAILY_RUNS") {
		t.Fatalf("3/3 应拦下并提示变量名，得到 %v", err)
	}
}

func TestVUsLimit(t *testing.T) {
	l := Limits{MaxVUs: 100}
	if err := l.Check(Usage{VUs: 100}); err != nil {
		t.Fatalf("刚好等于上限应放行: %v", err)
	}
	if err := l.Check(Usage{VUs: 101}); err == nil || !strings.Contains(err.Error(), "K6P_MAX_VUS_PER_RUN") {
		t.Fatalf("超过上限应拦下，得到 %v", err)
	}
}

// TestPerActorActive 是同一条「全局 4 个」被一个人吃掉的场景：
// 全局还剩额度，但他自己已经占满，于是被按人那条挡住，而不是让别人无路可走。
func TestPerActorActive(t *testing.T) {
	l := Limits{MaxActive: 4, MaxActivePerActor: 1}
	if err := l.Check(Usage{Active: 1, Actor: "alice", ActorActive: 0}); err != nil {
		t.Fatalf("alice 第一次应放行: %v", err)
	}
	err := l.Check(Usage{Active: 2, Actor: "alice", ActorActive: 1})
	if err == nil {
		t.Fatal("alice 第二个执行应被按人配额挡住")
	}
	var ex *Exceeded
	if !asExceeded(err, &ex) || ex.Kind != "user_active" {
		t.Fatalf("应是 user_active，得到 %v", err)
	}
	if !strings.Contains(err.Error(), "alice") || !strings.Contains(err.Error(), "K6P_MAX_ACTIVE_RUNS_PER_USER") {
		t.Fatalf("提示要说清是谁、以及改哪个变量，得到 %q", err.Error())
	}
	// 同样的全局用量，换成 bob 就该放行——这正是按人配额的意义。
	if err := l.Check(Usage{Active: 2, Actor: "bob", ActorActive: 0}); err != nil {
		t.Fatalf("bob 不该被 alice 的用量挡住: %v", err)
	}
}

func TestPerActorDaily(t *testing.T) {
	l := Limits{MaxDaily: 50, MaxDailyPerActor: 2}
	if err := l.Check(Usage{Today: 40, Actor: "bob", ActorToday: 1}); err != nil {
		t.Fatalf("1/2 应放行: %v", err)
	}
	err := l.Check(Usage{Today: 41, Actor: "bob", ActorToday: 2})
	if err == nil || !strings.Contains(err.Error(), "K6P_MAX_DAILY_RUNS_PER_USER") {
		t.Fatalf("应被按人每日配额挡住，得到 %v", err)
	}
}

// TestPerActorIgnoresEmptyActor 记住一条边界：没有身份就不按人算。
// 否则没配 header 的调用方会被一个它无法满足的规则整体挡死。
func TestPerActorIgnoresEmptyActor(t *testing.T) {
	l := Limits{MaxActivePerActor: 1, MaxDailyPerActor: 1}
	if err := l.Check(Usage{Actor: "", ActorActive: 9, ActorToday: 9}); err != nil {
		t.Fatalf("空 actor 不该被按人配额拦，得到 %v", err)
	}
}

// TestGlobalCheckedBeforePerActor 「平台满了」和「你自己满了」要分开报。
func TestGlobalCheckedBeforePerActor(t *testing.T) {
	l := Limits{MaxActive: 4, MaxActivePerActor: 1}
	err := l.Check(Usage{Active: 4, Actor: "alice", ActorActive: 1})
	if err == nil || !strings.Contains(err.Error(), "K6P_MAX_ACTIVE_RUNS（") && !strings.Contains(err.Error(), "K6P_MAX_ACTIVE_RUNS") {
		t.Fatalf("两条都满时应报全局，得到 %v", err)
	}
	var ex *Exceeded
	if !asExceeded(err, &ex) || ex.Kind != "active" {
		t.Fatalf("应先报全局 active，得到 %v", err)
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv("K6P_MAX_ACTIVE_RUNS", "4")
	t.Setenv("K6P_MAX_DAILY_RUNS", "20")
	t.Setenv("K6P_MAX_VUS_PER_RUN", "abc") // 非法值当作不限，不要因为手滑把平台锁死
	t.Setenv("K6P_MAX_ACTIVE_RUNS_PER_USER", "2")
	t.Setenv("K6P_MAX_DAILY_RUNS_PER_USER", "5")
	l := FromEnv()
	if l.MaxActive != 4 || l.MaxDaily != 20 || l.MaxVUs != 0 || l.MaxActivePerActor != 2 || l.MaxDailyPerActor != 5 {
		t.Fatalf("FromEnv = %+v", l)
	}
	if !l.Scoped() {
		t.Fatal("配了按人配额，Scoped 应为 true")
	}
	t.Setenv("K6P_MAX_ACTIVE_RUNS", "-3")
	if FromEnv().MaxActive != 0 {
		t.Fatal("负数应当作不限")
	}
	t.Setenv("K6P_MAX_ACTIVE_RUNS_PER_USER", "")
	t.Setenv("K6P_MAX_DAILY_RUNS_PER_USER", "")
	if FromEnv().Scoped() {
		t.Fatal("没配按人配额，Scoped 应为 false")
	}
}

// asExceeded 是个小工具：不引 errors 包也能断言类型。
func asExceeded(err error, target **Exceeded) bool {
	if e, ok := err.(*Exceeded); ok {
		*target = e
		return true
	}
	return false
}
