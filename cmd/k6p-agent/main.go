// k6p-agent 是数据面守护进程，跑在压测机上。
//
// 它只做三件事：向控制面报活、接收分片任务、把 k6 拉起来并通过 HTTP 暴露状态。
// k6 的控制端口不需要对外暴露，控制面只访问 Agent 的 9090。
package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/arayte-xu/k6p/internal/agentstate"
	"github.com/arayte-xu/k6p/internal/engine"
)

const version = "0.3.0"

func main() {
	addr := flag.String("addr", ":9090", "Agent 监听地址")
	control := flag.String("server", "http://127.0.0.1:8080", "控制面地址")
	workDir := flag.String("work", "k6p-shards", "分片脚本与摘要的落盘目录")
	labels := flag.String("labels", "", "标签，形如 region=sz,env=perf")
	maxVU := flag.Int("max-vu", 0, "本机可承载的最大 VU（0 表示按 CPU 估算：每核 300）")
	netMbps := flag.Int("net-mbps", 1000, "网卡带宽（Mbps），用于容量反算")
	id := flag.String("id", "", "Agent ID，默认取主机名")
	k6Bin := flag.String("k6", "", "k6 可执行文件路径")
	portBase := flag.Int("port-base", 6565, "本机 k6 控制端口起始值；同一台机器跑多个 Agent 时用不同值避开撞车")
	memMB := flag.Int("max-mem-mb", 0, "本机可给压测用的内存（MB）；0 表示读系统总内存")
	flag.Parse()

	if *id == "" {
		h, _ := os.Hostname()
		if h == "" {
			h = "agent"
		}
		*id = h
	}
	if *maxVU <= 0 {
		*maxVU = runtime.NumCPU() * 300
	}
	if *memMB <= 0 {
		// 探测不到就是 0：控制面会把内存维度当成「未知」，不参与放置。
		*memMB = systemMemMB()
	}
	if *k6Bin != "" {
		_ = os.Setenv("K6_BIN", *k6Bin)
	}

	k6Path, err := engine.LocateK6()
	if err != nil {
		log.Printf("[warn] k6 not found: %v", err)
	}
	k6Ver := "unknown"
	if k6Path != "" {
		if v, err := engine.K6Version(context.Background(), k6Path); err == nil {
			k6Ver = v
		}
	}

	ag := &agent{
		id:       *id,
		labels:   parseLabels(*labels),
		workDir:  *workDir,
		netMbps:  *netMbps,
		maxVU:    *maxVU,
		memMB:    *memMB,
		portBase: *portBase,
		k6Ver:    k6Ver,
		runner:   &engine.Runner{K6Path: k6Path},
		jobs:     map[string]*jobEntry{},
	}

	// 分片现场落盘：Agent 被 kill 时没有任何机会跑清理代码，
	// 只能靠上一次写下的 jobs.json 在下次启动时把还活着的 k6 找回来停掉。
	reg, err := agentstate.Open(filepath.Join(*workDir, "jobs.json"))
	if err != nil {
		log.Printf("[warn] open job registry: %v", err)
	}
	ag.registry = reg

	// 先清理上一轮的残骸，再对外提供服务——否则控制面可能在我们停进程的同时派新任务。
	if left := reg.List(); len(left) > 0 {
		res := agentstate.StopLeftovers(context.Background(), nil, left)
		log.Printf("recovered %d leftover shard(s): stopped=%d gone=%d", res.Total, res.Stopped, res.Gone)
		for _, n := range res.Notes {
			log.Printf("  - %s", n)
		}
		if err := reg.Clear(); err != nil {
			log.Printf("[warn] clear job registry: %v", err)
		}
	}

	go ag.heartbeatLoop(*control)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "id": ag.id, "version": version, "k6": k6Ver})
	})
	mux.HandleFunc("POST /v1/jobs", ag.createJob)
	mux.HandleFunc("GET /v1/jobs", ag.listJobs)
	mux.HandleFunc("GET /v1/jobs/{id}/status", ag.jobStatus)
	mux.HandleFunc("GET /v1/jobs/{id}/metrics", ag.jobMetrics)
	mux.HandleFunc("POST /v1/jobs/{id}/unpause", ag.jobUnpause)
	mux.HandleFunc("POST /v1/jobs/{id}/stop", ag.jobStop)
	mux.HandleFunc("DELETE /v1/jobs/{id}", ag.jobRemove)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           agentAuth(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
	}

	log.Printf("k6p-agent %s started id=%s addr=%s k6=%s maxVU=%d memMB=%d netMbps=%d", version, ag.id, *addr, k6Ver, *maxVU, *memMB, *netMbps)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("k6p-agent: %v", err)
	}
}

