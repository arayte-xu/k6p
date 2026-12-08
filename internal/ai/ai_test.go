package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func mockChat(t *testing.T, responses []string) *Client {
	t.Helper()
	var idx int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") == "" {
			t.Error("missing authorization header")
		}
		content := responses[idx]
		if idx < len(responses)-1 {
			idx++
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": content}},
			},
		})
	}))
	t.Cleanup(srv.Close)

	return &Client{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model", HTTP: srv.Client()}
}

const validSpecJSON = `{
  "version": 1,
  "name": "登录压测",
  "target": { "baseUrl": "http://127.0.0.1:9" },
  "load": { "model": "constant-vus", "vus": 2, "duration": "10s" },
  "flow": [{ "id": "login", "method": "POST", "path": "/login", "body": { "u": "a" } }],
  "slo": { "p95": 500, "errorRate": 0.01 }
}`

func TestGenerateSpecParsesCodeFence(t *testing.T) {
	c := mockChat(t, []string{"```json\n" + validSpecJSON + "\n```"})

	spec, _, err := c.GenerateSpec(context.Background(), "登录接口", "http://127.0.0.1:9")
	if err != nil {
		t.Fatalf("GenerateSpec: %v", err)
	}
	if spec.Name != "登录压测" {
		t.Fatalf("name = %q", spec.Name)
	}
	if len(spec.Flow) != 1 || spec.Flow[0].ID != "login" {
		t.Fatalf("flow = %+v", spec.Flow)
	}
}

func TestGenerateSpecRetriesAfterBadJSON(t *testing.T) {
	c := mockChat(t, []string{"这不是 JSON", validSpecJSON})

	spec, _, err := c.GenerateSpec(context.Background(), "登录接口", "http://127.0.0.1:9")
	if err != nil {
		t.Fatalf("GenerateSpec should retry: %v", err)
	}
	if spec.Load.VUs != 2 {
		t.Fatalf("vus = %d", spec.Load.VUs)
	}
}

func TestGenerateSpecRejectsInvalidSpec(t *testing.T) {
	// 缺 flow，编译器校验会失败；两次都坏，应返回错误。
	bad := `{"name":"x","target":{"baseUrl":"http://a"},"load":{"model":"constant-vus","vus":1,"duration":"1s"},"flow":[]}`
	c := mockChat(t, []string{bad, bad})

	_, _, err := c.GenerateSpec(context.Background(), "x", "http://a")
	if err == nil {
		t.Fatal("expected error for spec without flow")
	}
}

func TestOverrideBaseURL(t *testing.T) {
	c := mockChat(t, []string{validSpecJSON})

	spec, _, err := c.GenerateSpec(context.Background(), "x", "https://staging.example.com")
	if err != nil {
		t.Fatalf("GenerateSpec: %v", err)
	}
	if spec.Target.BaseURL != "https://staging.example.com" {
		t.Fatalf("baseUrl = %q, want caller-supplied", spec.Target.BaseURL)
	}
}

func TestUnavailableWithoutKey(t *testing.T) {
	c := &Client{}
	if c.Available() {
		t.Fatal("client without key should be unavailable")
	}
	if _, _, err := c.GenerateSpec(context.Background(), "x", ""); err == nil {
		t.Fatal("expected error")
	}
}

func TestAnalyzeSendsPayload(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		got = req.Messages[len(req.Messages)-1].Content
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": "结论：达标。"}}},
		})
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, APIKey: "k", Model: "m", HTTP: srv.Client()}
	out, err := c.Analyze(context.Background(), map[string]any{"p95": 120.5})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if !strings.Contains(out, "达标") {
		t.Fatalf("unexpected analysis: %q", out)
	}
	if !strings.Contains(got, "120.5") {
		t.Fatalf("payload should carry the metric, got %q", got)
	}
}

func TestStripCodeFence(t *testing.T) {
	cases := map[string]string{
		"{\"a\":1}":                "{\"a\":1}",
		"```json\n{\"a\":1}\n```":  "{\"a\":1}",
		"```\n{\"a\":1}\n```":      "{\"a\":1}",
	}
	for in, want := range cases {
		if got := stripCodeFence(in); got != want {
			t.Errorf("stripCodeFence(%q) = %q, want %q", in, got, want)
		}
	}
}