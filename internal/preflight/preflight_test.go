package preflight

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/arayte-xu/k6p/internal/engine"
	"github.com/arayte-xu/k6p/pkg/model"
)

func specFor(base string, path string) *model.Spec {
	return &model.Spec{
		Version: 1,
		Name:    "预检用例",
		Target:  model.Target{BaseURL: base, Env: "local"},
		Load:    model.Load{Model: "constant-vus", VUs: 2, Duration: "5s"},
		Flow: []model.Step{{
			ID: "root", Method: "GET", Path: path,
			Checks: []model.Check{{Name: "200", Expr: "r.status === 200"}},
		}},
	}
}

func levelOf(r Result, name string) string {
	if c := checkNamed(r, name); c != nil {
		return c.Level
	}
	return ""
}

func checkNamed(r Result, name string) *Check {
	for i := range r.Checks {
		if strings.HasPrefix(r.Checks[i].Name, name) {
			return &r.Checks[i]
		}
	}
	return nil
}

func TestRunPassesOnReachableTarget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	res := Run(context.Background(), specFor(srv.URL, "/"), Options{
		Agents: []engine.AgentProfile{{ID: "a1", CPUCores: 16, NetMbps: 1000}},
	})
	if res.Verdict != LevelPass {
		t.Fatalf("verdict = %s, checks = %+v", res.Verdict, res.Checks)
	}
	if levelOf(res, "probe GET /") != LevelPass {
		t.Fatalf("probe check missing or not pass: %+v", res.Checks)
	}
	if res.BaseURL == "" {
		t.Error("baseUrl should be reported")
	}
}

// 目标连不上是最常见的失败，必须直接判 fail，而不是让人发起后等半天。
func TestRunFailsWhenTargetRefuses(t *testing.T) {
	// 先占一个端口再放掉，保证这个端口确实没人监听。
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	res := Run(context.Background(), specFor("http://"+addr, "/"), Options{Timeout: time.Second})
	if res.Verdict != LevelFail {
		t.Fatalf("verdict = %s, want fail; checks = %+v", res.Verdict, res.Checks)
	}
	c := checkNamed(res, "probe GET /")
	if c == nil || !strings.Contains(c.Detail, "连不上") {
		t.Errorf("probe check = %+v, want 连不上", c)
	}
}

// baseUrl 写成运行时变量时没有可探测的地址：这不是错误，但要明确说「这一项没查」。
func TestRunWarnsOnTemplatedBaseWithoutOverride(t *testing.T) {
	spec := specFor("${env.K6P_PREFLIGHT_TEST_UNSET}", "/")
	res := Run(context.Background(), spec, Options{})
	if res.Verdict != LevelWarn {
		t.Fatalf("verdict = %s, want warn", res.Verdict)
	}
	if levelOf(res, "target.reachable") != LevelWarn {
		t.Fatalf("checks = %+v", res.Checks)
	}

	// 给了覆盖地址就应该真的去探。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	res = Run(context.Background(), spec, Options{BaseURL: srv.URL,
		Agents: []engine.AgentProfile{{ID: "a1", CPUCores: 16}}})
	if levelOf(res, "probe GET /") != LevelPass {
		t.Fatalf("override baseUrl should be probed: %+v", res.Checks)
	}
}

// 服务端 500 不该拦下执行（可能是被测系统本来就在故障中，压测正是要看这个），
// 但必须让人先知道。
func TestRunWarnsOnServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	res := Run(context.Background(), specFor(srv.URL, "/api/orders"), Options{
		Agents: []engine.AgentProfile{{ID: "a1", CPUCores: 16}},
	})
	if res.Verdict != LevelWarn {
		t.Fatalf("verdict = %s, want warn; checks = %+v", res.Verdict, res.Checks)
	}
	if c := res.Checks[len(res.Checks)-2]; c.Level != LevelWarn || !strings.Contains(c.Detail, "500") {
		t.Errorf("probe check = %+v, want warn with 500", c)
	}
}

// 元数据地址这类目标在守卫处就该被拦死，连探测都不需要。
func TestRunFailsOnBlockedTarget(t *testing.T) {
	res := Run(context.Background(), specFor("http://169.254.169.254", "/latest/meta-data/"), Options{})
	if res.Verdict != LevelFail {
		t.Fatalf("verdict = %s, want fail", res.Verdict)
	}
	if levelOf(res, "target.guard") != LevelFail {
		t.Fatalf("checks = %+v", res.Checks)
	}
	for _, c := range res.Checks {
		if strings.HasPrefix(c.Name, "probe ") {
			t.Fatalf("must not probe a blocked target: %+v", c)
		}
	}
}

// 同一个接口在 flow 里出现两次（比如登录后的两个分支）只探一次。
func TestDuplicateStepsProbedOnce(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
	}))
	defer srv.Close()

	spec := specFor(srv.URL, "/")
	spec.Flow = append(spec.Flow, model.Step{ID: "again", Method: "GET", Path: "/"})
	Run(context.Background(), spec, Options{Agents: []engine.AgentProfile{{ID: "a1", CPUCores: 16}}})
	if hits != 1 {
		t.Fatalf("hits = %d, want 1", hits)
	}
}

// 密钥没配时预检必须提前拦住：发起之后每个请求都带错签名，报告会像「系统不稳」。
func TestPreflightSignerSecret(t *testing.T) {
	spec := specFor("http://127.0.0.1:9", "/pay")
	spec.Signer = &model.Signer{
		Algo:      "hmac-sha256",
		SecretRef: "shop-hmac",
		Template:  "ts=${ts}&nonce=${nonce}",
	}

	res := Run(context.Background(), spec, Options{SkipCapacity: true, Timeout: time.Second})
	if res.Verdict != LevelFail {
		t.Fatalf("verdict = %s, want fail", res.Verdict)
	}
	if got := levelOf(res, "signer.secret"); got != LevelFail {
		t.Fatalf("signer.secret = %q, want fail (checks=%+v)", got, res.Checks)
	}
	// 密钥缺失时不该再去探测目标：先修密钥，探测没有意义。
	if c := checkNamed(res, "probe"); c != nil {
		t.Errorf("密钥缺失时不该继续探测：%+v", *c)
	}

	t.Setenv("K6P_SECRET_SHOP_HMAC", "s3cret")
	res = Run(context.Background(), spec, Options{SkipCapacity: true, Timeout: time.Second})
	if got := levelOf(res, "signer.secret"); got != LevelPass {
		t.Fatalf("signer.secret = %q, want pass (checks=%+v)", got, res.Checks)
	}
}
