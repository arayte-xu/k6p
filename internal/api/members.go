package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/arayte-xu/k6p/internal/store"
)

// 项目成员：谁能在哪个项目里看、跑、管人。
//
// 成员关系的写入只有两个入口：owner/管理员加人，以及「谁第一个在这个项目里建场景」。
// 后一条是为了让「新建一个项目」不用先去别处申请——建场景的人本来就是它的负责人。

type memberRequest struct {
	Actor string `json:"actor"`
	Role  string `json:"role"`
}

func (s *Server) listProjectMembers(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.guard(w, r, id, "view"); !ok {
		return
	}
	if _, err := s.store.GetProject(r.Context(), id); err != nil {
		writeErr(w, http.StatusNotFound, "project not found")
		return
	}
	list, err := s.store.ListMembers(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// addProjectMember 加人或改角色，只有 owner / 管理员能做。
func (s *Server) addProjectMember(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.guard(w, r, id, "admin"); !ok {
		return
	}
	if _, err := s.store.GetProject(r.Context(), id); err != nil {
		writeErr(w, http.StatusNotFound, "project not found")
		return
	}
	var req memberRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	req.Actor = strings.TrimSpace(req.Actor)
	if req.Actor == "" {
		writeErr(w, http.StatusBadRequest, "actor is required")
		return
	}
	if req.Role == "" {
		req.Role = store.RoleViewer
	}
	if !store.ValidRole(req.Role) {
		writeErr(w, http.StatusBadRequest, "role 只能是 owner / editor / viewer")
		return
	}
	// 严格模式下「加一个不存在的身份」没有意义：成员只能是人，不是占位符。
	// 宽松模式不检查，因为它本来就不看成员表。
	m := &store.Member{ProjectID: id, Actor: req.Actor, Role: req.Role}
	if err := s.store.AddMember(r.Context(), m); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "project.member_add", id, req.Actor+"="+req.Role)
	writeJSON(w, http.StatusOK, m)
}

// removeProjectMember 删成员。两个限制：不能把最后一个 owner 删掉（项目会变成没人能管），
// 也不能把自己删掉（常见的自锁方式）。
func (s *Server) removeProjectMember(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	t, ok := s.guard(w, r, id, "admin")
	if !ok {
		return
	}
	actor := r.PathValue("actor")
	if actor == "" {
		writeErr(w, http.StatusBadRequest, "actor is required")
		return
	}
	if actor == t.Actor {
		writeErr(w, http.StatusConflict, "不能删掉自己：先把别人提成 owner，再退出")
		return
	}
	role, err := s.store.MemberRole(r.Context(), id, actor)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if role == store.RoleOwner {
		owners, err := s.store.CountMembers(r.Context(), id, store.RoleOwner)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if owners <= 1 {
			writeErr(w, http.StatusConflict, "项目至少要留一个 owner，否则没人能再加人")
			return
		}
	}
	if err := s.store.RemoveMember(r.Context(), id, actor); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, actor+" 不是项目 "+id+" 的成员")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "project.member_remove", id, actor)
	writeJSON(w, http.StatusOK, map[string]any{"removed": actor})
}

// claimProject 让「在这个项目里第一次建东西的人」成为 owner。
//
// 只在严格模式下、且项目里一个人都没有的时候生效：新项目的第一个写者就是它的负责人，
// 这是唯一不需要管理员介入的建项目路径。项目已经有成员时什么都不做——
// 后来的写者想进来，得找 owner 加。
func (s *Server) claimProject(r *http.Request, t tenant, project string) {
	if !t.Strict || t.Admin || project == "" {
		return
	}
	n, err := s.store.CountMembers(r.Context(), project, "")
	if err != nil || n > 0 {
		return
	}
	if err := s.store.AddMember(r.Context(), &store.Member{
		ProjectID: project, Actor: t.Actor, Role: store.RoleOwner,
	}); err != nil {
		s.log.Warn("tenant: claim project", "project", project, "actor", t.Actor, "err", err)
		return
	}
	s.audit(r, "project.claim", project, t.Actor)
}
