// Package api 提供 k6p 的 HTTP 接口与内嵌控制台。
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/arayte-xu/k6p/internal/ai"
	"github.com/arayte-xu/k6p/internal/engine"
	"github.com/arayte-xu/k6p/internal/policy"
	"github.com/arayte-xu/k6p/internal/quota"
	"github.com/arayte-xu/k6p/internal/retention"
	"github.com/arayte-xu/k6p/internal/store"
	"github.com/arayte-xu/k6p/web"
)

// Server 是 HTTP 服务。
type Server struct {
	store     *store.Store
	orch      *engine.Orchestrator
	ai        *ai.Client
	policy    *policy.Policy
	quota     quota.Limits
	retention retention.Policy
	apiToken  string
	agentTok  string
	version   string
	k6Version string
	startedAt time.Time
	log       *slog.Logger
	// queue 是「配额满了先排队」的节拍与上限，见 queue.go。
	queue QueueOptions
	// tenant 是可见性隔离的开关与管理员名单，见 tenant.go。
	tenant TenantOptions
	// auth 是账号体系的开关与会话时长，见 auth.go。
	auth AuthOptions
	// 登录失败节流与 last_seen 限流都只在内存里：重启清零可以接受，
	// 落到库里反而让「猜密码」变成对数据库的写压力。
	failMu sync.Mutex
	fails  map[string]*loginFail
	seenMu sync.Mutex
	seenAt map[string]time.Time
	// quotaGate 罩住「查配额 + 占位」这一小段：两个请求各自查到还有空位、
	// 然后各插一条，就能一起越过上限。它不罩 k6 启动，别把慢操作塞进来。
	quotaGate sync.Mutex
	// setupMu 让「空库才能建第一个账号」这件事在并发下也只有一个人做成。
	setupMu sync.Mutex
	// streamMu 保护 tickets：SSE 的短票据（见 auth.go）。
	streamMu sync.Mutex
	tickets  map[string]streamTicket
	// launch 让单测换掉「怎么把一条执行跑起来」。队列要验的是调度、
	// 状态机和顺序，不是 k6 进程；真跑一次要几百毫秒，还会污染测试机的进程表。
	launch func(*store.Run, int) error
}

// New 组装 API 服务。
//
// 访问控制从环境变量读取，留空即关闭（本地开发零配置）：
//
//	K6P_API_TOKEN    控制面 /api/* 的 Bearer Token
//	K6P_AGENT_TOKEN  Agent 侧 /agent/* 的注册令牌
//	K6P_PROD_HOSTS   生产域名清单，命中即需 allowProdTest + 审批
func New(st *store.Store, orch *engine.Orchestrator, version, k6Version string, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{
		store:     st,
		orch:      orch,
		ai:        ai.NewFromEnv(),
		policy:    policy.FromEnv(),
		quota:     quota.FromEnv(),
		retention: retention.FromEnv(),
		apiToken:  strings.TrimSpace(os.Getenv("K6P_API_TOKEN")),
		agentTok:  strings.TrimSpace(os.Getenv("K6P_AGENT_TOKEN")),
		version:   version,
		k6Version: k6Version,
		startedAt: time.Now(),
		log:       log,
		queue:     DefaultQueueOptions(),
		tenant:    TenantFromEnv(),
		auth:      AuthFromEnv(),
		fails:     map[string]*loginFail{},
		seenAt:    map[string]time.Time{},
		tickets:   map[string]streamTicket{},
	}
}

