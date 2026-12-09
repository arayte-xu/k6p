// Package policy 承载「不允许轻易压到生产」这条硬规则。
//
// 设计意图很简单：配置里列出的生产域名是一道物理门禁，不是提示。
// 命中生产域名时，除了 spec 自己声明 allowProdTest，还必须带上审批信息
// （谁批的、哪个工单），两者缺一直接拒绝，并且拒绝本身也进审计。
package policy

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/arayte-xu/k6p/pkg/model"
)

// Policy 是目标准入策略。
type Policy struct {
	// ProdHosts 是生产域名清单，支持精确域名和 *.example.com 通配后缀。
	ProdHosts []string

	// ProdApprovals 是生产压测需要的审批人数（双人复核），默认 2。
	// 压生产是不可逆的外部影响，一个人按下去就该有人复核——这不是流程洁癖。
	ProdApprovals int
}

// Approval 是一次生产压测的审批凭据。
//
// 双人复核：Approvers 里要有足够多**不同的人**，且发起人不能给自己批。
// ApprovedBy 保留是为了兼容老调用方（它等价于 Approvers 里只有一个人）。
type Approval struct {
	Approvers  []string `json:"approvers,omitempty"`
	ApprovedBy string   `json:"approvedBy,omitempty"`
	Ticket     string   `json:"ticket,omitempty"`
	Reason     string   `json:"reason,omitempty"`
}

// Names 返回去重后的审批人列表。同一个人写两遍不算两个人。
func (a *Approval) Names() []string {
	if a == nil {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(a.Approvers)+1)
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		key := strings.ToLower(s)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, s)
	}
	for _, n := range a.Approvers {
		add(n)
	}
	add(a.ApprovedBy)
	return out
}

// ErrProdNotAllowed 表示目标命中生产域名但缺少授权。
var ErrProdNotAllowed = errors.New("target resolves to a production host")

// FromEnv 从 K6P_PROD_HOSTS 读取生产域名清单（逗号分隔）。
func FromEnv() *Policy {
	n := 2
	if v := strings.TrimSpace(os.Getenv("K6P_PROD_APPROVALS")); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			n = parsed
		}
	}
	return &Policy{ProdHosts: splitList(os.Getenv("K6P_PROD_HOSTS")), ProdApprovals: n}
}

// requiredApprovals 返回生效的审批人数，未配置时按 2 人。
func (p *Policy) requiredApprovals() int {
	if p == nil || p.ProdApprovals <= 0 {
		return 2
	}
	return p.ProdApprovals
}

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(strings.ToLower(part)); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// IsProdHost 判断 host 是否命中生产清单。
//
// 匹配前先去掉端口和末尾的点，避免 https://api.example.com:443 这种写法绕过。
func (p *Policy) IsProdHost(host string) bool {
	if p == nil || len(p.ProdHosts) == 0 {
		return false
	}
	h := normalizeHost(host)
	if h == "" {
		return false
	}
	for _, raw := range p.ProdHosts {
		// 清单里写 host:port 是常见手误（照抄 baseUrl），也按 host 级别比对：
		// 门禁是「这台机器能不能压」，端口换个号不该就漏过去。
		pat := normalizeHost(raw)
		if pat == "" {
			continue
		}
		if strings.HasPrefix(pat, "*.") {
			suffix := pat[1:] // ".example.com"
			if strings.HasSuffix(h, suffix) || h == suffix[1:] {
				return true
			}
			continue
		}
		if h == pat {
			return true
		}
	}
	return false
}

func normalizeHost(host string) string {
	h := strings.TrimSpace(strings.ToLower(host))
	h = strings.TrimSuffix(h, ".")
	if i := strings.LastIndex(h, ":"); i > 0 && !strings.Contains(h[i:], "]") {
		h = h[:i]
	}
	// IPv6 字面量带方括号（[::1]、[fd00:ec2::254]），比对前要脱掉，
	// 否则元数据地址换个写法就能绕过。
	if strings.HasPrefix(h, "[") {
		if i := strings.Index(h, "]"); i > 0 {
			h = h[1:i]
		}
	}
	return h
}

