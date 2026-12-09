package engine

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arayte-xu/k6p/internal/compiler"
	"github.com/arayte-xu/k6p/internal/metrics"
	"github.com/arayte-xu/k6p/internal/observe"
	"github.com/arayte-xu/k6p/internal/secrets"
	"github.com/arayte-xu/k6p/internal/store"
	"github.com/arayte-xu/k6p/pkg/model"
)

// Orchestrator 负责把一次执行拆成分片、对齐启动、收集结果并给出结论。
//
// P0 阶段分片落在本机（多进程），分布式 Agent 通过同一个 Job/Runner 抽象接入，
// 编排逻辑不变，只是 Start 的位置从本地进程变成远程任务。
type Orchestrator struct {
	store     *store.Store
	runner    *Runner
	bus       *Bus
	workDir   string
	maxShards int

	mu     sync.Mutex
	active map[string]*activeRun
	agents []AgentTarget
	// agentResolver 在每次执行开始前刷新机器容量（Agent 注册时上报的 CPU / 上限随时会变）。
	agentResolver func(context.Context, []AgentTarget) []AgentTarget
	logger        *slog.Logger

	// onFinish 在每次执行进入终态后回调，用来做通知一类的副作用。
	// 放在这里是因为只有编排器知道"这一轮真的结束了"，包括失败与超时。
	onFinish func(ctx context.Context, runID string)

	// walMu 保护 wals / walFlush：每个进行中的执行一个 WAL 文件与上次落库时间。
	// 采样循环只 append，真正写库按 flushEvery 节流。
	walMu    sync.Mutex
	wals     map[string]*SampleWAL
	walFlush map[string]time.Time
}

type activeRun struct {
	mu      sync.Mutex
	handles []ShardHandle
	cancel  context.CancelFunc
}

// New 创建编排器。maxShards 限制单次执行的分片数，<=0 时默认 4。
func New(st *store.Store, k6Path, workDir string, maxShards int) *Orchestrator {
	if maxShards <= 0 {
		maxShards = 4
	}
	if workDir == "" {
		workDir = filepath.Join(os.TempDir(), "k6p-runs")
	}
	return &Orchestrator{
		store:     st,
		runner:    &Runner{K6Path: k6Path},
		bus:       NewBus(),
		workDir:   workDir,
		maxShards: maxShards,
		active:    map[string]*activeRun{},
	}
}

// Bus 暴露事件总线，供 SSE handler 订阅。
func (o *Orchestrator) Bus() *Bus { return o.bus }

// SetAgents 设置远程压测机列表。为空时全部分片落在本机进程上。
//
// 分片按容量分配（见 Place）：容量大的机器拿更多分片，而不是按台数平摊。
// 容量来自 AgentTarget 的 MaxVU / CPUCores，可用 SetAgentResolver 在执行前刷新。
// SetAgents 更新远程压测机列表。
func (o *Orchestrator) SetAgents(list []AgentTarget) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.agents = append([]AgentTarget(nil), list...)
}

// SetAgentResolver 注册「执行前刷新机器容量」的回调。
//
// 为什么不在 SetAgents 的时候刷一次就完：Agent 是随时注册、随时改上限的，
// 控制面启动时它们可能还没上线。放在每次执行开始前刷，代价是每轮几次 SQLite 查询。
func (o *Orchestrator) SetAgentResolver(fn func(context.Context, []AgentTarget) []AgentTarget) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.agentResolver = fn
}

// Agents 返回当前远程压测机列表。
func (o *Orchestrator) Agents() []AgentTarget {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]AgentTarget(nil), o.agents...)
}

// SetFinishHook 注册执行结束回调。回调在独立 goroutine 里跑，不允许阻塞收尾。
func (o *Orchestrator) SetFinishHook(fn func(ctx context.Context, runID string)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.onFinish = fn
}

func (o *Orchestrator) fireFinish(ctx context.Context, runID string) {
	o.mu.Lock()
	fn := o.onFinish
	o.mu.Unlock()
	if fn == nil {
		return
	}
	go func() {
		// 收尾的上下文可能已被取消，独立给一个短超时的上下文。
		c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		fn(c, runID)
	}()
}

// launch 启动第 i 个分片。place 是 Place 给出的落点下标；-1 或越界表示落在本机。
//
// 本机端口不写死 6565+i：同一台机器上可能有别的进程（或上一次执行的残留）
// 正占着某个端口，k6 会以 bind 失败直接退出。这里从 6565 起找第一个空闲端口。
func (o *Orchestrator) launch(ctx context.Context, place []int, i int, job Job, targets []AgentTarget, used map[int]bool) (ShardHandle, string, error) {
	if len(targets) == 0 || i >= len(place) || place[i] < 0 || place[i] >= len(targets) {
		job.Port = pickPort(6565, used)
		h, err := o.runner.Start(ctx, job)
		return h, "", err
	}

	target := targets[place[i]]
	job.Port = 0 // 端口由 Agent 分配
	l := &RemoteLauncher{Target: target}
	h, err := l.Launch(ctx, job)
	return h, target.ID, err
}

