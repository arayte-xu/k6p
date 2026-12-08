package compiler

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/arayte-xu/k6p/pkg/model"
)

// TestGeneratedScriptParses 用 node --check 做一次真实语法校验。
// 机器上没有 node 时跳过，不影响 CI 之外的本地开发。
func TestGeneratedScriptParses(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found, skip syntax check")
	}

	specs := []*model.Spec{baseSpec(), signedSpec(), csvSpec()}
	for i, s := range specs {
		out, err := Compile(s)
		if err != nil {
			t.Fatalf("spec %d: compile: %v", i, err)
		}
		f := filepath.Join(t.TempDir(), "script.mjs")
		if err := os.WriteFile(f, []byte(out), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(node, "--check", f)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("spec %d: node --check failed: %v\n%s\n--- script ---\n%s", i, err, b, out)
		}
	}
}

func signedSpec() *model.Spec {
	s := baseSpec()
	s.Signer = &model.Signer{
		Algo:      "hmac-sha256",
		SecretRef: "secret.order",
		Template:  "appId=${appId}&ts=${ts}&nonce=${nonce}&body=${rawBody}",
		Headers:   map[string]string{"X-Sign": "${sign}"},
	}
	return s
}

func csvSpec() *model.Spec {
	s := baseSpec()
	s.Data = &model.DataSet{Source: "csv", File: "users.csv", Strategy: "random"}
	return s
}
