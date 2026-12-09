// Package preflight 在真正发起压测之前，把「这次能不能跑」问一遍。
//
// 一次 2 小时的压测在第 3 秒因为地址写错、路径不存在、机器不够而失败，
// 代价不是那 3 秒，而是人已经等在那儿的时间。所以发起前先花几百毫秒做一轮预检：
// spec 能不能编译、目标地址让不让打、每个接口真实回什么、压测机够不够。
//
// 预检只回答「能不能开始」，不判断系统好坏——那是压测本身的事。
package preflight

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/arayte-xu/k6p/internal/compiler"
	"github.com/arayte-xu/k6p/internal/engine"
	"github.com/arayte-xu/k6p/internal/policy"
	"github.com/arayte-xu/k6p/internal/secrets"
	"github.com/arayte-xu/k6p/pkg/model"
)

// 三档，语义固定：
//   - pass：查过，没问题
//   - warn：能跑，但有东西值得先看一眼（比如接口已经 500 了）
//   - fail：不能跑，发起也会被拒
const (
	LevelPass = "pass"
	LevelWarn = "warn"
	LevelFail = "fail"
)

// Check 是一条预检结果。
type Check struct {
	Name    string `json:"name"`
	Level   string `json:"level"`
	Detail  string `json:"detail"`
	Hint    string `json:"hint,omitempty"`
	Elapsed int64  `json:"elapsedMs,omitempty"`
}

// Result 是整轮预检的结论。
type Result struct {
	Verdict   string  `json:"verdict"` // pass / warn / fail
	Checks    []Check `json:"checks"`
	ElapsedMS int64   `json:"elapsedMs"`
	BaseURL   string  `json:"baseUrl,omitempty"`
}

// Options 控制预检的行为。
type Options struct {
	// Client 允许测试注入，nil 时用带 Timeout 的默认值。
	Client *http.Client
	// Timeout 是单个请求的超时，默认 3s。预检本身要快，不能代替压测。
	Timeout time.Duration
	// BaseURL 用于 baseUrl 写成 ${env.NAME} 的场景：这时地址只有运行时才知道，
	// 由调用方（API 的 override / CLI 的 -base-url）补一个真实地址。
	BaseURL string
	// Agents 是当前可用的压测机，用于容量检查。
	Agents []engine.AgentProfile
	// SkipCapacity 关掉容量检查。CLI 在本机执行，没有压测机是正常状态，
	// 每次都提示「没有注册的压测机」只会制造噪声。
	SkipCapacity bool
	// MaxProbes 最多探测多少个接口，默认 12。预检不是压测，别把目标当靶子。
	MaxProbes int
}