// pickPort 找一个本机可绑定的端口，并记入 used 避免同批分片撞车。
func pickPort(base int, used map[int]bool) int {
	for p := base; p < base+2000; p++ {
		if used[p] {
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			continue
		}
		_ = ln.Close()
		used[p] = true
		return p
	}
	used[base] = true
	return base
}

// Start 异步发起一次执行，立即返回。
func (o *Orchestrator) Start(run *store.Run, shardCount int) error {
	if shardCount <= 0 {
		shardCount = 1
	}
	if clamped := clampShards(shardCount, run.PlannedVUs, o.maxShards); clamped != shardCount {
		o.log().Warn("shards clamped", "run", run.ID,
			"want_shards", shardCount, "got_shards", clamped,
			"vus", run.PlannedVUs, "max_shards", o.maxShards)
		shardCount = clamped
	}
	if shardCount <= 0 {
		shardCount = 1
	}

	o.mu.Lock()
	if _, exists := o.active[run.ID]; exists {
		o.mu.Unlock()
		return fmt.Errorf("engine: run %s is already active", run.ID)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ar := &activeRun{cancel: cancel}
	o.active[run.ID] = ar
	o.mu.Unlock()

	go o.execute(ctx, run, shardCount, ar)
	return nil
}

// Stop 停止一次执行。graceful 为 true 时先让 k6 吐完 summary。
func (o *Orchestrator) Stop(runID string, graceful bool) error {
	o.mu.Lock()
	ar, ok := o.active[runID]
	o.mu.Unlock()
	if !ok {
		return fmt.Errorf("engine: run %s is not active", runID)
	}

	ar.mu.Lock()
	handles := append([]ShardHandle(nil), ar.handles...)
	ar.mu.Unlock()

	for _, h := range handles {
		h.Stop(graceful)
	}
	return nil
}

// Active 返回当前在跑的执行数。
func (o *Orchestrator) Active() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.active)
}

// ActiveRunIDs 返回正在执行的 ID 列表。
func (o *Orchestrator) ActiveRunIDs() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]string, 0, len(o.active))
	for id := range o.active {
		out = append(out, id)
	}
	return out
}

