// k6p 是面向 CI 的命令行：校验场景、编译脚本、跑一次压测并按阈值决定退出码。
//
// 典型用法：
//
//	k6p validate -f scenario.json
//	k6p run -f scenario.json -shards 4 --base-url https://staging.example.com
//
// run 的退出码：0 达标，1 未达标，2 执行异常（编译失败、k6 起不来等）。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/arayte-xu/k6p/internal/compiler"
	"github.com/arayte-xu/k6p/internal/dryrun"
	"github.com/arayte-xu/k6p/internal/engine"
	"github.com/arayte-xu/k6p/internal/policy"
	"github.com/arayte-xu/k6p/internal/preflight"
	"github.com/arayte-xu/k6p/internal/report"
	"github.com/arayte-xu/k6p/internal/store"
	"github.com/arayte-xu/k6p/pkg/model"
)

const version = "0.3.0"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	switch os.Args[1] {
	case "run":
		os.Exit(cmdRun(os.Args[2:]))
	case "validate":
		os.Exit(cmdValidate(os.Args[2:]))
	case "preflight":
		os.Exit(cmdPreflight(os.Args[2:]))
	case "dryrun":
		os.Exit(cmdDryRun(os.Args[2:]))
	case "compile":
		os.Exit(cmdCompile(os.Args[2:]))
	case "version", "-v", "--version":
		fmt.Printf("k6p %s\n", version)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `k6p - k6 压测平台命令行

用法:
  k6p validate -f <spec.json>              校验场景，不执行
  k6p preflight -f <spec.json> [选项]      跑前预检：编译 + 目标守卫 + 逐个接口试探 + 容量
  k6p dryrun   -f <spec.json> [选项]      对着内置假目标试跑一遍：验证脚本跑得起来（不是压测）
  k6p compile  -f <spec.json> [-o out.js]  只编译出 k6 脚本
  k6p run      -f <spec.json> [选项]       执行一次压测

preflight 选项:
  -base-url string   覆盖 target.baseUrl（baseUrl 写成 ${env.NAME} 时必填，否则跳过探测）
  -json              以 JSON 输出，便于脚本消费
  -timeout duration  单个接口的探测超时（默认 3s）

dryrun 选项:
  -iterations int    试跑迭代次数（默认 3）
  -json              以 JSON 输出
  -timeout duration  整体超时（默认 60s）

run 选项:
  -shards int        分片数（默认 1）
  -base-url string   覆盖 target.baseUrl
  -json              以 JSON 输出完整报告
  -html path         额外写一份离线 HTML 报告（单文件，可直接存档/转发）
  -timeout duration  整体超时（默认 30m）
  -keep              保留工作目录，便于排查

退出码: 0 达标 / 1 未达标 / 2 执行异常
`)
}

// splitCSV 把 -approvers a,b 这样的逗号列表拆开，去掉空项。
func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func loadSpec(path string) (*model.Spec, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var spec model.Spec
	if err := json.Unmarshal(b, &spec); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	spec.Normalize()
	return &spec, nil
}

func cmdValidate(args []string) int {
	fs := flag.NewFlagSet("validate", flag.ExitOnError)
	file := fs.String("f", "", "TestSpec 文件")
	_ = fs.Parse(args)

	if *file == "" {
		fmt.Fprintln(os.Stderr, "缺少 -f")
		return 2
	}
	spec, err := loadSpec(*file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取失败:", err)
		return 2
	}
	res, err := compiler.CompileSpec(spec)
	if err != nil {
		fmt.Fprintln(os.Stderr, "校验失败:", err)
		return 2
	}
	plan, err := engine.BuildPlan(spec, 1)
	if err != nil {
		fmt.Fprintln(os.Stderr, "分片计划失败:", err)
		return 2
	}
	fmt.Printf("OK  %s\n", spec.Name)
	fmt.Printf("脚本 sha256 %s\n", res.Hash[:12])
	fmt.Printf("单分片目标  %d VUs / %d RPS / %s\n", plan.TotalVUs, plan.TotalRPS, time.Duration(plan.DurationMs)*time.Millisecond)
	return 0
}

