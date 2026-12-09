// Package model 定义 k6p 的领域模型。
//
// Spec 是平台的数据中轴：UI 表单、AI 生成、编译器、执行编排、报告都围绕它转。
// 设计约束见 docs/k6-platform-design.md §4。
package model

import (
	"fmt"
	"strings"
	"time"
)

// Spec 是一份完整的压测场景定义。
type Spec struct {
	Version     int               `json:"version"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Mode        RunMode           `json:"mode,omitempty"`
	K6Version   string            `json:"k6Version,omitempty"`
	Target      Target            `json:"target"`
	Load        Load              `json:"load"`
	Flow        []Step            `json:"flow"`
	Data        *DataSet          `json:"data,omitempty"`
	Signer      *Signer           `json:"signer,omitempty"`
	Setup       *Hook             `json:"setup,omitempty"`
	Teardown    *Hook             `json:"teardown,omitempty"`
	Thresholds  []Threshold       `json:"thresholds,omitempty"`
	SLO         *SLO              `json:"slo,omitempty"`
	Tags        map[string]string `json:"tags,omitempty"`

	// Observe 是被测系统侧的 Prometheus 采样配置，留空则不采集。
	Observe *Observe `json:"observe,omitempty"`

	// Abort 是自动熔断条件，留空则只在执行结束后判定，中途不停。
	Abort *Abort `json:"abort,omitempty"`

	// AllowProdTest 是「允许压生产」的显式声明。默认 false。
	// 平台侧的准入策略会拿它和 K6P_PROD_HOSTS 一起判断，两者都在才放行。
	AllowProdTest bool `json:"allowProdTest,omitempty"`
}

// Abort 是自动熔断条件。
//
// 压到一半发现错误率 40% 还在继续打，等于用生产服务做破坏性试验。
// 熔断看的是「最近一个采样窗口」而不是累计值：累计比率一旦抬高就再也降不下来，
// 会让一次已经恢复的执行被一路判死。
type Abort struct {
	// ErrorRate 是窗口错误率上限（0~1），0 表示不按错误率熔断。
	ErrorRate float64 `json:"errorRate,omitempty"`
	// P95 是 p95 延迟上限（毫秒），0 表示不按延迟熔断。
	P95 float64 `json:"p95,omitempty"`
	// Consecutive 是连续命中多少个窗口才停，默认 3。单点毛刺不该打断一次执行。
	Consecutive int `json:"consecutive,omitempty"`
	// MinRequests 是窗口内最少请求数，低于它不判定（起步阶段样本太少）。
	MinRequests int64 `json:"minRequests,omitempty"`
}

// Target 是被测服务入口。baseUrl 必须通过环境变量注入，禁止硬编码域名。
//
// Override 是平台层的临时覆盖（例如在 UI 里换一个测试环境地址），
// 不参与编译，也不会写进脚本。
type Target struct {
	BaseURL  string `json:"baseUrl"`
	Env      string `json:"env,omitempty"`
	Override string `json:"override,omitempty"`
}

// Load 直接对齐 k6 的 executor，编译期一对一映射，不做语义转换。
//
// 六种 executor 各自需要不同字段，这里全部平铺，编译器按 model 取用：
//
//	constant-vus          vus, duration
//	ramping-vus           stages, startVUs
//	constant-arrival-rate rate, timeUnit, duration, preAllocatedVUs, maxVUs
//	ramping-arrival-rate  startRate, timeUnit, stages, preAllocatedVUs, maxVUs
//	per-vu-iterations     vus, iterations
//	shared-iterations     vus, iterations
type Load struct {
	Model           string     `json:"model"`
	Duration        string     `json:"duration,omitempty"`
	VUs             int        `json:"vus,omitempty"`
	StartVUs        int        `json:"startVUs,omitempty"`
	Iterations      int        `json:"iterations,omitempty"`
	Rate            int        `json:"rate,omitempty"`
	StartRate       int        `json:"startRate,omitempty"`
	TimeUnit        string     `json:"timeUnit,omitempty"`
	Stages          []Stage    `json:"stages,omitempty"`
	PreAllocatedVUs int        `json:"preAllocatedVUs,omitempty"`
	MaxVUs          int        `json:"maxVUs,omitempty"`
	ThinkTime       *ThinkTime `json:"thinkTime,omitempty"`
}

// Stage 是 ramping 系列 executor 的一个阶段。
type Stage struct {
	Duration string `json:"duration"`
	Target   int    `json:"target"`
}

// ThinkTime 是步骤之间的停留时间。
type ThinkTime struct {
	Type string  `json:"type"`
	Min  float64 `json:"min"`
	Max  float64 `json:"max"`
}

// Step 是链路中的一个请求步骤。
type Step struct {
	ID      string            `json:"id"`
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    map[string]any    `json:"body,omitempty"`
	Extract []Extract         `json:"extract,omitempty"`
	Checks  []Check           `json:"checks,omitempty"`
	Tags    map[string]string `json:"tags,omitempty"`
}

// Extract 从上一步响应里提取变量，供后续步骤引用。
type Extract struct {
	Var  string `json:"var"`
	From string `json:"from"` // json | header | regex
	Expr string `json:"expr"`
}

// Check 是业务层断言。只校验 HTTP 200 是压测假通过的头号原因。
type Check struct {
	Name string `json:"name"`
	Expr string `json:"expr"`
}

// DataSet 是参数化数据源。
type DataSet struct {
	Source   string `json:"source"`   // csv | json
	File     string `json:"file"`     // 相对路径，运行时由 DATA_FILE 指向
	Strategy string `json:"strategy"` // per-vu-row | random | sequential
}

// Signer 是声明式签名配置，密钥只引用 secretRef，不落明文。
type Signer struct {
	Algo      string            `json:"algo"`      // hmac-sha256 | md5-concat | rsa-sha256
	SecretRef string            `json:"secretRef"` // 密钥库引用，运行时解析成 SIGN_SECRET
	Template  string            `json:"template"`  // 待签名原文，${x} 从 ENV.SIGN_X 取
	Headers   map[string]string `json:"headers,omitempty"`
}

// Hook 是 setup / teardown 阶段（造数与清理）。
type Hook struct {
	Concurrency int    `json:"concurrency,omitempty"`
	Steps       []Step `json:"steps"`
}

// Observe 是被测系统侧的观测配置。
//
// 只接 Prometheus 协议：压测机看得到的是「请求慢」，服务端才看得到「为什么慢」。
// 没有这一段，归因最多到「服务端饱和」，说不出是连接池、GC 还是下游。
type Observe struct {
	// Prometheus 是查询入口，例如 http://prom.internal:9090。
	Prometheus string `json:"prometheus"`
	// IntervalSec 是采样间隔，默认 5 秒。太密会把 Prometheus 打疼，太疏看不出拐点。
	IntervalSec int `json:"intervalSec,omitempty"`
	// LookbackSec 是 PromQL 里 rate(...[1m]) 的窗口参照，仅作说明用。
	Queries []ObserveQuery `json:"queries"`
}

// ObserveQuery 是一条 PromQL 采样。
type ObserveQuery struct {
	Name string `json:"name"`
	Expr string `json:"expr"`
	Unit string `json:"unit,omitempty"`
	// HigherIsWorse 影响归因措辞：CPU 升高是坏事，空闲连接数升高不是。
	HigherIsWorse *bool `json:"higherIsWorse,omitempty"`
}

// Threshold 编译成 k6 的 threshold 语法，selector 对应 tag 过滤。
type Threshold struct {
	Metric   string  `json:"metric"`
	Selector string  `json:"selector,omitempty"`
	Stat     string  `json:"stat"`
	Op       string  `json:"op"`
	Value    float64 `json:"value"`
}

// RunMode 对应设计文档 §5.8 的四类测试，判据与配额各不相同。
type RunMode string

// 四类压测。load 是默认值。
const (
	ModeLoad   RunMode = "load"
	ModeStress RunMode = "stress"
	ModeSoak   RunMode = "soak"
	ModeSpike  RunMode = "spike"
)

// SLO 由场景手工填写，不接外部 SLO 平台，也不从历史数据推断。
type SLO struct {
	P95       float64 `json:"p95"`       // 毫秒
	ErrorRate float64 `json:"errorRate"` // 0~1
}

// Normalize 补齐默认值，保证下游拿到的是可直接使用的 Spec。
func (s *Spec) Normalize() {
	if s.Version == 0 {
		s.Version = 1
	}
	if s.Mode == "" {
		s.Mode = ModeLoad
	}
	if s.Load.TimeUnit == "" {
		s.Load.TimeUnit = "1s"
	}
	if s.Load.Model == "" {
		s.Load.Model = "constant-vus"
	}
	if s.Data != nil && s.Data.Strategy == "" {
		s.Data.Strategy = "per-vu-row"
	}
	if s.Signer != nil && s.Signer.Algo == "" {
		s.Signer.Algo = "hmac-sha256"
	}
	if s.Abort != nil {
		if s.Abort.Consecutive <= 0 {
			s.Abort.Consecutive = 3
		}
		if s.Abort.MinRequests <= 0 {
			s.Abort.MinRequests = 100
		}
	}
}

// AbortActive 判断是否配了可用的熔断条件。
func (s *Spec) AbortActive() bool {
	return s.Abort != nil && (s.Abort.ErrorRate > 0 || s.Abort.P95 > 0)
}

// TotalDuration 返回负载模型的名义总时长，用于配额校验与 soak 判据。
// 无法推断时（迭代型）返回 0。
func (l Load) TotalDuration() time.Duration {
	if l.Duration != "" {
		if d, err := ParseDuration(l.Duration); err == nil {
			return d
		}
	}
	var total time.Duration
	for _, st := range l.Stages {
		if d, err := ParseDuration(st.Duration); err == nil {
			total += d
		}
	}
	return total
}

// ParseDuration 解析 k6 风格时长（60s / 5m / 2h），并兼容纯数字（按秒）。
func ParseDuration(s string) (time.Duration, error) {
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	return time.ParseDuration(s)
}

// EffectiveThresholds 返回判定用的阈值。
//
// SLO 是简化写法（只填 p95 与错误率），thresholds 是完整写法；
// 两者都填时以 thresholds 为准，避免出现两套互相矛盾的判据。
func (s *Spec) EffectiveThresholds() []Threshold {
	if len(s.Thresholds) > 0 {
		return s.Thresholds
	}
	if s.SLO == nil {
		return nil
	}
	var out []Threshold
	if s.SLO.P95 > 0 {
		out = append(out, Threshold{Metric: "http_req_duration", Stat: "p95", Op: "<", Value: s.SLO.P95})
	}
	if s.SLO.ErrorRate > 0 {
		out = append(out, Threshold{Metric: "http_req_failed", Stat: "rate", Op: "<", Value: s.SLO.ErrorRate})
	}
	return out
}

// MetricSuffix 把 step id 转成合规的 k6 指标名片段（只保留字母数字，其余转下划线）。
// 编译器与指标聚合两侧都必须用同一套规则，否则对不上号。
func MetricSuffix(id string) string {
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "step"
	}
	return b.String()
}