func (o *Orchestrator) execute(parent context.Context, run *store.Run, shardCount int, ar *activeRun) {
	defer func() {
		o.mu.Lock()
		delete(o.active, run.ID)
		o.mu.Unlock()
		ar.cancel()
	}()

	ctx := parent
	o.setStatus(ctx, run.ID, store.RunQueued, "")

	// 0. 有 observe 配置就同时开一路服务端采样。与压测并行，失败不影响压测。
	if col := observe.New(run.ID, run.Spec.Observe, o.store, o.logger); col != nil {
		go col.Run(ctx)
		o.log().Info("observe: sampling started", "run", run.ID, "interval", col.Interval().String(), "queries", len(run.Spec.Observe.Queries))
	}

	// 1. 编译。编译失败说明场景本身有问题，直接失败，不烧压测窗。
	res, err := compiler.CompileSpec(&run.Spec)
	if err != nil {
		o.finishWithError(ctx, run, "compile: "+err.Error())
		return
	}

	baseURL, err := ResolveBaseURL(&run.Spec)
	if err != nil {
		o.finishWithError(ctx, run, "target: "+err.Error())
		return
	}

	// 2. 分片计划。
	plan, err := BuildPlan(&run.Spec, shardCount)
	if err != nil {
		o.finishWithError(ctx, run, "plan: "+err.Error())
		return
	}

	// 3. 超时预算：压测时长 + 5 分钟收尾。soak 类长测试不会被 60 分钟卡死。
	budget := time.Duration(plan.DurationMs)*time.Millisecond + 5*time.Minute
	if budget < 5*time.Minute {
		budget = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	shards := make([]store.Shard, len(plan.Shards))
	for i, sp := range plan.Shards {
		shards[i] = store.Shard{
			ID:      store.NewID("shd"),
			RunID:   run.ID,
			Seq:     i,
			Segment: sp.Segment,
			Target:  sp.Goal,
			Status:  "pending",
		}
	}
	if err := o.store.CreateShards(ctx, shards); err != nil {
		o.finishWithError(ctx, run, "persist shards: "+err.Error())
		return
	}

	// 签名密钥在拉起任何分片之前解析：解析不出来就别起 k6。
	// 带着空密钥跑，服务端会回一片 401，报告上看起来是「系统不稳定」。
	signEnv, err := secrets.SignerEnv(&run.Spec)
	if err != nil {
		// 分片已经落库了，别让它们停在 pending：界面上「排队中」会让人以为是排队等机器。
		for i := range shards {
			shards[i].Status = "failed"
			shards[i].Error = err.Error()
			_ = o.store.UpdateShard(ctx, &shards[i])
		}
		o.finishWithError(ctx, run, err.Error())
		return
	}

	// 4. 拉起全部分片，先暂停。
	o.setStatus(ctx, run.ID, store.RunProvisioning, "")

	// 分片落点：按每台机器的容量分配，不是轮转。
	// 4 核和 32 核各分到同样多的 VU，弱的那台会先饱和——它的 p95 拖高全局，
	// 报告上却只会写「系统变慢了」。
	o.mu.Lock()
	resolver := o.agentResolver
	targets := append([]AgentTarget(nil), o.agents...)
	o.mu.Unlock()
	if resolver != nil && len(targets) > 0 {
		targets = resolver(ctx, targets)
	}
	shardVUs := make([]int, len(plan.Shards))
	for i, sp := range plan.Shards {
		shardVUs[i] = shardPlanVUs(sp)
	}
	// 需求侧：一个 VU 要花多少带宽与内存。
	// 同场景跑过就先量一遍（响应体多大、每 VU 发多少请求），量不到再退回估算。
	measured := o.lastMeasure(ctx, run.ScenarioID)
	envKB := 0.0
	if v := strings.TrimSpace(os.Getenv("K6P_PLACE_RESP_KB")); v != "" {
		envKB = envFloat("K6P_PLACE_RESP_KB", 0)
	}
	demand, demandNote := resolveDemand(demandInput{
		Spec:       &run.Spec,
		Plan:       plan,
		Measured:   measured,
		EnvRespKB:  envKB,
		MemMBPerVU: envFloat("K6P_PLACE_MEM_PER_VU_MB", 3),
	})
	place := PlaceDemand(shardVUs, targets, demand)
	if len(targets) > 0 {
		o.log().Info("shards placed", "run", run.ID, "shards", len(plan.Shards),
			"placement", PlacementSummaryDemand(place, shardVUs, targets, demand))
		if !demand.Empty() {
			o.log().Info("placement detail", "run", run.ID,
				"detail", PlacementDetail(place, shardVUs, targets, demand),
				"per_vu_bytes", int(demand.BytesPerSecPerVU), "per_vu_mem_mb", demand.MemMBPerVU,
				"source", demandNote)
		}
		for _, ov := range PlacementOverloads(shardVUs, targets, demand) {
			msg := "placement over capacity"
			args := []any{"run", run.ID, "dimension", ov.Dim,
				"want", int(ov.Want), "capacity", int(ov.Cap),
				"hint", "加机器或减小负载，否则弱机会先饱和、数字偏低"}
			if ov.Dim == "vu" {
				// 老字段名保留：有人的告警规则是按 want_vus 配的。
				args = append(args, "want_vus", int(ov.Want), "capacity_vus", int(ov.Cap))
			}
			o.log().Warn(msg, args...)
		}
	}

	handles := make([]ShardHandle, 0, len(plan.Shards))
	startFails := 0
	usedPorts := map[int]bool{}
	for i, sp := range plan.Shards {
		dir := filepath.Join(o.workDir, run.ID, fmt.Sprintf("shard-%02d", i))
		job := Job{
			RunID:      run.ID,
			ShardID:    shards[i].ID,
			Index:      i,
			Script:     res.Script,
			BaseURL:    baseURL,
			Env:        secrets.Merge(sp.Env, signEnv),
			Segment:    sp.Segment,
			SegmentSeq: sp.SegmentSeq,
			Dir:        dir,
			Paused:     true,
		}
		h, agentID, err := o.launch(ctx, place, i, job, targets, usedPorts)
		if err != nil {
			startFails++
			shards[i].Status = "failed"
			shards[i].Error = err.Error()
			_ = o.store.UpdateShard(ctx, &shards[i])
			continue
		}
		shards[i].AgentID = agentID
		shards[i].Status = "starting"
		// 现场落库：控制面要是下一秒被 kill，重启时只能靠这两项找回残留的 k6。
		// 放在 unpause 之前写，覆盖「正在压测时崩溃」这个最要紧的窗口。
		shards[i].PID = h.PID()
		shards[i].ControlAddr = h.ControlAddr()
		now := time.Now().UTC()
		shards[i].StartedAt = &now
		_ = o.store.UpdateShard(ctx, &shards[i])
		handles = append(handles, h)
	}

	ar.mu.Lock()
	ar.handles = handles
	ar.mu.Unlock()

	if len(handles) == 0 {
		o.finishWithError(ctx, run, "all shards failed to start")
		return
	}

	// 5. 就绪屏障：所有分片加载完脚本才允许开跑。
	o.setStatus(ctx, run.ID, store.RunSyncing, "")
	if ok, why := o.waitAllReady(ctx, handles); !ok {
		for _, h := range handles {
			h.Stop(false)
		}
		o.finishWithError(ctx, run, "sync failed: "+why)
		return
	}

	// 6. T0 齐发。
	o.setStatus(ctx, run.ID, store.RunRunning, "")
	if err := o.unpauseTogether(ctx, handles); err != nil {
		for _, h := range handles {
			h.Stop(false)
		}
		o.finishWithError(ctx, run, "unpause: "+err.Error())
		return
	}

	// 7. 盯盘。
	results, abortReason := o.watch(ctx, run, handles, shards)

	// 8. 收尾前把采样 WAL 里剩下的点落库：报告一生成就要能读到完整曲线。
	o.closeWAL(ctx, run.ID)

	// 9. 收尾聚合。
	o.collect(ctx, run, shards, results, startFails, abortReason)
}

// waitAllReady 等所有分片就绪。失败时把第一个错误原文带回去——k6 的
// stderr 是排查启动失败的唯一线索，只回一句「not all shards became ready」
// 等于让人去猜。
func (o *Orchestrator) waitAllReady(ctx context.Context, handles []ShardHandle) (bool, string) {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		fails int
		first string
	)
	for _, h := range handles {
		wg.Add(1)
		go func(h ShardHandle) {
			defer wg.Done()
			if err := h.WaitReady(ctx, 45*time.Second); err != nil {
				mu.Lock()
				fails++
				if first == "" {
					first = err.Error()
				}
				mu.Unlock()
			}
		}(h)
	}
	wg.Wait()
	return fails == 0, first
}

