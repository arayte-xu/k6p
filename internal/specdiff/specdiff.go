package specdiff

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Change 是一处差异。
//
// Path 用点号表示层级，数组下标写成 [i]：load.vus、flow[0].checks[1].expr。
// Old / New 是 JSON 文本而不是原始类型：diff 的消费者是人和网页，
// 「"5000ms" → "8000ms"」比 interface{} 更好用，也不用为每种字段写格式化。
type Change struct {
	Path string `json:"path"`
	Kind string `json:"kind"` // added / removed / changed
	Old  string `json:"old,omitempty"`
	New  string `json:"new,omitempty"`
}

// Diff 比较两份 TestSpec 的结构化差异。
//
// 做法是「先摊平成 叶子路径 → 值」，再比两张表。这样不用为每个字段写规则：
// 新增字段、嵌套数组、checks 里加一条断言，都会自然出现在结果里。
// 代价是「移动一项」会显示成一组 removed + added，而不是一条 moved——
// 对压测脚本来说这个精度够用，脚本里本来也没有「顺序无关的集合」。
func Diff(before, after any) []Change {
	a := flatten(before, "")
	b := flatten(after, "")

	out := make([]Change, 0, 8)
	for path, v := range a {
		nv, ok := b[path]
		if !ok {
			out = append(out, Change{Path: path, Kind: "removed", Old: v})
			continue
		}
		if nv != v {
			out = append(out, Change{Path: path, Kind: "changed", Old: v, New: nv})
		}
	}
	for path, v := range b {
		if _, ok := a[path]; !ok {
			out = append(out, Change{Path: path, Kind: "added", New: v})
		}
	}
	// 稳定排序：同一份快照对比多少次，输出都一样（不然 UI 上顺序会跳）。
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Kind < out[j].Kind
	})
	return out
}

// flatten 把 JSON 结构摊平成 path → 值的 JSON 文本。
//
// 空数组 / 空对象也留一个叶子：否则「把 flow 清空」会变成「什么都没变」。
func flatten(v any, prefix string) map[string]string {
	out := map[string]string{}
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 0 && prefix != "" {
			out[prefix] = "{}"
			return out
		}
		for k, sub := range t {
			out[join(prefix, k)] = ""
			for p, s := range flatten(sub, join(prefix, k)) {
				out[p] = s
			}
		}
	case []any:
		if len(t) == 0 && prefix != "" {
			out[prefix] = "[]"
			return out
		}
		for i, sub := range t {
			for p, s := range flatten(sub, fmt.Sprintf("%s[%d]", prefix, i)) {
				out[p] = s
			}
		}
	default:
		if prefix != "" {
			out[prefix] = render(v)
		}
	}
	// 中间节点（"flow" 这种）不该留空值：它们只是容器，去掉。
	for p, s := range out {
		if s == "" {
			delete(out, p)
		}
	}
	return out
}

func join(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

func render(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// Summary 是给列表用的「一句话」：改了 3 处（负载 1、流程 2）。
//
// 只按顶层字段归类。列表里不需要知道具体哪一行，点进去看正文。
func Summary(changes []Change) string {
	if len(changes) == 0 {
		return "无变化"
	}
	groups := map[string]int{}
	for _, c := range changes {
		top := c.Path
		if i := strings.IndexAny(top, ".["); i > 0 {
			top = top[:i]
		}
		groups[top]++
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s %d", k, groups[k]))
	}
	return fmt.Sprintf("改了 %d 处（%s）", len(changes), strings.Join(parts, "、"))
}
