package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/arayte-xu/k6p/internal/compiler"
	"github.com/arayte-xu/k6p/internal/dryrun"
	"github.com/arayte-xu/k6p/internal/engine"
	"github.com/arayte-xu/k6p/internal/policy"
	"github.com/arayte-xu/k6p/internal/preflight"
	"github.com/arayte-xu/k6p/internal/quota"
	"github.com/arayte-xu/k6p/internal/report"
	"github.com/arayte-xu/k6p/internal/store"
	"github.com/arayte-xu/k6p/pkg/model"
)

// ---------------------------------------------------------------- basic

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"version":    s.version,
		"k6":         s.k6Version,
		"time":       time.Now().UTC(),
		"uptimeSec":  int(time.Since(s.startedAt).Seconds()),
		"activeRuns": s.orch.Active(),
	})
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	stats, err := s.store.Stats(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	stats["activeRuns"] = s.orch.Active()
	writeJSON(w, http.StatusOK, stats)
}

// ---------------------------------------------------------------- scenarios

type scenarioRequest struct {
	Name string            `json:"name"`
	Spec model.Spec        `json:"spec"`
	Tags map[string]string `json:"tags,omitempty"`
	// ProjectID 决定这个场景的执行算在谁头上。不填就是 default——
	// 单团队部署不该被要求先想清楚多租户。
	ProjectID string `json:"projectId,omitempty"`
	// Note 是这次保存的一句话说明，进修订记录。只对 update 有意义。
	Note string `json:"note,omitempty"`
}

func (s *Server) listScenarios(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListScenarios(r.Context(), 200)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 严格模式下「看不见」比「点了 403」更好：列表里根本不该出现别人的项目。
	t, ok := s.identity(w, r)
	if !ok {
		return
	}
	set, all := s.visibleProjects(r.Context(), t)
	list = filterByProject(list, set, all, func(sc store.Scenario) string { return sc.ProjectID })
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) createScenario(w http.ResponseWriter, r *http.Request) {
	var req scenarioRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	if req.Name == "" {
		req.Name = req.Spec.Name
	}
	if req.Name == "" {
		writeErr(w, http.StatusBadRequest, "name is required")
		return
	}

	if err := compiler.Validate(&req.Spec); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// 建场景时就挡住元数据地址，别等到发起时才报错。
	if err := policy.GuardTarget(&req.Spec); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Spec.Normalize()

	sc := &store.Scenario{Name: req.Name, Spec: req.Spec, Tags: req.Tags, Mode: string(req.Spec.Mode),
		ProjectID: defaultStr(req.ProjectID, "default")}
	// 严格模式下「谁第一个在空项目里建场景，谁就是 owner」：这是唯一不需要管理员
	// 介入就能建项目的路径，否则新项目永远没人有资格加第一个成员。
	if t, ok := s.identity(w, r); !ok {
		return
	} else {
		s.claimProject(r, t, sc.ProjectID)
	}
	if _, ok := s.guard(w, r, sc.ProjectID, "edit"); !ok {
		return
	}
	sc.RevisionActor = resolveActor(r, "")
	if sc.Mode == "" {
		sc.Mode = string(model.ModeLoad)
	}
	// 项目是个被引用的标签：第一次出现时先登记进目录，否则「项目」页永远只有 default。
	if err := s.store.EnsureProject(r.Context(), sc.ProjectID); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.store.CreateScenario(r.Context(), sc); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "scenario.create", sc.ID, sc.Name)
	writeJSON(w, http.StatusCreated, sc)
}

func (s *Server) getScenario(w http.ResponseWriter, r *http.Request) {
	sc, err := s.store.GetScenario(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "scenario not found")
		return
	}
	if _, ok := s.guard(w, r, sc.ProjectID, "view"); !ok {
		return
	}
	writeJSON(w, http.StatusOK, sc)
}

func (s *Server) updateScenario(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing, err := s.store.GetScenario(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "scenario not found")
		return
	}
	if _, ok := s.guard(w, r, existing.ProjectID, "edit"); !ok {
		return
	}

	var req scenarioRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	if err := compiler.Validate(&req.Spec); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := policy.GuardTarget(&req.Spec); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Spec.Normalize()

	existing.Name = req.Name
	if existing.Name == "" {
		existing.Name = req.Spec.Name
	}
	existing.Spec = req.Spec
	existing.Tags = req.Tags
	existing.Mode = string(req.Spec.Mode)
	// 谁改的、为什么改：修订记录里这两列比脚本 diff 更常被问起。
	existing.RevisionActor = resolveActor(r, "")
	existing.RevisionNote = req.Note
	if req.ProjectID != "" && req.ProjectID != existing.ProjectID {
		// 把场景搬到另一个项目，等于在那边新写一份：两个项目都得有 edit。
		if _, ok := s.guard(w, r, req.ProjectID, "edit"); !ok {
			return
		}
		existing.ProjectID = req.ProjectID
	}

	if existing.ProjectID != "" {
		if err := s.store.EnsureProject(r.Context(), existing.ProjectID); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if err := s.store.UpdateScenario(r.Context(), existing); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "scenario.update", id, fmt.Sprintf("v%d", existing.SpecVersion))
	writeJSON(w, http.StatusOK, existing)
}

