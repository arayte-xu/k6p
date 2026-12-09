package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Job 是一个分片的执行参数。
type Job struct {
	RunID      string            `json:"runId"`
	ShardID    string            `json:"shardId"`
	Index      int               `json:"index"`
	Script     string            `json:"script"`
	BaseURL    string            `json:"baseUrl"`
	Env        map[string]string `json:"env,omitempty"`
	Segment    string            `json:"segment,omitempty"`
	SegmentSeq string            `json:"segmentSeq,omitempty"`
	Dir        string            `json:"dir,omitempty"`
	Port       int               `json:"port,omitempty"`
	Paused     bool              `json:"paused"`
	Duration   time.Duration     `json:"-"`
}

// Result 是一个分片的执行结果。
type Result struct {
	ExitCode  int
	Summary   []byte
	Stderr    string
	StartedAt time.Time
	EndedAt   time.Time
	Err       error
}

// Runner 负责拉起 k6 子进程。
type Runner struct {
	K6Path string
}

// Start 启动一个分片。Paused 为 true 时 k6 加载脚本但不开始施压，
// 由编排器统一 Unpause，实现 T0 对齐。
func (r *Runner) Start(ctx context.Context, job Job) (*Handle, error) {
	if r.K6Path == "" {
		return nil, fmt.Errorf("engine: k6 path is empty")
	}
	// 工作目录必须是绝对路径：k6 用 cmd.Dir 当基准解析脚本参数，
	// 若这里传相对路径（默认 -work runs 就是），k6 会把 "runs/run_x/shard-00/script.js"
	// 再拼到同一个基准上，得到 runs/run_x/shard-00/runs/run_x/shard-00/script.js 而启动失败。
	dir, err := filepath.Abs(job.Dir)
	if err != nil {
		return nil, fmt.Errorf("engine: resolve work dir: %w", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("engine: create work dir: %w", err)
	}

	scriptPath := filepath.Join(dir, "script.js")
	if err := os.WriteFile(scriptPath, []byte(job.Script), 0o644); err != nil {
		return nil, fmt.Errorf("engine: write script: %w", err)
	}
	summaryPath := filepath.Join(dir, "summary.json")

	port := job.Port
	if port == 0 {
		port = 6565
	}
	args := []string{
		"run",
		"--quiet",
		"--no-color",
		"--address", fmt.Sprintf("127.0.0.1:%d", port),
	}
	if job.Paused {
		args = append(args, "--paused")
	}
	if job.Segment != "" {
		args = append(args, "--execution-segment", job.Segment)
		if job.SegmentSeq != "" {
			args = append(args, "--execution-segment-sequence", job.SegmentSeq)
		}
	}
	args = append(args, scriptPath)

	cmd := exec.Command(r.K6Path, args...)
	cmd.Dir = dir

	env := os.Environ()
	env = append(env,
		"BASE_URL="+job.BaseURL,
		"RUN_ID="+job.RunID,
		"SUMMARY_OUT="+summaryPath,
		"K6_NO_USAGE_REPORT=true",
	)
	for k, v := range job.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env

	stderr := &limitedBuffer{max: 64 * 1024}
	cmd.Stdout = io.Discard
	cmd.Stderr = stderr

	h := &Handle{
		job:     job,
		cmd:     cmd,
		stderr:  stderr,
		summary: summaryPath,
		exited:  make(chan struct{}),
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("engine: start k6: %w", err)
	}
	h.started = time.Now()
	h.pid = cmd.Process.Pid

	go func() {
		h.waitErr = cmd.Wait()
		close(h.exited)
	}()

	return h, nil
}

// Handle 是一个运行中的分片。
type Handle struct {
	job     Job
	cmd     *exec.Cmd
	stderr  *limitedBuffer
	summary string
	started time.Time
	pid     int

	exited  chan struct{}
	waitErr error

	mu      sync.Mutex
	stopped bool
}

// PID 返回 k6 进程号。
func (h *Handle) PID() int { return h.pid }

// ControlAddr 返回 k6 的 HTTP 控制地址，如 http://127.0.0.1:6565。
func (h *Handle) ControlAddr() string { return h.baseURL() }

// Paused 表示该分片是否处于待发状态。
func (h *Handle) Paused() bool { return h.job.Paused }

// WaitReady 等 k6 的 REST 服务端口起来。
func (h *Handle) WaitReady(ctx context.Context, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 700 * time.Millisecond}

	for time.Now().Before(deadline) {
		select {
		case <-h.exited:
			return fmt.Errorf("k6 exited before becoming ready: %v: %s", h.waitErr, h.stderr.String())
		default:
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.baseURL()+"/v1/status", nil)
		if err == nil {
			if resp, err := client.Do(req); err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return nil
				}
			}
		}
		time.Sleep(120 * time.Millisecond)
	}
	return fmt.Errorf("k6 control port not ready within %s", timeout)
}

