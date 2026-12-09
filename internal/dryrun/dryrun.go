// Package dryrun 让场景先对着一个假目标跑一遍，验证「编译通过」之外的另一种失败：
// 脚本能生成，但跑起来会崩。
//
// 编译只证明语法对。真正跑起来才会碰到的事——提取的变量没取到、handleSummary 里
// 写错了字段、数据文件缺行、check 表达式引用了不存在的变量——都不会在编译期暴露。
// 所以这里用 1 个 VU、几次迭代、对着进程内的假服务跑一遍：
// 假服务对任何路径都回 200 和一小段 JSON，脚本只要能顺利走完，链路就是通的。
package dryrun

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/arayte-xu/k6p/internal/compiler"
	"github.com/arayte-xu/k6p/internal/engine"
	"github.com/arayte-xu/k6p/pkg/model"
)

// StepHit 是最小一次试跑里某个步骤被真实请求到的次数。
type StepHit struct {
	ID     string `json:"id"`
	Path   string `json:"path"`
	Hits   int64  `json:"hits"`
	Sample string `json:"sample,omitempty"`
}

// Result 是一次试跑的结论。
type Result struct {
	OK         bool      `json:"ok"`
	ExitCode   int       `json:"exitCode"`
	DurationMS int64     `json:"elapsedMs"`
	Steps      []StepHit `json:"steps"`
	Missing    []string  `json:"missing,omitempty"`
	Summary    bool      `json:"summary"`
	Stderr     string    `json:"stderr,omitempty"`
	Notes      []string  `json:"notes,omitempty"`
}

// Options 控制试跑。
type Options struct {
	K6Path     string
	WorkDir    string
	Iterations int
	Timeout    time.Duration
}