// ---------------------------------------------------------------- agent

type agent struct {
	id      string
	labels  map[string]string
	workDir string
	netMbps int
	maxVU   int
	memMB   int
	// portBase 是本机 k6 控制端口的起点。同一台机器上跑多个 Agent 时，
	// 各自从 6565 起分配就会抢同一个端口——k6 bind 失败直接退出，
	// 分片在 starting 就挂了，报告上却只是一次「执行失败」。
	portBase int
	k6Ver    string
	runner   *engine.Runner
	// registry 是跨进程的现场记录，Agent 重启后靠它清残骸；可能为 nil（打开失败时）。
	registry *agentstate.Registry

	mu       sync.Mutex
	jobs     map[string]*jobEntry
	nextPort int
}

type jobEntry struct {
	job     engine.Job
	handle  *engine.Handle
	port    int
	state   string // starting | ready | running | done
	ready   bool
	started time.Time
}

func (a *agent) createJob(w http.ResponseWriter, r *http.Request) {
	var job engine.Job
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<20)).Decode(&job); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid job: "+err.Error())
		return
	}
	if job.Script == "" {
		writeErr(w, http.StatusBadRequest, "script is required")
		return
	}

	a.mu.Lock()
	port := a.allocPortLocked()
	shardID := job.ShardID
	if shardID == "" {
		shardID = fmt.Sprintf("shard-%d", time.Now().UnixNano())
	}
	job.Port = port
	if job.Dir == "" {
		job.Dir = fmt.Sprintf("%s/%s", a.workDir, shardID)
	}
	a.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	h, err := a.runner.Start(ctx, job)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	entry := &jobEntry{job: job, handle: h, port: port, state: "starting", started: time.Now()}

	a.mu.Lock()
	a.jobs[shardID] = entry
	a.mu.Unlock()

	// 记录现场，供下一次 Agent 启动时清理。
	if a.registry != nil {
		if err := a.registry.Add(agentstate.Entry{
			ShardID:   shardID,
			RunID:     job.RunID,
			PID:       h.PID(),
			Port:      port,
			StartedAt: entry.started,
		}); err != nil {
			log.Printf("[warn] record shard %s: %v", shardID, err)
		}
	}

	// 后台等 k6 控制端口起来，之后 status 直接读标志位。
	go func() {
		if err := h.WaitReady(context.Background(), 60*time.Second); err != nil {
			return
		}
		a.mu.Lock()
		if e, ok := a.jobs[shardID]; ok {
			e.ready = true
			if e.state == "starting" {
				e.state = "ready"
			}
		}
		a.mu.Unlock()
	}()

	writeJSON(w, http.StatusOK, map[string]any{"shardId": shardID, "port": port})
}

func (a *agent) jobStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	a.mu.Lock()
	e, ok := a.jobs[id]
	a.mu.Unlock()
	if !ok {
		// 404 是「我这边没有这个任务」：可能是 Agent 重启过，控制面据此判分片丢失。
		writeErr(w, http.StatusNotFound, "job not found")
		return
	}

	st := map[string]any{
		"state":    e.state,
		"ready":    e.ready,
		"done":     false,
		"pid":      e.handle.PID(),
		"port":     e.port,
		"exitCode": 0,
	}

	select {
	case <-e.handle.Done():
		res := e.handle.Wait()
		st["done"] = true
		st["state"] = "done"
		st["exitCode"] = res.ExitCode
		st["summary"] = res.Summary
		st["stderr"] = res.Stderr
		if res.Err != nil {
			st["error"] = res.Err.Error()
		}
	default:
	}

	writeJSON(w, http.StatusOK, st)
}

// listJobs 让运维能一眼看到这台机器上还挂着哪些分片（以及注册表里有没有没清干净的）。
func (a *agent) listJobs(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	out := make([]map[string]any, 0, len(a.jobs))
	for id, e := range a.jobs {
		out = append(out, map[string]any{
			"shardId": id, "runId": e.job.RunID, "port": e.port,
			"state": e.state, "pid": e.handle.PID(), "startedAt": e.started,
		})
	}
	a.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"jobs": out})
}