func (s *Server) deleteScenario(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if sc, err := s.store.GetScenario(r.Context(), id); err == nil {
		if _, ok := s.guard(w, r, sc.ProjectID, "edit"); !ok {
			return
		}
	}
	if err := s.store.DeleteScenario(r.Context(), id); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "scenario.delete", id, "")
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

func (s *Server) compileScenario(w http.ResponseWriter, r *http.Request) {
	sc, err := s.store.GetScenario(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "scenario not found")
		return
	}
	if _, ok := s.guard(w, r, sc.ProjectID, "view"); !ok {
		return
	}
	res, err := compiler.CompileSpec(&sc.Spec)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"script": res.Script,
		"hash":   res.Hash,
		"env":    res.Env,
	})
}

func (s *Server) validateScenario(w http.ResponseWriter, r *http.Request) {
	var req scenarioRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}

	res, err := compiler.CompileSpec(&req.Spec)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"valid": false, "error": err.Error()})
		return
	}

	// 顺带把分片计划与容量评估跑一遍，问题在发起前就暴露。
	plan, planErr := engine.BuildPlan(&req.Spec, 1)
	out := map[string]any{
		"valid":      true,
		"scriptHash": res.Hash,
		"script":     res.Script,
	}
	if planErr == nil {
		out["totalVus"] = plan.TotalVUs
		out["totalRps"] = plan.TotalRPS
	}
	writeJSON(w, http.StatusOK, out)
}

// validateSpecBody 校验「还没保存」的 TestSpec，编辑器里点一下就能知道能不能跑。
func (s *Server) validateSpecBody(w http.ResponseWriter, r *http.Request) {
	var spec model.Spec
	if err := decodeJSON(w, r, &spec); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	spec.Normalize()

	res, err := compiler.CompileSpec(&spec)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"valid": false, "error": err.Error()})
		return
	}

	out := map[string]any{
		"valid":      true,
		"script":     res.Script,
		"scriptHash": res.Hash,
	}
	// 目标地址有问题不算语法错误，但要在编辑器里提前警示（发起时会被拒）。
	if err := policy.GuardTarget(&spec); err != nil {
		out["warning"] = err.Error()
	}
	if plan, err := engine.BuildPlan(&spec, 1); err == nil {
		out["totalVus"] = plan.TotalVUs
		out["totalRps"] = plan.TotalRPS
	}
	writeJSON(w, http.StatusOK, out)
}

