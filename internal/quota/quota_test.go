package quota

import (
	"strings"
	"testing"
)

func TestUnlimitedByDefault(t *testing.T) {
	l := Limits{}
	for _, c := range []struct{ active, today, vus int }{{1000, 1000, 100000}, {0, 0, 0}} {
		if err := l.Check(c.active, c.today, c.vus); err != nil {
			t.Fatalf("没配额时不该拦，得到 %v", err)
		}
	}
}

func TestActiveRunsLimit(t *testing.T) {
	l := Limits{MaxActive: 2}
	if err := l.Check(1, 0, 1); err != nil {
		t.Fatalf("1/2 应放行: %v", err)
	}
	err := l.Check(2, 0, 1)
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
	if err := l.Check(0, 2, 0); err != nil {
		t.Fatalf("2/3 应放行: %v", err)
	}
	if err := l.Check(0, 3, 0); err == nil || !strings.Contains(err.Error(), "K6P_MAX_DAILY_RUNS") {
		t.Fatalf("3/3 应拦下并提示变量名，得到 %v", err)
	}
}

func TestVUsLimit(t *testing.T) {
	l := Limits{MaxVUs: 100}
	if err := l.Check(0, 0, 100); err != nil {
		t.Fatalf("刚好等于上限应放行: %v", err)
	}
	if err := l.Check(0, 0, 101); err == nil || !strings.Contains(err.Error(), "K6P_MAX_VUS_PER_RUN") {
		t.Fatalf("超过上限应拦下，得到 %v", err)
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv("K6P_MAX_ACTIVE_RUNS", "4")
	t.Setenv("K6P_MAX_DAILY_RUNS", "20")
	t.Setenv("K6P_MAX_VUS_PER_RUN", "abc") // 非法值当作不限，不要因为手滑把平台锁死
	l := FromEnv()
	if l.MaxActive != 4 || l.MaxDaily != 20 || l.MaxVUs != 0 {
		t.Fatalf("FromEnv = %+v", l)
	}
	t.Setenv("K6P_MAX_ACTIVE_RUNS", "-3")
	if FromEnv().MaxActive != 0 {
		t.Fatal("负数应当作不限")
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