// Run 跑完整一轮预检。它从不返回 error：预检的意义是把问题变成一条条结果，
// 而不是在第一个问题上就中断，那样用户得反复试。
func Run(ctx context.Context, spec *model.Spec, opt Options) Result {
	start := time.Now()
	res := Result{Checks: []Check{}}

	add := func(c Check) { res.Checks = append(res.Checks, c) }

	if spec == nil {
		add(Check{Name: "spec", Level: LevelFail, Detail: "场景为空"})
		return finish(res, start)
	}
	spec.Normalize()

	// 1. 规格与编译：这两步不过，后面的探测没有意义。
	if err := compiler.Validate(spec); err != nil {
		add(Check{Name: "spec.valid", Level: LevelFail, Detail: err.Error(),
			Hint: "先修 JSON 结构或必填字段，编译不过的 spec 发起时也会被拒"})
		return finish(res, start)
	}
	add(Check{Name: "spec.valid", Level: LevelPass, Detail: "结构校验通过"})

	compiled, err := compiler.CompileSpec(spec)
	if err != nil {
		add(Check{Name: "spec.compile", Level: LevelFail, Detail: err.Error()})
		return finish(res, start)
	}
	add(Check{Name: "spec.compile", Level: LevelPass, Detail: "脚本编译通过 · " + shortHash(compiled.Hash)})

	// 2. 目标守卫：元数据地址、非 local 回环、生产域名不带审批，都在这里拦下来。
	if err := policy.GuardTarget(spec); err != nil {
		add(Check{Name: "target.guard", Level: LevelFail, Detail: err.Error(),
			Hint: "生产目标需要 allowProdTest + 审批；云元数据与链路本地地址一律禁止"})
		return finish(res, start)
	}
	add(Check{Name: "target.guard", Level: LevelPass, Detail: "目标地址允许发起"})

	// 2.5 签名密钥：能在编译期查的就别留到运行期。密钥没配时 k6 照样能起来，
	//     只是每个请求都带着错签名，服务端回一片 401，报告看起来像「系统不稳」。
	if spec.Signer != nil && spec.Signer.Algo != "md5-concat" {
		if _, err := secrets.SignerEnv(spec); err != nil {
			add(Check{Name: "signer.secret", Level: LevelFail, Detail: err.Error(),
				Hint: "签名密钥只在控制面解析，不写进 spec；配好 K6P_SECRET_<名字> 或 K6P_SECRETS_FILE"})
			return finish(res, start)
		}
		add(Check{Name: "signer.secret", Level: LevelPass, Detail: "签名密钥可用（" + spec.Signer.SecretRef + "）"})
	}

	// 3. 可达性：逐个接口真打一次。这是预检里唯一有外部副作用的动作，
	//    但每个接口最多一次、且带独立超时。
	base, why := resolveBase(spec, opt.BaseURL)
	if base == "" {
		add(Check{Name: "target.reachable", Level: LevelWarn, Detail: why,
			Hint: "把地址写实（或配好对应环境变量），预检才能真正验证连通性"})
	} else {
		res.BaseURL = base
		probeSteps(ctx, spec, base, opt, add)
	}

	// 4. 容量：机器不够不会让压测失败，只会让它变慢或抖，所以是 warn。
	if !opt.SkipCapacity {
		checkCapacity(spec, opt.Agents, add)
	}

	return finish(res, start)
}

// finish 汇总三档里最严重的一档作为整体结论。
func finish(r Result, start time.Time) Result {
	r.Verdict = LevelPass
	for _, c := range r.Checks {
		switch c.Level {
		case LevelFail:
			r.Verdict = LevelFail
		case LevelWarn:
			if r.Verdict == LevelPass {
				r.Verdict = LevelWarn
			}
		}
	}
	r.ElapsedMS = time.Since(start).Milliseconds()
	return r
}

// resolveBase 取出真正能连的地址。它复用执行时的那套解析（覆盖 > ${env.NAME} > 字面量），
// 因为「预检时能连的地址」和「发起时实际会连的地址」必须是同一个，否则预检就是自欺欺人。
//
// 解析不出来时返回空串和一句能看懂的原因，而不是猜测一个地址去撞。
func resolveBase(spec *model.Spec, override string) (base string, why string) {
	s := *spec
	if o := strings.TrimSpace(override); o != "" {
		s.Target.Override = o
	}
	raw, err := engine.ResolveBaseURL(&s)
	if err != nil {
		return "", "地址没能解析：" + firstLine(err.Error())
	}
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.Contains(raw, "${") || strings.Contains(raw, "{{") {
		return "", "target.baseUrl 是模板变量，取不到真实地址"
	}
	if u, perr := url.Parse(raw); perr != nil || u.Scheme == "" || u.Host == "" {
		return "", "target.baseUrl 不是合法地址：" + raw
	}
	return strings.TrimRight(raw, "/"), ""
}

func probeSteps(ctx context.Context, spec *model.Spec, base string, opt Options, add func(Check)) {
	client := opt.Client
	timeout := opt.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	max := opt.MaxProbes
	if max <= 0 {
		max = 12
	}

	seen := map[string]bool{}
	n := 0
	for _, s := range spec.Flow {
		key := strings.ToUpper(s.Method) + " " + s.Path
		if seen[key] {
			continue
		}
		seen[key] = true
		if n >= max {
			add(Check{Name: "target.reachable", Level: LevelWarn,
				Detail: fmt.Sprintf("接口超过 %d 个，只探测了前 %d 个", max, max)})
			break
		}
		n++
		add(probeOne(ctx, client, timeout, base, s))
	}
}