// preflightSpecBody 是跑前预检：编译、守卫、逐个接口试探、容量。
//
// scenarioId 与 spec 二选一：编辑器里还没保存的场景可以直接传 spec。
// 结果永远是 200——预检的产出是「几条检查项」，不是 HTTP 层面的成败。
func (s *Server) preflightSpec(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ScenarioID string     `json:"scenarioId"`
		Spec       model.Spec `json:"spec"`
		BaseURL    string     `json:"baseUrl"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}

	spec := req.Spec
	if req.ScenarioID != "" {
		sc, err := s.store.GetScenario(r.Context(), req.ScenarioID)
		if err != nil {
			writeErr(w, http.StatusNotFound, "scenario not found")
			return
		}
		spec = sc.Spec
	}
	if spec.Target.BaseURL == "" && req.BaseURL == "" {
		writeErr(w, http.StatusBadRequest, "scenarioId or spec is required")
		return
	}

	list, _ := s.store.ListAgents(r.Context())
	profiles := make([]engine.AgentProfile, 0, len(list))
	for _, a := range list {
		profiles = append(profiles, engine.AgentProfile{
			ID: a.ID, CPUCores: a.CPUCores, NetMbps: a.NetMbps, MaxVU: a.MaxVU,
		})
	}

	res := preflight.Run(r.Context(), &spec, preflight.Options{
		Timeout: 3 * time.Second,
		BaseURL: req.BaseURL,
		Agents:  profiles,
	})
	if req.ScenarioID != "" {
		s.audit(r, "scenario.preflight", req.ScenarioID, "verdict="+res.Verdict)
	}
	writeJSON(w, http.StatusOK, res)
}

// dryrunSpec 对着内置假目标试跑一遍：验证「脚本跑得起来」，不碰真实目标。
//
// 它比 preflight 重（要真起一次 k6），但仍然是秒级；跑不起来通常是没有 k6 或编译失败，
// 这两种情况返回 4xx/5xx，脚本自身的问题放在 200 的结果里。
func (s *Server) dryrunSpec(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ScenarioID string     `json:"scenarioId"`
		Spec       model.Spec `json:"spec"`
		Iterations int        `json:"iterations"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}

	spec := req.Spec
	if req.ScenarioID != "" {
		sc, err := s.store.GetScenario(r.Context(), req.ScenarioID)
		if err != nil {
			writeErr(w, http.StatusNotFound, "scenario not found")
			return
		}
		spec = sc.Spec
	}
	if spec.Target.BaseURL == "" {
		writeErr(w, http.StatusBadRequest, "scenarioId or spec is required")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	res, err := dryrun.Run(ctx, &spec, dryrun.Options{Iterations: req.Iterations, Timeout: 60 * time.Second})
	if err != nil {
		// 没有 k6 是部署问题，不是用户输入问题，单独给 503 让前端能说清楚。
		if strings.Contains(err.Error(), "找不到 k6") {
			writeErr(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.ScenarioID != "" {
		s.audit(r, "scenario.dryrun", req.ScenarioID, fmt.Sprintf("ok=%v exit=%d", res.OK, res.ExitCode))
	}
	writeJSON(w, http.StatusOK, res)
}

// compileSpecBody 只返回编译产物，不落库。
func (s *Server) compileSpecBody(w http.ResponseWriter, r *http.Request) {
	var spec model.Spec
	if err := decodeJSON(w, r, &spec); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	res, err := compiler.CompileSpec(&spec)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"script": res.Script,
		"hash":   res.Hash,
		"env":    res.Env,
	})
}

// ---------------------------------------------------------------- runs

type startRunRequest struct {
	ScenarioID  string `json:"scenarioId"`
	Shards      int    `json:"shards"`
	BaseURL     string `json:"baseUrl"`
	TriggeredBy string `json:"triggeredBy"`
	// Actor 是「谁发起的」。HTTP 入口从 X-K6P-Actor 头取，调度器固定写 scheduler。
	// 它决定执行记录的归属，也决定按人配额算在谁头上。
	Actor string `json:"actor"`
	// 生产目标的审批凭据，只在目标命中生产清单时才需要。
	// 默认要两位不同的人（K6P_PROD_APPROVALS 可调），且发起人不能给自己批。
	Approvers  []string `json:"approvers"`
	ApprovedBy string   `json:"approvedBy"`
	Ticket     string   `json:"ticket"`
	Reason     string   `json:"reason"`

	// Queue 为 true 表示「槽位满了就排队，别直接拒」。
	//
	// 默认 false：配额挡下来是个明确的信号，替所有人改成排队会让「被拒」
	// 这件本该立刻知道的事变成一条静默等待的记录。要排队的调用方自己说。
	Queue bool `json:"queue"`
}

// resolveActor 决定这次发起算在谁头上。
//
// 优先用中间件解析出的身份（登录令牌 → 信任头）；没有时退回 triggeredBy——老调用方
// 习惯把发起人写在 triggeredBy 里（CLI 的 -requester 就是这么传的），直接按
// "anonymous" 处理会让「自己批自己」这类检查在升级后静默失效。
func resolveActor(r *http.Request, triggeredBy string) string {
	if v := strings.TrimSpace(actorOf(r)); v != "" && v != "anonymous" {
		return v
	}
	v := strings.TrimSpace(triggeredBy)
	switch strings.ToLower(v) {
	case "", "ui", "web", "console", "cli", "api", "schedule", "scheduler":
		return "anonymous"
	}
	return v
}

// resolveProject 取「这次算在哪个项目」。头里有就用头的，没有就空——
// 空表示不按项目算账，而不是替你编一个 default（场景自己有 default）。
func resolveProject(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get("X-K6P-Project"))
}

func (s *Server) startRun(w http.ResponseWriter, r *http.Request) {
	var req startRunRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	if req.ScenarioID == "" {
		writeErr(w, http.StatusBadRequest, "scenarioId is required")
		return
	}
	if id := identityOf(r); id.Source == "session" {
		// 登录之后，「谁发起的」由令牌决定，不由 body 决定：
		// 允许 body 里写别人的名字，按人配额和归属就又回到自报了。
		if req.Actor != "" && req.Actor != id.Actor {
			writeErr(w, http.StatusForbidden,
				"actor 只能是当前登录的 "+id.Actor+"：想算在别人头上，让对方自己登录发起")
			return
		}
		req.Actor = id.Actor
	} else if req.Actor == "" {
		req.Actor = resolveActor(r, req.TriggeredBy)
	}

	run, status, err := s.startScenarioRun(r.Context(), req)
	if err != nil {
		// 拒绝也要留痕：谁想在什么场景上跑、被哪一条规则挡下。
		action := "run.denied"
		if status == http.StatusTooManyRequests {
			action = "run.quota_denied"
		}
		s.audit(r, action, req.ScenarioID, err.Error())
		writeErr(w, status, err.Error())
		return
	}
	if status == http.StatusAccepted {
		// 排队和发起是两件事：审计上分开，事后才分得清「这条等了 20 分钟才跑」。
		s.audit(r, "run.queued", run.ID, fmt.Sprintf("scenario=%s reason=%s", run.ScenarioID, run.Error))
		writeJSON(w, http.StatusAccepted, run)
		return
	}
	s.audit(r, "run.start", run.ID, fmt.Sprintf("scenario=%s shards=%d", run.ScenarioID, run.Shards))
	if names := (&policy.Approval{Approvers: req.Approvers, ApprovedBy: req.ApprovedBy}).Names(); len(names) > 0 {
		s.audit(r, "run.approved", run.ID,
			fmt.Sprintf("approvers=%s ticket=%s requester=%s", strings.Join(names, ","), req.Ticket, run.TriggeredBy))
	}
	writeJSON(w, http.StatusCreated, run)
}