// unpauseTogether 让所有分片在同一时刻开始施压，误差控制在毫秒级。
func (o *Orchestrator) unpauseTogether(ctx context.Context, handles []ShardHandle) error {
	t0 := time.Now().Add(300 * time.Millisecond)

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []string
	)
	for _, h := range handles {
		wg.Add(1)
		go func(h ShardHandle) {
			defer wg.Done()
			if d := time.Until(t0); d > 0 {
				time.Sleep(d)
			}
			if err := h.Unpause(ctx); err != nil {
				mu.Lock()
				errs = append(errs, err.Error())
				mu.Unlock()
			}
		}(h)
	}
	wg.Wait()
	if len(errs) > 0 {
		return fmt.Errorf("%d shards failed to unpause: %s", len(errs), strings.Join(errs, "; "))
	}
	return nil
}

// flushEvery 是采样点从本机文件落进 SQLite 的间隔。
//
// 5 秒是刻意的：采样本身 2 秒一跳，如果每跳都写库，就等于把 SQLite 的写锁
// 和心跳、状态更新放在同一个 2 秒节拍上抢；5 秒一批则一批 10~12 个点，
// 一次事务写完，锁冲突窗口小一个数量级。代价是进程被硬杀时最多丢 5 秒的点，
// 而这 5 秒在重启后由 WAL 重放补回来。
const flushEvery = 5 * time.Second

// recordClientSample 把实时快照先追加进 WAL，再按 flushEvery 批量落库。
//
// 常开：一次 30 分钟的执行也才 900 个点 × 4 条序列，换来的是 soak 判据
// （后段比前段慢多少）和「没有 Prometheus 时也有客户端基线」。
func (o *Orchestrator) recordClientSample(ctx context.Context, runID string, snap *liveSnapshot) {
	ts := snap.At.UnixMilli()
	pts := []store.Sample{
		{RunID: runID, Series: store.SeriesClientRPS, TsMs: ts, Value: snap.RPS, Unit: "req/s"},
		{RunID: runID, Series: store.SeriesClientP95, TsMs: ts, Value: snap.P95, Unit: "ms"},
		{RunID: runID, Series: store.SeriesClientErrorRate, TsMs: ts, Value: snap.ErrorRate, Unit: "ratio"},
		{RunID: runID, Series: store.SeriesClientVUs, TsMs: ts, Value: float64(snap.VUs), Unit: "vu"},
	}

	w := o.walFor(runID)
	if w == nil {
		// 连 WAL 都开不了（磁盘满/权限）时才退回直写，别让采样彻底断掉。
		if err := o.store.AddSamples(ctx, pts); err != nil {
			o.log().Warn("engine: persist client samples", "run", runID, "err", err)
		}
		return
	}
	if err := w.Append(pts); err != nil {
		o.log().Warn("engine: append samples wal", "run", runID, "err", err)
	}

	o.walMu.Lock()
	last := o.walFlush[runID]
	due := time.Since(last) >= flushEvery
	if due {
		o.walFlush[runID] = time.Now()
	}
	o.walMu.Unlock()
	if !due {
		return
	}
	if n, err := w.Flush(ctx, o.store, runID); err != nil {
		// 失败不推进偏移，下一个 5 秒重来；点还在文件里，不会丢。
		o.log().Warn("engine: flush samples wal", "run", runID, "err", err)
	} else if n > 0 {
		o.log().Debug("engine: samples flushed", "run", runID, "points", n)
	}
}

