//go:build !linux && !windows

package main

// systemMemMB 在没有探测手段的平台上返回 0，表示「不知道」。
// 0 会让内存维度退出放置判定，而不是把每台机器都判成过载。
func systemMemMB() int { return 0 }