func (a *agent) jobMetrics(w http.ResponseWriter, r *http.Request) {
	e := a.lookup(w, r.PathValue("id"))
	if e == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	snap, err := e.handle.Snapshot(ctx)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (a *agent) jobUnpause(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	e := a.lookup(w, id)
	if e == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	if err := e.handle.Unpause(ctx); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	a.mu.Lock()
	if cur, ok := a.jobs[id]; ok {
		cur.state = "running"
	}
	a.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *agent) jobStop(w http.ResponseWriter, r *http.Request) {
	e := a.lookup(w, r.PathValue("id"))
	if e == nil {
		return
	}
	var req struct {
		Graceful bool `json:"graceful"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	e.handle.Stop(req.Graceful)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *agent) jobRemove(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	a.mu.Lock()
	delete(a.jobs, id)
	a.mu.Unlock()
	if a.registry != nil {
		if err := a.registry.Remove(id); err != nil {
			log.Printf("[warn] forget shard %s: %v", id, err)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"removed": id})
}

func (a *agent) lookup(w http.ResponseWriter, id string) *jobEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.jobs[id]
	if !ok {
		writeErr(w, http.StatusNotFound, "job not found")
		return nil
	}
	return e
}

// allocPortLocked 分配一个本机 k6 控制端口。调用方需持锁。
func (a *agent) allocPortLocked() int {
	base := a.portBase
	if base <= 0 {
		base = 6565
	}
	if a.nextPort == 0 {
		a.nextPort = base
	}
	for i := 0; i < 2000; i++ {
		p := a.nextPort
		a.nextPort++
		if a.nextPort > base+2000 {
			a.nextPort = base
		}
		if !portInUse(p) && !a.portAssignedLocked(p) {
			return p
		}
	}
	return 6565
}

func (a *agent) portAssignedLocked(p int) bool {
	for _, e := range a.jobs {
		if e.port == p {
			return true
		}
	}
	return false
}

func portInUse(p int) bool {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
	if err != nil {
		return true
	}
	_ = ln.Close()
	return false
}

// ---------------------------------------------------------------- heartbeat

// agentAuth 给 Agent 自己的管理接口加共享令牌。控制面下发任务时会带上
// X-K6P-Agent-Token；不配置则放行，方便单机调试。
func agentAuth(next http.Handler) http.Handler {
	want := strings.TrimSpace(os.Getenv("K6P_AGENT_TOKEN"))
	if want == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		got := r.Header.Get("X-K6P-Agent-Token")
		if got == "" {
			if h := r.Header.Get("Authorization"); len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
				got = strings.TrimSpace(h[7:])
			}
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *agent) heartbeatLoop(control string) {
	control = strings.TrimRight(control, "/")
	client := &http.Client{Timeout: 5 * time.Second}

	send := func() {
		h, _ := os.Hostname()
		body, _ := json.Marshal(map[string]any{
			"ID":            a.id,
			"Hostname":      h,
			"Labels":        a.labels,
			"CPUCores":      runtime.NumCPU(),
			"MemMB":         a.memMB,
			"NetMbps":       a.netMbps,
			"MaxVU":         a.maxVU,
			"K6Versions":    []string{a.k6Ver},
			"Status":        "online",
			"LastHeartbeat": time.Now().UTC(),
		})
		req, err := http.NewRequest(http.MethodPost, control+"/agent/v1/heartbeat", bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		// 控制面若配置了 K6P_AGENT_TOKEN，注册时必须带上，否则 401。
		if tok := strings.TrimSpace(os.Getenv("K6P_AGENT_TOKEN")); tok != "" {
			req.Header.Set("X-K6P-Agent-Token", tok)
		}
		resp, err := client.Do(req)
		if err != nil {
			return
		}
		resp.Body.Close()
	}

	send()
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for range t.C {
		send()
	}
}

// ---------------------------------------------------------------- helpers

func parseLabels(s string) map[string]string {
	out := map[string]string{}
	for _, kv := range strings.Split(s, ",") {
		kv = strings.TrimSpace(kv)
		if kv == "" {
			continue
		}
		parts := strings.SplitN(kv, "=", 2)
		if len(parts) == 2 {
			out[parts[0]] = parts[1]
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}