// startScenarioRun 是「发起一次执行」的唯一实现：HTTP 入口和定时调度都走这里，
// 于是守卫、生产准入、配额、落库、起编排只有一份代码，不会出现「定时任务绕过了审批」。
//
// 返回的 int 是给 HTTP 层的状态码；调度器只关心是不是 nil。
func (s *Server) startScenarioRun(ctx context.Context, req startRunRequest) (*store.Run, int, error) {
	sc, err := s.store.GetScenario(ctx, req.ScenarioID)
	if err != nil {
		return nil, http.StatusNotFound, fmt.Errorf("scenario not found")
	}

	spec := sc.Spec
	if req.BaseURL != "" {
		spec.Target.Override = req.BaseURL
	}
	if _, err := engine.ResolveBaseURL(&spec); err != nil {
		return nil, http.StatusBadRequest, err
	}

	plan, err := engine.BuildPlan(&spec, max(1, req.Shards))
	if err != nil {
		return nil, http.StatusBadRequest, err
	}

	// 出站目标守卫：元数据地址、链路本地、非 local 环境的回环一律拒绝。
	// 这一层挡手滑，硬边界在压测机的出站规则。
	if err := policy.GuardTarget(&spec); err != nil {
		return nil, http.StatusForbidden, err
	}

	// 生产准入：命中 K6P_PROD_HOSTS 时，必须 spec.allowProdTest + 双人审批同时到。
	// 这里的 requester 必须是「人」，不能用 triggeredBy（那是 ui/cli/schedule）：
	// 双人复核挡的是「同一个人自己批自己」，拿流程名去比永远不相等，等于没挡。
	requester := defaultStr(req.Actor, defaultStr(req.TriggeredBy, "ui"))
	if err := s.policy.CheckTarget(&spec, &policy.Approval{
		Approvers:  req.Approvers,
		ApprovedBy: req.ApprovedBy,
		Ticket:     req.Ticket,
		Reason:     req.Reason,
	}, requester); err != nil {
		return nil, http.StatusForbidden, err
	}

	// 配额：同时进行中的执行数、当天次数、单次 VU。放在建 run 之前，
	// 被挡下的请求不该在库里留下一条 failed 记录——那不是执行失败，是没开始。
	// 项目从场景继承：执行归谁，看场景写在哪个项目下。
	// 不读请求头——否则谁都能把一次 500 VU 的执行记到别人项目头上。
	project := defaultStr(sc.ProjectID, "default")
	// 权限先于配额：不是这个项目的人，连「满了没满」都不该知道。
	// 判定用「人」，配额归属用「桶」：cron 触发时 Actor 是 schedule:<id>，
	// 真正该被判定的是这条规则的创建者。
	subject := requester
	if strings.HasPrefix(requester, "schedule:") {
		subject = defaultStr(req.TriggeredBy, requester)
	}
	if role, ok := s.allowProject(ctx, subject, project, "edit"); !ok {
		who := "不是项目 " + project + " 的成员"
		if role != "" {
			who = "在项目 " + project + " 里是 " + role
		}
		return nil, http.StatusForbidden, fmt.Errorf("%s，不能在这个项目里发起执行", who)
	}
	// 配额检查与落库必须在同一把锁里：分开做的话，两个并发请求都会读到
	// 「还有空位」，然后各插一条，一起越过上限。锁只罩这两步——k6 启动在锁外。
	s.quotaGate.Lock()
	quotaErr := s.checkQuota(ctx, requester, project, plan.TotalVUs)
	if quotaErr == nil {
		run := &store.Run{
			ScenarioID:   sc.ID,
			ScenarioName: sc.Name,
			Spec:         spec,
			Mode:         sc.Mode,
			Env:          spec.Target.Env,
			PlannedVUs:   plan.TotalVUs,
			PlannedRPS:   plan.TotalRPS,
			TriggeredBy:  defaultStr(req.TriggeredBy, "ui"),
			Actor:        requester,
			ProjectID:    project,
			Shards:       shardCount(req.Shards),
		}
		// 默认状态 pending 本身就算「进行中」，所以插进去之后下一个请求
		// 复查配额时就能看见它，不会再放一条进来。
		if err := s.store.CreateRun(ctx, run); err != nil {
			s.quotaGate.Unlock()
			return nil, http.StatusInternalServerError, err
		}
		s.quotaGate.Unlock()

		if err := s.start(run, run.Shards); err != nil {
			_ = s.store.SetRunStatus(ctx, run.ID, store.RunFailed, err.Error())
			return nil, http.StatusConflict, err
		}
		return run, http.StatusCreated, nil
	}
	s.quotaGate.Unlock()

	var ex *quota.Exceeded
	if req.Queue && errors.As(quotaErr, &ex) && queueableKind(ex.Kind) {
		return s.enqueueRun(ctx, req, sc, spec, plan.TotalVUs, plan.TotalRPS, requester, project, quotaErr)
	}
	return nil, http.StatusTooManyRequests, quotaErr
}

