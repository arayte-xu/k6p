// k6p-server 是控制面入口：HTTP API + 内嵌控制台 + 本机执行编排。
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/arayte-xu/k6p/internal/api"
	"github.com/arayte-xu/k6p/internal/engine"
	"github.com/arayte-xu/k6p/internal/notify"
	"github.com/arayte-xu/k6p/internal/recover"
	"github.com/arayte-xu/k6p/internal/report"
	"github.com/arayte-xu/k6p/internal/retention"
	"github.com/arayte-xu/k6p/internal/store"
)

const version = "0.3.0"

func main() {
	addr := flag.String("addr", ":8080", "HTTP 监听地址")
	dbPath := flag.String("db", "k6p.db", "SQLite 数据文件")
	workDir := flag.String("work", "runs", "编译产物与分片日志的落盘目录")
	maxShards := flag.Int("max-shards", 16, "单次执行允许的最大分片数（本机进程数上限）")
	k6Bin := flag.String("k6", "", "k6 可执行文件路径，留空按 K6_BIN/PATH 探测")
	agents := flag.String("agents", "", "远程压测机列表，逗号分隔，形如 http://10.0.0.11:9090,http://10.0.0.12:9090")
	maintain := flag.Duration("maintain", 6*time.Hour, "数据保留清理的间隔（仅在配置了保留期时生效）")
	scheduleTick := flag.Duration("schedule-tick", 20*time.Second, "定时执行的检查间隔")
	queueTick := flag.Duration("queue-tick", 2*time.Second, "排队执行的扫描间隔")
	queueMaxWait := flag.Duration("queue-max-wait", 30*time.Minute, "排队最长等多久，超时即放弃（0 表示不限）")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	if *k6Bin != "" {
		if err := os.Setenv("K6_BIN", *k6Bin); err != nil {
			log.Error("set K6_BIN", "err", err)
		}
	}

	k6Path, err := engine.LocateK6()
	if err != nil {
		// 没有 k6 也能起控制面：可以编辑场景、看历史报告，只是无法发起执行。
		log.Warn("k6 not found, runs will fail until it is installed", "err", err)
	} else {
		log.Info("k6 located", "path", k6Path)
	}

	k6Version := "unknown"
	if k6Path != "" {
		if v, err := engine.K6Version(context.Background(), k6Path); err == nil {
			k6Version = v
		}
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		log.Error("open store", "err", err)
		os.Exit(1)
	}
	defer st.Close()

	ctx := context.Background()

	// 控制面重启后，上一轮的执行已经没有编排器在管了。两件事按顺序做：
	// 先停掉还在打目标的 k6 残留进程（否则它会继续压到自身超时），再标孤儿。
	// 不做「接管继续跑」：T0 时刻、熔断窗口这些内存状态都没了，硬接管比中断更危险。
	if recovered, err := recover.Run(ctx, st, recover.Options{}); err != nil {
		log.Warn("crash recovery failed", "err", err)
	} else {
		for _, r := range recovered {
			log.Warn("recovered interrupted run",
				"run", r.RunID, "scenario", r.Scenario, "was", r.WasStatus,
				"shards", r.Shards, "stopped", r.Stopped, "self_exited", r.Unreachable)
		}
	}

	// 采样 WAL 重放：上一次如果是硬杀，最后几个采样点还停在 work/<run>/samples.wal。
	// 补进去之后 timeline 与 soak 判据才是完整的；重放本身是幂等 upsert，跑多少遍都行。
	if n, runs, err := engine.ReplaySampleWALs(ctx, st, *workDir); err != nil {
		log.Warn("samples wal replay", "err", err, "points", n)
	} else if n > 0 {
		log.Info("samples wal replay", "points", n, "runs", len(runs))
	}

	// default 必须先存在：它是所有没指定项目的场景与执行的归属。
	if err := st.EnsureProject(ctx, store.DefaultProjectID); err != nil {
		log.Warn("ensure default project", "err", err)
	}

	orch := engine.New(st, k6Path, *workDir, *maxShards)

	// 有远程 Agent 时，分片按容量下发；否则全部落在本机进程。
	if list := parseAgents(*agents); len(list) > 0 {
		orch.SetAgents(list)
		log.Info("remote agents configured", "count", len(list))

		// 执行前刷新容量：Agent 注册时会上报 CPU 核数与 -max-vu 上限，
		// 这两个数字决定它该拿几个分片。静态列表里只有地址，容量得从库里取。
		orch.SetAgentResolver(func(ctx context.Context, base []engine.AgentTarget) []engine.AgentTarget {
			registered, err := st.ListAgents(ctx)
			if err != nil {
				log.Warn("refresh agent capacity failed", "err", err)
				return base
			}
			byID := make(map[string]store.Agent, len(registered))
			for _, a := range registered {
				byID[a.ID] = a
			}
			out := make([]engine.AgentTarget, len(base))
			copy(out, base)
			for i := range out {
				a, ok := byID[out[i].ID]
				if !ok {
					continue
				}
				// 只用上报值填空：静态配置已经写了的以配置为准（运维显式覆盖）。
				if out[i].CPUCores == 0 {
					out[i].CPUCores = a.CPUCores
				}
				if out[i].MaxVU == 0 {
					out[i].MaxVU = a.MaxVU
				}
				if out[i].NetMbps == 0 {
					out[i].NetMbps = a.NetMbps
				}
				if out[i].MemMB == 0 {
					out[i].MemMB = a.MemMB
				}
			}
			return out
		})
	}

	// 执行结束后推一条群通知。没配 K6P_WEBHOOK_URL 时完全静默。
	if nt := notify.FromEnv(); nt.Enabled() {
		publicURL := strings.TrimRight(os.Getenv("K6P_PUBLIC_URL"), "/")
		orch.SetFinishHook(func(ctx context.Context, runID string) {
			run, err := st.GetRun(ctx, runID)
			if err != nil {
				log.Warn("notify: load run", "run", runID, "err", err)
				return
			}
			shards, _ := st.ListShards(ctx, runID)
			rep := report.Build(run, shards, nil)
			link := ""
			if publicURL != "" {
				link = publicURL + "/#/run/" + runID
			}
			if err := nt.Send(ctx, notify.FormatRun(rep.Scenario, rep.Conclusion, rep.Headline, link)); err != nil {
				log.Warn("notify failed", "run", runID, "err", err)
				return
			}
			log.Info("notified", "run", runID, "conclusion", rep.Conclusion)
		})
		log.Info("webhook enabled", "format", defaultStr(os.Getenv("K6P_WEBHOOK_FORMAT"), "raw"))
	}

	// 数据保留：默认三条都不开（永久保留），开了就按各自的天数定期清理。
	// 第一时间先跑一次，让「保留期改小了」这件事在启动日志里立刻可见，而不是等 6 小时。
	pol := retention.FromEnv()
	if pol.Active() {
		log.Info("retention enabled",
			"runs", durDays(pol.Runs), "samples", durDays(pol.Samples), "audit", durDays(pol.Audit))
	}
	// janitor 常开：除了数据保留，它还要清过期会话。会话过期这件事跟
	// K6P_RETAIN_* 配没配无关——不配也得清，否则过期行只会在「被再次使用」时消失。
	go janitor(ctx, st, pol, *maintain, log)

	srv := api.New(st, orch, version, k6Version, log)
	// 定时执行：按 tick 看有没有到点的规则。没有规则时这一跳只花一次空查询。
	srv.StartScheduler(ctx, *scheduleTick)
	// 排队执行：配额满了选择排队的那批，靠这个循环在槽位空出来后接上。
	// 队列存在库里，重启后自己会接着扫，不需要额外的恢复逻辑。
	srv.SetQueue(api.QueueOptions{Tick: *queueTick, MaxWait: *queueMaxWait})
	go srv.RunQueue(ctx)
	if *queueMaxWait > 0 {
		log.Info("queue enabled", "tick", queueTick.String(), "max_wait", queueMaxWait.String())
	} else {
		log.Info("queue enabled", "tick", queueTick.String(), "max_wait", "unlimited")
	}

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		// 不设 WriteTimeout：SSE 是长连接，写超时会把实时推送掐断。
	}

	go func() {
		log.Info("k6p-server started", "addr", *addr, "version", version, "k6", k6Version, "db", *dbPath, "work", *workDir)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("listen", "err", err)
			os.Exit(1)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig

	log.Info("shutting down, stopping active runs")
	for _, id := range orch.ActiveRunIDs() {
		_ = orch.Stop(id, true)
	}

	shutdownCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		log.Error("shutdown", "err", err)
	}
	log.Info("bye")
}

