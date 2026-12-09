package store

import (
	"time"

	"github.com/arayte-xu/k6p/pkg/model"
)

// RunStatus 是执行状态机的状态，见设计文档 §5.5。
type RunStatus string

// 状态机取值。终态不可再迁移。
const (
	RunPending      RunStatus = "pending"
	RunQueued       RunStatus = "queued"
	RunProvisioning RunStatus = "provisioning"
	RunSyncing      RunStatus = "syncing"
	RunRunning      RunStatus = "running"
	RunCompleted    RunStatus = "completed"
	RunFailed       RunStatus = "failed"
	RunSyncFailed   RunStatus = "sync_failed"
	RunAborted      RunStatus = "aborted"
	RunOrphaned     RunStatus = "orphaned"
)

// Terminal 判断是否终态。
func (s RunStatus) Terminal() bool {
	switch s {
	case RunCompleted, RunFailed, RunSyncFailed, RunAborted, RunOrphaned:
		return true
	}
	return false
}

// 结论取值。doubtful 表示数据缺失或压测机自身成为瓶颈，结论不可信。
const (
	ConclusionPass     = "pass"
	ConclusionFail     = "fail"
	ConclusionDoubtful = "doubtful"
)

// Scenario 是一个可复用的压测场景。
type Scenario struct {
	ID          string
	ProjectID   string
	Name        string
	Spec        model.Spec
	SpecVersion int
	Mode        string
	Tags        map[string]string
	CreatedAt   time.Time
	UpdatedAt   time.Time

	// RevisionActor / RevisionNote 只用于写修订记录，不落在 scenario 表里：
	// 场景要有「谁在什么时候改成什么样」，而归属信息属于修订，不属于脚本本身。
	RevisionActor string
	RevisionNote  string
}

// Run 是一次执行。Spec 是发起时的快照，改场景不影响历史执行。
type Run struct {
	ID            string
	ScenarioID    string
	ScenarioName  string
	Spec          model.Spec
	Status        RunStatus
	Mode          string
	Env           string
	PlannedVUs    int
	PlannedRPS    int
	AgentCount    int
	Conclusion    string
	BaselineRunID string
	TriggeredBy   string
	// Actor 是发起的这个人（X-K6P-Actor / CLI -requester / 调度器）。
	// 它和 TriggeredBy 不是一回事：TriggeredBy 说「怎么发起的」，Actor 说「谁」。
	Actor string
	// ProjectID 是这次执行算在哪个项目头上，从场景继承（场景改了项目，旧执行不变）。
	// 按项目配额靠它：一个团队占满平台时，被挡的应该是这个团队。
	ProjectID string
	// Shards 是发起时要的分片数。排队中的执行还没建分片，重启后要靠它把队拉起来。
	Shards    int
	Error     string
	CreatedAt time.Time
	StartedAt *time.Time
	EndedAt   *time.Time
}

// Schedule 是一条定时执行规则：某场景按 cron 表达式定期跑一次。
//
// NextRunAt 是算好的绝对时刻，不是每次现算：调度循环只回答「谁过期了」，
// 表达式解析和时区换算都发生在写入的那一刻，出错也是当场能看见的 400。
type Schedule struct {
	ID           string
	ScenarioID   string
	ScenarioName string // 列表展示用，落库时不存，读的时候 join 出来
	ProjectID    string // 同理：从场景 join 出来，可见性隔离按它判定
	Cron         string
	Shards       int
	BaseURL      string
	TriggeredBy  string
	Enabled      bool
	LastRunAt    *time.Time
	NextRunAt    *time.Time
	CreatedAt    time.Time
}

// Shard 是一个执行分片，对应一台 Agent 上的一个 k6 进程。
type Shard struct {
	ID          string
	RunID       string
	Seq         int
	AgentID     string
	Segment     string
	Target      string
	Status      string
	ExitCode    int
	SummaryJSON string
	Error       string
	StartedAt   *time.Time
	EndedAt     *time.Time
	// PID 与 ControlAddr 是崩溃恢复用的现场：控制面进程被杀时 k6 子进程不会跟着退，
	// 重启后要靠这两项把残留进程找回来停掉。
	PID         int
	ControlAddr string
}

// Agent 是压测机上的守护进程。
type Agent struct {
	ID            string
	Hostname      string
	Labels        map[string]string
	CPUCores      int
	MemMB         int
	NetMbps       int
	MaxVU         int
	K6Versions    []string
	Status        string
	LastHeartbeat time.Time
	RegisteredAt  time.Time
}

// Online 判断心跳是否在有效期（15s 超时，设计文档 §5.5）。
func (a Agent) Online(now time.Time) bool {
	return now.Sub(a.LastHeartbeat) < 15*time.Second
}

// Insight 是执行过程中自动识别的事件（拐点、错误突增、客户端瓶颈）。
type Insight struct {
	ID        string
	RunID     string
	Type      string
	Severity  string
	Title     string
	Detail    string
	OffsetSec int
	CreatedAt time.Time
}

// 洞察类型。
const (
	InsightCapacityBreak = "capacity_break"
	InsightErrorSpike    = "error_spike"
	InsightClientBottle  = "client_bottleneck"
	InsightDropped       = "dropped_iterations"
	InsightConfig        = "config"
	// InsightAbort 是自动熔断留下的记录：为什么中途停了，比停在哪个请求上更有价值。
	InsightAbort = "auto_abort"
	// InsightRecovered 是控制面重启后对残留执行的追认，severity=warn。
	InsightRecovered = "recovered"
)

// Audit 是一条审计记录。
type Audit struct {
	ID        string
	Actor     string
	Action    string
	Target    string
	Detail    string
	IP        string
	CreatedAt time.Time
}

// Sample 是时间线上的一个点。客户端与服务端指标共用这个结构。
type Sample struct {
	RunID  string
	Series string
	TsMs   int64
	Value  float64
	Unit   string
}

// 客户端侧保留的序列名。带 client. 前缀，和 Prometheus 指标区分开。
const (
	SeriesClientRPS       = "client.rps"
	SeriesClientP95       = "client.p95"
	SeriesClientErrorRate = "client.error_rate"
	SeriesClientVUs       = "client.vus"
)