// enqueueRun 把一条执行放进队里，而不是拒绝它。
//
// 落库时状态就是 queued，错误字段写的是「为什么在排」——这条记录从此刻起可查、
// 可取消、可以等，和被拒绝（不留记录）是两件事。分片数先存下来：
// 排队时还没建分片，轮到那一刻（哪怕跨了一次重启）得知道当初要几个。
func (s *Server) enqueueRun(ctx context.Context, req startRunRequest, sc *store.Scenario,
	spec model.Spec, vus, rps int, requester, project string, reason error) (*store.Run, int, error) {
	run := &store.Run{
		ScenarioID:   sc.ID,
		ScenarioName: sc.Name,
		Spec:         spec,
		Status:       store.RunQueued,
		Mode:         sc.Mode,
		Env:          spec.Target.Env,
		PlannedVUs:   vus,
		PlannedRPS:   rps,
		TriggeredBy:  defaultStr(req.TriggeredBy, "ui"),
		Actor:        requester,
		ProjectID:    project,
		Shards:       shardCount(req.Shards),
		Error:        "排队中：" + reason.Error(),
	}
	if err := s.store.CreateRun(ctx, run); err != nil {
		return nil, http.StatusInternalServerError, err
	}
	return run, http.StatusAccepted, nil
}

// shardCount 归一化分片数：请求没写就是 2。
func shardCount(n int) int {
	if n <= 0 {
		return 2
	}
	return n
}

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListRuns(r.Context(), r.URL.Query().Get("scenarioId"), 100)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	t, ok := s.identity(w, r)
	if !ok {
		return
	}
	set, all := s.visibleProjects(r.Context(), t)
	list = filterByProject(list, set, all, func(run store.Run) string { return run.ProjectID })
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) getRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "run not found")
		return
	}
	if _, ok := s.guard(w, r, run.ProjectID, "view"); !ok {
		return
	}
	shards, _ := s.store.ListShards(r.Context(), id)
	insights, _ := s.store.ListInsights(r.Context(), id)
	view := map[string]any{
		"run":      run,
		"shards":   shards,
		"insights": insights,
	}
	if q := s.queueView(r.Context(), run); q != nil {
		view["queue"] = q
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) stopRun(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode string `json:"mode"`
	}
	_ = decodeJSON(w, r, &req)
	graceful := req.Mode != "force"

	id := r.PathValue("id")
	if run, err := s.store.GetRun(r.Context(), id); err == nil {
		if _, ok := s.guard(w, r, run.ProjectID, "edit"); !ok {
			return
		}
	}
	// 排队中的执行没有分片可停，走「退出队列」：状态直接到 aborted，
	// 后台扫队时会跳过它，不会轮到又把它拉起来。
	if run, err := s.store.GetRun(r.Context(), id); err == nil && run.Status == store.RunQueued {
		_ = s.store.SetRunStatus(r.Context(), id, store.RunAborted, "排队时被取消")
		s.audit(r, "run.dequeue", id, "取消排队")
		writeJSON(w, http.StatusOK, map[string]any{"stopped": id, "mode": "dequeue"})
		return
	}
	if err := s.orch.Stop(id, graceful); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	s.audit(r, "run.stop", id, req.Mode)
	writeJSON(w, http.StatusOK, map[string]any{"stopped": id, "mode": defaultStr(req.Mode, "graceful")})
}

func (s *Server) getReport(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "run not found")
		return
	}
	if _, ok := s.guard(w, r, run.ProjectID, "view"); !ok {
		return
	}
	shards, err := s.store.ListShards(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	insights, _ := s.store.ListInsights(r.Context(), id)

	// 采样既是服务端观测的来源，也是摘要缺失时重建 KPI 的唯一依据，所以先取。
	samples, _ := s.store.ListSamples(r.Context(), id)
	rep := report.Build(run, shards, insights, report.WithSamples(samples))
	// 服务端观测段：没采到就是 nil，报告里不会出现空壳。
	rep.Observe = report.BuildObserve(samples, run.Spec.Observe)
	rep.Soak = report.BuildSoak(samples, rep.DurationMs)
	rep.ChangePoint = report.BuildChangePoint(samples)
	writeJSON(w, http.StatusOK, rep)
}

