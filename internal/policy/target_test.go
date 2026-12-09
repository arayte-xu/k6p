package policy

import (
	"errors"
	"strings"
	"testing"

	"github.com/arayte-xu/k6p/pkg/model"
)

func specWith(baseURL, override, env string) *model.Spec {
	s := &model.Spec{}
	s.Target.BaseURL = baseURL
	s.Target.Override = override
	s.Target.Env = env
	return s
}

func TestGuardBlocksMetadata(t *testing.T) {
	cases := []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"http://[fd00:ec2::254]/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://169.254.170.2/v2/credentials",
	}
	for _, u := range cases {
		err := GuardURL(u, "staging")
		if !errors.Is(err, ErrTargetForbidden) {
			t.Errorf("%s should be forbidden, got %v", u, err)
		}
	}
}

func TestGuardBlocksLinkLocalRange(t *testing.T) {
	// 169.254 整段都拒绝，不只是 .169.254。
	if err := GuardURL("http://169.254.7.7:8080/", "staging"); !errors.Is(err, ErrTargetForbidden) {
		t.Fatalf("link-local should be forbidden, got %v", err)
	}
}

func TestGuardLoopbackDependsOnEnv(t *testing.T) {
	if err := GuardURL("http://127.0.0.1:18080/", "local"); err != nil {
		t.Fatalf("local env should allow loopback: %v", err)
	}
	err := GuardURL("http://127.0.0.1:8080/", "staging")
	if !errors.Is(err, ErrTargetForbidden) {
		t.Fatalf("staging should reject loopback, got %v", err)
	}
	if err != nil && !strings.Contains(err.Error(), "target.env") {
		t.Errorf("error should tell how to fix: %v", err)
	}
	if err := GuardURL("http://[::1]:8080/", "prod"); !errors.Is(err, ErrTargetForbidden) {
		t.Fatalf("ipv6 loopback should be rejected outside local, got %v", err)
	}
}

func TestGuardAllowsNormalHost(t *testing.T) {
	if err := GuardURL("https://staging.example.com/api", "staging"); err != nil {
		t.Fatalf("public host should pass: %v", err)
	}
	// 模板变量还原不了时不能误杀，交给运行时。
	if err := GuardURL("https://${env.TARGET_HOST}/api", "staging"); err != nil {
		t.Fatalf("unresolved template should pass: %v", err)
	}
}

func TestGuardTargetUsesOverride(t *testing.T) {
	s := specWith("http://staging.example.com", "http://169.254.169.254/", "staging")
	if err := GuardTarget(s); !errors.Is(err, ErrTargetForbidden) {
		t.Fatalf("override should be guarded, got %v", err)
	}
	if h := TargetHost(s); h != "169.254.169.254" {
		t.Errorf("TargetHost = %q", h)
	}
}

func TestGuardTargetNil(t *testing.T) {
	if err := GuardTarget(nil); err != nil {
		t.Fatalf("nil spec: %v", err)
	}
}
