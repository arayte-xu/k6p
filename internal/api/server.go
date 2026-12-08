// Package api 提供 k6p 的 HTTP 接口与内嵌控制台。
package api

import (
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/arayte-xu/k6p/internal/ai"
	"github.com/arayte-xu/k6p/internal/engine"
	"github.com/arayte-xu/k6p/internal/store"
	"github.com/arayte-xu/k6p/web"
)

// Server 是 HTTP 服务。
type Server struct {
	store     *store.Store
	orch      *engine.Orchestrator
	ai        *ai.Client
	version   string
	k6Version string
	startedAt time.Time
	log       *slog.Logger
}

// New 组装 API 服务。
func New(st *store.Store, orch *engine.Orchestrator, version, k6Version string, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{
		store:     st,
		orch:      orch,
		ai:        ai.NewFromEnv(),
		version:   version,
		k6Version: k6Version,
		startedAt: time.Now(),
		log:       log,
	}
}

// Handler 返回带中间件的路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /api/v1/stats", s.stats)

	mux.HandleFunc("GET /api/v1/scenarios", s.listScenarios)
	mux.HandleFunc("POST /api/v1/scenarios", s.createScenario)
	mux.HandleFunc("GET /api/v1/scenarios/{id}", s.getScenario)
	mux.HandleFunc("PUT /api/v1/scenarios/{id}", s.updateScenario)
	mux.HandleFunc("DELETE /api/v1/scenarios/{id}", s.deleteScenario)
	mux.HandleFunc("POST /api/v1/scenarios/{id}/compile", s.compileScenario)
	mux.HandleFunc("POST /api/v1/scenarios/{id}/validate", s.validateScenario)
	mux.HandleFunc("POST /api/v1/validate", s.validateSpecBody)
	mux.HandleFunc("POST /api/v1/compile", s.compileSpecBody)

	mux.HandleFunc("POST /api/v1/runs", s.startRun)
	mux.HandleFunc("GET /api/v1/runs", s.listRuns)
	mux.HandleFunc("GET /api/v1/runs/{id}", s.getRun)
	mux.HandleFunc("POST /api/v1/runs/{id}/stop", s.stopRun)
	mux.HandleFunc("GET /api/v1/runs/{id}/report", s.getReport)
	mux.HandleFunc("GET /api/v1/runs/{id}/stream", s.stream)

	mux.HandleFunc("GET /api/v1/agents", s.listAgents)
	mux.HandleFunc("POST /api/v1/estimate", s.estimate)
	mux.HandleFunc("GET /api/v1/audit", s.listAudit)

	// AI 能力
	mux.HandleFunc("GET /api/v1/ai/status", s.aiStatus)
	mux.HandleFunc("POST /api/v1/ai/spec", s.aiGenerateSpec)
	mux.HandleFunc("POST /api/v1/runs/{id}/analyze", s.analyzeRun)

	// Agent 侧接口
	mux.HandleFunc("POST /agent/v1/heartbeat", s.agentHeartbeat)

	// 控制台静态资源
	mux.Handle("/", s.staticHandler())

	return s.withMiddleware(mux)
}

func (s *Server) withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.log.Error("panic", "path", r.URL.Path, "recover", rec)
				writeErr(w, http.StatusInternalServerError, "internal error")
			}
		}()

		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, PATCH, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		start := time.Now()
		next.ServeHTTP(w, r)
		if !strings.HasPrefix(r.URL.Path, "/api/v1/runs/") || !strings.HasSuffix(r.URL.Path, "/stream") {
			s.log.Debug("http", "method", r.Method, "path", r.URL.Path, "dur", time.Since(start).String())
		}
	})
}

func (s *Server) staticHandler() http.Handler {
	sub, err := fs.Sub(web.FS, ".")
	if err != nil {
		return http.NotFoundHandler()
	}
	fileServer := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 单页应用：未知路径一律回 index.html，让前端路由接管
		if r.URL.Path != "/" {
			if f, err := sub.Open(strings.TrimPrefix(r.URL.Path, "/")); err == nil {
				_ = f.Close()
			} else {
				r.URL.Path = "/"
			}
		}
		fileServer.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------- helpers

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func (s *Server) audit(r *http.Request, action, target, detail string) {
	_ = s.store.AddAudit(r.Context(), &store.Audit{
		Actor:  actorOf(r),
		Action: action,
		Target: target,
		Detail: detail,
		IP:     clientIP(r),
	})
}

func actorOf(r *http.Request) string {
	if v := r.Header.Get("X-K6P-Actor"); v != "" {
		return v
	}
	return "anonymous"
}

func clientIP(r *http.Request) string {
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		return strings.Split(v, ",")[0]
	}
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	return host
}