// observeSeries 只返回时间线，方便前端单独画图或外部系统取数。
func (s *Server) observeSeries(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "run not found")
		return
	}
	if _, ok := s.guard(w, r, run.ProjectID, "view"); !ok {
		return
	}
	samples, err := s.store.ListSamples(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := report.BuildObserve(samples, run.Spec.Observe)
	if out == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "series": []any{}})
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// scenarioTrend 给出同一场景最近若干次已完成执行的走势。
//
// 只取 completed：aborted / failed 的 p95 只覆盖停止前的一段，混进趋势图会出现假断崖。
func (s *Server) scenarioTrend(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	scn, err := s.store.GetScenario(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "scenario not found")
		return
	}
	if _, ok := s.guard(w, r, scn.ProjectID, "view"); !ok {
		return
	}

	runs, err := s.store.ListRuns(r.Context(), id, 60)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	pts := make([]report.TrendPoint, 0, 20)
	for _, run := range runs {
		if run.Status != store.RunCompleted {
			continue
		}
		shards, err := s.store.ListShards(r.Context(), run.ID)
		if err != nil {
			continue
		}
		samples, _ := s.store.ListSamples(r.Context(), run.ID)
		rep := report.Build(&run, shards, nil, report.WithSamples(samples))
		if rep.Aggregate == nil {
			continue
		}
		pts = append(pts, report.TrendPoint{
			RunID:      run.ID,
			At:         run.StartedAt,
			P95:        rep.Aggregate.Overall.P95,
			P99:        rep.Aggregate.Overall.P99,
			RPS:        rep.Aggregate.RPS,
			ErrorRate:  rep.Aggregate.ErrorRate,
			Conclusion: rep.Conclusion,
			Status:     string(run.Status),
		})
		if len(pts) >= 20 {
			break
		}
	}

	writeJSON(w, http.StatusOK, report.BuildTrend(id, pts))
}

// runTimeline 回放一次执行的客户端时间线。
// 采样是常开的，所以历史执行也能画出 RPS / p95 曲线；没有这个接口，
// 打开一条已结束的执行只会看到一张空白画布。
func (s *Server) runTimeline(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if run, err := s.store.GetRun(r.Context(), id); err == nil {
		if _, ok := s.guard(w, r, run.ProjectID, "view"); !ok {
			return
		}
	}
	samples, err := s.store.ListSamples(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"points": report.BuildTimeline(samples)})
}

// compareRun 把本次执行和同场景上一次已完成的执行放在一起看。
//
// 回归门禁最怕"这次 p95 高一点到底算不算回退"，所以这里直接给出相对基线的
// 变化百分比与是否越过阈值，而不是把两个数字丢给使用者自己比。
func (s *Server) compareRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "run not found")
		return
	}
	if _, ok := s.guard(w, r, run.ProjectID, "view"); !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.comparisonFor(r.Context(), run))
}

// comparisonFor 找同场景上一次已完成的执行作为基线，并算出对比结果。
func (s *Server) comparisonFor(ctx context.Context, run *store.Run) *report.Comparison {
	shards, _ := s.store.ListShards(ctx, run.ID)
	samples, _ := s.store.ListSamples(ctx, run.ID)
	current := report.Build(run, shards, nil, report.WithSamples(samples))

	var base *report.Report
	if run.ScenarioID != "" {
		list, _ := s.store.ListRuns(ctx, run.ScenarioID, 50)
		for i := range list {
			cand := &list[i]
			if cand.ID == run.ID || cand.Status != store.RunCompleted {
				continue
			}
			// 只认时间更早的，避免把"未来"的执行当基线。
			if run.StartedAt != nil && cand.StartedAt != nil && !cand.StartedAt.Before(*run.StartedAt) {
				continue
			}
			bs, _ := s.store.ListShards(ctx, cand.ID)
			base = report.Build(cand, bs, nil)
			break
		}
	}
	return report.Compare(base, current)
}

// exportReport 输出可直接贴进 PR 的 Markdown（?format=json 则回原始报告）。
func (s *Server) exportReport(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "run not found")
		return
	}
	if _, ok := s.guard(w, r, run.ProjectID, "view"); !ok {
		return
	}
	shards, _ := s.store.ListShards(r.Context(), id)
	insights, _ := s.store.ListInsights(r.Context(), id)
	samples, _ := s.store.ListSamples(r.Context(), id)
	rep := report.Build(run, shards, insights, report.WithSamples(samples))
	var timeline []report.TimelinePoint
	if len(samples) > 0 {
		rep.Observe = report.BuildObserve(samples, run.Spec.Observe)
		rep.Soak = report.BuildSoak(samples, rep.DurationMs)
		rep.ChangePoint = report.BuildChangePoint(samples)
		timeline = report.BuildTimeline(samples)
	}

	if r.URL.Query().Get("format") == "json" {
		writeJSON(w, http.StatusOK, rep)
		return
	}

	cmp := s.comparisonFor(r.Context(), run)

	// 离线 HTML：单文件、无外链，发给不看平台的人。
	if r.URL.Query().Get("format") == "html" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.html"`, run.ID))
		_, _ = w.Write([]byte(report.HTML(rep, cmp, timeline)))
		return
	}

	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.md"`, run.ID))
	_, _ = w.Write([]byte(report.Markdown(rep, cmp)))
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("id")
	run, err := s.store.GetRun(r.Context(), runID)
	if err != nil {
		// 以前这里「查不到就当没权限」，照样开一条 200 的流：客户端永远等不到数据，
		// 也不会知道是自己把 ID 写错了。
		writeErr(w, http.StatusNotFound, "run not found")
		return
	}
	// 两条路进来：带票（EventSource，票在签发时已经过 guard）或带正常身份（curl /
	// 控制台里能自定义请求头的场景）。
	if tok := r.URL.Query().Get("ticket"); tok != "" {
		rid, ok := s.redeemStreamTicket(tok)
		if !ok || rid != run.ID {
			writeErr(w, http.StatusUnauthorized, "票据无效或已过期：重新换一张（POST /api/v1/runs/{id}/stream-ticket）")
			return
		}
	} else if _, ok := s.guard(w, r, run.ProjectID, "view"); !ok {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	ch, cancel := s.orch.Bus().Subscribe(runID)
	defer cancel()

	// 先补一个当前状态，避免前端连接晚了看不到任何事件。
	if run, err := s.store.GetRun(r.Context(), runID); err == nil {
		sendSSE(w, engine.Event{
			RunID: runID, Type: engine.EventStatus, At: time.Now(),
			Data: map[string]any{"status": string(run.Status)},
		})
		flusher.Flush()
	}

	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case e, ok := <-ch:
			if !ok {
				return
			}
			sendSSE(w, e)
			flusher.Flush()
			if e.Type == engine.EventDone {
				return
			}
		}
	}
}