func probeOne(ctx context.Context, client *http.Client, timeout time.Duration, base string, s model.Step) Check {
	method := strings.ToUpper(strings.TrimSpace(s.Method))
	if method == "" {
		method = http.MethodGet
	}
	target := base + "/" + strings.TrimLeft(s.Path, "/")
	name := "probe " + method + " " + s.Path

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, method, target, nil)
	if err != nil {
		return Check{Name: name, Level: LevelFail, Detail: err.Error()}
	}
	// 只带场景里写死的头；带签名/变量的头在预检里没有意义，也不该发给目标。
	for k, v := range s.Headers {
		if strings.Contains(v, "${") || strings.Contains(v, "{{") {
			continue
		}
		req.Header.Set(k, v)
	}
	req.Header.Set("User-Agent", "k6p-preflight/1")

	t0 := time.Now()
	resp, err := client.Do(req)
	elapsed := time.Since(t0).Milliseconds()
	if err != nil {
		msg := err.Error()
		low := strings.ToLower(msg)
		switch {
		// 各平台的措辞不一样：Linux "connection refused"，Windows
		// "No connection could be made because the target machine actively refused it"。
		case strings.Contains(low, "refused"):
			return Check{Name: name, Level: LevelFail, Elapsed: elapsed,
				Detail: "连不上 " + hostOf(target) + "（端口没有监听）",
				Hint:   "服务没起、端口写错，或压测机到目标之间不通"}
		case strings.Contains(low, "no such host"), strings.Contains(low, "server misbehaving"):
			return Check{Name: name, Level: LevelFail, Elapsed: elapsed,
				Detail: "域名解析失败：" + hostOf(target),
				Hint:   "检查 baseUrl 拼写，以及压测机的 DNS 配置"}
		case strings.Contains(low, "timeout"), strings.Contains(low, "deadline exceeded"):
			return Check{Name: name, Level: LevelFail, Elapsed: elapsed,
				Detail: fmt.Sprintf("连接超时（%dms 内没有响应）", elapsed),
				Hint:   "多半是安全组/防火墙没放通，或者服务卡死"}
		}
		return Check{Name: name, Level: LevelFail, Elapsed: elapsed,
			Detail: "请求失败：" + firstLine(msg)}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()

	switch {
	case resp.StatusCode >= 500:
		return Check{Name: name, Level: LevelWarn, Elapsed: elapsed,
			Detail: fmt.Sprintf("返回 %d（%dms）", resp.StatusCode, elapsed),
			Hint:   "服务端已经出错。现在压它只会把错误率顶上去，先确认服务是好的"}
	case resp.StatusCode >= 400:
		return Check{Name: name, Level: LevelWarn, Elapsed: elapsed,
			Detail: fmt.Sprintf("返回 %d（%dms）", resp.StatusCode, elapsed),
			Hint:   "4xx 多半是路径、鉴权或必填参数不对；如果是有意构造的负向用例可以忽略"}
	default:
		return Check{Name: name, Level: LevelPass, Elapsed: elapsed,
			Detail: fmt.Sprintf("返回 %d（%dms）", resp.StatusCode, elapsed)}
	}
}

func checkCapacity(spec *model.Spec, agents []engine.AgentProfile, add func(Check)) {
	if len(agents) == 0 {
		// 没有 Agent 时平台会退化为本机执行，这是允许的，只是容量没法保证。
		add(Check{Name: "capacity", Level: LevelWarn,
			Detail: "没有注册的压测机，只能在本机执行",
			Hint:   "分布式执行需要先启动 k6p-agent；本机执行受单机 CPU 与网卡限制"})
		return
	}
	cap := engine.EstimateCapacity(spec, agents, 0, true)
	if cap.RequiredAgents > len(agents) {
		add(Check{Name: "capacity", Level: LevelWarn,
			Detail: fmt.Sprintf("%d VU 需要约 %d 台压测机，当前只有 %d 台（瓶颈：%s）",
				cap.TotalVUs, cap.RequiredAgents, len(agents), cap.Bottleneck),
			Hint: "机器不够时 p95 会被压测机自己拖高，报告会把压力机当成被测系统的瓶颈"})
		return
	}
	add(Check{Name: "capacity", Level: LevelPass,
		Detail: fmt.Sprintf("%d VU / 约 %d RPS，%d 台压测机够用（瓶颈：%s）",
			cap.TotalVUs, cap.EstimatedRPS, len(agents), cap.Bottleneck)})
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return u.Host
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
