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
	"strings"

	"github.com/arayte-xu/k6p/pkg/model"
)

// Policy 是目标准入策略。
type Policy struct {
	// ProdHosts 是生产域名清单，支持精确域名和 *.example.com 通配后缀。
	ProdHosts []string
}

// Approval 是一次生产压测的审批凭据。
type Approval struct {
	ApprovedBy string `json:"approvedBy,omitempty"`
	Ticket     string `json:"ticket,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// ErrProdNotAllowed 表示目标命中生产域名但缺少授权。
var ErrProdNotAllowed = errors.New("target resolves to a production host")

// FromEnv 从 K6P_PROD_HOSTS 读取生产域名清单（逗号分隔）。
func FromEnv() *Policy {
	return &Policy{ProdHosts: splitList(os.Getenv("K6P_PROD_HOSTS"))}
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
	for _, pat := range p.ProdHosts {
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

// CheckTarget 检查一次 run 的目标地址是否允许施压。
//
// 规则：
//  1. 目标不在生产清单里 —— 放行。
//  2. 在生产清单里，但 spec.allowProdTest 为 false —— 拒绝。
//  3. 在生产清单里且已声明允许，但审批信息不全 —— 拒绝。
//  4. 其余放行。
func (p *Policy) CheckTarget(spec *model.Spec, ap *Approval) error {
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
	if ap == nil || strings.TrimSpace(ap.ApprovedBy) == "" || strings.TrimSpace(ap.Ticket) == "" {
		return fmt.Errorf("%w: %s；allowProdTest 已开启，但缺少 approvedBy 与 ticket", ErrProdNotAllowed, host)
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
