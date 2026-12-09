package cron

import (
	"testing"
	"time"
)

func mustParse(t *testing.T, expr string) *Schedule {
	t.Helper()
	s, err := Parse(expr)
	if err != nil {
		t.Fatalf("parse %q: %v", expr, err)
	}
	return s
}

// base 固定成一个工作日早上，避免测试依赖「今天是周几」。
var base = time.Date(2026, 12, 9, 8, 30, 0, 0, time.Local) // 周三

func TestNextEveryFiveMinutes(t *testing.T) {
	s := mustParse(t, "*/5 * * * *")
	got, err := s.Next(base)
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	want := time.Date(2026, 12, 9, 8, 35, 0, 0, time.Local)
	if !got.Equal(want) {
		t.Fatalf("next = %v, want %v", got, want)
	}
}

func TestNextDaily(t *testing.T) {
	s := mustParse(t, "0 9 * * *")
	got, _ := s.Next(base)
	if want := time.Date(2026, 12, 9, 9, 0, 0, 0, time.Local); !got.Equal(want) {
		t.Fatalf("当天 9 点 = %v, want %v", got, want)
	}
	// 9 点之后再问，应该是明天 9 点。
	got, _ = s.Next(time.Date(2026, 12, 9, 9, 0, 0, 0, time.Local))
	if want := time.Date(2026, 12, 10, 9, 0, 0, 0, time.Local); !got.Equal(want) {
		t.Fatalf("次日 9 点 = %v, want %v", got, want)
	}
}

// 月末的边界：31 号的表达式在只有 30 天的月份要跳过。
func TestNextSkipsShortMonths(t *testing.T) {
	s := mustParse(t, "0 0 31 * *")
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.Local)
	got, err := s.Next(from)
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	if want := time.Date(2026, 12, 31, 0, 0, 0, 0, time.Local); !got.Equal(want) {
		t.Fatalf("next = %v, want %v（11 月没有 31 号）", got, want)
	}
}

func TestWeekdayParsing(t *testing.T) {
	// 0 与 7 都是周日。
	sun0 := mustParse(t, "0 3 * * 0")
	sun7 := mustParse(t, "0 3 * * 7")
	for _, s := range []*Schedule{sun0, sun7} {
		got, _ := s.Next(base)
		if want := time.Date(2026, 12, 13, 3, 0, 0, 0, time.Local); !got.Equal(want) {
			t.Fatalf("%q next = %v, want %v（周日）", s.String(), got, want)
		}
	}
}

func TestShortcuts(t *testing.T) {
	for expr, want := range map[string]string{
		"@hourly":  "0 * * * *",
		"@daily":   "0 0 * * *",
		"@weekly":  "0 0 * * 0",
		"@monthly": "0 0 1 * *",
	} {
		if got := mustParse(t, expr).String(); got != want {
			t.Fatalf("%s 展开成 %q, want %q", expr, got, want)
		}
	}
}

func TestParseErrors(t *testing.T) {
	for _, expr := range []string{
		"",
		"* * * *",     // 只有四个字段
		"* * * * * *", // 六个字段
		"61 * * * *",  // 分钟越界
		"* 24 * * *",  // 小时越界
		"*/0 * * * *", // 步长 0
		"5-1 * * * *", // 区间反了
		"abc * * * *", // 不是数字
	} {
		if _, err := Parse(expr); err == nil {
			t.Fatalf("%q 应该解析失败", expr)
		}
	}
}

// 永不命中的表达式要报错，而不是返回零值时间让调度器每秒重试。
func TestNeverFires(t *testing.T) {
	s := mustParse(t, "0 0 31 2 *") // 2 月 31 日
	if _, err := s.Next(base); err == nil {
		t.Fatal("2 月 31 日应该报「5 年内没有命中时刻」")
	}
}

// cron 的经典语义：日与周都限定时是「或」，只限定一个时是「且」。
func TestDomDowSemantics(t *testing.T) {
	// 每月 15 号或每周一。
	s := mustParse(t, "0 0 15 * 1")
	from := time.Date(2026, 12, 9, 0, 0, 0, 0, time.Local)
	got, _ := s.Next(from)
	if want := time.Date(2026, 12, 14, 0, 0, 0, 0, time.Local); !got.Equal(want) {
		t.Fatalf("next = %v, want %v（14 号是周一）", got, want)
	}

	// 只限定日：每周都看，但只有 15 号命中。
	s = mustParse(t, "0 0 15 * *")
	got, _ = s.Next(from)
	if want := time.Date(2026, 12, 15, 0, 0, 0, 0, time.Local); !got.Equal(want) {
		t.Fatalf("next = %v, want %v", got, want)
	}
}

func TestHourJumpIsFast(t *testing.T) {
	// 每天 23:59 触发，从 0 点开始算，逐分钟走也只 1439 步；这里断言它能在瞬间给出结果。
	s := mustParse(t, "59 23 * * *")
	start := time.Now()
	got, err := s.Next(time.Date(2026, 12, 9, 0, 0, 0, 0, time.Local))
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("算下一次用了 %v，太慢", d)
	}
	if want := time.Date(2026, 12, 9, 23, 59, 0, 0, time.Local); !got.Equal(want) {
		t.Fatalf("next = %v, want %v", got, want)
	}
}