// walFor 拿到（或在首次采样时创建）某次执行的 WAL。
func (o *Orchestrator) walFor(runID string) *SampleWAL {
	o.walMu.Lock()
	defer o.walMu.Unlock()
	if o.wals == nil {
		o.wals = map[string]*SampleWAL{}
		o.walFlush = map[string]time.Time{}
	}
	if w, ok := o.wals[runID]; ok {
		return w
	}
	w, err := OpenSampleWAL(o.workDir, runID)
	if err != nil {
		o.log().Warn("engine: open samples wal", "run", runID, "err", err)
		return nil
	}
	o.wals[runID] = w
	o.walFlush[runID] = time.Now()
	return w
}

// closeWAL 在收尾时把剩下的点落库并关文件。
//
// 落库失败也不删文件：下次启动 ReplaySampleWALs 会把它补进去。
func (o *Orchestrator) closeWAL(ctx context.Context, runID string) {
	o.walMu.Lock()
	w, ok := o.wals[runID]
	delete(o.wals, runID)
	delete(o.walFlush, runID)
	o.walMu.Unlock()
	if !ok || w == nil {
		return
	}
	// 收尾这条日志无条件打：n=0 也是结论（「这批点已经被 5 秒节拍带走了」），
	// 只在 n>0 时打会让「跑完但没日志」和「收尾没执行」看起来一样。
	if n, err := w.Flush(ctx, o.store, runID); err != nil {
		o.log().Warn("engine: final samples flush", "run", runID, "err", err)
	} else {
		o.log().Info("engine: samples flushed at finish", "run", runID, "points", n)
	}
	_ = w.Close()
}

func (o *Orchestrator) log() *slog.Logger {
	if o.logger != nil {
		return o.logger
	}
	return slog.Default()
}

