package policy

import (
	"strings"
	"testing"

	"github.com/arayte-xu/k6p/pkg/model"
)

func specFor(base string, allow bool) *model.Spec {
	return &model.Spec{Target: model.Target{BaseURL: base}, AllowProdTest: allow}
}

func TestIsProdHost(t *testing.T) {
	p := &Policy{ProdHosts: []string{"api.prod.example.com", "*.corp.example.com"}}
	cases := map[string]bool{
		"api.prod.example.com":     true,
		"api.prod.example.com:443": true,
		"API.PROD.EXAMPLE.COM.":    true,
		"api.staging.example.com":  false,
		"corp.example.com":         true,
		"a.b.corp.example.com":     true,
		"example.com":              false,
		"xcorp.example.com":        false,
	}
	for host, want := range cases {
		if got := p.IsProdHost(host); got != want {
			t.Errorf("IsProdHost(%q) = %v, want %v", host, got, want)
		}
	}
}

// TestProdListWithPort 清单里照抄 baseUrl 带上端口时也要命中：
// 门禁是「这台机器能不能压」，换个端口不该漏过去。
func TestProdListWithPort(t *testing.T) {
	p := &Policy{ProdHosts: []string{"127.0.0.1:18080", "api.prod.example.com:8443"}}
	for _, host := range []string{"127.0.0.1", "127.0.0.1:9000", "api.prod.example.com"} {
		if !p.IsProdHost(host) {
			t.Errorf("IsProdHost(%q) 应为 true", host)
		}
	}
	if p.IsProdHost("127.0.0.2") {
		t.Error("清单外的 host 不该命中")
	}
}

func TestCheckTargetNonProd(t *testing.T) {
	p := &Policy{ProdHosts: []string{"api.prod.example.com"}}
	if err := p.CheckTarget(specFor("http://127.0.0.1:8080", false), nil, ""); err != nil {
		t.Fatalf("local target should pass: %v", err)
	}
	if err := p.CheckTarget(specFor("", false), nil, ""); err != nil {
		t.Fatalf("empty target should pass: %v", err)
	}
}

func TestCheckTargetProdRequiresFlag(t *testing.T) {
	p := &Policy{ProdHosts: []string{"api.prod.example.com"}}
	err := p.CheckTarget(specFor("https://api.prod.example.com", false), nil, "")
	if err == nil || !strings.Contains(err.Error(), "allowProdTest") {
		t.Fatalf("want allowProdTest error, got %v", err)
	}
}

func TestCheckTargetProdRequiresApproval(t *testing.T) {
	p := &Policy{ProdHosts: []string{"api.prod.example.com"}}
	sp := specFor("https://api.prod.example.com", true)
	if err := p.CheckTarget(sp, nil, ""); err == nil {
		t.Fatal("expected error without approval")
	}
	if err := p.CheckTarget(sp, &Approval{ApprovedBy: "alice", Ticket: "OPS-1"}, ""); err == nil {
		t.Fatal("单人审批应该被拦下（默认双人复核）")
	}
	if err := p.CheckTarget(sp, &Approval{Approvers: []string{"alice", "bob"}, Ticket: "OPS-1"}, ""); err != nil {
		t.Fatalf("双人 + 工单应放行: %v", err)
	}
}

func TestCheckTargetUsesOverride(t *testing.T) {
	p := &Policy{ProdHosts: []string{"prod.example.com"}}
	sp := specFor("http://127.0.0.1", false)
	sp.Target.Override = "https://prod.example.com"
	if err := p.CheckTarget(sp, nil, ""); err == nil {
		t.Fatal("override to prod must be caught")
	}
}

func TestHostOfURL(t *testing.T) {
	cases := map[string]string{
		"https://a.b.com:8443/x": "a.b.com",
		"a.b.com":                "a.b.com",
		"":                       "",
	}
	for in, want := range cases {
		if got := HostOfURL(in); got != want {
			t.Errorf("HostOfURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEnvNames(t *testing.T) {
	got := EnvNames("${env.BASE_URL}/api/${env.TENANT}")
	if len(got) != 2 || got[0] != "BASE_URL" || got[1] != "TENANT" {
		t.Fatalf("EnvNames = %v", got)
	}
}

func TestApprovalNamesDedupesAndMerges(t *testing.T) {
	ap := &Approval{Approvers: []string{"alice", "Alice", " bob "}, ApprovedBy: "alice"}
	got := ap.Names()
	if len(got) != 2 || got[0] != "alice" || got[1] != "bob" {
		t.Fatalf("Names() = %v", got)
	}
	if n := (&Approval{}).Names(); len(n) != 0 {
		t.Fatalf("空审批人应返回空列表，得到 %v", n)
	}
	var nilAp *Approval
	if n := nilAp.Names(); n != nil {
		t.Fatalf("nil 审批应返回 nil，得到 %v", n)
	}
}

func TestProdRequiresTwoDistinctApprovers(t *testing.T) {
	p := &Policy{ProdHosts: []string{"api.prod.example.com"}}
	sp := specFor("https://api.prod.example.com", true)

	// 同一个人重复写两遍不算两个人。
	err := p.CheckTarget(sp, &Approval{Approvers: []string{"alice", "alice"}, Ticket: "OPS-1"}, "")
	if err == nil || !strings.Contains(err.Error(), "2 位不同的审批人") {
		t.Fatalf("重复审批人应被拦下，得到 %v", err)
	}
	// 两个人才行。
	if err := p.CheckTarget(sp, &Approval{Approvers: []string{"alice", "bob"}, Ticket: "OPS-1"}, ""); err != nil {
		t.Fatalf("双人应放行: %v", err)
	}
}

func TestProdRequesterCannotSelfApprove(t *testing.T) {
	p := &Policy{ProdHosts: []string{"api.prod.example.com"}}
	sp := specFor("https://api.prod.example.com", true)

	err := p.CheckTarget(sp, &Approval{Approvers: []string{"alice", "Alice"}, Ticket: "OPS-1"}, "alice")
	if err == nil || !strings.Contains(err.Error(), "不能给自己审批") {
		t.Fatalf("自审应被拦下，得到 %v", err)
	}
	// 发起人不在审批人里就没事。
	if err := p.CheckTarget(sp, &Approval{Approvers: []string{"alice", "bob"}, Ticket: "OPS-1"}, "carol"); err != nil {
		t.Fatalf("发起人不在名单里应放行: %v", err)
	}
}

func TestProdApprovalsFollowEnv(t *testing.T) {
	t.Setenv("K6P_PROD_HOSTS", "api.prod.example.com")
	t.Setenv("K6P_PROD_APPROVALS", "1")
	p := FromEnv()
	sp := specFor("https://api.prod.example.com", true)
	if err := p.CheckTarget(sp, &Approval{ApprovedBy: "alice", Ticket: "OPS-1"}, ""); err != nil {
		t.Fatalf("K6P_PROD_APPROVALS=1 时单人应放行: %v", err)
	}
	// 非法值退回默认 2。
	t.Setenv("K6P_PROD_APPROVALS", "abc")
	if n := FromEnv().requiredApprovals(); n != 2 {
		t.Fatalf("非法配置应退回 2，得到 %d", n)
	}
}

func TestMissingTicketStillBlocks(t *testing.T) {
	p := &Policy{ProdHosts: []string{"api.prod.example.com"}}
	sp := specFor("https://api.prod.example.com", true)
	err := p.CheckTarget(sp, &Approval{Approvers: []string{"alice", "bob"}}, "")
	if err == nil || !strings.Contains(err.Error(), "ticket") {
		t.Fatalf("缺工单应被拦下，得到 %v", err)
	}
}