// Unpause 让暂停中的 k6 开始施压。这是 T0 对齐的最后一跳。
//
// k6 的 REST 接口是 JSON:API 风格，body 必须是 data.attributes 结构；
// 直接发 {"paused":false} 会被静默忽略（返回 200 但状态不变），这是一个很容易踩的坑。
func (h *Handle) Unpause(ctx context.Context) error {
	body := strings.NewReader(`{"data":{"type":"status","id":"default","attributes":{"paused":false}}}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, h.baseURL()+"/v1/status", body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("engine: unpause: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("engine: unpause returned %d", resp.StatusCode)
	}
	return nil
}

// Snapshot 是从 k6 控制端口读到的一次实时快照。
type Snapshot struct {
	At                time.Time `json:"at"`
	Requests          int64     `json:"requests"`
	RPS               float64   `json:"rps"`
	VUs               int       `json:"vus"`
	P95               float64   `json:"p95"`
	ErrorRate         float64   `json:"errorRate"`
	DroppedIterations int64     `json:"droppedIterations"`
}

// Snapshot 读取当前实时指标。失败不影响压测，只是少一个数据点。
func (h *Handle) Snapshot(ctx context.Context) (*Snapshot, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.baseURL()+"/v1/metrics", nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	return parseSnapshot(body)
}

// parseSnapshot 把 /v1/metrics 的响应解成实时快照。
//
// 两种形状都要认：真实 k6 走 JSON:API（样本在 attributes 里），
// 早期的 mockk6 与旧版本把 values/sample 放在顶层。只认一种的后果是
// 另一种静默全 0——图表照画，只是全是零线，比报错更难发现。
func parseSnapshot(body []byte) (*Snapshot, error) {
	var payload struct {
		Data []struct {
			ID         string             `json:"id"`
			Metric     string             `json:"metric"`
			Values     map[string]float64 `json:"values"`
			Sample     map[string]float64 `json:"sample"`
			Attributes struct {
				Values map[string]float64 `json:"values"`
				Sample map[string]float64 `json:"sample"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}

	snap := &Snapshot{At: time.Now()}
	for _, m := range payload.Data {
		key := m.ID
		if key == "" {
			key = m.Metric
		}
		values, sample := m.Values, m.Sample
		if len(m.Attributes.Values) > 0 {
			values = m.Attributes.Values
		}
		if len(m.Attributes.Sample) > 0 {
			sample = m.Attributes.Sample
		}
		get := func(name string) (float64, bool) {
			if v, ok := values[name]; ok {
				return v, true
			}
			v, ok := sample[name]
			return v, ok
		}
		switch key {
		case "http_reqs":
			if v, ok := get("count"); ok {
				snap.Requests = int64(v)
			}
			if v, ok := get("rate"); ok {
				snap.RPS = v
			}
		case "vus":
			if v, ok := get("value"); ok {
				snap.VUs = int(v)
			} else if v, ok := get("max"); ok {
				snap.VUs = int(v)
			}
		case "http_req_duration":
			if v, ok := get("p(95)"); ok {
				snap.P95 = v
			} else if v, ok := get("avg"); ok {
				snap.P95 = v
			}
		case "http_req_failed":
			if v, ok := get("rate"); ok {
				snap.ErrorRate = v
			}
		case "dropped_iterations":
			if v, ok := get("count"); ok {
				snap.DroppedIterations = int64(v)
			}
		}
	}
	return snap, nil
}

// Stop 停止分片。graceful 走 k6 自己的控制接口，让它把手上的迭代收尾并把 summary 写完；
// 超时或接口不可达才强杀。
//
// 早前这里用的是 Process.Signal(os.Interrupt)，在 Windows 上必然失败（等于直接 Kill），
// 熔断/取消时 summary 会整片丢失，报告只剩空壳。PATCH /v1/status 的 stopped 属性是 k6 官方
// 的跨平台停止姿势，语义等价于「跑完当前迭代再退出」。
func (h *Handle) Stop(graceful bool) {
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return
	}
	h.stopped = true
	h.mu.Unlock()

	if graceful {
		if h.gracefulStop() {
			return
		}
	}
	_ = h.cmd.Process.Kill()
}

// gracefulStop 请求 k6 自行收尾，返回是否在超时前正常退出。
func (h *Handle) gracefulStop() bool {
	body := strings.NewReader(`{"data":{"type":"status","id":"default","attributes":{"stopped":true}}}`)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, h.baseURL()+"/v1/status", body)
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return false
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return false
	}

	// 收尾要给 k6 时间跑完 handleSummary 并把 json 落盘，30 秒对单分片足够。
	select {
	case <-h.exited:
		return true
	case <-time.After(30 * time.Second):
		return false
	}
}

// Wait 等进程结束并收集摘要。
func (h *Handle) Wait() *Result {
	<-h.exited

	res := &Result{
		StartedAt: h.started,
		EndedAt:   time.Now(),
		Stderr:    h.stderr.String(),
	}
	if h.waitErr != nil {
		res.Err = h.waitErr
		if ee, ok := h.waitErr.(*exec.ExitError); ok {
			res.ExitCode = ee.ExitCode()
		} else {
			res.ExitCode = -1
		}
	}
	if b, err := os.ReadFile(h.summary); err == nil {
		res.Summary = b
	} else if res.Err == nil {
		res.Err = fmt.Errorf("engine: summary file missing: %w", err)
		res.ExitCode = -1
	}
	return res
}

// Done 返回一个在进程退出时关闭的通道，供编排器做非阻塞检查。
func (h *Handle) Done() <-chan struct{} { return h.exited }

func (h *Handle) baseURL() string {
	port := h.job.Port
	if port == 0 {
		port = 6565
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

// limitedBuffer 只保留前 max 字节，避免 stderr 把内存吃光。
type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if room := l.max - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}