// watch 每 2 秒抓一次实时指标，跑规则判定，直到全部分片退出。
//
// 第二个返回值是熔断原因：非空表示这次执行是被平台主动停掉的。
func (o *Orchestrator) watch(ctx context.Context, run *store.Run, handles []ShardHandle, shards []store.Shard) ([]*Result, string) {
	results := make([]*Result, len(handles))
	var wg sync.WaitGroup
	for i, h := range handles {
		wg.Add(1)
		go func(i int, h ShardHandle) {
			defer wg.Done()
			results[i] = h.Wait()
		}(i, h)
	}
	allDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(allDone)
	}()

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	var prevP95 float64
	seen := map[string]bool{}
	highErrorTicks := 0

	// 熔断看的是最近一个窗口，不是累计值。累计错误率一旦抬起来就再也降不下去，
	// 用它熔断会让一次已经恢复的执行被一路判死。
	var prevReq int64
	var prevFailed float64
	abortHits := 0
	abortReason := ""

	for {
		select {
		case <-allDone:
			// 收尾补一个点：短于一个节拍（2s）的执行，ticker 一次都没跳，
			// 报告里有数字、回放却是空曲线。补最后这一帧，至少留下终点。
			if snap := o.snapshotAll(ctx, handles); snap != nil {
				o.recordClientSample(ctx, run.ID, snap)
			}
			return results, abortReason

		case <-ctx.Done():
			for _, h := range handles {
				h.Stop(true)
			}
			select {
			case <-allDone:
			case <-time.After(15 * time.Second):
			}
			return results, abortReason

		case <-ticker.C:
			snap := o.snapshotAll(ctx, handles)
			if snap == nil {
				continue
			}
			o.publish(run.ID, EventMetric, snap)
			// 客户端点也落库，和服务端采样放在同一根时间轴上，事后才能对齐。
			o.recordClientSample(ctx, run.ID, snap)

			// 规则一：压测机打不满目标速率，本轮数据不可信。
			if snap.DroppedIterations > 0 && !seen["dropped"] {
				seen["dropped"] = true
				o.insight(ctx, run.ID, store.InsightDropped, "warn",
					"压测机未达到目标速率",
					fmt.Sprintf("dropped_iterations=%d，说明预分配 VU 不足或压测机已饱和，结论可信度降低", snap.DroppedIterations), 0)
			}

			// 规则二：错误率持续高位。
			if snap.ErrorRate > 0.05 {
				highErrorTicks++
				if highErrorTicks == 3 && !seen["error"] {
					seen["error"] = true
					o.insight(ctx, run.ID, store.InsightErrorSpike, "error",
						"错误率持续超过 5%",
						fmt.Sprintf("最近 6 秒错误率 %.2f%%，建议检查被测服务日志与依赖状态", snap.ErrorRate*100), 0)
				}
			} else {
				highErrorTicks = 0
			}

			// 规则三：p95 突增，标记容量拐点。
			if prevP95 > 0 && snap.P95 > prevP95*2 && snap.P95 > 100 && !seen["break"] {
				seen["break"] = true
				o.insight(ctx, run.ID, store.InsightCapacityBreak, "warn",
					"检测到性能拐点",
					fmt.Sprintf("p95 从 %.0fms 跃升到 %.0fms（当前 %d VUs，%.0f RPS）",
						prevP95, snap.P95, snap.VUs, snap.RPS), 0)
			}
			if snap.P95 > 0 {
				prevP95 = snap.P95
			}

			// 规则四：自动熔断。窗口内的真实错误率与 p95 任一越线且连续命中，
			// 主动 graceful stop，别拿生产服务做破坏性试验。
			if run.Spec.AbortActive() && abortReason == "" {
				failed := snap.ErrorRate * float64(snap.Requests)
				dReq := snap.Requests - prevReq
				dFailed := failed - prevFailed
				prevReq, prevFailed = snap.Requests, failed

				cfg := run.Spec.Abort
				hit := ""
				if dReq >= cfg.MinRequests {
					winRate := 0.0
					if dReq > 0 {
						winRate = dFailed / float64(dReq)
					}
					if cfg.ErrorRate > 0 && winRate >= cfg.ErrorRate {
						hit = fmt.Sprintf("窗口错误率 %.2f%% ≥ %.2f%%", winRate*100, cfg.ErrorRate*100)
					}
					if cfg.P95 > 0 && snap.P95 >= cfg.P95 {
						hit = fmt.Sprintf("p95 %.0fms ≥ %.0fms", snap.P95, cfg.P95)
					}
				}
				if hit == "" {
					abortHits = 0
				} else {
					abortHits++
				}
				if abortHits >= cfg.Consecutive {
					abortReason = fmt.Sprintf("自动熔断：连续 %d 个采样窗口命中（%s）", abortHits, hit)
					o.insight(ctx, run.ID, store.InsightAbort, "error", "自动熔断，主动停止施压",
						fmt.Sprintf("%s；停止时 %d VUs、%.0f req/s", abortReason, snap.VUs, snap.RPS), 0)
					o.publish(run.ID, EventInsight, map[string]any{"type": store.InsightAbort, "reason": abortReason})
					for _, h := range handles {
						h.Stop(true)
					}
				}
			}
		}
	}
}

// liveSnapshot 是聚合后的实时快照。
type liveSnapshot struct {
	At                time.Time `json:"at"`
	Requests          int64     `json:"requests"`
	RPS               float64   `json:"rps"`
	VUs               int       `json:"vus"`
	P95               float64   `json:"p95"`
	ErrorRate         float64   `json:"errorRate"`
	DroppedIterations int64     `json:"droppedIterations"`
}

func (o *Orchestrator) snapshotAll(ctx context.Context, handles []ShardHandle) *liveSnapshot {
	agg := &liveSnapshot{At: time.Now()}
	var failed float64
	got := false

	for _, h := range handles {
		s, err := h.Snapshot(ctx)
		if err != nil {
			continue
		}
		got = true
		agg.Requests += s.Requests
		agg.RPS += s.RPS
		agg.VUs += s.VUs
		agg.DroppedIterations += s.DroppedIterations
		if s.P95 > agg.P95 {
			agg.P95 = s.P95 // 实时只做趋势，最终值以合并结果为准
		}
		failed += s.ErrorRate * float64(s.Requests)
	}
	if !got {
		return nil
	}
	if agg.Requests > 0 {
		agg.ErrorRate = failed / float64(agg.Requests)
	}
	return agg
}

