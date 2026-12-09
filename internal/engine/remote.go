package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// AgentTarget 是一台可下发分片的远程压测机。
//
// URL 指向 Agent 的 HTTP 接口（默认 9090），控制面只连这一个端口；
// k6 自己的 REST 端口不需要对外暴露。
type AgentTarget struct {
	ID       string `json:"id"`
	URL      string `json:"url"`
	CPUCores int    `json:"cpuCores,omitempty"`
	MemMB    int    `json:"memMB,omitempty"`
	NetMbps  int    `json:"netMbps,omitempty"`
	MaxVU    int    `json:"maxVu,omitempty"`
}

// RemoteLauncher 把分片下发到 Agent 执行。
type RemoteLauncher struct {
	Target AgentTarget
	Client *http.Client
}

// agentStatus 是 Agent 侧返回的分片状态。
type agentStatus struct {
	State    string `json:"state"` // starting | ready | running | done | failed
	Ready    bool   `json:"ready"`
	Done     bool   `json:"done"`
	PID      int    `json:"pid"`
	ExitCode int    `json:"exitCode"`
	Summary  []byte `json:"summary,omitempty"` // JSON 里是 base64
	Stderr   string `json:"stderr,omitempty"`
	Error    string `json:"error,omitempty"`
	Port     int    `json:"port,omitempty"`
}

