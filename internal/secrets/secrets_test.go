package secrets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arayte-xu/k6p/pkg/model"
)

func TestEnvName(t *testing.T) {
	cases := map[string]string{
		"shop-hmac":      "K6P_SECRET_SHOP_HMAC",
		"shop.hmac-prod": "K6P_SECRET_SHOP_HMAC_PROD",
		"v2/key":         "K6P_SECRET_V2_KEY",
	}
	for in, want := range cases {
		if got := EnvName(in); got != want {
			t.Errorf("EnvName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveFromPrefixedEnv(t *testing.T) {
	t.Setenv(EnvName("shop-hmac"), "s3cret")
	got, err := Resolve("shop-hmac")
	if err != nil || got != "s3cret" {
		t.Fatalf("Resolve = %q, %v", got, err)
	}
}

// env:NAME 形态用于接已有的注入链路，不该被 K6P_ 前缀规则改写。
func TestResolveExplicitEnv(t *testing.T) {
	t.Setenv("MY_SIGN_KEY", "abc")
	got, err := Resolve("env:MY_SIGN_KEY")
	if err != nil || got != "abc" {
		t.Fatalf("Resolve = %q, %v", got, err)
	}
	if _, err := Resolve("env:NOT_SET_ANYWHERE"); err == nil {
		t.Fatal("want error for a missing env var")
	}
}

func TestResolveFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secrets.json")
	if err := os.WriteFile(path, []byte(`{"api-key":"from-file"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(FileEnv, path)

	got, err := Resolve("api-key")
	if err != nil || got != "from-file" {
		t.Fatalf("Resolve = %q, %v", got, err)
	}
}

// 文件坏掉和「文件里没这个 key」是两种错：前者要说清是文件的问题，
// 否则运维会去环境变量里找半天。
func TestResolveBrokenFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secrets.json")
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(FileEnv, path)

	_, err := Resolve("api-key")
	if err == nil || !strings.Contains(err.Error(), "不是") {
		t.Fatalf("err = %v, want a parse complaint", err)
	}
}

// 找不到密钥时的提示必须给出两条具体的出路，并带上推导出来的环境变量名。
func TestResolveMissingMentionsBothSources(t *testing.T) {
	_, err := Resolve("missing-key")
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"K6P_SECRET_MISSING_KEY", FileEnv} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want it to mention %s", err, want)
		}
	}
}

func TestSignerEnv(t *testing.T) {
	if env, err := SignerEnv(&model.Spec{}); err != nil || env != nil {
		t.Fatalf("no signer: env=%v err=%v", env, err)
	}
	// md5-concat 不需要密钥，不该因为没配密钥就把一次压测拦住。
	md5 := &model.Spec{Signer: &model.Signer{Algo: "md5-concat", SecretRef: "x"}}
	if env, err := SignerEnv(md5); err != nil || env != nil {
		t.Fatalf("md5: env=%v err=%v", env, err)
	}

	t.Setenv(EnvName("k1"), "v1")
	hmac := &model.Spec{Signer: &model.Signer{Algo: "hmac-sha256", SecretRef: "k1"}}
	env, err := SignerEnv(hmac)
	if err != nil {
		t.Fatalf("hmac: %v", err)
	}
	if env["SIGN_SECRET"] != "v1" {
		t.Fatalf("env = %v, want SIGN_SECRET=v1", env)
	}

	// 没配密钥必须报错：空密钥跑出来的 HMAC 会被服务端全判 401。
	missing := &model.Spec{Signer: &model.Signer{Algo: "hmac-sha256", SecretRef: "nope"}}
	if _, err := SignerEnv(missing); err == nil {
		t.Fatal("want error when the secret is missing")
	}
}

func TestMerge(t *testing.T) {
	base := map[string]string{"K6_VUS": "10", "SIGN": "a"}
	got := Merge(base, map[string]string{"SIGN": "b"})
	if got["K6_VUS"] != "10" || got["SIGN"] != "b" {
		t.Fatalf("merged = %v", got)
	}
	if base["SIGN"] != "a" {
		t.Error("Merge must not mutate the base map")
	}
	if Merge(base, nil)["SIGN"] != "a" {
		t.Error("Merge with nil extra should return base as-is")
	}
}