func (o *Orchestrator) collect(ctx context.Context, run *store.Run, shards []store.Shard, results []*Result, startFails int, abortReason string) {
	summaries := make([]*metrics.Summary, 0, len(results))
	missing := make([]string, 0)
	okCount := 0

	for i, r := range results {
		if r == nil {
			continue
		}
		idx := i
		if idx < len(shards) {
			s := &shards[idx]
			ended := r.EndedAt.UTC()
			s.EndedAt = &ended
			s.ExitCode = r.ExitCode
			switch {
			case r.ExitCode == 0 && len(r.Summary) > 0:
				s.Status = "passed"
			case len(r.Summary) > 0:
				s.Status = "threshold_failed"
			default:
				s.Status = "failed"
				// 优先用编排层拿到的错误：Agent 重启、连不上、进程起不来这类情况
				// k6 根本没机会写 stderr，只落 stderr 会留下一片空白，看的人无从下手。
				if r.Err != nil {
					s.Error = truncate(r.Err.Error(), 500)
				} else {
					s.Error = truncate(r.Stderr, 500)
				}
			}
			s.SummaryJSON = string(r.Summary)
			_ = o.store.UpdateShard(ctx, s)

			if len(r.Summary) == 0 {
				missing = append(missing, s.ID)
				continue
			}
		}

		summary, err := metrics.ParseSummary(r.Summary)
		if err != nil {
			if idx < len(shards) {
				missing = append(missing, shards[idx].ID)
			}
			continue
		}
		summaries = append(summaries, summary)
		okCount++
	}

	stepIDs := make([]string, 0, len(run.Spec.Flow))
	for _, s := range run.Spec.Flow {
		stepIDs = append(stepIDs, s.ID)
	}

	agg := metrics.Merge(summaries, missing, stepIDs)
	ths := effectiveThresholds(run)
	thResults := metrics.EvaluateThresholds(ths, agg)
	conclusion := metrics.Conclusion(thResults, agg)

	_ = o.store.SetRunConclusion(ctx, run.ID, conclusion, okCount+startFails)

	// 把每个 threshold 的结论也写成洞察，报告里能直接看到哪条没过。
	for _, tr := range thResults {
		if tr.Passed {
			continue
		}
		o.insight(ctx, run.ID, store.InsightConfig, "warn",
			fmt.Sprintf("阈值未达标：%s %s %s %g", tr.Metric, tr.Stat, tr.Op, tr.Value),
			fmt.Sprintf("实际值 %.2f%s", tr.Actual, suffix(tr.Note)), 0)
	}

	if len(summaries) == 0 {
		// 熔断时 k6 可能来不及写 summary：这是主动停的结果，不该报成执行失败。
		if abortReason != "" {
			msg := abortReason + "；分片未产出摘要，指标不完整"
			_ = o.store.SetRunStatus(ctx, run.ID, store.RunAborted, msg)
			o.publish(run.ID, EventDone, map[string]any{
				"status":     string(store.RunAborted),
				"conclusion": conclusion,
				"error":      msg,
				"aggregate":  agg,
				"thresholds": thResults,
			})
			o.fireFinish(ctx, run.ID)
			return
		}
		msg := "no shard produced a summary"
		// 一个摘要都没拿到时，把第一个分片的真实原因带到执行级错误上：
		// 只写「没有摘要」等于什么都没说，用户得自己去翻分片才知道发生了什么。
		for _, s := range shards {
			if s.Status == "failed" && s.Error != "" {
				msg += ": " + s.Error
				break
			}
		}
		o.finishWithError(ctx, run, msg)
		return
	}

	status := store.RunCompleted
	errMsg := ""
	if len(missing) > 0 {
		errMsg = fmt.Sprintf("%d/%d shards missing summary", len(missing), len(shards))
	}
	// 熔断是终态，别把原因埋在 missing 里：报告和列表都要一眼看到为什么停。
	if abortReason != "" {
		status = store.RunAborted
		if errMsg != "" {
			errMsg = abortReason + "；" + errMsg
		} else {
			errMsg = abortReason
		}
	}
	_ = o.store.SetRunStatus(ctx, run.ID, status, errMsg)
	o.publish(run.ID, EventDone, map[string]any{
		"status":     string(status),
		"conclusion": conclusion,
		"aggregate":  agg,
		"thresholds": thResults,
	})
	o.fireFinish(ctx, run.ID)
}

func suffix(note string) string {
	if note == "" {
		return ""
	}
	return "（" + note + "）"
}

// effectiveThresholds 把 SLO 转成 threshold：SLO 是简化写法，thresholds 是完整写法。
func effectiveThresholds(run *store.Run) []model.Threshold {
	return run.Spec.EffectiveThresholds()
}

func (o *Orchestrator) setStatus(ctx context.Context, runID string, status store.RunStatus, errMsg string) {
	if err := o.store.SetRunStatus(ctx, runID, status, errMsg); err != nil {
		return
	}
	o.publish(runID, EventStatus, map[string]any{"status": string(status)})
}

