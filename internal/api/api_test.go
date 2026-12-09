package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arayte-xu/k6p/internal/engine"
	"github.com/arayte-xu/k6p/internal/store"
	"github.com/arayte-xu/k6p/pkg/model"
)

func newTestServer(t *testing.T) http.Handler {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	orch := engine.New(st, "", dir, 2)
	return New(st, orch, "test", "0.54.0", nil).Handler()
}

func do(t *testing.T, h http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if s, ok := body.(string); ok {
			buf.WriteString(s)
		} else if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

const sampleSpec = `{
  "version": 1,
  "name": "接口冒烟",
  "target": { "baseUrl": "http://127.0.0.1:9", "env": "local" },
  "load": { "model": "constant-vus", "vus": 1, "duration": "1s" },
  "flow": [{ "id": "ping", "method": "GET", "path": "/ping" }],
  "slo": { "p95": 500, "errorRate": 0.01 }
}`

func TestHealthz(t *testing.T) {
	h := newTestServer(t)
	rec := do(t, h, http.MethodGet, "/healthz", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["status"] != "ok" {
		t.Fatalf("unexpected body: %v", out)
	}
}

func TestCreateScenarioRejectsMetadataTarget(t *testing.T) {
	h := newTestServer(t)

	spec := `{
	  "version": 1, "name": "偷凭证",
	  "target": { "baseUrl": "http://169.254.169.254/latest/meta-data/", "env": "local" },
	  "load": { "model": "constant-vus", "vus": 1, "duration": "1s" },
	  "flow": [{ "id": "a", "method": "GET", "path": "/" }]
	}`
	rec := do(t, h, http.MethodPost, "/api/v1/scenarios", map[string]any{
		"name": "偷凭证",
		"spec": json.RawMessage(spec),
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "元数据") {
		t.Fatalf("error should mention metadata: %s", rec.Body.String())
	}
}

func TestRunRejectsMetadataOverride(t *testing.T) {
	h := newTestServer(t)

	rec := do(t, h, http.MethodPost, "/api/v1/scenarios", map[string]any{
		"name": "正常场景",
		"spec": json.RawMessage(sampleSpec),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d: %s", rec.Code, rec.Body.String())
	}
	var created store.Scenario
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// 场景本身合法，但发起时把 override 改成元数据地址。
	rec = do(t, h, http.MethodPost, "/api/v1/runs", map[string]any{
		"scenarioId": created.ID,
		"shards":     1,
		"baseUrl":    "http://169.254.169.254/",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403: %s", rec.Code, rec.Body.String())
	}
}

func TestScenarioLifecycle(t *testing.T) {
	h := newTestServer(t)

	// 创建
	rec := do(t, h, http.MethodPost, "/api/v1/scenarios", map[string]any{
		"name": "冒烟场景",
		"spec": json.RawMessage(sampleSpec),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d: %s", rec.Code, rec.Body.String())
	}
	var created store.Scenario
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.ID == "" {
		t.Fatal("created scenario has no id")
	}

	// 列表
	rec = do(t, h, http.MethodGet, "/api/v1/scenarios", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d", rec.Code)
	}
	var list []store.Scenario
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("list len = %d, want 1", len(list))
	}

	// 编译
	rec = do(t, h, http.MethodPost, "/api/v1/scenarios/"+created.ID+"/compile", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("compile status = %d: %s", rec.Code, rec.Body.String())
	}
	var compiled struct {
		Script string `json:"script"`
		Hash   string `json:"hash"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &compiled); err != nil {
		t.Fatalf("decode compile: %v", err)
	}
	if compiled.Script == "" || compiled.Hash == "" {
		t.Fatalf("empty compile result: %+v", compiled)
	}

	// 删除
	rec = do(t, h, http.MethodDelete, "/api/v1/scenarios/"+created.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status = %d", rec.Code)
	}
}

func TestValidateSpec(t *testing.T) {
	h := newTestServer(t)

	rec := do(t, h, http.MethodPost, "/api/v1/validate", json.RawMessage(sampleSpec))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Valid bool   `json:"valid"`
		Error string `json:"error"`
		VUs   int    `json:"totalVus"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !out.Valid {
		t.Fatalf("spec should be valid: %s", out.Error)
	}
	if out.VUs != 1 {
		t.Fatalf("totalVus = %d, want 1", out.VUs)
	}
}

func TestValidateRejectsBadSpec(t *testing.T) {
	h := newTestServer(t)

	bad := `{"name":"","target":{"baseUrl":"x"},"load":{"model":"constant-vus","vus":1,"duration":"1s"},"flow":[{"id":"a","method":"GET","path":"/a"}]}`
	rec := do(t, h, http.MethodPost, "/api/v1/validate", json.RawMessage(bad))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var out struct {
		Valid bool   `json:"valid"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Valid {
		t.Fatal("spec without name should be rejected")
	}
	if out.Error == "" {
		t.Fatal("expected error message")
	}
}

func TestStartRunWithoutScenario(t *testing.T) {
	h := newTestServer(t)
	rec := do(t, h, http.MethodPost, "/api/v1/runs", map[string]any{"scenarioId": "missing"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", rec.Code, rec.Body.String())
	}
}

func TestEstimate(t *testing.T) {
	h := newTestServer(t)
	rec := do(t, h, http.MethodPost, "/api/v1/estimate", map[string]any{
		"spec":         json.RawMessage(sampleSpec),
		"avgRespBytes": 10240,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["requiredAgents"] == nil {
		t.Fatalf("missing requiredAgents: %v", out)
	}
}

// 预检接口对「还没保存的 spec」也要能用：编辑器里改到一半就想知道能不能跑。
func TestPreflightUnsavedSpec(t *testing.T) {
	h := newTestServer(t)
	rec := do(t, h, http.MethodPost, "/api/v1/preflight", map[string]any{
		"spec": json.RawMessage(sampleSpec),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Verdict string `json:"verdict"`
		Checks  []struct {
			Name  string `json:"name"`
			Level string `json:"level"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// sampleSpec 指向 127.0.0.1:9，必然连不上，结论必须是 fail 而不是「没事」。
	if out.Verdict != "fail" {
		t.Fatalf("verdict = %s, checks = %+v", out.Verdict, out.Checks)
	}
	found := false
	for _, c := range out.Checks {
		if c.Name == "probe GET /ping" && c.Level == "fail" {
			found = true
		}
	}
	if !found {
		t.Fatalf("probe check missing: %+v", out.Checks)
	}
}

// 试跑接口：对未保存的 spec 也要能用，且真的会起一次 k6（CI 环境有 k6）。
func TestDryRunUnsavedSpec(t *testing.T) {
	if _, err := engine.LocateK6(); err != nil {
		t.Skip("本机没有 k6")
	}
	h := newTestServer(t)
	rec := do(t, h, http.MethodPost, "/api/v1/dryrun", map[string]any{
		"spec":       json.RawMessage(sampleSpec),
		"iterations": 1,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK    bool `json:"ok"`
		Steps []struct {
			ID   string `json:"id"`
			Hits int64  `json:"hits"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// sampleSpec 指向不存在的目标，但试跑打的是内置假目标，所以这里必须能跑通：
	// 这正是「脚本对不对」和「目标通不通」分开验证的意义。
	if !out.OK {
		t.Fatalf("dry run failed: %s", rec.Body.String())
	}
	if len(out.Steps) != 1 || out.Steps[0].Hits == 0 {
		t.Fatalf("steps = %+v", out.Steps)
	}
}

// 模板接口是只读的：它不该依赖 store 里有没有数据，也不该 404 一个内置模板。
func TestTemplatesAPI(t *testing.T) {
	h := newTestServer(t)

	rec := do(t, h, http.MethodGet, "/api/v1/templates", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var list []struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Steps int    `json:"steps"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v (%s)", err, rec.Body.String())
	}
	if len(list) < 4 {
		t.Fatalf("got %d templates, want at least 4", len(list))
	}
	if list[0].Name == "" || list[0].Steps == 0 {
		t.Errorf("template summary is empty: %+v", list[0])
	}

	rec = do(t, h, http.MethodGet, "/api/v1/templates/"+list[0].ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get %s: code=%d body=%s", list[0].ID, rec.Code, rec.Body.String())
	}
	var one struct {
		ID   string     `json:"id"`
		Spec model.Spec `json:"spec"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &one); err != nil {
		t.Fatalf("decode one: %v", err)
	}
	if len(one.Spec.Flow) == 0 {
		t.Error("template spec 里没有 flow")
	}
	if one.Spec.Target.BaseURL == "" {
		t.Error("template spec 里没有 baseUrl")
	}

	if rec := do(t, h, http.MethodGet, "/api/v1/templates/no-such-template", nil); rec.Code != http.StatusNotFound {
		t.Errorf("unknown template: code=%d, want 404", rec.Code)
	}
}

func TestProdRunNeedsTwoDistinctApprovers(t *testing.T) {
	t.Setenv("K6P_PROD_HOSTS", "api.prod.example.com")
	h := newTestServer(t)

	// 场景允许压生产，但审批在发起时才检查。
	spec := strings.Replace(sampleSpec, `"baseUrl": "http://127.0.0.1:9"`,
		`"baseUrl": "https://api.prod.example.com"`, 1)
	spec = strings.Replace(spec, `"env": "local"`, `"env": "prod"`, 1)
	spec = strings.Replace(spec, "{", `{"allowProdTest": true,`, 1)
	if !strings.Contains(spec, "api.prod.example.com") || !strings.Contains(spec, `"env": "prod"`) {
		t.Fatalf("测试用的 spec 替换失败：%s", spec)
	}
	rec := do(t, h, http.MethodPost, "/api/v1/scenarios", map[string]any{
		"name": "生产场景",
		"spec": json.RawMessage(spec),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d: %s", rec.Code, rec.Body.String())
	}
	var created store.Scenario
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// 一位审批人：不够。
	rec = do(t, h, http.MethodPost, "/api/v1/runs", map[string]any{
		"scenarioId": created.ID,
		"shards":     1,
		"approvers":  []string{"alice"},
		"ticket":     "OPS-1",
	})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "2 位不同的审批人") {
		t.Fatalf("单人审批 status = %d body = %s", rec.Code, rec.Body.String())
	}

	// 两个人，但其中一个是发起人：自己批自己不算。
	rec = do(t, h, http.MethodPost, "/api/v1/runs", map[string]any{
		"scenarioId":  created.ID,
		"shards":      1,
		"triggeredBy": "alice",
		"approvers":   []string{"alice", "bob"},
		"ticket":      "OPS-1",
	})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "不能给自己审批") {
		t.Fatalf("自审 status = %d body = %s", rec.Code, rec.Body.String())
	}

	// 同一个人写两遍也不算两个人。
	rec = do(t, h, http.MethodPost, "/api/v1/runs", map[string]any{
		"scenarioId": created.ID,
		"shards":     1,
		"approvers":  []string{"alice", "ALICE"},
		"ticket":     "OPS-1",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("重复审批人 status = %d body = %s", rec.Code, rec.Body.String())
	}
}
func TestQuotaBlocksStart(t *testing.T) {
	t.Setenv("K6P_MAX_ACTIVE_RUNS", "1")
	t.Setenv("K6P_MAX_VUS_PER_RUN", "2")
	t.Setenv("K6P_MAX_DAILY_RUNS", "")

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "quota.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := New(st, engine.New(st, "", dir, 2), "test", "0.54.0", nil).Handler()

	// 单次 VU 超限：5 > 2，必须 429，而且不许在库里留下一条「失败的执行」。
	specBig := strings.Replace(sampleSpec, `"vus": 1`, `"vus": 5`, 1)
	rec := do(t, h, http.MethodPost, "/api/v1/scenarios", map[string]any{
		"name": "大压测", "spec": json.RawMessage(specBig),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create big scenario = %d: %s", rec.Code, rec.Body.String())
	}
	var big store.Scenario
	_ = json.Unmarshal(rec.Body.Bytes(), &big)

	rec = do(t, h, http.MethodPost, "/api/v1/runs", map[string]any{"scenarioId": big.ID, "shards": 1})
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "K6P_MAX_VUS_PER_RUN") {
		t.Fatalf("超 VU status = %d body = %s", rec.Code, rec.Body.String())
	}
	if n, _ := st.CountRunsSince(context.Background(), time.Now().Add(-time.Hour)); n != 0 {
		t.Fatalf("被配额挡下的请求不该落库，当前 %d 条", n)
	}

	// 同时在跑 1 个（上限 1），再发起必须被挡。
	rec = do(t, h, http.MethodPost, "/api/v1/scenarios", map[string]any{
		"name": "小压测", "spec": json.RawMessage(sampleSpec),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create small scenario = %d: %s", rec.Code, rec.Body.String())
	}
	var small store.Scenario
	_ = json.Unmarshal(rec.Body.Bytes(), &small)
	if err := st.CreateRun(context.Background(), &store.Run{ID: "run_quota_1", ScenarioID: small.ID, Status: "running"}); err != nil {
		t.Fatalf("seed active run: %v", err)
	}

	rec = do(t, h, http.MethodPost, "/api/v1/runs", map[string]any{"scenarioId": small.ID, "shards": 1})
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "K6P_MAX_ACTIVE_RUNS") {
		t.Fatalf("超并发 status = %d body = %s", rec.Code, rec.Body.String())
	}

	// /api/v1/policy 要把现状和上限都给出去，前端才能显示「进行中 1/1 · 今日 1/不限」。
	rec = do(t, h, http.MethodGet, "/api/v1/policy", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("policy status = %d", rec.Code)
	}
	var pol struct {
		Quota struct {
			Active    int `json:"active"`
			MaxActive int `json:"maxActive"`
			Today     int `json:"today"`
			MaxVUs    int `json:"maxVUs"`
		} `json:"quota"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pol); err != nil {
		t.Fatalf("decode policy: %v", err)
	}
	if pol.Quota.Active != 1 || pol.Quota.MaxActive != 1 || pol.Quota.Today != 1 || pol.Quota.MaxVUs != 2 {
		t.Fatalf("policy quota = %+v", pol.Quota)
	}
}
