// Package agentstate 记录 Agent 拉起的分片现场，并在 Agent 重启后清理残骸。
//
// 与控制面的 internal/recover 是一对：控制面记的是「哪个分片在哪台机器、控制地址是什么」，
// Agent 记的是「这台机器上的 k6 用哪个端口、属于哪个 run」。两边都可能被 kill，
// 各管各的那一半现场。
package agentstate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Entry 是一个已经被拉起来的分片。
type Entry struct {
	ShardID   string    `json:"shardId"`
	RunID     string    `json:"runId,omitempty"`
	PID       int       `json:"pid"`
	Port      int       `json:"port"`
	StartedAt time.Time `json:"startedAt"`
}

// Registry 是 jobs.json 的内存视图，每次变更都整份落盘。
//
// 用文件而不是内存，是因为它要跨进程生命周期读：Agent 被 kill 后没有任何机会
// 执行清理代码，只能靠这份「上一次写下的现场」来找回残留进程。
type Registry struct {
	path string

	mu      sync.Mutex
	entries map[string]Entry
}

// Open 打开（或创建）注册表文件。
func Open(path string) (*Registry, error) {
	r := &Registry{path: path, entries: map[string]Entry{}}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return r, nil
		}
		return nil, fmt.Errorf("agentstate: read %s: %w", path, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return r, nil
	}
	var list []Entry
	if err := json.Unmarshal(raw, &list); err != nil {
		// 文件坏了不阻断启动：最坏结果是这一轮残留进程清不掉，比 Agent 起不来好。
		return r, fmt.Errorf("agentstate: decode %s: %w", path, err)
	}
	for _, e := range list {
		if e.ShardID != "" {
			r.entries[e.ShardID] = e
		}
	}
	return r, nil
}

// Path 返回注册表文件路径。
func (r *Registry) Path() string { return r.path }

// Add 记录一个分片并立即落盘。
func (r *Registry) Add(e Entry) error {
	r.mu.Lock()
	r.entries[e.ShardID] = e
	r.mu.Unlock()
	return r.flush()
}

// Remove 删掉一个分片并落盘。
func (r *Registry) Remove(shardID string) error {
	r.mu.Lock()
	delete(r.entries, shardID)
	r.mu.Unlock()
	return r.flush()
}

// List 返回当前所有条目，按启动时间排序（老的在前，便于按顺序清理）。
func (r *Registry) List() []Entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Entry, 0, len(r.entries))
	for _, e := range r.entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].ShardID < out[j].ShardID
		}
		return out[i].StartedAt.Before(out[j].StartedAt)
	})
	return out
}

// Clear 清空注册表（重启清理完成后调用）。
func (r *Registry) Clear() error {
	r.mu.Lock()
	r.entries = map[string]Entry{}
	r.mu.Unlock()
	return r.flush()
}

// flush 原子写：先写临时文件再 rename，避免 kill 时留下半截 JSON。
func (r *Registry) flush() error {
	r.mu.Lock()
	list := make([]Entry, 0, len(r.entries))
	for _, e := range r.entries {
		list = append(list, e)
	}
	r.mu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].StartedAt.Before(list[j].StartedAt) })

	body, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o755); err != nil {
		return fmt.Errorf("agentstate: mkdir: %w", err)
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return fmt.Errorf("agentstate: write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, r.path); err != nil {
		return fmt.Errorf("agentstate: rename: %w", err)
	}
	return nil
}

// Client 收窄成接口，测试里可以替换。
type Client interface {
	Do(req *http.Request) (*http.Response, error)
}

// CleanupResult 是一次残骸清理的统计。
type CleanupResult struct {
	Total   int
	Stopped int
	Gone    int
	// Notes 是给人看的逐条说明，写进日志。
	Notes []string
}

// StopLeftovers 尝试停掉上一次 Agent 生命周期留下的 k6。
//
// 判断「还活着吗」不看 PID，而是看 k6 的控制端口是否还能连上：
// PID 会复用，端口是 k6 自己绑的，语义更准确。端口连不上说明进程已经退了，
// 这种情况不算异常——它可能已经把场景跑完了。
func StopLeftovers(ctx context.Context, client Client, entries []Entry) CleanupResult {
	res := CleanupResult{Total: len(entries)}
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}

	for _, e := range entries {
		if e.Port <= 0 {
			res.Gone++
			continue
		}
		addr := fmt.Sprintf("http://127.0.0.1:%d", e.Port)
		if !alive(ctx, client, addr) {
			res.Gone++
			res.Notes = append(res.Notes, fmt.Sprintf("%s（端口 %d）已退出", shortID(e.ShardID), e.Port))
			continue
		}
		if err := stop(ctx, client, addr); err != nil {
			res.Notes = append(res.Notes, fmt.Sprintf("%s（端口 %d）停止失败：%v", shortID(e.ShardID), e.Port, err))
			continue
		}
		// k6 收到 graceful stop 后要跑完 handleSummary 才退，给几秒。
		if waitGone(ctx, client, addr, 5*time.Second) {
			res.Stopped++
			res.Notes = append(res.Notes, fmt.Sprintf("%s（端口 %d）已停止", shortID(e.ShardID), e.Port))
		} else {
			res.Notes = append(res.Notes, fmt.Sprintf("%s（端口 %d）已发出停止但 5s 内未退出", shortID(e.ShardID), e.Port))
		}
	}
	return res
}

func alive(ctx context.Context, client Client, addr string) bool {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr+"/v1/status", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	return true
}

func stop(ctx context.Context, client Client, addr string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// k6 的 JSON:API 结构；顶层 {"stopped":true} 会被静默忽略。
	body := []byte(`{"data":{"type":"status","id":"default","attributes":{"stopped":true}}}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, addr+"/v1/status", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

func waitGone(ctx context.Context, client Client, addr string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !alive(ctx, client, addr) {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

func shortID(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
