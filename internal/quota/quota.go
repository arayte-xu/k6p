// Package quota 是「压测平台的资源闸门」。
//
// 一个共享的压测平台最怕的不是压不准，而是被别人一次跑满：4 个人同时发起 2000 VU，
// 谁的数据都不准，还谁也说不清是谁的锅。所以配额不是管理层的流程，是测量精度的前提。
package quota

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Limits 是当前生效的配额。0 一律表示不限。
type Limits struct {
	MaxActive int // 同时进行中的执行数
	MaxDaily  int // 当天发起的执行数
	MaxVUs    int // 单次执行的总 VU
}

// FromEnv 读取 K6P_MAX_ACTIVE_RUNS / K6P_MAX_DAILY_RUNS / K6P_MAX_VUS_PER_RUN。
//
// 默认全不限：配额应该是部署方按机器容量显式开的，而不是我们替人决定上限。
func FromEnv() Limits {
	return Limits{
		MaxActive: envInt("K6P_MAX_ACTIVE_RUNS"),
		MaxDaily:  envInt("K6P_MAX_DAILY_RUNS"),
		MaxVUs:    envInt("K6P_MAX_VUS_PER_RUN"),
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
	Kind  string // active / daily / vus
	Limit int
	Want  int // 当前值（active/daily 为已用，vus 为本次申请）
	Hint  string
}

func (e *Exceeded) Error() string {
	switch e.Kind {
	case "active":
		return fmt.Sprintf("当前已有 %d 个执行在跑（上限 %d），等一个跑完再发起；确需更高并发请调大 K6P_MAX_ACTIVE_RUNS", e.Want, e.Limit)
	case "daily":
		return fmt.Sprintf("今天已经发起 %d 次执行（上限 %d），明天再来；或调大 K6P_MAX_DAILY_RUNS", e.Want, e.Limit)
	case "vus":
		return fmt.Sprintf("这次要 %d 个 VU，超过单次上限 %d；改小 load 或调大 K6P_MAX_VUS_PER_RUN", e.Want, e.Limit)
	default:
		return "quota exceeded"
	}
}

// Check 检查一次发起是否越界。active 是当前进行中的执行数，today 是今天已发起的次数，
// vus 是本次计划的总 VU。任何一项为 0 表示不限，直接放行。
func (l Limits) Check(active, today, vus int) error {
	if l.MaxActive > 0 && active >= l.MaxActive {
		return &Exceeded{Kind: "active", Limit: l.MaxActive, Want: active}
	}
	if l.MaxDaily > 0 && today >= l.MaxDaily {
		return &Exceeded{Kind: "daily", Limit: l.MaxDaily, Want: today}
	}
	if l.MaxVUs > 0 && vus > l.MaxVUs {
		return &Exceeded{Kind: "vus", Limit: l.MaxVUs, Want: vus}
	}
	return nil
}