// cmdPreflight 在真正压之前把该问的问完。退出码和 run 保持一致的口径：
// 0 能跑（含 warn）/ 1 不能跑。
func cmdPreflight(args []string) int {
	fs := flag.NewFlagSet("preflight", flag.ExitOnError)
	file := fs.String("f", "", "TestSpec 文件")
	baseURL := fs.String("base-url", "", "覆盖 target.baseUrl")
	asJSON := fs.Bool("json", false, "输出 JSON")
	timeout := fs.Duration("timeout", 3*time.Second, "单个接口的探测超时")
	_ = fs.Parse(args)

	if *file == "" {
		fmt.Fprintln(os.Stderr, "缺少 -f")
		return 2
	}
	spec, err := loadSpec(*file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取失败:", err)
		return 2
	}

	res := preflight.Run(context.Background(), spec, preflight.Options{
		Timeout:      *timeout,
		BaseURL:      *baseURL,
		SkipCapacity: true, // CLI 就是在本机跑，没有压测机不是问题
	})

	if *asJSON {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
	} else {
		fmt.Printf("预检 %s · %s（%dms）\n\n", spec.Name, verdictLabel(res.Verdict), res.ElapsedMS)
		for _, c := range res.Checks {
			fmt.Printf("  %-6s %-22s %s\n", c.Level, c.Name, c.Detail)
			if c.Hint != "" {
				fmt.Printf("         %-22s → %s\n", "", c.Hint)
			}
		}
		if res.BaseURL != "" {
			fmt.Printf("\n探测地址 %s\n", res.BaseURL)
		}
	}

	if res.Verdict == preflight.LevelFail {
		return 1
	}
	return 0
}

// cmdDryRun 对着内置假目标试跑一遍。它验证的是「脚本跑得起来」，
// 和 preflight 的「目标连得上」是两件不同的事，所以分成两条命令。
func cmdDryRun(args []string) int {
	fs := flag.NewFlagSet("dryrun", flag.ExitOnError)
	file := fs.String("f", "", "TestSpec 文件")
	asJSON := fs.Bool("json", false, "输出 JSON")
	iterations := fs.Int("iterations", 3, "试跑迭代次数")
	timeout := fs.Duration("timeout", 60*time.Second, "整体超时")
	_ = fs.Parse(args)

	if *file == "" {
		fmt.Fprintln(os.Stderr, "缺少 -f")
		return 2
	}
	spec, err := loadSpec(*file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取失败:", err)
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout+10*time.Second)
	defer cancel()
	res, err := dryrun.Run(ctx, spec, dryrun.Options{Iterations: *iterations, Timeout: *timeout})
	if err != nil {
		fmt.Fprintln(os.Stderr, "试跑没能开始:", err)
		return 2
	}

	if *asJSON {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
	} else {
		state := "通过"
		if !res.OK {
			state = "没通过"
		}
		fmt.Printf("试跑 %s · %s（%dms，k6 退出码 %d）\n\n", spec.Name, state, res.DurationMS, res.ExitCode)
		for _, s := range res.Steps {
			mark := "ok"
			if s.Hits == 0 {
				mark = "未走到"
			}
			line := fmt.Sprintf("  %-6s %-10s %s × %d", mark, s.ID, s.Path, s.Hits)
			if s.Sample != "" {
				line += "  例：" + s.Sample
			}
			fmt.Println(line)
		}
		for _, n := range res.Notes {
			fmt.Println("  注意：" + n)
		}
		if res.Stderr != "" {
			fmt.Println("\n--- k6 输出（末尾） ---")
			fmt.Println(res.Stderr)
		}
	}

	if !res.OK {
		return 1
	}
	return 0
}

func verdictLabel(v string) string {
	switch v {
	case preflight.LevelFail:
		return "不能跑"
	case preflight.LevelWarn:
		return "能跑，但有几处要先看一眼"
	default:
		return "可以发起"
	}
}

func cmdCompile(args []string) int {
	fs := flag.NewFlagSet("compile", flag.ExitOnError)
	file := fs.String("f", "", "TestSpec 文件")
	out := fs.String("o", "", "输出脚本路径，留空打印到 stdout")
	_ = fs.Parse(args)

	if *file == "" {
		fmt.Fprintln(os.Stderr, "缺少 -f")
		return 2
	}
	spec, err := loadSpec(*file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取失败:", err)
		return 2
	}
	script, err := compiler.Compile(spec)
	if err != nil {
		fmt.Fprintln(os.Stderr, "编译失败:", err)
		return 2
	}
	if *out == "" {
		fmt.Print(script)
		return 0
	}
	if err := os.WriteFile(*out, []byte(script), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "写入失败:", err)
		return 2
	}
	fmt.Println("已写入", *out)
	return 0
}

