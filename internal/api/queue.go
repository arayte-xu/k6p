package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/arayte-xu/k6p/internal/quota"
	"github.com/arayte-xu/k6p/internal/store"
)

// QueueOptions 控制「配额满了先排队」的两个时间参数。
type QueueOptions struct {
	// Tick 是扫队间隔：多久看一眼有没有人该轮到。
	Tick time.Duration
	// MaxWait 是排队上限，超过就放弃并说明原因；0 表示不限。
	MaxWait time.Duration
}

// DefaultQueueOptions 是默认节拍：2 秒扫一次队，最多等 30 分钟。
//
// 节拍不求快：队列的意义是「槽位一空就接上」，2 秒的滞后对一次几十秒的压测
// 可以忽略，而每秒扫库换不来任何东西。
func DefaultQueueOptions() QueueOptions {
	return QueueOptions{Tick: 2 * time.Second, MaxWait: 30 * time.Minute}
}

// SetQueue 覆盖排队参数，必须在 RunQueue 之前调用。
func (s *Server) SetQueue(opt QueueOptions) {
	if opt.Tick <= 0 {
		opt.Tick = 2 * time.Second
	}
	if opt.MaxWait < 0 {
		opt.MaxWait = 0
	}
	s.queue = opt
}

// queueableKind 判断这次配额不足是不是「等一会儿会好」。
//
// 只有并发槽位类值得排：active / project_active / user_active——它们会随着别的执行
// 结束而空出来。daily 是今天的次数，排队排到明天才变好；vus 是这一次要得太多，
// 等多久都还是那么多。这两类排队等于骗人，所以直接拒。
func queueableKind(kind string) bool {
	switch kind {
	case "active", "project_active", "user_active":
		return true
	}
	return false
}

// RunQueue 起一个后台循环按顺序把排队中的执行拉起来，ctx 结束即退出。
func (s *Server) RunQueue(ctx context.Context) {
	tick := s.queue.Tick
	if tick <= 0 {
		tick = 2 * time.Second
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			started, aborted := s.dispatchQueue(ctx)
			if started+aborted > 0 {
				s.log.Info("queue: dispatched", "started", started, "aborted", aborted)
			}
		}
	}
}

// dispatchQueue 扫一遍队：能起的起，等不到的放弃。
//
// 顺序是「先来先跑」，但不做严格队头阻塞：队头如果只是被自己项目的配额挡着，
// 后面别的项目的执行照样可以起——让一个占满的项目把整条队拖死，是最容易被骂的那种公平。
func (s *Server) dispatchQueue(ctx context.Context) (started, aborted int) {
	queued, err := s.store.ListQueuedRuns(ctx, 100)
	if err != nil {
		s.log.Warn("queue: list", "err", err)
		return 0, 0
	}
	if len(queued) == 0 {
		return 0, 0
	}
	maxWait := s.queue.MaxWait
	now := time.Now()

	for i := range queued {
		run := &queued[i]
		waited := now.Sub(run.CreatedAt)

		if maxWait > 0 && waited > maxWait {
			msg := fmt.Sprintf("排队 %s 仍没轮到（%s），本次放弃；想让它等到就调大 -queue-max-wait",
				shortDur(waited), s.queueBlockReason(ctx, run))
			_ = s.store.SetRunStatus(ctx, run.ID, store.RunAborted, msg)
			s.auditAs(ctx, run.Actor, "queue", "run.queue_timeout", run.ID, msg)
			aborted++
			continue
		}

		if err := s.checkQuota(ctx, run.Actor, run.ProjectID, run.PlannedVUs); err != nil {
			var ex *quota.Exceeded
			if errors.As(err, &ex) && queueableKind(ex.Kind) {
				// 槽位还没空出来。不看这一条之后的队尾也一样挡着——
				// 但别的项目可能空着，所以继续看下一条，而不是 break。
				continue
			}
			// daily / vus 这类「排队也不会变好」的限制在半路出现了（有人调小了上限，
			// 或者今天次数用光了）：说清楚原因结束，别让它一直躺在队里。
			msg := "排队期间配额规则变得更严，已经不可能轮到：" + err.Error()
			_ = s.store.SetRunStatus(ctx, run.ID, store.RunAborted, msg)
			s.auditAs(ctx, run.Actor, "queue", "run.queue_timeout", run.ID, msg)
			aborted++
			continue
		}

		// 先把「排队中」那句原因清掉，再交给编排：状态从 queued 直接翻到 provisioning，
		// 中间不该留一段「已开始但还写着排队」的记录。
		if err := s.store.SetRunStatus(ctx, run.ID, store.RunQueued, ""); err != nil {
			s.log.Warn("queue: clear reason", "run", run.ID, "err", err)
			continue
		}
		if err := s.start(run, run.Shards); err != nil {
			_ = s.store.SetRunStatus(ctx, run.ID, store.RunFailed, "排队轮到但起不来："+err.Error())
			s.auditAs(ctx, run.Actor, "queue", "run.queue_failed", run.ID, err.Error())
			continue
		}
		s.auditAs(ctx, run.Actor, "queue", "run.queue_started", run.ID,
			fmt.Sprintf("排队 %s 后轮到，分片 %d", shortDur(waited), run.Shards))
		started++
	}
	return started, aborted
}

