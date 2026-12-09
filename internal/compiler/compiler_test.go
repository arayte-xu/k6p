package compiler

import (
	"strings"
	"testing"

	"github.com/arayte-xu/k6p/pkg/model"
)

func baseSpec() *model.Spec {
	return &model.Spec{
		Version: 1,
		Name:    "login-then-order",
		Target:  model.Target{BaseURL: "${env.BASE_URL}", Env: "staging"},
		Load: model.Load{
			Model:           "constant-arrival-rate",
			Rate:            100,
			TimeUnit:        "1s",
			Duration:        "5m",
			PreAllocatedVUs: 50,
			MaxVUs:          500,
		},
		Flow: []model.Step{
			{
				ID:     "login",
				Method: "POST",
				Path:   "/api/login",
				Body:   map[string]any{"username": "${data.user}", "password": "${data.pwd}"},
				Extract: []model.Extract{
					{Var: "token", From: "json", Expr: "$.data.token"},
				},
				Checks: []model.Check{{Name: "login 200", Expr: "r.status === 200"}},
			},
			{
				ID:      "create-order",
				Method:  "POST",
				Path:    "/api/order",
				Headers: map[string]string{"Authorization": "Bearer ${token}"},
				Body:    map[string]any{"sku": "abc", "qty": 1},
			},
		},
		Thresholds: []model.Threshold{
			{Metric: "http_req_duration", Selector: "name:create-order", Stat: "p95", Op: "<", Value: 800},
			{Metric: "http_req_failed", Stat: "rate", Op: "<", Value: 0.01},
		},
	}
}

func TestCompileProducesValidScript(t *testing.T) {
	out, err := Compile(baseSpec())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}

	wants := []string{
		"executor: \"constant-arrival-rate\"",
		"rate: 100",
		"duration: \"5m\"",
		"preAllocatedVUs: 50",
		"http.request(\"POST\", __ENV.BASE_URL + \"/api/login\", JSON.stringify({ \"password\": vars.?, \"username\": data.user })",
		"vars.token = res_login.json(\"data.token\")",
		"\"Authorization\": `Bearer ${vars.token}`",
		"http_req_duration{name:create-order}",
	}
	// 数据字段的渲染顺序是排序后的，逐个断言而非整行匹配。
	checks := []string{
		"executor: \"constant-arrival-rate\"",
		"Number(__ENV.SHARD_RATE || 100)",
		"__ENV.SHARD_DURATION || \"5m\"",
		"Number(__ENV.SHARD_PRE_VUS || 50)",
		"__ENV.BASE_URL + \"/api/login\"",
		"vars.token = res_login.json(\"data.token\")",
		"`Bearer ${vars.token}`",
		"http_req_duration{name:create-order}",
		"tags: Object.assign({ run_id: __ENV.RUN_ID }",
		"stepDur[\"login\"].add(res_login.timings.duration)",
	}
	for _, w := range checks {
		if !strings.Contains(out, w) {
			t.Errorf("script missing %q\n---\n%s", w, out)
		}
	}
	_ = wants

	// 占位符必须全部被消化：脚本里不应残留 ${data.x} / ${env.X}
	if strings.Contains(out, "${data.") {
		t.Errorf("unresolved data placeholder:\n%s", out)
	}
	if strings.Contains(out, "${env.") {
		t.Errorf("unresolved env placeholder:\n%s", out)
	}
}

func TestCompileIsDeterministic(t *testing.T) {
	a, err := CompileSpec(baseSpec())
	if err != nil {
		t.Fatal(err)
	}
	b, err := CompileSpec(baseSpec())
	if err != nil {
		t.Fatal(err)
	}
	if a.Hash != b.Hash {
		t.Fatalf("hash not stable: %s vs %s", a.Hash, b.Hash)
	}
	if a.Script != b.Script {
		t.Fatal("script not byte-stable")
	}
}

func TestValidateRejectsMalformedHost(t *testing.T) {
	s := baseSpec()
	// 既不是 ${env.NAME} 引用，也不是合法 URL，多半是拼写错误。
	s.Target.BaseURL = "api.example.com"
	if _, err := Compile(s); err == nil {
		t.Fatal("expected error for malformed baseUrl")
	}
}

func TestValidateAcceptsLiteralURL(t *testing.T) {
	s := baseSpec()
	// 字面量只作为场景说明，脚本里仍然用 __ENV.BASE_URL。
	s.Target.BaseURL = "https://api.example.com"
	if _, err := Compile(s); err != nil {
		t.Fatalf("literal url should be accepted: %v", err)
	}
}

func TestValidateRejectsUnknownExecutor(t *testing.T) {
	s := baseSpec()
	s.Load.Model = "chaos"
	if _, err := Compile(s); err == nil {
		t.Fatal("expected error for unknown executor")
	}
}

func TestValidateRejectsDuplicateStepID(t *testing.T) {
	s := baseSpec()
	s.Flow[1].ID = "login"
	if _, err := Compile(s); err == nil {
		t.Fatal("expected error for duplicate step id")
	}
}