func sendSSE(w http.ResponseWriter, e engine.Event) {
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Type, b)
}

// ---------------------------------------------------------------- agents

func (s *Server) listAgents(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListAgents(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := time.Now()
	type agentView struct {
		store.Agent
		Online bool `json:"online"`
	}
	out := make([]agentView, 0, len(list))
	for _, a := range list {
		out = append(out, agentView{Agent: a, Online: a.Online(now)})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) agentHeartbeat(w http.ResponseWriter, r *http.Request) {
	var a store.Agent
	if err := decodeJSON(w, r, &a); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	if a.ID == "" {
		writeErr(w, http.StatusBadRequest, "id is required")
		return
	}
	if err := s.store.UpsertAgent(r.Context(), &a); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------------------------------------------------------------- estimate & audit

func (s *Server) estimate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ScenarioID   string     `json:"scenarioId"`
		Spec         model.Spec `json:"spec"`
		AvgRespBytes float64    `json:"avgRespBytes"`
		KeepAlive    bool       `json:"keepAlive"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}

	spec := req.Spec
	if req.ScenarioID != "" {
		sc, err := s.store.GetScenario(r.Context(), req.ScenarioID)
		if err != nil {
			writeErr(w, http.StatusNotFound, "scenario not found")
			return
		}
		spec = sc.Spec
	}

	list, _ := s.store.ListAgents(r.Context())
	profiles := make([]engine.AgentProfile, 0, len(list))
	for _, a := range list {
		profiles = append(profiles, engine.AgentProfile{
			ID: a.ID, CPUCores: a.CPUCores, NetMbps: a.NetMbps, MaxVU: a.MaxVU,
		})
	}
	if len(profiles) == 0 {
		// 没注册 Agent 时按一台 16C32G / 1Gbps 兜底，让用户至少能看到量级
		profiles = []engine.AgentProfile{{ID: "assumed-16c", CPUCores: 16, NetMbps: 1000}}
	}

	writeJSON(w, http.StatusOK, engine.EstimateCapacity(&spec, profiles, req.AvgRespBytes, req.KeepAlive))
}

func (s *Server) listAudit(w http.ResponseWriter, r *http.Request) {
	// 审计里有所有人的动作、来源 IP 和被操作的 ID，没有项目这一列可分片：
	// 一旦开了隔离或登录，它就不再是「谁都能看的时间线」，只给管理员。
	t, ok := s.identity(w, r)
	if !ok {
		return
	}
	if (t.Strict || s.auth.Enabled) && !t.Admin {
		writeErr(w, http.StatusForbidden, "审计里有所有人的动作与来源 IP，只有管理员能看")
		return
	}
	list, err := s.store.ListAudit(r.Context(), 200)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// quotaUsage 统计一次发起时的用量：全局两项 + 按人两项。
// 统计失败不拦人：配额是保护，不是单点故障——数据库读不出来时宁可放行也不要全站停摆。
func (s *Server) quotaUsage(ctx context.Context, actor, project string, vus int) quota.Usage {
	active, _ := s.store.ListActiveRuns(ctx)
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	todayRuns, _ := s.store.CountRunsSince(ctx, today)

	u := quota.Usage{Active: len(active), Today: todayRuns, VUs: vus, Actor: actor, Project: project}
	if project != "" {
		u.ProjectActive, _ = s.store.CountActiveRunsByProject(ctx, project)
		u.ProjectToday, _ = s.store.CountRunsSinceByProject(ctx, project, today)
	}
	if actor != "" {
		u.ActorActive, _ = s.store.CountActiveRunsByActor(ctx, actor)
		u.ActorToday, _ = s.store.CountRunsSinceByActor(ctx, actor, today)
	}
	return u
}

// checkQuota 统计当前用量并交给 quota.Limits 判定。
func (s *Server) checkQuota(ctx context.Context, actor, project string, vus int) error {
	if s.quota == (quota.Limits{}) {
		return nil
	}
	return s.quota.Check(s.quotaUsage(ctx, actor, project, vus))
}

// quotaSnapshot 给前端一份「当前用量 + 上限」。上限为 0 表示不限。
// actor 非空时额外给「我的」两项：全局还剩多少是一回事，我还能不能再跑是另一回事。
func (s *Server) quotaSnapshot(ctx context.Context, actor, project string) map[string]any {
	u := s.quotaUsage(ctx, actor, project, 0)
	out := map[string]any{
		"active":    u.Active,
		"maxActive": s.quota.MaxActive,
		"today":     u.Today,
		"maxDaily":  s.quota.MaxDaily,
		"maxVUs":    s.quota.MaxVUs,
		"perUser":   s.quota.Scoped(),

		"perProject": s.quota.ProjectScoped(),
	}
	if project != "" {
		out["project"] = project
		out["projectUsage"] = map[string]any{
			"active":    u.ProjectActive,
			"maxActive": s.quota.MaxActivePerProject,
			"today":     u.ProjectToday,
			"maxDaily":  s.quota.MaxDailyPerProject,
		}
	}
	if actor != "" {
		out["actor"] = actor
		out["mine"] = map[string]any{
			"active":    u.ActorActive,
			"maxActive": s.quota.MaxActivePerActor,
			"today":     u.ActorToday,
			"maxDaily":  s.quota.MaxDailyPerActor,
		}
	}
	return out
}

// getPolicy 把当前生效的准入策略告诉前端，方便在界面上提示「生产保护已开启」。
func (s *Server) getPolicy(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"prodHosts":       s.policy.ProdHosts,
		"prodGuardActive": len(s.policy.ProdHosts) > 0,
		// 前端据此提示「还需要几个审批人」，别让人填一个就被拒。
		"prodApprovals": s.policy.ProdApprovals,
		// 配额现状给首页显示「进行中 1/4 · 今日 3/20」。
		"quota": s.quotaSnapshot(r.Context(), actorOf(r), resolveProject(r)),
		// 保留期按天给，0 表示永久保留；前端只在这条开了的时候显示。
		"retention": map[string]int{
			"runs":    int(s.retention.Runs.Hours() / 24),
			"samples": int(s.retention.Samples.Hours() / 24),
			"audit":   int(s.retention.Audit.Hours() / 24),
		},
		"apiAuth":   s.apiToken != "",
		"agentAuth": s.agentTok != "",
	})
}

// ---------------------------------------------------------------- ai

func (s *Server) aiStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"available": s.ai.Available(),
		"model":     s.ai.Model,
		"baseUrl":   s.ai.BaseURL,
	})
}

// aiGenerateSpec 把一句自然语言需求变成可编译的 TestSpec。
// 产物仍要经过编译器校验，模型说能跑不算数。
func (s *Server) aiGenerateSpec(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Prompt  string `json:"prompt"`
		BaseURL string `json:"baseUrl"`
		Name    string `json:"name"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	if req.Prompt == "" {
		writeErr(w, http.StatusBadRequest, "prompt is required")
		return
	}
	if !s.ai.Available() {
		writeErr(w, http.StatusNotImplemented, "AI 未启用：请设置 K6P_AI_KEY（可选 K6P_AI_BASE_URL / K6P_AI_MODEL）")
		return
	}

	spec, raw, err := s.ai.GenerateSpec(r.Context(), req.Prompt, req.BaseURL)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if req.Name != "" {
		spec.Name = req.Name
	}

	s.audit(r, "ai.spec", "", req.Prompt)
	writeJSON(w, http.StatusOK, map[string]any{
		"spec": spec,
		"raw":  raw,
	})
}

// analyzeRun 让模型解读一次执行。只喂聚合数字，不给原始样本，
// 也不允许它改判定。
func (s *Server) analyzeRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "run not found")
		return
	}
	if _, ok := s.guard(w, r, run.ProjectID, "view"); !ok {
		return
	}
	shards, _ := s.store.ListShards(r.Context(), id)
	samples, _ := s.store.ListSamples(r.Context(), id)
	rep := report.Build(run, shards, nil, report.WithSamples(samples))

	if !s.ai.Available() {
		writeErr(w, http.StatusNotImplemented, "AI 未启用：请设置 K6P_AI_KEY")
		return
	}

	agg := rep.Aggregate
	summary := map[string]any{
		"结论":    rep.Conclusion,
		"说明":    rep.Headline,
		"模式":    rep.Mode,
		"请求总数":  agg.Requests,
		"平均RPS": agg.RPS,
		"错误率":   agg.ErrorRate,
		"p50":   agg.Overall.P50,
		"p95":   agg.Overall.P95,
		"p99":   agg.Overall.P99,
		"分片有数据": fmt.Sprintf("%d/%d", agg.ShardsOK, agg.Shards),
		"丢弃迭代":  agg.DroppedIterations,
		"阈值":    rep.Thresholds,
		"接口":    rep.Steps,
	}

	text, err := s.ai.Analyze(r.Context(), summary)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	s.audit(r, "run.analyze", id, "")
	writeJSON(w, http.StatusOK, map[string]any{
		"analysis":   text,
		"conclusion": rep.Conclusion,
	})
}

// ---------------------------------------------------------------- misc

func defaultStr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}
