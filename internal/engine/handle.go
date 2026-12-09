package engine

import (
	"context"
	"time"
)

// ShardHandle 是一个运行中的分片。
//
// 本地 k6 进程（Handle）与远程 Agent 上的分片（RemoteHandle）实现同一套操作，
// 编排器因此不需要关心分片落在哪台机器上。
type ShardHandle interface {
	// PID 返回 k6 进程号，远程分片返回 Agent 上报的进程号。
	PID() int
	// ControlAddr 返回可以停掉这个分片的控制地址，落库供崩溃恢复使用：
	// 本地是 k6 的 HTTP 控制端口，远程是 Agent 上该分片的作业地址。
	ControlAddr() string
	// WaitReady 等 k6 控制端口可用（脚本已加载完）。
	WaitReady(ctx context.Context, timeout time.Duration) error
	// Unpause 解除暂停，开始施压。
	Unpause(ctx context.Context) error
	// Snapshot 读一次实时指标。
	Snapshot(ctx context.Context) (*Snapshot, error)
	// Stop 停止分片，graceful 时先让 k6 吐完 summary。
	Stop(graceful bool)
	// Wait 阻塞到分片结束并返回结果。
	Wait() *Result
	// Done 在分片结束时关闭。
	Done() <-chan struct{}
}

// Launcher 负责把分片放到某个地方执行。
type Launcher interface {
	Launch(ctx context.Context, job Job) (ShardHandle, error)
}

// 编译期断言：Runner 满足 Launcher。
var _ Launcher = (*Runner)(nil)

// Launch 实现 Launcher 接口。
func (r *Runner) Launch(ctx context.Context, job Job) (ShardHandle, error) {
	return r.Start(ctx, job)
}
