package api

import (
	"context"
	"net/http"
	"os"
	"strings"

	"github.com/arayte-xu/k6p/internal/store"
)

// 可见性隔离：项目从「一个标签」变成「一道边界」。
//
// 默认是关的——绝大多数部署是「一个团队一台平台」，硬隔离只会让人觉得处处要配人。
// 打开（K6P_TENANT_STRICT=1）之后，每个请求都要回答「这个人能看/能改哪个项目」，
// 回答不出来就是 401（不知道你是谁）或 403（知道了但没你的份）。
//
// 这一层的边界是**信任头**（X-K6P-Actor），不是登录：它挡的是「手滑跑到别人项目」和
// 「误看到别人的曲线」，不挡「故意冒充」。真正的身份要等账号体系，那件事不能靠一个头。

// tenant 是一次请求里的「我是谁、能不能越权」。
type tenant struct {
	Actor  string
	Strict bool
	Admin  bool // K6P_TENANT_ADMINS 里的人：全可见，且能管任何项目的成员
}

// TenantOptions 是严格模式的两项配置。
type TenantOptions struct {
	Strict bool
	Admins map[string]bool
}

// TenantFromEnv 读严格模式开关与管理员名单。
func TenantFromEnv() TenantOptions {
	opt := TenantOptions{Strict: envBool("K6P_TENANT_STRICT"), Admins: map[string]bool{}}
	for _, a := range strings.Split(os.Getenv("K6P_TENANT_ADMINS"), ",") {
		if a = strings.TrimSpace(a); a != "" {
			opt.Admins[a] = true
		}
	}
	// 严格模式却没有管理员：第一个「谁都能管」的地方就是死锁本身
	// （项目没人，谁都没资格加第一个成员）。这种情况直接退回宽松，并在启动日志里说明。
	// 但开了账号体系之后不存在这个死锁：第一个建账号的人就是管理员，
	// 所以这条回退只在没有账号体系时生效——否则「开了登录却没隔离」会静默发生。
	if opt.Strict && len(opt.Admins) == 0 && !envBool("K6P_AUTH") {
		opt.Strict = false
	}
	return opt
}

func envBool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// tenantOf 解析这次请求的身份。
func (s *Server) tenantOf(r *http.Request) tenant {
	actor := actorOf(r)
	id := identityOf(r)
	return tenant{Actor: actor, Strict: s.tenant.Strict, Admin: id.Admin || s.tenant.Admins[actor]}
}

// identity 在严格模式下要求「知道自己是谁」：没有身份就没有可见性可言。
func (s *Server) identity(w http.ResponseWriter, r *http.Request) (tenant, bool) {
	t := s.tenantOf(r)
	if t.Strict && t.Actor == "anonymous" {
		if s.auth.Enabled {
			writeErr(w, http.StatusUnauthorized, "严格模式需要先登录：没有身份就没有可见性（POST /api/v1/auth/login）")
		} else {
			writeErr(w, http.StatusUnauthorized, "严格模式需要 X-K6P-Actor：没有身份就没有可见性")
		}
		return t, false
	}
	return t, true
}

// role 返回某人在某项目里的角色；宽松模式下一律按 owner 处理（等于不设边界）。
func (s *Server) role(ctx context.Context, t tenant, project string) string {
	if !t.Strict {
		return store.RoleOwner
	}
	if t.Admin {
		return store.RoleOwner
	}
	role, err := s.store.MemberRole(ctx, project, t.Actor)
	if err != nil {
		s.log.Warn("tenant: member role", "project", project, "actor", t.Actor, "err", err)
		return ""
	}
	return role
}

// canSee / canEdit / canAdmin 是三档角色的三段判断。
func canSee(role string) bool   { return role != "" }
func canEdit(role string) bool  { return role == store.RoleOwner || role == store.RoleEditor }
func canAdmin(role string) bool { return role == store.RoleOwner }

// allowProject 是不写 HTTP 响应的版本：调度器、队列这类没有请求对象的地方用它。
//
// 返回角色和是否放行；不放行时调用方自己决定怎么说（HTTP 回答 403，
// 调度器只打一条 Warn——它没有人可以回话）。
func (s *Server) allowProject(ctx context.Context, actor, project, need string) (string, bool) {
	t := tenant{Actor: actor, Strict: s.tenant.Strict, Admin: s.tenant.Admins[actor]}
	if !t.Admin && s.auth.Enabled {
		// 调度器与队列手里只有名字，没有请求：管理员的判定得回库看一眼，
		// 否则「账号里是管理员、名单里没有」的人在定时任务这条路上会突然降级。
		if u, err := s.store.GetUser(ctx, actor); err == nil && u.Admin {
			t.Admin = true
		}
	}
	if !t.Strict {
		return store.RoleOwner, true
	}
	role := s.role(ctx, t, project)
	switch need {
	case "edit":
		return role, canEdit(role)
	case "admin":
		return role, canAdmin(role)
	}
	return role, canSee(role)
}

// guard 是各 handler 的统一入口：需要 view / edit / admin 三档之一。
//
// 返回 false 表示已经写过响应，调用方直接 return。
func (s *Server) guard(w http.ResponseWriter, r *http.Request, project, need string) (tenant, bool) {
	t, ok := s.identity(w, r)
	if !ok {
		return t, false
	}
	if !t.Strict {
		return t, true
	}
	role := s.role(r.Context(), t, project)
	var pass bool
	switch need {
	case "edit":
		pass = canEdit(role)
	case "admin":
		pass = canAdmin(role)
	default:
		pass = canSee(role)
	}
	if pass {
		return t, true
	}
	if role == "" {
		writeErr(w, http.StatusForbidden, "你不是项目 "+project+" 的成员；找这个项目的 owner 把你加进去")
	} else {
		writeErr(w, http.StatusForbidden, "你在项目 "+project+" 里是 "+role+"，这一步需要 "+need)
	}
	return t, false
}

// visibleProjects 返回「这个人能看的项目集合」。all 为 true 表示不设边界。
//
// 只在严格模式下有意义；宽松模式直接 all=true，避免每个列表接口都多一次查询。
func (s *Server) visibleProjects(ctx context.Context, t tenant) (set map[string]bool, all bool) {
	if !t.Strict || t.Admin {
		return nil, true
	}
	ids, err := s.store.ProjectsOfActor(ctx, t.Actor)
	if err != nil {
		s.log.Warn("tenant: projects of actor", "actor", t.Actor, "err", err)
		return map[string]bool{}, false
	}
	set = make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set, false
}

// filterByProject 按可见性过滤一个带项目字段的列表。
//
// 用泛型是为了让「过滤」只有一份实现：场景、执行、定时规则的项目字段名不同，
// 但判定逻辑必须一模一样——三处各写一遍，迟早有一处忘了加。
func filterByProject[T any](list []T, set map[string]bool, all bool, projectOf func(T) string) []T {
	if all {
		return list
	}
	out := make([]T, 0, len(list))
	for _, item := range list {
		if set[projectOf(item)] {
			out = append(out, item)
		}
	}
	return out
}
