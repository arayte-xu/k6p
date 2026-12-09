// Package observe 从被测系统的 Prometheus 拉时间线。
//
// 压测机只能看到「请求变慢了」，看不到「为什么慢」。这一段的目的就是把服务端的
// CPU、连接池、GC、下游延迟拉进来，和客户端 p95 放在同一根时间轴上，才有归因的可能。
//
// 刻意只做 instant query：rate(...[1m]) 这类写法由使用者写在 PromQL 里，
// 平台不做窗口计算，避免两套口径打架。
package observe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/arayte-xu/k6p/internal/store"
	"github.com/arayte-xu/k6p/pkg/model"
)

// DefaultInterval 是默认采样间隔。
const DefaultInterval = 5 * time.Second

// Sink 负责落盘。抽成接口是为了让采集器能被单测替换。
type Sink interface {
	AddSamples(ctx context.Context, samples []store.Sample) error
}

// Collector 按固定间隔查询 Prometheus，并把结果写到时间线。
type Collector struct {
	baseURL  string
	interval time.Duration
	queries  []model.ObserveQuery
	runID    string
	sink     Sink
	client   *http.Client
	log      *slog.Logger

	// 连续失败计数，用来在日志里降噪：第一次失败打 warn，之后每 10 次打一条。
	failures int
}

// New 构造采集器。config 为空或没有查询时返回 nil，调用方按 nil 处理。
func New(runID string, cfg *model.Observe, sink Sink, log *slog.Logger) *Collector {
	if cfg == nil || strings.TrimSpace(cfg.Prometheus) == "" || len(cfg.Queries) == 0 {
		return nil
	}
	if log == nil {
		log = slog.Default()
	}
	interval := time.Duration(cfg.IntervalSec) * time.Second
	if interval <= 0 {
		interval = DefaultInterval
	}
	// 下限 1 秒：再密就是拿 Prometheus 做压力测试了。
	if interval < time.Second {
		interval = time.Second
	}
	return &Collector{
		baseURL:  strings.TrimRight(cfg.Prometheus, "/"),
		interval: interval,
		queries:  cfg.Queries,
		runID:    runID,
		sink:     sink,
		client:   &http.Client{Timeout: 8 * time.Second},
		log:      log,
	}
}

// Interval 暴露采样间隔，编排器用它决定客户端点与采样点是否同频。
func (c *Collector) Interval() time.Duration {
	if c == nil {
		return DefaultInterval
	}
	return c.interval
}

// Run 一直采到 ctx 结束。启动时先立刻采一次，避免短执行一条数据都没有。
func (c *Collector) Run(ctx context.Context) {
	if c == nil {
		return
	}
	c.collectOnce(ctx)
	t := time.NewTicker(c.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			// 收尾再采一次，把最后一段压测的服务端状态带上。
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			c.collectOnce(shutdown)
			cancel()
			return
		case <-t.C:
			c.collectOnce(ctx)
		}
	}
}

func (c *Collector) collectOnce(ctx context.Context) {
	samples := make([]store.Sample, 0, len(c.queries))
	failed := 0

	for _, q := range c.queries {
		v, ts, err := c.query(ctx, q.Expr)
		if err != nil {
			failed++
			if c.failures == 0 || c.failures%10 == 0 {
				c.log.Warn("observe: query failed", "run", c.runID, "series", q.Name, "err", err)
			}
			continue
		}
		if ts == 0 {
			ts = time.Now().UnixMilli()
		}
		samples = append(samples, store.Sample{
			RunID:  c.runID,
			Series: q.Name,
			TsMs:   ts,
			Value:  v,
			Unit:   q.Unit,
		})
	}

	if failed > 0 {
		c.failures++
	} else {
		c.failures = 0
	}
	if len(samples) == 0 {
		return
	}
	// 写库失败不影响压测本身，但要留痕。
	if err := c.sink.AddSamples(ctx, samples); err != nil {
		c.log.Warn("observe: persist failed", "run", c.runID, "err", err)
	}
}

// query 执行一条 instant query，返回数值与 Prometheus 给出的时间戳（毫秒）。
//
// 空结果不算错误：压测刚开始时 rate(...[1m]) 还没有足够样本，这是正常现象。
func (c *Collector) query(ctx context.Context, expr string) (float64, int64, error) {
	u := c.baseURL + "/api/v1/query?query=" + url.QueryEscape(expr)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return 0, 0, fmt.Errorf("prometheus %d: %s", resp.StatusCode, truncate(string(body), 200))
	}

	var out struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Value []json.RawMessage `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return 0, 0, fmt.Errorf("decode: %w", err)
	}
	if out.Status != "success" {
		return 0, 0, fmt.Errorf("prometheus error: %s", out.Error)
	}
	if len(out.Data.Result) == 0 || len(out.Data.Result[0].Value) < 2 {
		return 0, 0, nil // 暂无数据，跳过这次采样
	}

	var tsSec float64
	if err := json.Unmarshal(out.Data.Result[0].Value[0], &tsSec); err != nil {
		return 0, 0, fmt.Errorf("decode ts: %w", err)
	}
	var raw string
	if err := json.Unmarshal(out.Data.Result[0].Value[1], &raw); err != nil {
		return 0, 0, fmt.Errorf("decode value: %w", err)
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("parse value %q: %w", raw, err)
	}
	return v, int64(tsSec * 1000), nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
