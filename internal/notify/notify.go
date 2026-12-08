// Package notify 把一次执行的结论推到群里。
//
// 只做「失败时一定要有人看到」这一件事，因此刻意只支持纯文本 webhook：
// 压测平台的通知价值在于结论与链接，不在于富文本排版。
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// Notifier 是 webhook 客户端。URL 为空时 Enabled() 返回 false，调用方直接跳过。
type Notifier struct {
	URL    string
	Format string // feishu / dingtalk / wecom / raw
	Client *http.Client
}

// FromEnv 读取 K6P_WEBHOOK_URL 与 K6P_WEBHOOK_FORMAT。
func FromEnv() *Notifier {
	return &Notifier{
		URL:    strings.TrimSpace(os.Getenv("K6P_WEBHOOK_URL")),
		Format: strings.ToLower(strings.TrimSpace(os.Getenv("K6P_WEBHOOK_FORMAT"))),
		Client: &http.Client{Timeout: 8 * time.Second},
	}
}

// Enabled 表示是否配置了 webhook。
func (n *Notifier) Enabled() bool {
	return n != nil && n.URL != ""
}

// Payload 按目标平台拼出请求体。飞书用 msg_type，钉钉与企业微信用 msgtype。
func (n *Notifier) Payload(text string) ([]byte, error) {
	switch n.Format {
	case "feishu":
		return json.Marshal(map[string]any{
			"msg_type": "text",
			"content":  map[string]string{"text": text},
		})
	case "dingtalk", "wecom":
		return json.Marshal(map[string]any{
			"msgtype": "text",
			"text":    map[string]string{"content": text},
		})
	default:
		return json.Marshal(map[string]string{"text": text})
	}
}

// Send 推送一段文本。失败只返回错误，由调用方决定是否记日志，不影响执行本身。
func (n *Notifier) Send(ctx context.Context, text string) error {
	if !n.Enabled() {
		return nil
	}
	body, err := n.Payload(text)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := n.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("webhook: %d", resp.StatusCode)
	}
	return nil
}

// FormatRun 生成一条适合群聊阅读的通知。
func FormatRun(scenario, conclusion, headline, link string) string {
	icon := map[string]string{"pass": "✅", "fail": "❌", "doubtful": "⚠️"}[conclusion]
	if icon == "" {
		icon = "•"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s k6p 压测结束：%s\n%s\n", icon, scenario, headline)
	if link != "" {
		fmt.Fprintf(&b, "详情：%s\n", link)
	}
	return b.String()
}