// janitor 定期清理过期数据。定时器的第一跳立刻执行，之后按 interval 走。
//
// 清理失败只记日志不退出：维护任务不应该让控制面停摆，下一个周期会重试。
func janitor(ctx context.Context, st *store.Store, pol retention.Policy, interval time.Duration, log *slog.Logger) {
	if interval <= 0 {
		interval = 6 * time.Hour
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		res, err := pol.Clean(ctx, st, time.Now())
		switch {
		case err != nil:
			log.Warn("retention failed", "err", err)
		case res.Empty():
			log.Debug("retention: nothing to clean")
		default:
			log.Info("retention: cleaned", "runs", res.Runs, "samples", res.Samples, "audit", res.Audit)
		}
		// 过期会话顺手清掉：它不在 retention 的范围内（那是数据保留策略），
		// 但没有清理的话，session 表只会越积越多，而每一行都是一份密码学随机值。
		if n, err := st.PruneSessions(ctx, time.Now()); err != nil {
			log.Warn("session prune failed", "err", err)
		} else if n > 0 {
			log.Info("sessions pruned", "n", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// durDays 把保留期打成「30d」这种日志里一眼能懂的形式。
func durDays(d time.Duration) string {
	if d <= 0 {
		return "keep"
	}
	return strconv.Itoa(int(d.Hours()/24)) + "d"
}

// parseAgents 解析 -agents 参数，ID 用主机部分，便于在 UI 上区分。
// parseAgents 解析 -agents：逗号分隔，每项可以是 url，也可以是 "id=url"。
//
// 为什么要能指定 id：容量信息是按 Agent 的 -id 存在库里的，而 url 里的 host:port
// 跟 -id 通常不是一回事（Agent 可以 -id web-01 却监听 :19090）。给了 id 就对得上，
// 不给就退回用 host 当 id——老写法照样能用。
func parseAgents(raw string) []engine.AgentTarget {
	var out []engine.AgentTarget
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		id := ""
		target := item
		if i := strings.Index(item, "="); i > 0 && !strings.Contains(item[:i], "/") {
			id = strings.TrimSpace(item[:i])
			target = strings.TrimSpace(item[i+1:])
		}
		if id == "" {
			id = target
			if u, err := url.Parse(target); err == nil && u.Host != "" {
				id = u.Host
			}
		}
		out = append(out, engine.AgentTarget{ID: id, URL: target})
	}
	return out
}

func defaultStr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}
