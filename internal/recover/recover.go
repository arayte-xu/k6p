// Package recover 负责控制面重启后的现场清理。
//
// 解决的问题很具体：k6p-server 被 kill -9（或 OOM、或机器重启）时，它拉起的 k6
// 子进程不会跟着退。这些进程会继续按原计划打压力目标，可能还要跑几十分钟，
// 而且平台上没有任何东西知道它们存在——列表里那条 run 还写着「运行中」。
//
// 所以恢复只做两件事，顺序很重要：
//  1. 先按落库的 control_addr 停掉还活着的 k6，止住正在施加的压力；
//  2. 再把 run 标成 orphaned，说明数据只覆盖崩溃前那一段。
//
// 不做「接管继续跑」：控制面重启后编排器的内存状态（T0 时刻、滑动窗口、熔断计数器）
// 全丢了，硬接管等于用残缺状态去判定熔断，比中断更危险。宁可让这一次执行作废。
package recover

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/arayte-xu/k6p/internal/store"
)

// Result 是一次恢复动作的结果，供启动日志和审计使用。
type Result struct {
	RunID       string
	Scenario    string
	WasStatus   string
	Shards      int
	Stopped     int
	Unreachable int
	Err         string
}

// Client 收窄成接口，测试里换成假 k6 控制端口。
type Client interface {
	Do(req *http.Request) (*http.Response, error)
}

// Options 允许注入 HTTP 客户端与超时。
type Options struct {
	HTTP    Client
	Timeout time.Duration
}

// Run 扫描所有非终态执行并清理。
//
// 返回的 Result 只含「确实处理过」的执行；没有残留的直接跳过，不打印噪音。
func Run(ctx context.Context, st *store.Store, opt Options) ([]Result, error) {
	if opt.HTTP == nil {
		opt.HTTP = &http.Client{Timeout: 5 * time.Second}
	}
	if opt.Timeout <= 0 {
		opt.Timeout = 3 * time.Second
	}

	actives, err := st.ListActiveRuns(ctx)
	if err != nil {
		return nil, err
	}

	var out []Result
	for _, run := range actives {
		res := Result{RunID: run.ID, Scenario: run.ScenarioName, WasStatus: string(run.Status)}

		shards, err := st.ListShards(ctx, run.ID)
		if err != nil {
			res.Err = err.Error()
			out = append(out, res)
			continue
		}
		res.Shards = len(shards)

		var notes []string
		for i := range shards {
			sh := &shards[i]
			if isTerminalShard(sh.Status) {
				continue
			}
			if sh.ControlAddr == "" {
				sh.Status = "orphaned"
				sh.Error = "平台重启，分片状态未知（未记录控制地址）"
				_ = st.UpdateShard(ctx, sh)
				continue
			}
			if err := stopShard(ctx, opt, sh); err != nil {
				res.Unreachable++
				notes = append(notes, fmt.Sprintf("分片 %d 已退出或不可达（%v）", sh.Seq, err))
			} else {
				res.Stopped++
				notes = append(notes, fmt.Sprintf("分片 %d 的 k6 进程已停止", sh.Seq))
			}
			sh.Status = "orphaned"
			sh.Error = "平台重启，分片被中断"
			_ = st.UpdateShard(ctx, sh)
		}

		detail := fmt.Sprintf("平台重启，执行被中断。%d 个分片中有 %d 个残留进程已停止，%d 个已自行退出；指标只覆盖崩溃前的部分。",
			res.Shards, res.Stopped, res.Unreachable)
		if len(notes) > 0 {
			detail += " " + strings.Join(notes, "；") + "。"
		}

		if err := st.SetRunStatus(ctx, run.ID, store.RunOrphaned, detail); err != nil {
			res.Err = err.Error()
		}
		_ = st.AddInsight(ctx, &store.Insight{
			RunID:    run.ID,
			Type:     store.InsightRecovered,
			Severity: "warn",
			Title:    "执行被中断：控制面重启",
			Detail:   detail,
		})
		_ = st.AddAudit(ctx, &store.Audit{
			Actor:  "system",
			Action: "run.recovered",
			Target: run.ID,
			Detail: detail,
		})
		out = append(out, res)
	}
	return out, nil
}

// stopShard 让分片停下来。本地走 k6 控制接口，远程走 Agent 的停止接口。
func stopShard(ctx context.Context, opt Options, sh *store.Shard) error {
	ctx, cancel := context.WithTimeout(ctx, opt.Timeout)
	defer cancel()

	var (
		method  = http.MethodPatch
		url     = strings.TrimRight(sh.ControlAddr, "/") + "/v1/status"
		body    []byte
		headers = map[string]string{"Content-Type": "application/json"}
	)
	if sh.AgentID != "" {
		// 远程分片的管理接口挂在 Agent 上，地址已经是 .../v1/jobs/<id>。
		method = http.MethodPost
		url = strings.TrimRight(sh.ControlAddr, "/") + "/stop"
		body = nil
		if tok := strings.TrimSpace(os.Getenv("K6P_AGENT_TOKEN")); tok != "" {
			headers["X-K6P-Agent-Token"] = tok
		}
	} else {
		// k6 的 JSON:API 结构，顶层 {"stopped":true} 会被静默忽略。
		body = []byte(`{"data":{"type":"status","id":"default","attributes":{"stopped":true}}}`)
	}

	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := opt.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("stop returned %d", resp.StatusCode)
	}
	return nil
}

// isTerminalShard 判断分片是否已经结束，结束的不用管。
func isTerminalShard(status string) bool {
	switch status {
	case "passed", "failed", "aborted", "orphaned", "done":
		return true
	}
	return false
}
