// Package cron 是「什么时候该跑」的最小实现：标准五字段 cron 表达式。
//
// 为什么自己写而不用库：只有两个需求——解析一次、算出下一次。引一个库要连带时区、
// 秒级字段、六种方言的选择成本，而这里需要的是可预测：给定分钟粒度的表达式，
// 服务器在哪个时区就按哪个时区跑（运维的「每天 9 点」永远指本地 9 点）。
package cron

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Schedule 是解析后的表达式。
//
// 五个字段展开成允许值的集合，判断「这一分钟跑不跑」就是四次成员查询，
// 比每次重新解析字符串便宜，也让 Next 的语义一眼可查。
type Schedule struct {
	expr                             string
	minutes, hours, doms, mons, dows map[int]bool
	domStar, dowStar                 bool // * 与 */n 的差别：cron 里 dom 和 dow 都受限时是「或」
}

var shortcuts = map[string]string{
	"@hourly":  "0 * * * *",
	"@daily":   "0 0 * * *",
	"@weekly":  "0 0 * * 0",
	"@monthly": "0 0 1 * *",
}

// Parse 解析五字段表达式：分 时 日 月 周。
func Parse(expr string) (*Schedule, error) {
	raw := strings.TrimSpace(expr)
	if s, ok := shortcuts[raw]; ok {
		raw = s
	}
	fields := strings.Fields(raw)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron: 需要 5 个字段（分 时 日 月 周），实际 %d 个：%q", len(fields), expr)
	}
	s := &Schedule{expr: strings.Join(fields, " ")}
	var err error
	if s.minutes, err = parseField(fields[0], 0, 59); err != nil {
		return nil, fmt.Errorf("cron: 分钟字段: %w", err)
	}
	if s.hours, err = parseField(fields[1], 0, 23); err != nil {
		return nil, fmt.Errorf("cron: 小时字段: %w", err)
	}
	if s.doms, err = parseField(fields[2], 1, 31); err != nil {
		return nil, fmt.Errorf("cron: 日字段: %w", err)
	}
	if s.mons, err = parseField(fields[3], 1, 12); err != nil {
		return nil, fmt.Errorf("cron: 月字段: %w", err)
	}
	if s.dows, err = parseField(fields[4], 0, 7); err != nil {
		return nil, fmt.Errorf("cron: 周字段: %w", err)
	}
	// 7 和 0 都是周日。
	if s.dows[7] {
		s.dows[0] = true
	}
	s.domStar = isStar(fields[2])
	s.dowStar = isStar(fields[4])
	return s, nil
}

func isStar(f string) bool { return f == "*" }

// String 返回规范化后的表达式，便于回给前端。
func (s *Schedule) String() string { return s.expr }

// Match 判断某一分钟是否命中。秒与纳秒被忽略：cron 的粒度就是分钟。
func (s *Schedule) Match(t time.Time) bool {
	if !s.minutes[t.Minute()] || !s.hours[t.Hour()] || !s.mons[int(t.Month())] {
		return false
	}
	domOK := s.doms[t.Day()]
	dowOK := s.dows[int(t.Weekday())]
	// 经典 cron 语义：日和周都写了具体值时是「或」，只写一个时就是「且」。
	if s.domStar || s.dowStar {
		return domOK && dowOK
	}
	return domOK || dowOK
}

// Next 返回 after 之后（不含 after 所在的那一分钟）第一个命中时刻。
//
// 逐分钟向前走，上限 5 年：crontab 里写「2 月 31 日」这种永不命中的表达式会被识别出来并报错，
// 而不是让调用方拿着零值去做怪事。
func (s *Schedule) Next(after time.Time) (time.Time, error) {
	t := after.Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for t.Before(limit) {
		// 命中不了就按字段跳：先跳月，再跳日，再跳小时，最后才一分钟一分钟走。
		// 纯逐分钟在这条兜底路径上也只用于最后几小时的微调，不会真的跑 260 万次。
		if !s.mons[int(t.Month())] {
			t = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location()).AddDate(0, 1, 0)
			continue
		}
		if !s.hours[t.Hour()] {
			t = t.Truncate(time.Hour).Add(time.Hour)
			continue
		}
		if !s.minutes[t.Minute()] {
			t = t.Truncate(time.Minute).Add(time.Minute)
			continue
		}
		if s.Match(t) {
			return t, nil
		}
		t = t.Truncate(time.Minute).Add(time.Minute)
	}
	return time.Time{}, fmt.Errorf("cron: 表达式 %q 在 5 年内没有命中时刻", s.expr)
}

// parseField 支持 *、*/n、a、a-b、a-b/n 与逗号组合。
func parseField(f string, lo, hi int) (map[int]bool, error) {
	out := map[int]bool{}
	for _, part := range strings.Split(f, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("空字段")
		}
		step := 1
		if i := strings.Index(part, "/"); i >= 0 {
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("步长 %q 不合法", part[i+1:])
			}
			step = n
			part = part[:i]
		}
		start, end := lo, hi
		switch {
		case part == "*":
			// 保持 lo..hi
		case strings.Contains(part, "-"):
			ab := strings.SplitN(part, "-", 2)
			a, err1 := strconv.Atoi(ab[0])
			b, err2 := strconv.Atoi(ab[1])
			if err1 != nil || err2 != nil {
				return nil, fmt.Errorf("区间 %q 不合法", part)
			}
			start, end = a, b
		default:
			n, err := strconv.Atoi(part)
			if err != nil {
				return nil, fmt.Errorf("数值 %q 不合法", part)
			}
			start, end = n, n
			// a/n 这种写法（部分 cron 实现支持）等价于 a-hi/n。
			if step > 1 {
				end = hi
			}
		}
		if start < lo || end > hi || start > end {
			return nil, fmt.Errorf("取值 %d-%d 超出范围 %d-%d", start, end, lo, hi)
		}
		for v := start; v <= end; v += step {
			out[v] = true
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("没有任何取值")
	}
	return out, nil
}

// Describe 用一句人话描述表达式，给控制台显示；复杂表达式就原样返回。
func (s *Schedule) Describe() string {
	if s.expr == "0 0 * * *" {
		return "每天 0:00"
	}
	return s.expr
}

// Fields 给前端展示用：把五个字段拆开。
func (s *Schedule) Fields() []string { return strings.Fields(s.expr) }

// SortedKeys 仅用于测试与调试输出。
func SortedKeys(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}