// start 把一条执行真正交给编排器；单测可通过 launch 注入替身。
func (s *Server) start(run *store.Run, shards int) error {
	if s.launch != nil {
		return s.launch(run, shards)
	}
	return s.orch.Start(run, shards)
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
	mux.HandleFunc("GET /api/v1/scenarios/{id}/trend", s.scenarioTrend)
	// 修订历史：改过的脚本要能查「谁在什么时候改成了什么样」。
	mux.HandleFunc("GET /api/v1/scenarios/{id}/revisions", s.listScenarioRevisions)
	mux.HandleFunc("GET /api/v1/scenarios/{id}/revisions/{rev}", s.getScenarioRevision)
	mux.HandleFunc("POST /api/v1/validate", s.validateSpecBody)
	mux.HandleFunc("POST /api/v1/compile", s.compileSpecBody)
	mux.HandleFunc("GET /api/v1/templates", s.listTemplates)
	mux.HandleFunc("GET /api/v1/templates/{id}", s.getTemplate)
	mux.HandleFunc("POST /api/v1/preflight", s.preflightSpec)
	mux.HandleFunc("POST /api/v1/dryrun", s.dryrunSpec)

	mux.HandleFunc("POST /api/v1/runs", s.startRun)
	mux.HandleFunc("GET /api/v1/runs", s.listRuns)
	mux.HandleFunc("GET /api/v1/runs/{id}", s.getRun)
	mux.HandleFunc("POST /api/v1/runs/{id}/stop", s.stopRun)
	mux.HandleFunc("GET /api/v1/runs/{id}/report", s.getReport)
	mux.HandleFunc("GET /api/v1/runs/{id}/observe", s.observeSeries)
	mux.HandleFunc("GET /api/v1/runs/{id}/timeline", s.runTimeline)
	mux.HandleFunc("GET /api/v1/runs/{id}/compare", s.compareRun)
	mux.HandleFunc("GET /api/v1/runs/{id}/export", s.exportReport)
	mux.HandleFunc("GET /api/v1/runs/{id}/stream", s.stream)
	// EventSource 不能带请求头：先换一张 60 秒内、只对这一条执行有效的票。
	mux.HandleFunc("POST /api/v1/runs/{id}/stream-ticket", s.streamTicketHandler)

	mux.HandleFunc("GET /api/v1/schedules", s.listSchedules)
	mux.HandleFunc("POST /api/v1/schedules", s.createSchedule)
	mux.HandleFunc("PUT /api/v1/schedules/{id}", s.updateSchedule)
	mux.HandleFunc("DELETE /api/v1/schedules/{id}", s.deleteSchedule)

	mux.HandleFunc("GET /api/v1/projects", s.listProjects)
	mux.HandleFunc("POST /api/v1/projects", s.createProject)
	mux.HandleFunc("GET /api/v1/projects/{id}", s.getProject)
	mux.HandleFunc("PUT /api/v1/projects/{id}", s.updateProject)
	mux.HandleFunc("DELETE /api/v1/projects/{id}", s.deleteProject)
	// 成员：谁能看、谁能跑、谁能管人。严格模式下这才是可见性的依据。
	mux.HandleFunc("GET /api/v1/projects/{id}/members", s.listProjectMembers)
	mux.HandleFunc("POST /api/v1/projects/{id}/members", s.addProjectMember)
	mux.HandleFunc("DELETE /api/v1/projects/{id}/members/{actor}", s.removeProjectMember)

	mux.HandleFunc("GET /api/v1/agents", s.listAgents)
	mux.HandleFunc("POST /api/v1/estimate", s.estimate)
	mux.HandleFunc("GET /api/v1/audit", s.listAudit)
	mux.HandleFunc("GET /api/v1/policy", s.getPolicy)

	// 账号与登录：真身份。见 auth.go。
	mux.HandleFunc("GET /api/v1/auth/status", s.authStatus)
	mux.HandleFunc("POST /api/v1/auth/setup", s.authSetup)
	mux.HandleFunc("POST /api/v1/auth/login", s.authLogin)
	mux.HandleFunc("POST /api/v1/auth/logout", s.authLogout)
	mux.HandleFunc("POST /api/v1/auth/password", s.authPassword)
	mux.HandleFunc("GET /api/v1/users", s.listUsers)
	mux.HandleFunc("POST /api/v1/users", s.createUser)
	mux.HandleFunc("DELETE /api/v1/users/{actor}", s.deleteUser)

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

		// 先认人，再判权：/api 的令牌校验要知道「这个 Bearer 是不是一个有效会话」，
		// 各 handler 也要从 context 里拿同一个身份，不能各读各的头。
		id := s.identify(r)
		r = r.WithContext(context.WithValue(r.Context(), ctxIdentity, &id))

		if !s.authorized(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="k6p"`)
			writeErr(w, http.StatusUnauthorized, "unauthorized: missing or invalid token")
			return
		}

		start := time.Now()
		next.ServeHTTP(w, r)
		if !strings.HasPrefix(r.URL.Path, "/api/v1/runs/") || !strings.HasSuffix(r.URL.Path, "/stream") {
			s.log.Debug("http", "method", r.Method, "path", r.URL.Path, "dur", time.Since(start).String())
		}
	})
}

// authorized 判断请求是否带着正确的令牌。
//
// /healthz 与静态资源永远放行，否则控制台自己都打不开；/agent/* 用独立的
// agent 令牌，避免把控制面令牌发给每一台压测机。对应令牌未配置时不设防，
// 方便本地直接 go run。
func (s *Server) authorized(r *http.Request) bool {
	path := r.URL.Path
	switch {
	case path == "/healthz":
		return true
	case strings.HasPrefix(path, "/agent/"):
		if s.agentTok == "" {
			return true
		}
		got := r.Header.Get("X-K6P-Agent-Token")
		if got == "" {
			got = bearerToken(r)
		}
		return equalToken(got, s.agentTok)
	case strings.HasPrefix(path, "/api/"):
		// SSE 的票是「通过鉴权之后换来的短期凭证」，它本身就是这次请求的凭据：
		// 有票就放行，票对不对、绑定哪条执行由 stream 自己验。
		if strings.HasSuffix(path, "/stream") && s.hasStreamTicket(r.URL.Query().Get("ticket")) {
			return true
		}
		if s.apiToken == "" {
			return true
		}
		got := bearerToken(r)
		if got == "" {
			// 老路子：机器令牌可以走 query（EventSource 不能自定义 header）。
			got = r.URL.Query().Get("token")
		}
		if equalToken(got, s.apiToken) {
			return true
		}
		// 开了账号体系之后，进来的是「人的令牌」而不是「机器的令牌」：
		// 已经用会话验过身，就放行；剩下能不能做某事由 tenant 判。
		if s.auth.Enabled && identityOf(r).Source == "session" {
			return true
		}
		return false
	default:
		return true
	}
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return r.Header.Get("X-K6P-Token")
}

func equalToken(got, want string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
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
	s.auditAs(r.Context(), actorOf(r), clientIP(r), action, target, detail)
}

// auditAs 用于没有 HTTP 请求的场景（定时触发）：actor 与来源显式给出。
func (s *Server) auditAs(ctx context.Context, actor, ip, action, target, detail string) {
	_ = s.store.AddAudit(ctx, &store.Audit{
		Actor:  actor,
		Action: action,
		Target: target,
		Detail: detail,
		IP:     ip,
	})
}

func actorOf(r *http.Request) string {
	// 走过中间件的请求：身份就是它解析出的那一份（会话令牌优先于信任头，
	// 开了账号体系之后头根本不会被读）。这里再读一次头，等于在门旁边留个洞。
	if resolved(r) {
		return defaultStr(identityOf(r).Actor, "anonymous")
	}
	// 没走中间件的调用（单测、内部直调）：没有解析结果可用，退回旧行为。
	if v := strings.TrimSpace(r.Header.Get("X-K6P-Actor")); v != "" {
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