// HostOfURL 取出 URL 的 host，解析失败返回空串。
func HostOfURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return normalizeHost(u.Host)
}

// IsProdTarget 判断这个 spec 会不会打到生产清单里的域名。
//
// 定时任务用它拒绝「无人值守地压生产」：审批的前提是有人在那一刻决定压，
// 一个 cron 表达式没法在每次触发前把人叫醒。
func (p *Policy) IsProdTarget(spec *model.Spec) bool {
	if spec == nil {
		return false
	}
	base := spec.Target.Override
	if base == "" {
		base = spec.Target.BaseURL
	}
	host := HostOfURL(hostFromTemplate(base))
	return host != "" && p.IsProdHost(host)
}

// CheckTarget 检查一次 run 的目标地址是否允许施压。
//
// 规则：
//  1. 目标不在生产清单里 —— 放行。
//  2. 在生产清单里，但 spec.allowProdTest 为 false —— 拒绝。
//  3. 在生产清单里且已声明允许，但审批信息不全 —— 拒绝。
//  4. 审批人不足 p.requiredApprovals() 人，或发起人给自己批了 —— 拒绝。
//  5. 其余放行。
//
// requester 是发起人（可以是空字符串：CLI 没填时不参与自审检查，但人数仍然照查）。
func (p *Policy) CheckTarget(spec *model.Spec, ap *Approval, requester string) error {
	if spec == nil {
		return errors.New("spec is required")
	}
	base := spec.Target.Override
	if base == "" {
		base = spec.Target.BaseURL
	}
	host := HostOfURL(hostFromTemplate(base))
	if host == "" {
		return nil
	}
	if !p.IsProdHost(host) {
		return nil
	}
	if !spec.AllowProdTest {
		return fmt.Errorf("%w: %s；如确需在生产施压，请在 spec 中设置 allowProdTest=true 并附带审批信息", ErrProdNotAllowed, host)
	}
	if ap == nil || strings.TrimSpace(ap.Ticket) == "" {
		return fmt.Errorf("%w: %s；allowProdTest 已开启，但缺少审批人与 ticket", ErrProdNotAllowed, host)
	}
	need := p.requiredApprovals()
	names := ap.Names()
	if len(names) == 0 {
		return fmt.Errorf("%w: %s；allowProdTest 已开启，但没有审批人", ErrProdNotAllowed, host)
	}
	// 双人复核：自己批自己等于没批。
	if r := strings.TrimSpace(requester); r != "" {
		for _, n := range names {
			if strings.EqualFold(strings.TrimSpace(n), r) {
				return fmt.Errorf("%w: %s；发起人 %s 不能给自己审批，需要另外 %d 位审批人",
					ErrProdNotAllowed, host, r, need)
			}
		}
	}
	if len(names) < need {
		return fmt.Errorf("%w: %s；生产压测需要 %d 位不同的审批人，当前只有 %d 位（%s）",
			ErrProdNotAllowed, host, need, len(names), strings.Join(names, ", "))
	}
	return nil
}

// hostFromTemplate 把 ${env.X} 这类模板尽量还原成字面量，无法还原时原样返回。
func hostFromTemplate(base string) string {
	base = strings.TrimSpace(base)
	if !strings.Contains(base, "${") {
		return base
	}
	for _, name := range EnvNames(base) {
		if v := os.Getenv(name); v != "" {
			base = strings.ReplaceAll(base, "${env."+name+"}", v)
		}
	}
	return base
}

// EnvNames 抽出 ${env.NAME} 里的变量名。
func EnvNames(s string) []string {
	var out []string
	for {
		i := strings.Index(s, "${env.")
		if i < 0 {
			return out
		}
		rest := s[i+len("${env."):]
		j := strings.IndexAny(rest, "}")
		if j < 0 {
			return out
		}
		out = append(out, rest[:j])
		s = rest[j+1:]
	}
}
