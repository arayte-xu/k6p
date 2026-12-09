package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/arayte-xu/k6p/internal/specdiff"
	"github.com/arayte-xu/k6p/internal/store"
)

// 场景修订的读接口。
//
// 写路径在 store（CreateScenario / UpdateScenario 同一个事务里落快照），
// 这里只负责「列出来」和「把两版之间的差异算给人看」。

// revisionView 是列表里的一行。不带 spec 正文：一个改过 200 次的场景，
// 列表里塞 200 份脚本既没人看，也把响应撑到几百 KB。
type revisionView struct {
	Rev       int               `json:"rev"`
	Name      string            `json:"name"`
	Actor     string            `json:"actor"`
	Note      string            `json:"note,omitempty"`
	CreatedAt string            `json:"createdAt"`
	Changes   []specdiff.Change `json:"changes,omitempty"`
	Summary   string            `json:"summary"`
}

// listScenarioRevisions 列出某场景的所有修订，新的在前。
//
// 每行的 changes 是「这一版相对上一版」的差异——列表页想知道「这次改了多少」，
// 而不是「一共改了多少」。所以第一版（rev=1）永远是「无变化」：它是起点。
func (s *Server) listScenarioRevisions(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sc, err := s.store.GetScenario(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "scenario not found")
		return
	}
	if _, ok := s.guard(w, r, sc.ProjectID, "view"); !ok {
		return
	}
	revs, err := s.store.ListScenarioRevisions(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	out := make([]revisionView, 0, len(revs))
	for _, rev := range revs {
		v := revisionView{
			Rev:       rev.Rev,
			Name:      rev.Name,
			Actor:     rev.Actor,
			Note:      rev.Note,
			CreatedAt: rev.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		}
		if prev, err := s.store.GetScenarioRevision(r.Context(), id, rev.Rev-1); err == nil {
			cur, err := s.store.GetScenarioRevision(r.Context(), id, rev.Rev)
			if err == nil {
				v.Changes = specdiff.Diff(specOf(prev), specOf(cur))
				v.Summary = specdiff.Summary(v.Changes)
			}
		}
		if v.Summary == "" {
			v.Summary = "起点"
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"scenarioId": id, "revisions": out})
}

// getScenarioRevision 取某一版的全文与差异。
func (s *Server) getScenarioRevision(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rev, err := strconv.Atoi(r.PathValue("rev"))
	if err != nil || rev < 1 {
		writeErr(w, http.StatusBadRequest, "rev must be a positive integer")
		return
	}
	cur, err := s.store.GetScenarioRevision(r.Context(), id, rev)
	if err != nil {
		if errors.Is(err, store.ErrRevisionNotFound) {
			writeErr(w, http.StatusNotFound, "revision not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	body := map[string]any{"revision": cur, "changes": []specdiff.Change{}}
	if prev, err := s.store.GetScenarioRevision(r.Context(), id, rev-1); err == nil {
		body["changes"] = specdiff.Diff(specOf(prev), specOf(cur))
	}
	writeJSON(w, http.StatusOK, body)
}

// specOf 把修订的 spec 摊成 any，交给 diff 做通用的结构比对。
//
// 走一遍 JSON 是故意的：diff 只看「序列化之后的形状」，
// 这样它不需要了解 model.Spec 的字段，模型加字段也不必改 diff。
func specOf(r *store.ScenarioRevision) any {
	b, err := json.Marshal(r.Spec)
	if err != nil {
		return map[string]any{}
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return map[string]any{}
	}
	return v
}
