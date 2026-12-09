package api

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/arayte-xu/k6p/internal/store"
)

// 项目目录：把「哪套系统」从字符串标签变成一个能查、能统计、能改名的对象。
//
// 它本身不是权限边界：成员与可见性在 tenant.go / members.go 里，
// 那两层用 project_member 表判定「谁能看见这个项目」，这里只管项目本体与用量。
// 这一层解决的问题是「项目列表在哪」：没有目录时，拼错一个 projectId 就凭空多出一个项目，
// 而且没有任何地方能看出「checkout 有 3 个场景、今天跑了 12 次」。

type projectRequest struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// projectView 是列表里的一行：项目本体 + 当前用量。
type projectView struct {
	store.Project
	Scenarios  int `json:"scenarios"`
	Runs       int `json:"runs"`
	Active     int `json:"active"`
	Today      int `json:"today"`
	MaxActive  int `json:"maxActive"`
	MaxDaily   int `json:"maxDaily"`
	UnderQuota bool `json:"underQuota"` // 是否配了按项目配额（0 表示不限，前端别画成 0/0）
}

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListProjects(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	t, ok := s.identity(w, r)
	if !ok {
		return
	}
	set, all := s.visibleProjects(r.Context(), t)
	out := make([]projectView, 0, len(list))
	for _, p := range list {
		// 严格模式下「我进不去」的项目不列：连「有这个名字」都不该透露。
		if !all && !set[p.ID] {
			continue
		}
		out = append(out, s.projectUsageView(r, p))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) projectUsageView(r *http.Request, p store.Project) projectView {
	ctx := r.Context()
	v := projectView{Project: p}
	v.Scenarios, _ = s.store.CountScenariosByProject(ctx, p.ID)
	v.Runs, _ = s.store.CountRunsByProject(ctx, p.ID)
	v.Active, _ = s.store.CountActiveRunsByProject(ctx, p.ID)
	v.Today, _ = s.store.CountRunsSinceByProject(ctx, p.ID, todayStart(time.Now()))
	v.MaxActive = s.quota.MaxActivePerProject
	v.MaxDaily = s.quota.MaxDailyPerProject
	v.UnderQuota = v.MaxActive > 0 || v.MaxDaily > 0
	return v
}

func (s *Server) getProject(w http.ResponseWriter, r *http.Request) {
	p, err := s.store.GetProject(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "project not found")
		return
	}
	if _, ok := s.guard(w, r, p.ID, "view"); !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.projectUsageView(r, *p))
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	var req projectRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	if req.ID == "" {
		writeErr(w, http.StatusBadRequest, "id is required")
		return
	}
	if err := validProjectID(req.ID); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// 名字缺省用 id：界面上有个「新建项目」按钮，只填 id 就该能用。
	p := &store.Project{ID: req.ID, Name: req.Name, Description: req.Description}
	if err := s.store.CreateProject(r.Context(), p); err != nil {
		if errors.Is(err, store.ErrExists) {
			writeErr(w, http.StatusConflict, "项目 "+req.ID+" 已存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 建的人就是 owner：否则严格模式下新项目一个成员都没有，
	// 谁也没资格把第一个人加进去，项目等于建了个空壳。
	if t, ok := s.identity(w, r); ok && t.Strict && t.Actor != "anonymous" {
		m := &store.Member{ProjectID: p.ID, Actor: t.Actor, Role: store.RoleOwner}
		if err := s.store.AddMember(r.Context(), m); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.audit(r, "project.create", p.ID, p.Name)
	writeJSON(w, http.StatusCreated, s.projectUsageView(r, *p))
}

func (s *Server) updateProject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "project not found")
		return
	}
	// 改名与简介只有 owner 能改：viewer 不该能改掉别人看到的项目名。
	if _, ok := s.guard(w, r, id, "admin"); !ok {
		return
	}
	var req projectRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	if req.Name != "" {
		existing.Name = req.Name
	}
	existing.Description = req.Description
	if err := s.store.UpdateProject(r.Context(), existing); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "project.update", id, existing.Name)
	writeJSON(w, http.StatusOK, s.projectUsageView(r, *existing))
}

// deleteProject 只删空项目。
//
// 有场景或执行引用时不许删：场景的 projectId 是字符串，删了目录那条引用就变成孤儿，
// 下次它一被引用又自动建回来——删了等于没删，还多了一段没人知道的历史。
func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == store.DefaultProjectID {
		writeErr(w, http.StatusConflict, "default 是默认归属，不能删除")
		return
	}
	if _, ok := s.guard(w, r, id, "admin"); !ok {
		return
	}
	scenarios, _ := s.store.CountScenariosByProject(r.Context(), id)
	runs, _ := s.store.CountRunsByProject(r.Context(), id)
	if scenarios > 0 || runs > 0 {
		writeErr(w, http.StatusConflict,
			fmt.Sprintf("项目 %s 还有 %d 个场景、%d 条执行，先清空再删", id, scenarios, runs))
		return
	}
	if err := s.store.DeleteProject(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "project not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "project.delete", id, "")
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

// validProjectID 限制 id 的字符集：它会出现在 URL 里、日志里、告警文案里，
// 「项目 checkout 已经有 1 个执行在跑」这种句子里夹一个带空格的 id 会读不通。
func validProjectID(id string) error {
	if len(id) > 64 {
		return errors.New("项目 id 太长（最多 64 个字符）")
	}
	for _, c := range id {
		ok := c == '-' || c == '_' || c == '.' ||
			('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9')
		if !ok {
			return errors.New("项目 id 只能用字母、数字、- _ .")
		}
	}
	return nil
}

// todayStart 当天零点（本地时区）。
//
// 和 quota 里的日配额用同一个口径：都是「自然日」，不是「最近 24 小时」。
func todayStart(now time.Time) time.Time {
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
}
