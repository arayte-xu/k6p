package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/arayte-xu/k6p/internal/cron"
	"github.com/arayte-xu/k6p/internal/store"
)

// ---------------------------------------------------------------- schedules

type scheduleRequest struct {
	ScenarioID  string `json:"scenarioId"`
	Cron        string `json:"cron"`
	Shards      int    `json:"shards"`
	BaseURL     string `json:"baseUrl"`
	TriggeredBy string `json:"triggeredBy"`
	Enabled     *bool  `json:"enabled"`
}

func (s *Server) listSchedules(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListSchedules(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if list == nil {
		list = []store.Schedule{}
	}
	t, ok := s.identity(w, r)
	if !ok {
		return
	}
	set, all := s.visibleProjects(r.Context(), t)
	list = filterByProject(list, set, all, func(sch store.Schedule) string { return sch.ProjectID })
	writeJSON(w, http.StatusOK, list)
}

// createSchedule 建一条定时规则。
//
// 三道拦：表达式必须能算出下一次；场景必须存在；**生产目标直接拒**——
// 定时任务没有人可以在每次触发前审批，而「双人复核」的前提就是有人在场。
func (s *Server) createSchedule(w http.ResponseWriter, r *http.Request) {
	var req scheduleRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	if req.ScenarioID == "" {
		writeErr(w, http.StatusBadRequest, "scenarioId is required")
		return
	}
	sc, err := s.store.GetScenario(r.Context(), req.ScenarioID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "scenario not found")
		return
	}
	if _, ok := s.guard(w, r, sc.ProjectID, "edit"); !ok {
		return
	}
	expr, err := cron.Parse(req.Cron)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.policy.IsProdTarget(&sc.Spec) {
		s.audit(r, "schedule.rejected", sc.ID, "reason=prod-target cron="+req.Cron)
		writeErr(w, http.StatusBadRequest, "定时执行不能指向生产目标：触发时没有人在场审批，请改用人工发起")
		return
	}
	next, err := expr.Next(time.Now())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	triggeredBy := req.TriggeredBy
	if triggeredBy == "" && (s.tenant.Strict || s.auth.Enabled) {
		// 定时规则到点时没有人在场，谁是「那个人」只能记在规则上：
		// 严格模式下它是判权依据，开了账号体系后它也必须是登录身份，不能自报。
		triggeredBy = s.tenantOf(r).Actor
	}
	sch := &store.Schedule{
		ScenarioID:  sc.ID,
		Cron:        expr.String(),
		Shards:      req.Shards,
		BaseURL:     req.BaseURL,
		TriggeredBy: defaultStr(triggeredBy, "schedule"),
		Enabled:     enabled,
		NextRunAt:   &next,
	}
	if err := s.store.CreateSchedule(r.Context(), sch); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "schedule.create", sch.ID, "scenario="+sc.ID+" cron="+expr.String())
	writeJSON(w, http.StatusCreated, sch)
}

// updateSchedule 改表达式 / 分片 / 目标覆盖 / 开关。
func (s *Server) updateSchedule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cur, err := s.store.GetSchedule(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "schedule not found")
		return
	}
	if _, ok := s.guard(w, r, cur.ProjectID, "edit"); !ok {
		return
	}
	var req scheduleRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}

	expr, err := cron.Parse(defaultStr(req.Cron, cur.Cron))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	next, err := expr.Next(time.Now())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Shards > 0 {
		cur.Shards = req.Shards
	}
	if req.BaseURL != "" {
		cur.BaseURL = req.BaseURL
	}
	if req.TriggeredBy != "" {
		cur.TriggeredBy = req.TriggeredBy
	}
	if req.Enabled != nil {
		cur.Enabled = *req.Enabled
	}
	cur.Cron = expr.String()
	cur.NextRunAt = &next
	if err := s.store.UpdateSchedule(r.Context(), cur); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "schedule.update", cur.ID, fmt.Sprintf("cron=%s enabled=%v", cur.Cron, cur.Enabled))
	writeJSON(w, http.StatusOK, cur)
}

func (s *Server) deleteSchedule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if cur, err := s.store.GetSchedule(r.Context(), id); err == nil {
		if _, ok := s.guard(w, r, cur.ProjectID, "edit"); !ok {
			return
		}
	}
	if err := s.store.DeleteSchedule(r.Context(), id); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "schedule.delete", id, "")
	w.WriteHeader(http.StatusNoContent)
}

// tickSchedules 触发所有到点的规则，返回这次起了几条。
//
// 关键决定：**触发失败也要推进下一次**。否则一个总是被配额挡下的任务会每 30 秒重试一次，
// 把审计表刷满、把日志淹掉；下一次机会本来就在表达式里，不需要用重试去抢。
func (s *Server) tickSchedules(ctx context.Context, now time.Time) (started, failed int) {
	due, err := s.store.DueSchedules(ctx, now)
	if err != nil {
		s.log.Warn("schedule: list due", "err", err)
		return 0, 0
	}
	for _, sch := range due {
		expr, perr := cron.Parse(sch.Cron)
		if perr != nil {
			// 表达式是入库时校验过的，走到这里说明库里被人手改过：停掉它，别一直刷。
			s.log.Warn("schedule: bad cron in store", "id", sch.ID, "cron", sch.Cron, "err", perr)
			sch.Enabled = false
			_ = s.store.UpdateSchedule(ctx, &sch)
			continue
		}
		next, nerr := expr.Next(now)
		if nerr != nil {
			_ = s.store.DeleteSchedule(ctx, sch.ID)
			continue
		}

		// 归属算在「规则创建者」头上：按人配额若按 schedule:<id> 记，
		// 一个人建 N 条规则就凭空多出 N 份人均额度——排队那条路就白设了。
		// 只有老数据里 TriggeredBy 还是 ui/scheduler 时，才退回按规则记。
		// 审计仍然按 schedule:<id> 记，见下面的 auditAs。
		actor := strings.TrimSpace(sch.TriggeredBy)
		if actor == "" || actor == "ui" || actor == "scheduler" || actor == "schedule" {
			actor = "schedule:" + sch.ID
		}
		run, status, rerr := s.startScenarioRun(ctx, startRunRequest{
			ScenarioID:  sch.ScenarioID,
			Shards:      sch.Shards,
			BaseURL:     sch.BaseURL,
			TriggeredBy: sch.TriggeredBy,
			Actor:       actor,
		})
		if rerr != nil {
			failed++
			s.auditAs(ctx, "schedule:"+sch.ID, "scheduler", "schedule.run_failed", sch.ScenarioID,
				fmt.Sprintf("status=%d %s", status, rerr.Error()))
			s.log.Warn("schedule: start failed", "id", sch.ID, "scenario", sch.ScenarioID, "err", rerr)
		} else {
			started++
			s.auditAs(ctx, "schedule:"+sch.ID, "scheduler", "schedule.ran", run.ID,
				"scenario="+sch.ScenarioID+" cron="+sch.Cron)
		}
		if err := s.store.MarkScheduleRan(ctx, sch.ID, now, next); err != nil {
			s.log.Warn("schedule: mark ran", "id", sch.ID, "err", err)
		}
	}
	return started, failed
}

// StartScheduler 起后台调度循环。interval 决定「最多晚多久触发」，
// 默认 20 秒：定时压测不需要秒级准点，但也不能晚到下一分钟。
func (s *Server) StartScheduler(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 20 * time.Second
	}
	go func() {
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case t := <-tick.C:
				s.tickSchedules(ctx, t)
			}
		}
	}()
}
