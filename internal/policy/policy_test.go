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

func TestCheckTargetNonProd(t *testing.T) {
	p := &Policy{ProdHosts: []string{"api.prod.example.com"}}
	if err := p.CheckTarget(specFor("http://127.0.0.1:8080", false), nil); err != nil {
		t.Fatalf("local target should pass: %v", err)
	}
	if err := p.CheckTarget(specFor("", false), nil); err != nil {
		t.Fatalf("empty target should pass: %v", err)
	}
}

func TestCheckTargetProdRequiresFlag(t *testing.T) {
	p := &Policy{ProdHosts: []string{"api.prod.example.com"}}
	err := p.CheckTarget(specFor("https://api.prod.example.com", false), nil)
	if err == nil || !strings.Contains(err.Error(), "allowProdTest") {
		t.Fatalf("want allowProdTest error, got %v", err)
	}
}

func TestCheckTargetProdRequiresApproval(t *testing.T) {
	p := &Policy{ProdHosts: []string{"api.prod.example.com"}}
	sp := specFor("https://api.prod.example.com", true)
	if err := p.CheckTarget(sp, nil); err == nil {
		t.Fatal("expected error without approval")
	}
	if err := p.CheckTarget(sp, &Approval{ApprovedBy: "alice"}); err == nil {
		t.Fatal("expected error without ticket")
	}
	if err := p.CheckTarget(sp, &Approval{ApprovedBy: "alice", Ticket: "OPS-1"}); err != nil {
		t.Fatalf("want pass: %v", err)
	}
}

func TestCheckTargetUsesOverride(t *testing.T) {
	p := &Policy{ProdHosts: []string{"prod.example.com"}}
	sp := specFor("http://127.0.0.1", false)
	sp.Target.Override = "https://prod.example.com"
	if err := p.CheckTarget(sp, nil); err == nil {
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
