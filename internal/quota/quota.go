// Package quota 是「压测平台的资源闸门」。
//
// 一个共享的压测平台最怕的不是压不准，而是被别人一次跑满：4 个人同时发起 2000 VU，
// 谁的数据都不准，还谁也说不清是谁的锅。所以配额不是管理层的流程，是测量精度的前提。
//
// 闸门分两层：**全局**回答「平台还能不能再吃一次」，**按人**回答「这个人是不是已经占住了平台」。
// 只有全局时，一个人连开三次就把四个人的额度用完了——而规则里明明写着「上限 4」。
package quota

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Limits 是当前生效的配额。0 一律表示不限。
type Limits struct {
	MaxActive int // 全局：同时进行中的执行数
	MaxDaily  int // 全局：当天发起的执行数
	MaxVUs    int // 单次执行的总 VU

	// 按人。跟全局是「且」的关系：两条都要过。
	MaxActivePerActor int // 同一个人同时进行中的执行数
	MaxDailyPerActor  int // 同一个人当天发起的执行数
}

// Usage 是一次发起时的用量快照。
//
// 把三项用量打包成一个结构体，是因为 Check 的参数已经多到「第几个 int 是什么」看不出来了；
// 也顺便让调用方必须显式回答「按人的用量你查了没有」。
type Usage struct {
	Active int // 全局进行中
	Today  int // 全局今天已发起
	VUs    int // 本次计划 VU

	Actor       string // 发起人（"" 表示未知，按人配额对空 actor 不生效）
	ActorActive int    // 这个人进行中
	ActorToday  int    // 这个人今天已发起
}

// FromEnv 读取 K6P_MAX_* 五个环境变量。
//
// 默认全不限：配额应该是部署方按机器容量显式开的，而不是我们替人决定上限。
func FromEnv() Limits {
	return Limits{
		MaxActive:         envInt("K6P_MAX_ACTIVE_RUNS"),
		MaxDaily:          envInt("K6P_MAX_DAILY_RUNS"),
		MaxVUs:            envInt("K6P_MAX_VUS_PER_RUN"),
		MaxActivePerActor: envInt("K6P_MAX_ACTIVE_RUNS_PER_USER"),
		MaxDailyPerActor:  envInt("K6P_MAX_DAILY_RUNS_PER_USER"),
	}
}

func envInt(name string) int {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// Exceeded 描述被哪一条配额挡下。
type Exceeded struct {
	Kind  string // active / daily / vus / user_active / user_daily
	Limit int
	Want  int // 当前值（active/daily 为已用，vus 为本次申请）
	Actor string
}

func (e *Exceeded) Error() string {
	switch e.Kind {
	case "active":
		return fmt.Sprintf("当前已有 %d 个执行在跑（上限 %d），等一个跑完再发起；确需更高并发请调大 K6P_MAX_ACTIVE_RUNS", e.Want, e.Limit)
	case "daily":
		return fmt.Sprintf("今天已经发起 %d 次执行（上限 %d），明天再来；或调大 K6P_MAX_DAILY_RUNS", e.Want, e.Limit)
	case "vus":
		return fmt.Sprintf("这次要 %d 个 VU，超过单次上限 %d；改小 load 或调大 K6P_MAX_VUS_PER_RUN", e.Want, e.Limit)
	case "user_active":
		return fmt.Sprintf("%s 已经有 %d 个执行在跑（每人上限 %d），等自己的跑完；全局上限见 K6P_MAX_ACTIVE_RUNS，每人上限见 K6P_MAX_ACTIVE_RUNS_PER_USER", e.Actor, e.Want, e.Limit)
	case "user_daily":
		return fmt.Sprintf("%s 今天已经发起 %d 次（每人上限 %d），明天再来；或调大 K6P_MAX_DAILY_RUNS_PER_USER", e.Actor, e.Want, e.Limit)
	default:
		return "quota exceeded"
	}
}

// Check 检查一次发起是否越界。任何一项为 0 表示不限，直接放行。
//
// 顺序是有讲究的：先查全局，再查按人。被按人挡住的人应该看到「是你自己占满了」，
// 而不是「平台满了」——前者他能自己解决（等自己的跑完），后者只能等别人。
func (l Limits) Check(u Usage) error {
	if l.MaxActive > 0 && u.Active >= l.MaxActive {
		return &Exceeded{Kind: "active", Limit: l.MaxActive, Want: u.Active}
	}
	if l.MaxDaily > 0 && u.Today >= l.MaxDaily {
		return &Exceeded{Kind: "daily", Limit: l.MaxDaily, Want: u.Today}
	}
	if l.MaxVUs > 0 && u.VUs > l.MaxVUs {
		return &Exceeded{Kind: "vus", Limit: l.MaxVUs, Want: u.VUs}
	}
	// 按人配额对空 actor 不生效：没有身份就没法归账，硬拦会把所有没配 header 的调用方一起挡死。
	if u.Actor != "" {
		if l.MaxActivePerActor > 0 && u.ActorActive >= l.MaxActivePerActor {
			return &Exceeded{Kind: "user_active", Limit: l.MaxActivePerActor, Want: u.ActorActive, Actor: u.Actor}
		}
		if l.MaxDailyPerActor > 0 && u.ActorToday >= l.MaxDailyPerActor {
			return &Exceeded{Kind: "user_daily", Limit: l.MaxDailyPerActor, Want: u.ActorToday, Actor: u.Actor}
		}
	}
	return nil
}

// Scoped 表示是否配了任何一条按人配额（给 policy 接口和日志用）。
func (l Limits) Scoped() bool { return l.MaxActivePerActor > 0 || l.MaxDailyPerActor > 0 }