// Launch 在远程 Agent 上启动一个分片。
func (l *RemoteLauncher) Launch(ctx context.Context, job Job) (ShardHandle, error) {
	if l.Target.URL == "" {
		return nil, fmt.Errorf("engine: agent url is empty")
	}
	client := l.Client
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}

	body, err := json.Marshal(job)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(l.Target.URL, "/")+"/v1/jobs", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("engine: agent %s: %w", l.Target.ID, err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("engine: agent %s returned %d: %s", l.Target.ID, resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var out struct {
		ShardID string `json:"shardId"`
		Port    int    `json:"port"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("engine: decode agent response: %w", err)
	}

	h := &RemoteHandle{
		agent:   l.Target,
		client:  client,
		jobID:   out.ShardID,
		port:    out.Port,
		exited:  make(chan struct{}),
		started: time.Now(),
	}
	go h.poll()
	return h, nil
}

// ---------------------------------------------------------------- handle

// RemoteHandle 是一个跑在 Agent 上的分片。
type RemoteHandle struct {
	agent  AgentTarget
	client *http.Client
	jobID  string
	port   int

	started time.Time
	exited  chan struct{}

	mu   sync.Mutex
	res  *Result
	done bool

	stopOnce sync.Once
}

// PID 返回 Agent 上报的 k6 进程号。
func (h *RemoteHandle) PID() int {
	st, err := h.status(context.Background())
	if err != nil {
		return 0
	}
	return st.PID
}

// ControlAddr 返回 Agent 上该分片作业的地址，恢复时对它 POST /stop 即可。
func (h *RemoteHandle) ControlAddr() string {
	return strings.TrimRight(h.agent.URL, "/") + "/v1/jobs/" + h.jobID
}

// WaitReady 轮询 Agent，直到脚本加载完成。
func (h *RemoteHandle) WaitReady(ctx context.Context, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-h.exited:
			return fmt.Errorf("remote shard %s exited before ready: %s", h.jobID, h.errText())
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}

		st, err := h.status(ctx)
		if err != nil {
			continue
		}
		if st.Ready {
			return nil
		}
		if st.Done {
			return fmt.Errorf("remote shard %s failed to start: %s", h.jobID, startFailText(st))
		}
	}
	return fmt.Errorf("remote shard %s not ready within %s", h.jobID, timeout)
}

// startFailText 把「exit status 104」这种只有数字的失败补上 k6 自己说的话。
//
// k6 的退出码不查手册基本看不懂（104 是脚本配置错，106 才是端口被占），
// 而真正的原因一直躺在 stderr 里没人读——分片失败时控制台只显示一个数字，
// 排查的人得自己上机器复现一遍。
func startFailText(st *agentStatus) string {
	msg := strings.TrimSpace(st.Error)
	if msg == "" {
		msg = fmt.Sprintf("exit code %d", st.ExitCode)
	}
	// stderr 是多行时取最后一行非空的：k6 把根因放在末尾，前面的只是外壳。
	lines := strings.Split(strings.TrimSpace(st.Stderr), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			msg += ": " + clip(l, 300)
			break
		}
	}
	return msg
}

// clip 与 orchestrator 的 truncate 分开命名：两者都是「超长就截断」，但这里要保留中文省略号。
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// Unpause 让远程分片开始施压。
func (h *RemoteHandle) Unpause(ctx context.Context) error {
	_, err := h.call(ctx, http.MethodPost, "/unpause", nil)
	return err
}

// Snapshot 透传一次 Agent 侧读到的实时指标。
func (h *RemoteHandle) Snapshot(ctx context.Context) (*Snapshot, error) {
	raw, err := h.call(ctx, http.MethodGet, "/metrics", nil)
	if err != nil {
		return nil, err
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}

// Stop 通知 Agent 停止分片。
func (h *RemoteHandle) Stop(graceful bool) {
	h.stopOnce.Do(func() {
		body, _ := json.Marshal(map[string]bool{"graceful": graceful})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = h.call(ctx, http.MethodPost, "/stop", body)
	})
}

// Wait 阻塞到分片结束。
func (h *RemoteHandle) Wait() *Result {
	<-h.exited
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.res == nil {
		return &Result{ExitCode: -1, StartedAt: h.started, EndedAt: time.Now(), Err: fmt.Errorf("remote shard %s: no result", h.jobID)}
	}
	cp := *h.res
	return &cp
}

// Done 在分片结束时关闭。
func (h *RemoteHandle) Done() <-chan struct{} { return h.exited }

// poll 定期拉状态，直到 Agent 说分片结束。
// 远端失联时不无限等：超过 6 小时视为异常结束，避免编排器挂死。
func (h *RemoteHandle) poll() {
	defer close(h.exited)

	deadline := time.Now().Add(6 * time.Hour)
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()

	for range ticker.C {
		if time.Now().After(deadline) {
			h.finish(&Result{
				ExitCode:  -1,
				StartedAt: h.started,
				EndedAt:   time.Now(),
				Err:       fmt.Errorf("remote shard %s: poll timeout", h.jobID),
			})
			return
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		st, err := h.status(ctx)
		cancel()
		if err != nil {
			// 404 表示 Agent 那边没有这个任务了（多半是 Agent 重启、内存里的 job 表丢了）。
			// 这种情况不能 continue 等下去：分片永远不会再回话，只能立即判失败，
			// 否则整次执行要挂到 poll 的 6 小时上限。
			var he *httpStatusError
			if errors.As(err, &he) && he.Code == http.StatusNotFound {
				h.finish(&Result{
					ExitCode:  -1,
					StartedAt: h.started,
					EndedAt:   time.Now(),
					Err:       fmt.Errorf("agent %s 已不认识分片 %s（Agent 可能重启过），该分片结果不可得", h.agent.ID, h.jobID),
				})
				return
			}
			continue
		}
		if !st.Done {
			continue
		}

		res := &Result{
			ExitCode:  st.ExitCode,
			Summary:   st.Summary,
			Stderr:    st.Stderr,
			StartedAt: h.started,
			EndedAt:   time.Now(),
		}
		if st.Error != "" {
			res.Err = errors.New(st.Error)
		}
		h.finish(res)
		return
	}
}

func (h *RemoteHandle) finish(res *Result) {
	h.mu.Lock()
	if !h.done {
		h.done = true
		h.res = res
	}
	h.mu.Unlock()
}

func (h *RemoteHandle) errText() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.res == nil {
		return "no result"
	}
	if h.res.Err != nil {
		return h.res.Err.Error()
	}
	return h.res.Stderr
}

// ---------------------------------------------------------------- http

func (h *RemoteHandle) status(ctx context.Context) (*agentStatus, error) {
	raw, err := h.call(ctx, http.MethodGet, "/status", nil)
	if err != nil {
		return nil, err
	}
	var st agentStatus
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func (h *RemoteHandle) call(ctx context.Context, method, suffix string, body []byte) ([]byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	url := strings.TrimRight(h.agent.URL, "/") + "/v1/jobs/" + h.jobID + suffix
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Agent 侧若配置了 K6P_AGENT_TOKEN，所有管理调用都要带同一个令牌。
	if tok := strings.TrimSpace(os.Getenv("K6P_AGENT_TOKEN")); tok != "" {
		req.Header.Set("X-K6P-Agent-Token", tok)
	}

	resp, err := h.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 300 {
		return nil, &httpStatusError{Code: resp.StatusCode, Agent: h.agent.ID, Body: strings.TrimSpace(string(raw))}
	}
	return raw, nil
}

// httpStatusError 保留状态码：调用方要区分「Agent 说没有这个任务」（404，永久性）
// 和「这次没连上」（临时性），两者的处理完全不同。
type httpStatusError struct {
	Code  int
	Agent string
	Body  string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("agent %s: %d %s", e.Agent, e.Code, e.Body)
}