// queueBlockReason 用一句人话说明「现在为什么轮不到」。
func (s *Server) queueBlockReason(ctx context.Context, run *store.Run) string {
	u := s.quotaUsage(ctx, run.Actor, run.ProjectID, run.PlannedVUs)
	switch {
	case s.quota.MaxActive > 0:
		return fmt.Sprintf("在跑 %d/%d", u.Active, s.quota.MaxActive)
	case s.quota.MaxActivePerProject > 0:
		return fmt.Sprintf("项目 %s 在跑 %d/%d", run.ProjectID, u.ProjectActive, s.quota.MaxActivePerProject)
	case s.quota.MaxActivePerActor > 0:
		return fmt.Sprintf("%s 在跑 %d/%d", run.Actor, u.ActorActive, s.quota.MaxActivePerActor)
	}
	return "槽位一直被占着"
}

// queueView 给控制台一份「排在哪儿、等了多久、还要等多久」。
//
// 只对排队中的执行返回内容：跑起来之后这些字段就没有意义了，
// 返回一堆 0 会让人以为是「排到了第一名」。
func (s *Server) queueView(ctx context.Context, run *store.Run) map[string]any {
	if run.Status != store.RunQueued {
		return nil
	}
	ahead, err := s.store.CountQueuedAhead(ctx, run.ID)
	if err != nil {
		s.log.Warn("queue: position", "run", run.ID, "err", err)
	}
	u := s.quotaUsage(ctx, run.Actor, run.ProjectID, run.PlannedVUs)
	out := map[string]any{
		"position":   ahead + 1,
		"ahead":      ahead,
		"waitedSec":  int(time.Since(run.CreatedAt).Seconds()),
		"active":     u.Active,
		"maxActive":  s.quota.MaxActive,
		"blocked":    s.queueBlockReason(ctx, run),
		"tickSec":    int(s.queue.Tick.Seconds()),
		"maxWaitSec": int(s.queue.MaxWait.Seconds()),
	}
	if s.quota.MaxActivePerProject > 0 {
		out["projectActive"] = u.ProjectActive
		out["maxProjectActive"] = s.quota.MaxActivePerProject
	}
	if s.quota.MaxActivePerActor > 0 {
		out["actorActive"] = u.ActorActive
		out["maxActorActive"] = s.quota.MaxActivePerActor
	}
	return out
}

// shortDur 把「等了多久」说成人话：1m20s 而不是 1.3333333m。
func shortDur(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return d.Round(time.Second).String()
}
