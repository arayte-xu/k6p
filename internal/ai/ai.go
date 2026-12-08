// Package ai 把大模型接到平台的两个点上：生成 TestSpec、解读压测报告。
//
// 两条硬边界：
//  1. 模型不写 k6 脚本，只产出 TestSpec，由确定性编译器生成 JS；
//  2. 模型不参与达标判定，结论只由聚合数据与阈值复算得出。
package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/arayte-xu/k6p/internal/compiler"
	"github.com/arayte-xu/k6p/pkg/model"
)

// Client 是一个 OpenAI 兼容的对话接口客户端。
type Client struct {
	BaseURL string
	APIKey  string
	Model   string
	HTTP    *http.Client
}

// NewFromEnv 从环境变量构造。没有配置时不报错，Available 返回 false。
//
//	K6P_AI_BASE_URL  默认 https://api.openai.com/v1
//	K6P_AI_KEY       API Key
//	K6P_AI_MODEL     默认 gpt-4o-mini
func NewFromEnv() *Client {
	base := os.Getenv("K6P_AI_BASE_URL")
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	modelName := os.Getenv("K6P_AI_MODEL")
	if modelName == "" {
		modelName = "gpt-4o-mini"
	}
	return &Client{
		BaseURL: strings.TrimRight(base, "/"),
		APIKey:  os.Getenv("K6P_AI_KEY"),
		Model:   modelName,
		HTTP:    &http.Client{Timeout: 90 * time.Second},
	}
}

// Available 判断是否配置了密钥。
func (c *Client) Available() bool { return c != nil && c.APIKey != "" }

// ---------------------------------------------------------------- spec

const specSystem = `你是 k6 压测场景生成器。你只输出一个 JSON 对象，不输出任何解释、Markdown 或代码块。

JSON 必须符合下面的 TestSpec 结构（字段名区分大小写，未列出的字段不要输出）：

{
  "version": 1,
  "name": "场景名",
  "mode": "load | stress | soak | spike",
  "target": { "baseUrl": "由调用方提供的地址", "env": "staging" },
  "load": {
    "model": "constant-vus | ramping-vus | constant-arrival-rate | ramping-arrival-rate | per-vu-iterations | shared-iterations",
    "duration": "2m",
    "vus": 50,
    "startVUs": 1,
    "rate": 50,
    "timeUnit": "1s",
    "stages": [{ "duration": "30s", "target": 100 }],
    "preAllocatedVUs": 20,
    "maxVUs": 200
  },
  "flow": [
    {
      "id": "login",
      "method": "POST",
      "path": "/api/login",
      "headers": { "Content-Type": "application/json" },
      "body": { "username": "demo" },
      "extract": [{ "var": "token", "from": "json | header | regex", "expr": "$.data.token" }],
      "checks": [{ "name": "登录成功", "expr": "r.status === 200" }]
    }
  ],
  "slo": { "p95": 800, "errorRate": 0.01 }
}

规则：
1. flow 里的 path 只能写相对路径，禁止写域名。
2. 后续步骤引用前面提取的变量时用 ${变量名}，例如 "Authorization": "Bearer ${token}"。
3. checks 的表达式里用 r 表示响应对象，例如 r.status === 200。
4. extract.from 为 json 时 expr 用 $.a.b 形式。
5. 只生成一个 JSON 对象。`

// GenerateSpec 让模型产出一份 TestSpec，并在本地做编译校验，不合法时带着错误重试一次。
func (c *Client) GenerateSpec(ctx context.Context, prompt, baseURL string) (*model.Spec, string, error) {
	if !c.Available() {
		return nil, "", fmt.Errorf("ai: 未配置 K6P_AI_KEY")
	}

	user := fmt.Sprintf("目标地址：%s\n需求：%s", baseURL, prompt)
	var lastErr error

	for attempt := 0; attempt < 2; attempt++ {
		content, err := c.chat(ctx, specSystem, user, true)
		if err != nil {
			return nil, "", err
		}

		raw := stripCodeFence(content)
		var spec model.Spec
		if err := json.Unmarshal([]byte(raw), &spec); err != nil {
			lastErr = fmt.Errorf("模型输出不是合法 JSON: %w", err)
			user += fmt.Sprintf("\n\n上一次输出无法解析（%v），请只输出纯 JSON。", err)
			continue
		}

		spec.Normalize()
		if baseURL != "" {
			spec.Target.BaseURL = baseURL
		}
		if spec.Target.BaseURL == "" {
			spec.Target.BaseURL = baseURL
		}

		if err := compiler.Validate(&spec); err != nil {
			lastErr = err
			user += fmt.Sprintf("\n\n上一次输出未通过校验（%v），请修正后重新输出完整 JSON。", err)
			continue
		}

		return &spec, raw, nil
	}
	return nil, "", lastErr
}

// ---------------------------------------------------------------- analyze

const analyzeSystem = `你是性能测试分析师。你会收到一次 k6 压测的聚合结果（JSON）。
请用中文回答，结构固定为三段，总长度不超过 400 字：
1. 一句话结论：达标、未达标还是存疑，以及最关键的证据数字。
2. 最可能的 2-3 个原因，按可能性排序，每条都要引用具体指标。
3. 下一步建议：一到两条能验证假设的具体动作（调参、加机器、改接口、加监控）。
不要编造没有出现在数据里的指标，不要修改达标判定。`

// Analyze 让模型解读报告。返回纯文本。
func (c *Client) Analyze(ctx context.Context, summary any) (string, error) {
	if !c.Available() {
		return "", fmt.Errorf("ai: 未配置 K6P_AI_KEY")
	}
	b, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return "", err
	}
	return c.chat(ctx, analyzeSystem, string(b), false)
}

// ---------------------------------------------------------------- transport

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model          string        `json:"model"`
	Messages       []chatMessage `json:"messages"`
	Temperature    float64       `json:"temperature"`
	ResponseFormat *struct {
		Type string `json:"type"`
	} `json:"response_format,omitempty"`
}

// chat 调一次对话接口。
func (c *Client) chat(ctx context.Context, system, user string, jsonMode bool) (string, error) {
	req := chatRequest{
		Model: c.Model,
		Messages: []chatMessage{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
		Temperature: 0.2,
	}
	if jsonMode {
		req.ResponseFormat = &struct {
			Type string `json:"type"`
		}{Type: "json_object"}
	}

	body, err := json.Marshal(req)
	if err != nil {
		return "", err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)

	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("ai: 请求失败: %w", err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("ai: %d %s", resp.StatusCode, truncate(string(raw), 300))
	}

	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("ai: 解析响应失败: %w", err)
	}
	if len(out.Choices) == 0 {
		return "", fmt.Errorf("ai: 响应为空")
	}
	return strings.TrimSpace(out.Choices[0].Message.Content), nil
}

// stripCodeFence 容错处理模型习惯性套的 ```json ```。
func stripCodeFence(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimPrefix(s, "json")
	s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	return strings.TrimSpace(s)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