func cmdRun(args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	file := fs.String("f", "", "TestSpec 文件")
	shards := fs.Int("shards", 1, "分片数")
	baseURL := fs.String("base-url", "", "覆盖 target.baseUrl")
	asJSON := fs.Bool("json", false, "输出 JSON 报告")
	timeout := fs.Duration("timeout", 30*time.Minute, "整体超时")
	keep := fs.Bool("keep", false, "保留工作目录")
	k6Bin := fs.String("k6", "", "k6 可执行文件路径，留空按 K6_BIN/PATH 探测")
	approvers := fs.String("approvers", "", "生产压测审批人，逗号分隔；默认要两位不同的人（目标命中 K6P_PROD_HOSTS 时必填）")
	ticket := fs.String("ticket", "", "生产压测工单号（同上）")
	requester := fs.String("requester", "", "发起人（生产压测时用于挡住「自己批自己」，留空则不检查）")
	htmlOut := fs.String("html", "", "额外输出一份离线 HTML 报告到该路径（CI 存档用）")
	_ = fs.Parse(args)

	if *file == "" {
		fmt.Fprintln(os.Stderr, "缺少 -f")
		return 2
	}

	if *k6Bin != "" {
		_ = os.Setenv("K6_BIN", *k6Bin)
	}
	k6Path, err := engine.LocateK6()
	if err != nil {
		fmt.Fprintln(os.Stderr, "找不到 k6:", err)
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	spec, err := loadSpec(*file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取失败:", err)
		return 2
	}
	if *baseURL != "" {
		spec.Target.Override = *baseURL
	}
	if _, err := engine.ResolveBaseURL(spec); err != nil {
		fmt.Fprintln(os.Stderr, "目标地址缺失:", err)
		fmt.Fprintln(os.Stderr, "请用 -base-url 指定，或在环境里设置 K6P_BASE_URL")
		return 2
	}
	// 出站目标守卫：元数据地址、链路本地、非 local 环境的回环。
	if err := policy.GuardTarget(spec); err != nil {
		fmt.Fprintln(os.Stderr, "拒绝执行:", err)
		return 2
	}
	// 和生产环境同一套准入规则：CLI 不能绕过生产门禁。
	// 身份优先 -requester，其次 K6P_ACTOR（CI 里通常用环境变量，避免每行命令都写一遍）。
	who := *requester
	if who == "" {
		who = strings.TrimSpace(os.Getenv("K6P_ACTOR"))
	}
	pol := policy.FromEnv()
	if err := pol.CheckTarget(spec, &policy.Approval{
		Approvers: splitCSV(*approvers),
		Ticket:    *ticket,
	}, who); err != nil {
		fmt.Fprintln(os.Stderr, "拒绝执行:", err)
		return 2
	}

	workDir, err := os.MkdirTemp("", "k6p-run-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "创建临时目录失败:", err)
		return 2
	}
	if !*keep {
		defer os.RemoveAll(workDir)
	}

	st, err := store.Open(filepath.Join(workDir, "k6p.db"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "初始化存储失败:", err)
		return 2
	}
	defer st.Close()

	target := engine.New(st, k6Path, workDir, max(1, *shards))

	run := &store.Run{
		ScenarioID:   "cli",
		ScenarioName: spec.Name,
		Spec:         *spec,
		Mode:         string(spec.Mode),
		Env:          spec.Target.Env,
		TriggeredBy:  "cli",
		Actor:        who,
	}
	if err := st.CreateRun(ctx, run); err != nil {
		fmt.Fprintln(os.Stderr, "创建执行失败:", err)
		return 2
	}
	if err := target.Start(run, *shards); err != nil {
		fmt.Fprintln(os.Stderr, "启动失败:", err)
		return 2
	}

	if !*asJSON {
		fmt.Printf("执行 %s 已开始：%s，%d 分片\n", run.ID[:8], spec.Name, *shards)
	}

	final, err := waitTerminal(ctx, st, run.ID)
	if err != nil {
		// 超时或被中断时主动收掉分片，否则 k6 子进程会变成孤儿继续占着端口。
		_ = target.Stop(run.ID, false)
		fmt.Fprintln(os.Stderr, "等待执行结束失败:", err)
		return 2
	}
	shardsRows, _ := st.ListShards(ctx, run.ID)
	samples, _ := st.ListSamples(ctx, run.ID)
	rep := report.Build(final, shardsRows, nil, report.WithSamples(samples))
	// CLI 也能看服务端观测：有 observe 配置时采样已在跑，这里只是读回来。
	var timeline []report.TimelinePoint
	if len(samples) > 0 {
		rep.Observe = report.BuildObserve(samples, run.Spec.Observe)
		rep.Soak = report.BuildSoak(samples, rep.DurationMs)
		rep.ChangePoint = report.BuildChangePoint(samples)
		timeline = report.BuildTimeline(samples)
	}

	// CI 里典型用法：k6p run -f spec.json -html report.html，再把 report.html 当 artifact。
	if *htmlOut != "" {
		if err := os.WriteFile(*htmlOut, []byte(report.HTML(rep, nil, timeline)), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "写 HTML 报告失败:", err)
			return 2
		}
		if !*asJSON {
			fmt.Printf("HTML 报告已写入 %s\n", *htmlOut)
		}
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		printReport(rep)
	}

	switch {
	case final.Status == store.RunCompleted && rep.Conclusion == store.ConclusionPass:
		return 0
	case final.Status == store.RunCompleted || final.Status == store.RunSyncFailed:
		return 1
	default:
		return 1
	}
}

