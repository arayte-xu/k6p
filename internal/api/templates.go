package api

import (
	"net/http"

	"github.com/arayte-xu/k6p/internal/templates"
)

// templateItem 是列表项：不带完整 spec，省得一个请求搬回六份场景。
type templateItem struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Summary string   `json:"summary"`
	Tags    []string `json:"tags"`
	Mode    string   `json:"mode"`
	Steps   int      `json:"steps"`
}

// listTemplates 列出内置模板。模板编译在二进制里，所以这个接口永远不会空。
func (s *Server) listTemplates(w http.ResponseWriter, r *http.Request) {
	all, err := templates.Load()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]templateItem, 0, len(all))
	for _, t := range all {
		out = append(out, templateItem{
			ID: t.ID, Name: t.Name, Summary: t.Summary,
			Tags: t.Tags, Mode: string(t.Mode), Steps: t.Steps,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// getTemplate 返回完整 spec，控制台拿到之后改个名字和地址就能直接建场景。
func (s *Server) getTemplate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	t, ok := templates.Get(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "template not found: "+id)
		return
	}
	writeJSON(w, http.StatusOK, t)
}
