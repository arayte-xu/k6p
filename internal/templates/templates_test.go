package templates

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/arayte-xu/k6p/internal/compiler"
	"github.com/arayte-xu/k6p/internal/dryrun"
	"github.com/arayte-xu/k6p/internal/engine"
	"github.com/arayte-xu/k6p/pkg/model"
)

// 模板是「给人抄的样板」，所以它自己必须先过关：
// 结构能过校验、能编译成脚本、脚本能被 k6 真正加载起来。
func TestTemplatesAreValidAndCompile(t *testing.T) {
	all, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(all) < 4 {
		t.Fatalf("only %d templates, want at least 4", len(all))
	}
	seen := map[string]bool{}
	for _, tpl := range all {
		if seen[tpl.ID] {
			t.Errorf("duplicate template id %q", tpl.ID)
		}
		seen[tpl.ID] = true
		if tpl.Name == "" || tpl.Summary == "" {
			t.Errorf("%s: name and summary are required", tpl.ID)
		}
		if err := compiler.Validate(tpl.Spec); err != nil {
			t.Errorf("%s: validate: %v", tpl.ID, err)
			continue
		}
		if _, err := compiler.CompileSpec(tpl.Spec); err != nil {
			t.Errorf("%s: compile: %v", tpl.ID, err)
			continue
		}
		if tpl.Spec.Target.BaseURL == "" {
			t.Errorf("%s: baseUrl must not be empty", tpl.ID)
		}
	}
}

// 没有判据的场景等于没有结论：只测「快不快」而不说「多少算过关」，
// 报告最后只能靠人肉看曲线。模板必须带上 SLO 或 thresholds。
func TestTemplatesCarryCriteria(t *testing.T) {
	all, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	for _, tpl := range all {
		if len(tpl.Spec.EffectiveThresholds()) == 0 {
			t.Errorf("%s: 没有 SLO 也没有 thresholds", tpl.ID)
		}
		for _, step := range tpl.Spec.Flow {
			if len(step.Checks) == 0 {
				t.Errorf("%s: 步骤 %s 没有 checks", tpl.ID, step.ID)
			}
		}
	}
}

// 每个模板都要能对着假目标真的跑起来。这一条最贵（要起 k6），
// 但它挡住的是「模板里的 ${变量} 拼错了」这类只能靠运行发现的问题。
func TestTemplatesDryRun(t *testing.T) {
	k6, err := engine.LocateK6()
	if err != nil {
		t.Skip("本机没有 k6")
	}
	all, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	for _, tpl := range all {
		tpl := tpl
		t.Run(tpl.ID, func(t *testing.T) {
			res, err := dryrun.Run(context.Background(), tpl.Spec, dryrun.Options{
				K6Path: k6, WorkDir: t.TempDir(), Iterations: 2, Timeout: 90 * time.Second,
			})
			if err != nil {
				t.Fatalf("dryrun: %v", err)
			}
			if !res.OK {
				t.Fatalf("template %s 跑不起来：exit=%d notes=%v stderr=%s",
					tpl.ID, res.ExitCode, res.Notes, strings.TrimSpace(res.Stderr))
			}
			for _, s := range res.Steps {
				if s.Hits == 0 {
					t.Errorf("模板 %s 的步骤 %s 一次都没被请求到", tpl.ID, s.ID)
				}
			}
		})
	}
}

func TestGetUnknownID(t *testing.T) {
	if _, ok := Get("no-such-template"); ok {
		t.Fatal("unknown id must not resolve")
	}
	first, _ := Load()
	got, ok := Get(first[0].ID)
	if !ok || got.Name != first[0].Name {
		t.Fatalf("Get(%q) = %+v, ok=%v", first[0].ID, got, ok)
	}
}

func TestTagsDerivedFromSpec(t *testing.T) {
	soak, ok := Get("soak-30m")
	if !ok {
		t.Fatal("soak-30m missing")
	}
	joined := strings.Join(soak.Tags, ",")
	for _, want := range []string{"soak", "constant-vus", "长时", "熔断"} {
		if !strings.Contains(joined, want) {
			t.Errorf("tags = %v, want %q", soak.Tags, want)
		}
	}
	_ = model.ModeSoak
}
