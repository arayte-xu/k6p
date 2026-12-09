// Package retention 决定「数据留多久」。
//
// 一个天天被用的压测平台，增长最快的不是执行记录，是时间线：一个 30 分钟的长稳执行
// 光客户端四个序列就写出七千多个点，开着服务端观测还能再翻几倍。默认什么都不删是对的
// （谁也不想上线第二天发现自己去年的对照组没了），但「默认不删」和「不能删」是两件事。
//
// 这里只提供一件事：按三条独立的保留期清理过期数据，且只在终态执行上动手。
package retention

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Policy 是三条保留期，0 一律表示「永久保留」。
type Policy struct {
	Runs    time.Duration // 终态执行的整条记录（分片 / 洞察 / 时间线一起删）
	Samples time.Duration // 只删时间线，执行记录和结论保留
	Audit   time.Duration // 审计日志
}

// FromEnv 读取 K6P_RETAIN_RUN_DAYS / K6P_RETAIN_SAMPLE_DAYS / K6P_RETAIN_AUDIT_DAYS。
func FromEnv() Policy {
	return Policy{
		Runs:    days("K6P_RETAIN_RUN_DAYS"),
		Samples: days("K6P_RETAIN_SAMPLE_DAYS"),
		Audit:   days("K6P_RETAIN_AUDIT_DAYS"),
	}
}

func days(name string) time.Duration {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(n) * 24 * time.Hour
}

// Active 表示至少开了一条保留期。
func (p Policy) Active() bool { return p.Runs > 0 || p.Samples > 0 || p.Audit > 0 }

// Result 是一次清理删掉了多少。
type Result struct {
	Runs    int64
	Samples int64
	Audit   int64
}

func (r Result) Empty() bool { return r.Runs == 0 && r.Samples == 0 && r.Audit == 0 }

func (r Result) String() string {
	return fmt.Sprintf("执行 %d 条 / 采样 %d 个 / 审计 %d 条", r.Runs, r.Samples, r.Audit)
}

// Store 是清理需要的最小接口，方便测试用桩替换。
type Store interface {
	DeleteRunsEndedBefore(ctx context.Context, cutoff time.Time) (runs, samples int64, err error)
	DeleteSamplesBefore(ctx context.Context, cutoff time.Time) (int64, error)
	DeleteAuditBefore(ctx context.Context, cutoff time.Time) (int64, error)
}

// Clean 按策略清理 now 之前超过保留期的数据。
//
// 顺序上先删整条执行（连带它的时间线），再删「执行还在但时间线过期」的部分：
// 反过来的话，第二条会把第一条刚删完的行的 cutoff 边界重算一遍，虽然结果一样，
// 但日志里会出现「采样删了 0 个」这种看着像没生效的输出。
func (p Policy) Clean(ctx context.Context, st Store, now time.Time) (Result, error) {
	var out Result
	if !p.Active() {
		return out, nil
	}
	if p.Runs > 0 {
		n, samp, err := st.DeleteRunsEndedBefore(ctx, now.Add(-p.Runs))
		if err != nil {
			return out, fmt.Errorf("retention: 清理执行: %w", err)
		}
		out.Runs = n
		out.Samples += samp
	}
	if p.Samples > 0 {
		n, err := st.DeleteSamplesBefore(ctx, now.Add(-p.Samples))
		if err != nil {
			return out, fmt.Errorf("retention: 清理采样: %w", err)
		}
		out.Samples += n
	}
	if p.Audit > 0 {
		n, err := st.DeleteAuditBefore(ctx, now.Add(-p.Audit))
		if err != nil {
			return out, fmt.Errorf("retention: 清理审计: %w", err)
		}
		out.Audit = n
	}
	return out, nil
}