func waitTerminal(ctx context.Context, st *store.Store, runID string) (*store.Run, error) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			r, err := st.GetRun(ctx, runID)
			if err != nil {
				return nil, err
			}
			if r.Status.Terminal() {
				return r, nil
			}
		}
	}
}

func printReport(rep *report.Report) {
	agg := rep.Aggregate
	fmt.Println()
	fmt.Println("结论:", conclusionLabel(rep.Conclusion), "-", rep.Headline)
	fmt.Printf("状态: %s\n", rep.Status)
	if rep.Error != "" {
		fmt.Printf("原因: %s\n", rep.Error)
	}
	if rep.Status != string(store.RunCompleted) {
		for _, sh := range rep.Shards {
			// 执行级原因已经印过了，分片再印一遍同样的长句只是噪音。
			if sh.Error != "" && sh.Error != rep.Error {
				fmt.Printf("分片 %d 失败: %s\n", sh.Seq, sh.Error)
			}
		}
	}
	fmt.Println()
	if agg != nil {
		fmt.Printf("请求 %d · 平均 RPS %.1f · p95 %.0fms · 错误率 %.2f%%\n",
			agg.Requests, agg.RPS, agg.Overall.P95, agg.ErrorRate*100)
		fmt.Printf("分片 %d/%d 有数据 · 时长 %.1fs\n", agg.ShardsOK, agg.Shards, agg.DurationMs/1000)
		if agg.Estimated {
			fmt.Println("数据来源: 实时采样推算（估算值，仅供参考，不参与判定）")
		} else if agg.Partial {
			fmt.Println("警告: 部分分片未产出摘要，结论不可信")
		}
	}

	if len(rep.Thresholds) > 0 {
		fmt.Println()
		fmt.Println("阈值:")
		for _, t := range rep.Thresholds {
			// 没有样本时算出来的 0 几乎一定「通过」，看起来像好消息，其实是没数据。
			if t.Note != "" {
				tag := "无数据"
				if strings.Contains(t.Note, "估算") {
					tag = "估算"
				}
				fmt.Printf("  [%s] %s %s %s %.2f（%s）\n", tag, t.Metric, t.Stat, t.Op, t.Value, t.Note)
				continue
			}
			mark := "PASS"
			if !t.Passed {
				mark = "FAIL"
			}
			fmt.Printf("  [%s] %s %s %s %.2f (实际 %.2f)\n",
				mark, t.Metric, t.Stat, t.Op, t.Value, t.Actual)
		}
	}

	if len(rep.Steps) > 0 {
		fmt.Println()
		fmt.Println("接口:")
		for _, s := range rep.Steps {
			fmt.Printf("  %-24s 请求 %-8d p95 %-8.0fms 错误率 %.2f%%\n",
				s.Name, s.Requests, s.P95, s.ErrorRate*100)
		}
	}

	// 长测才有这两段：稳定性和拐点都只在采样够多时才有意义。
	if sk := rep.Soak; sk != nil && sk.Enabled {
		fmt.Println()
		fmt.Printf("长稳: %s\n", sk.Summary)
	}
	if cp := rep.ChangePoint; cp != nil {
		fmt.Printf("拐点: %s\n", cp.Summary)
	}
	fmt.Println()
}

func conclusionLabel(c string) string {
	switch c {
	case store.ConclusionPass:
		return "达标"
	case store.ConclusionFail:
		return "未达标"
	default:
		return "存疑"
	}
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