func (o *Orchestrator) finishWithError(ctx context.Context, run *store.Run, msg string) {
	_ = o.store.SetRunConclusion(ctx, run.ID, store.ConclusionDoubtful, 0)
	_ = o.store.SetRunStatus(ctx, run.ID, store.RunFailed, msg)
	o.publish(run.ID, EventDone, map[string]any{
		"status":     string(store.RunFailed),
		"conclusion": store.ConclusionDoubtful,
		"error":      msg,
	})
	o.fireFinish(ctx, run.ID)
}

func (o *Orchestrator) insight(ctx context.Context, runID, typ, severity, title, detail string, offset int) {
	in := &store.Insight{
		RunID: runID, Type: typ, Severity: severity,
		Title: title, Detail: detail, OffsetSec: offset,
	}
	_ = o.store.AddInsight(ctx, in)
	o.publish(runID, EventInsight, in)
}

func (o *Orchestrator) publish(runID, typ string, data any) {
	o.bus.Publish(Event{RunID: runID, Type: typ, At: time.Now(), Data: data})
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// ResolveBaseURL 解析 target.baseUrl。
//
// 场景里写的是 ${env.BASE_URL}，实际值来自平台配置：
// 先查 K6P_BASE_URL，再查 BASE_URL，避免把域名写死进场景。
func ResolveBaseURL(spec *model.Spec) (string, error) {
	raw := spec.Target.BaseURL
	if spec.Target.Override != "" {
		return spec.Target.Override, nil
	}
	if !strings.HasPrefix(raw, "${env.") {
		return raw, nil
	}
	name := strings.TrimSuffix(strings.TrimPrefix(raw, "${env."), "}")
	if v := os.Getenv("K6P_" + name); v != "" {
		return v, nil
	}
	if v := os.Getenv(name); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("environment variable %s is not set (spec.target.baseUrl references %s)", name, raw)
}

// shardPlanVUs 取一个分片计划的 VU 规模，用于放置时按容量分配。
//
// 迭代型 executor 靠 execution-segment 切分，每个分片的 VU 数相同，取 1 即可（等权）。
func shardPlanVUs(sp Shard) int {
	for _, k := range []string{EnvVUs, EnvPreVUs, EnvMaxVUs} {
		if v, ok := sp.Env[k]; ok {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				return n
			}
		}
	}
	return 1
}

func sumInts(v []int) int {
	n := 0
	for _, x := range v {
		n += x
	}
	return n
}

func totalCapacity(targets []AgentTarget) int {
	n := 0
	for _, t := range targets {
		n += t.CapacityVUs()
	}
	return n
}

// clampShards 定下这次执行真正切几片。
//
// 两个上限：平台的 max-shards，以及「每个分片至少 1 个 VU」。
// 后者是被 2 VU / 4 片那次真实失败逼出来的：有两片分到 0 个 VU，
// k6 报「the number of VUs must be more than 0」并以 104 退出，
// 整次执行判 failed——但发起人只是多填了个分片数，不是压测失败。
func clampShards(want, plannedVUs, maxShards int) int {
	if want <= 0 {
		want = 1
	}
	if maxShards > 0 && want > maxShards {
		want = maxShards
	}
	if plannedVUs > 0 && want > plannedVUs {
		want = plannedVUs
	}
	if want <= 0 {
		want = 1
	}
	return want
}

// placeDemand 估算「一个 VU 每秒吃掉多少带宽、占多少内存」。
//
// 三个来源，从准到糙：
//   - 每个 VU 的 RPS：arrival-rate 场景有显式 rate，直接除；有实测就用实测；
//     constant-vus 且从没跑过只能假设 1 次/秒；
//   - 响应体大小：同场景上一次已完成执行的 data_received / http_reqs 就是实测值；
//     显式配了 K6P_PLACE_RESP_KB 时以配置为准（人要覆盖一个估错的历史执行）；
//     两者都没有才用默认 10KB（和 EstimateCapacity 同一个口径）；
//   - 每个 VU 的内存：只能给默认 3MB（k6 跑简单链路的经验值），
//     可用 K6P_PLACE_MEM_PER_VU_MB 覆盖——内存占多少和脚本复杂度强相关，量不出来。
//
// 乘 2 是因为一条请求的字节数要算两遍：请求头出去、响应体回来。
func placeDemand(spec *model.Spec, plan *Plan) Demand {
	d, _ := resolveDemand(demandInput{
		Spec:       spec,
		Plan:       plan,
		EnvRespKB:  envFloat("K6P_PLACE_RESP_KB", 0),
		MemMBPerVU: envFloat("K6P_PLACE_MEM_PER_VU_MB", 3),
	})
	return d
}

func envFloat(key string, def float64) float64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 {
		return def
	}
	return f
}
