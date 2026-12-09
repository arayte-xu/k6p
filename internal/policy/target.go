package policy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/arayte-xu/k6p/pkg/model"
)

// ErrTargetForbidden 表示目标地址属于禁止施压的地址段。
//
// 这一层挡的是「手滑」和「照着教程抄了云元数据地址」，不是恶意脚本——
// 脚本是任意代码，真正的硬边界在压测机的出站规则（文档 §7）。
var ErrTargetForbidden = errors.New("target address is forbidden")

// metadataHosts 是云厂商元数据服务的固定入口，逐条列出来比只判网段更容易看懂。
var metadataHosts = map[string]string{
	"169.254.169.254":          "云元数据服务（AWS / GCP / Azure / 腾讯云）",
	"fd00:ec2::254":            "云元数据服务（IPv6）",
	"100.100.100.200":          "阿里云元数据服务",
	"169.254.170.2":            "ECS 任务元数据",
	"metadata":                 "Kubernetes 元数据别名",
	"metadata.google.internal": "GCP 元数据别名",
}

// forbiddenNets 是整段禁止的网段：链路本地（元数据都在这段里）。
var forbiddenNets = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{"169.254.0.0/16", "fe80::/10"} {
		_, n, err := net.ParseCIDR(c)
		if err == nil {
			out = append(out, n)
		}
	}
	return out
}()

// GuardTarget 检查 spec 的施压目标是否属于禁止地址。
//
// 返回 nil 表示放行。解析失败不阻断：离线环境不该因为 DNS 不通就建不了场景，
// 真正的解析锁定在 Agent 侧做。
func GuardTarget(spec *model.Spec) error {
	if spec == nil {
		return nil
	}
	base := spec.Target.Override
	if base == "" {
		base = spec.Target.BaseURL
	}
	return GuardURL(base, string(spec.Target.Env))
}

// GuardURL 检查一个目标 URL 是否允许施压。
//
// env 为 local 时放行回环地址（本机联调压自己的服务是正常用法），
// 其它环境打回环直接拒绝，避免把控制面或 Agent 自己压死。
func GuardURL(raw, env string) error {
	host := HostOfURL(hostFromTemplate(raw))
	if host == "" {
		return nil
	}
	if why, ok := metadataHosts[host]; ok {
		return fmt.Errorf("%w: %s 是%s，任何情况下都不允许施压", ErrTargetForbidden, host, why)
	}

	ips := resolveHost(host)
	if len(ips) == 0 {
		if ip := net.ParseIP(host); ip != nil {
			ips = []net.IP{ip}
		}
	}
	for _, ip := range ips {
		if why := classify(ip, env); why != "" {
			return fmt.Errorf("%w: %s 解析到 %s，%s", ErrTargetForbidden, host, ip, why)
		}
	}
	return nil
}

// classify 判断一个 IP 是否必须拒绝，返回原因（空串表示放行）。
func classify(ip net.IP, env string) string {
	for _, n := range forbiddenNets {
		if n.Contains(ip) {
			return "属于链路本地网段（云元数据在这里）"
		}
	}
	if ip.IsUnspecified() {
		return "是未指定地址"
	}
	if ip.IsLoopback() {
		if strings.EqualFold(strings.TrimSpace(env), "local") {
			return ""
		}
		return "是回环地址，会把控制面或压测机自己压垮；本机联调请把 target.env 设为 local"
	}
	return ""
}

// resolveHost 解析域名，最多等 1.5 秒。字面 IP 直接返回，不发 DNS。
func resolveHost(host string) []net.IP {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	var resolver net.Resolver
	addrs, err := resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil
	}
	out := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, a.IP)
	}
	return out
}

// TargetHost 是给审计与日志用的 host 提取（含 override 与模板还原）。
func TargetHost(spec *model.Spec) string {
	if spec == nil {
		return ""
	}
	base := spec.Target.Override
	if base == "" {
		base = spec.Target.BaseURL
	}
	if u, err := url.Parse(base); err == nil && u.Host != "" {
		return normalizeHost(u.Host)
	}
	return HostOfURL(base)
}
