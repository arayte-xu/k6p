// Package templates 提供一批内置场景模板。
//
// 模板的价值不在「省下打字」，而在于把「这个压测该怎么设计」的经验固定在文件里：
// 负载模型选得对不对、断言是不是只有 200、会不会在失败时把环境写脏。
// 每个模板都必须能通过 Validate、Compile 和 dryrun（见 templates_test.go），
// 否则它就成了「看起来能用、一点就错」的示例。
package templates

import (
	"embed"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/arayte-xu/k6p/pkg/model"
)

//go:embed builtin/*.json
var files embed.FS

// Template 是一个内置场景模板。
type Template struct {
	ID      string        `json:"id"`
	Name    string        `json:"name"`
	Summary string        `json:"summary"`
	Tags    []string      `json:"tags"`
	Mode    model.RunMode `json:"mode"`
	Steps   int           `json:"steps"`
	Spec    *model.Spec   `json:"spec"`
}

// Load 读取全部内置模板。文件名即 ID，读取顺序与文件名排序一致，保证列表稳定。
func Load() ([]Template, error) {
	entries, err := files.ReadDir("builtin")
	if err != nil {
		return nil, fmt.Errorf("templates: read builtin: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	out := make([]Template, 0, len(names))
	for _, name := range names {
		raw, err := files.ReadFile(path.Join("builtin", name))
		if err != nil {
			return nil, fmt.Errorf("templates: read %s: %w", name, err)
		}
		var spec model.Spec
		if err := json.Unmarshal(raw, &spec); err != nil {
			return nil, fmt.Errorf("templates: parse %s: %w", name, err)
		}
		spec.Normalize()
		out = append(out, Template{
			ID:      strings.TrimSuffix(name, ".json"),
			Name:    spec.Name,
			Summary: spec.Description,
			Tags:    tagsOf(spec),
			Mode:    spec.Mode,
			Steps:   len(spec.Flow),
			Spec:    &spec,
		})
	}
	return out, nil
}

// tagsOf 从负载模型和场景特征里推标签，省得每个模板手写一遍还写错。
func tagsOf(spec model.Spec) []string {
	var tags []string
	tags = append(tags, string(spec.Mode))
	if spec.Load.Model != "" {
		tags = append(tags, spec.Load.Model)
	}
	if spec.Load.TotalDuration() >= 20*time.Minute {
		tags = append(tags, "长时")
	}
	if spec.Abort != nil {
		tags = append(tags, "熔断")
	}
	if spec.Observe != nil {
		tags = append(tags, "观测")
	}
	return tags
}

// Get 按 ID 取一个模板。
func Get(id string) (Template, bool) {
	all, err := Load()
	if err != nil {
		return Template{}, false
	}
	for _, t := range all {
		if t.ID == id {
			return t, true
		}
	}
	return Template{}, false
}