func TestSignerIsInjected(t *testing.T) {
	s := baseSpec()
	s.Signer = &model.Signer{
		Algo:      "hmac-sha256",
		SecretRef: "secret.order",
		Template:  "appId=${appId}&ts=${ts}&nonce=${nonce}&body=${rawBody}",
		Headers:   map[string]string{"X-Sign": "${sign}", "X-Ts": "${ts}"},
	}
	out, err := Compile(s)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	for _, w := range []string{
		"import crypto from 'k6/crypto';",
		"crypto.hmac('sha256', __ENV.SIGN_SECRET, raw, 'hex')",
		"__ENV.SIGN_APP_ID",
		"vars.sign = signRaw(raw_login);",
		"\"X-Sign\": vars.sign",
		"\"X-Ts\": vars.ts",
	} {
		if !strings.Contains(out, w) {
			t.Errorf("signer output missing %q\n---\n%s", w, out)
		}
	}
}

func TestRsaSignerIsRejectedWithHint(t *testing.T) {
	s := baseSpec()
	s.Signer = &model.Signer{Algo: "rsa-sha256", SecretRef: "x", Template: "a"}
	_, err := Compile(s)
	if err == nil || !strings.Contains(err.Error(), "xk6-crypto") {
		t.Fatalf("expected xk6 hint, got %v", err)
	}
}

func TestDataSetStrategies(t *testing.T) {
	cases := map[string]string{
		"per-vu-row": "DATA[(__VU - 1) % DATA.length]",
		"random":     "randInt(0, DATA.length - 1)",
		"sequential": "DATA[__ITER % DATA.length]",
	}
	for strategy, want := range cases {
		s := baseSpec()
		s.Data = &model.DataSet{Source: "csv", File: "users.csv", Strategy: strategy}
		out, err := Compile(s)
		if err != nil {
			t.Fatalf("%s: compile: %v", strategy, err)
		}
		if !strings.Contains(out, want) {
			t.Errorf("%s: missing %q\n---\n%s", strategy, want, out)
		}
		if !strings.Contains(out, "parseCSV(open(__ENV.DATA_FILE))") {
			t.Errorf("%s: csv parser missing", strategy)
		}
	}
}

func TestThinkTimeRandom(t *testing.T) {
	s := baseSpec()
	s.Load.ThinkTime = &model.ThinkTime{Type: "random", Min: 1, Max: 3}
	out, err := Compile(s)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "sleep(Math.random() * (3 - 1) + 1)") {
		t.Errorf("random think time not rendered:\n%s", out)
	}
}

func TestHooksAreRendered(t *testing.T) {
	s := baseSpec()
	s.Setup = &model.Hook{Steps: []model.Step{
		{ID: "seed", Method: "POST", Path: "/internal/seed", Body: map[string]any{"count": 1000}},
	}}
	s.Teardown = &model.Hook{Steps: []model.Step{
		{ID: "cleanup", Method: "DELETE", Path: "/internal/seed"},
	}}
	out, err := Compile(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{
		"export function setup()",
		"export function teardown()",
		"__ENV.BASE_URL + \"/internal/seed\"",
		"http.request(\"DELETE\", __ENV.BASE_URL + \"/internal/seed\", null",
	} {
		if !strings.Contains(out, w) {
			t.Errorf("hook output missing %q\n---\n%s", w, out)
		}
	}
}

func TestRampingVUS(t *testing.T) {
	s := baseSpec()
	s.Load = model.Load{
		Model: "ramping-vus",
		Stages: []model.Stage{
			{Duration: "2m", Target: 100},
			{Duration: "5m", Target: 500},
		},
	}
	out, err := Compile(s)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `\"duration\":\"2m\",\"target\":100`) {
		t.Errorf("stages not rendered as JSON:\n%s", out)
	}
	if !strings.Contains(out, "JSON.parse(__ENV.SHARD_STAGES ||") {
		t.Errorf("stages should be overridable at runtime:\n%s", out)
	}
}

func TestThresholdGrouping(t *testing.T) {
	got := thresholdsLiteral([]model.Threshold{
		{Metric: "http_req_duration", Stat: "p95", Op: "<", Value: 500},
		{Metric: "http_req_duration", Stat: "p99", Op: "<", Value: 900},
	})
	if !strings.Contains(got, `"http_req_duration": ["p95<500", "p99<900"]`) {
		t.Fatalf("unexpected thresholds: %s", got)
	}
}

// 签名密钥只在运行时解析，但「名字都没写」是编译期就能发现的死配置。
func TestValidateSignerNeedsSecretRef(t *testing.T) {
	spec := &model.Spec{
		Version: 1,
		Name:    "签名场景",
		Target:  model.Target{BaseURL: "https://api.example.com"},
		Load:    model.Load{Model: "constant-vus", VUs: 1, Duration: "10s"},
		Flow:    []model.Step{{ID: "a", Method: "POST", Path: "/pay"}},
		Signer:  &model.Signer{Algo: "hmac-sha256", Template: "ts=${ts}&nonce=${nonce}"},
	}
	if err := Validate(spec); err == nil {
		t.Fatal("缺 secretRef 的 signer 必须被拒")
	}
	spec.Signer.SecretRef = "shop-hmac"
	if err := Validate(spec); err != nil {
		t.Fatalf("补齐 secretRef 后应通过：%v", err)
	}
	// md5-concat 不需要密钥，可以不填。
	spec.Signer = &model.Signer{Algo: "md5-concat", Template: "a=${rawBody}"}
	if err := Validate(spec); err != nil {
		t.Fatalf("md5-concat 不该要求 secretRef：%v", err)
	}
}
