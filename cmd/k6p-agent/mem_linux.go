//go:build linux

package main

import (
	"os"
	"strconv"
	"strings"
)

// systemMemMB 从 /proc/meminfo 读总内存。
//
// 为什么不用 MemAvailable：容量是「这台机器能给 k6 多少」，
// 已经跑着别的进程时 MemAvailable 会偏小，同一台机器的容量就会随负载漂移，
// 放置结果变得不可复现。总内存是硬件的属性，稳定。
func systemMemMB() int {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			return 0
		}
		kb, err := strconv.Atoi(f[1])
		if err != nil {
			return 0
		}
		return kb / 1024
	}
	return 0
}