// Run 用假目标跑一遍脚本。返回 error 只表示「跑不起来」（没有 k6、编译失败），
// 脚本自身的问题都放在 Result 里，因为那些是用户要读的内容。
func Run(ctx context.Context, spec *model.Spec, opt Options) (*Result, error) {
	if spec == nil {
		return nil, fmt.Errorf("dryrun: spec is required")
	}
	if opt.K6Path == "" {
		p, err := engine.LocateK6()
		if err != nil || p == "" {
			return nil, fmt.Errorf("dryrun: 找不到 k6，试跑需要本机装有 k6（或设置 K6_BIN）")
		}
		opt.K6Path = p
	}
	if opt.Iterations <= 0 {
		opt.Iterations = 3
	}
	if opt.Timeout <= 0 {
		opt.Timeout = 60 * time.Second
	}

	// 假目标：任何路径都回同一段 JSON。字段给全一点，让 extract 能取到值，
	// 后面的路径才不会变成 /orders/undefined（那会掩盖真正的路径拼接问题）。
	rec := &recorder{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.Method, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"id":"1","token":"dry-run-token","data":[]}`))
	}))
	defer srv.Close()

	probe := *spec
	probe.Normalize()
	probe.Target.Override = srv.URL
	// 只跑几次迭代：试跑不是压测，几秒钟就该结束。
	probe.Load = model.Load{Model: "shared-iterations", VUs: 1, Iterations: opt.Iterations}
	probe.Thresholds = nil // 假目标的延迟没有意义，别让它决定 exit code
	probe.Observe = nil
	probe.Abort = nil

	// 带签名的场景需要一个密钥才能把脚本跑起来。试跑只验证「脚本能不能走通」，
	// 用固定占位值即可——它不会打到任何真实服务，签名对不对不是这里要回答的问题。
	var signEnv map[string]string
	if probe.Signer != nil && probe.Signer.Algo != "md5-concat" {
		signEnv = map[string]string{"SIGN_SECRET": "dry-run-secret"}
	}

	script, err := compiler.Compile(&probe)
	if err != nil {
		return nil, fmt.Errorf("dryrun: compile: %w", err)
	}

	dir := opt.WorkDir
	if dir == "" {
		dir, err = os.MkdirTemp("", "k6p-dryrun-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
	}
	dir, _ = filepath.Abs(dir)

	port, err := freePort()
	if err != nil {
		return nil, err
	}

	runner := &engine.Runner{K6Path: opt.K6Path}
	h, err := runner.Start(ctx, engine.Job{
		RunID:   "dryrun",
		ShardID: "dryrun",
		Script:  script,
		BaseURL: srv.URL,
		Env:     signEnv,
		Dir:     dir,
		Port:    port,
	})
	if err != nil {
		return nil, err
	}

	t0 := time.Now()
	done := make(chan *engine.Result, 1)
	go func() { done <- h.Wait() }()

	var res *engine.Result
	select {
	case res = <-done:
	case <-time.After(opt.Timeout):
		h.Stop(false)
		select {
		case res = <-done:
		case <-time.After(5 * time.Second):
			return nil, fmt.Errorf("dryrun: k6 在 %s 内没有结束，强制放弃", opt.Timeout)
		}
	}

	out := &Result{
		ExitCode:   res.ExitCode,
		DurationMS: time.Since(t0).Milliseconds(),
		Steps:      rec.match(probe.Flow),
		Summary:    len(res.Summary) > 0,
		Stderr:     trimStderr(res.Stderr),
	}
	for _, s := range out.Steps {
		if s.Hits == 0 {
			out.Missing = append(out.Missing, s.ID)
		}
	}
	out.OK = out.ExitCode == 0 && len(out.Missing) == 0
	// 区分两种「没摘要」：脚本根本没加载起来（语法/表达式错），和脚本跑了但 handleSummary 坏了。
	// 前者是最有价值的一类发现——编译期看不出表达式语法错误，只有 k6 的解析器能。
	loadFailed := strings.Contains(out.Stderr, "could not initialize") ||
		strings.Contains(out.Stderr, "could not load JS test")
	if !out.Summary && loadFailed {
		out.Notes = append(out.Notes, "脚本加载失败：k6 的解析器拒绝了生成的脚本（多半是 checks / 变量表达式写错了），原因见下面的输出")
	} else if !out.Summary {
		out.Notes = append(out.Notes, "没有拿到 k6 摘要：脚本里给 __ENV.SUMMARY_OUT 写文件的 handleSummary 可能坏了")
	}
	if res.Err != nil && out.Stderr == "" {
		out.Notes = append(out.Notes, "k6 退出异常："+res.Err.Error())
	}
	// 变量没人提取时，路径会变成 /x/undefined/y——脚本不报错，但请求打的是错地址，
	// 这种问题在编译期永远看不见。只提示不判失败：变量也可能来自 setup 返回值。
	if vars := unboundVars(&probe); len(vars) > 0 {
		out.Notes = append(out.Notes,
			"路径里引用了没有来源的变量："+strings.Join(vars, "、")+"（没有任何步骤 extract 它，也不是数据集列）")
	}
	return out, nil
}

// unboundVars 找出路径里引用、但没有任何 extract 或数据集列提供的变量。
func unboundVars(spec *model.Spec) []string {
	known := map[string]bool{}
	for _, s := range spec.Flow {
		for _, e := range s.Extract {
			known[e.Var] = true
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, s := range spec.Flow {
		for _, v := range templateVars(s.Path) {
			if known[v] || seen[v] {
				continue
			}
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// templateVars 取出 ${name} 形式的变量名。
func templateVars(s string) []string {
	var out []string
	for {
		i := strings.Index(s, "${")
		if i < 0 {
			return out
		}
		s = s[i+2:]
		j := strings.Index(s, "}")
		if j < 0 {
			return out
		}
		out = append(out, s[:j])
		s = s[j+1:]
	}
}

// recorder 记录假目标收到的请求。单个 VU 顺序发也可能被 handler 并发处理，
// 所以老老实实加锁。
type recorder struct {
	mu   sync.Mutex
	rows [][2]string
}

func (r *recorder) add(method, path string) {
	r.mu.Lock()
	r.rows = append(r.rows, [2]string{method, path})
	r.mu.Unlock()
}

func (r *recorder) snapshot() [][2]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make([][2]string, len(r.rows))
	copy(cp, r.rows)
	return cp
}

// match 把收到的请求对回步骤。路径里可能带提取出来的变量（/orders/${id}），
// 所以按「字面前缀」对齐；同前缀不同方法（PUT/DELETE /items/${id}）再靠方法区分。
//
// 每个请求只算给最匹配的那一个步骤：/orders 与 /orders/${id} 都能匹配
// /orders/123，如果两个都记，计数会互相污染，看不出到底是哪一步没走到。
func (r *recorder) match(flow []model.Step) []StepHit {
	rows := r.snapshot()
	out := make([]StepHit, len(flow))
	prefixes := make([]string, len(flow))
	for i, s := range flow {
		out[i] = StepHit{ID: s.ID, Path: s.Path}
		prefixes[i] = literalPrefix(s.Path)
	}

	for _, row := range rows {
		method := row[0]
		p := strings.TrimSuffix(strings.SplitN(row[1], "?", 2)[0], "/")
		if p == "" {
			p = "/"
		}
		best := -1
		for i := range flow {
			if !strings.HasPrefix(p, prefixes[i]) {
				continue
			}
			if best < 0 || better(i, best, method, flow, prefixes) {
				best = i
			}
		}
		if best < 0 {
			continue
		}
		out[best].Hits++
		if out[best].Sample == "" {
			out[best].Sample = method + " " + row[1]
		}
	}
	return out
}

// better 判断候选 a 是否比当前最优 b 更贴合这次请求：
// 方法相同的优先，其次前缀更长。
func better(a, b int, method string, flow []model.Step, prefixes []string) bool {
	ma := strings.EqualFold(flow[a].Method, method)
	mb := strings.EqualFold(flow[b].Method, method)
	if ma != mb {
		return ma
	}
	return len(prefixes[a]) > len(prefixes[b])
}

// literalPrefix 取路径中第一个变量（或查询串）之前的字面部分，保留变量前那个分隔斜杠：
// /orders/${id} 的前缀是 /orders/，这样它和 /orders 就能区分开。
//
// 查询串必须切掉：假目标记录的是 URL.Path，不含 ?page=1，前缀连查询串一起比就永远匹配不上。
func literalPrefix(p string) string {
	cut := len(p)
	for _, mark := range []string{"${", "{{", "?"} {
		if i := strings.Index(p, mark); i >= 0 && i < cut {
			cut = i
		}
	}
	if cut == 0 {
		return "/"
	}
	return p[:cut]
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func trimStderr(s string) string {
	s = strings.TrimSpace(s)
	const max = 4000
	if len(s) > max {
		s = s[len(s)-max:]
	}
	return s
}
