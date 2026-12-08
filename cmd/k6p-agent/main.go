// k6p-agent 是压测机上的守护进程。
//
// 职责：向控制面注册、上报心跳与资源水位、按任务拉起 k6 子进程、
// 执行出站网络管控、采集指标并在失联时本地缓冲（WAL）。
// P0 阶段仅保留进程骨架与心跳循环。
package main

import (
	"flag"
	"log"
	"time"
)

const version = "0.1.0-dev"

func main() {
	server := flag.String("server", "http://127.0.0.1:8080", "控制面地址")
	labels := flag.String("labels", "", "标签，形如 region=sz,net=10g")
	maxVU := flag.Int("max-vu", 1000, "本机允许承载的最大 VU 数")
	interval := flag.Duration("heartbeat", 5*time.Second, "心跳间隔")
	flag.Parse()

	if *maxVU <= 0 {
		log.Fatalf("k6p-agent: max-vu 必须为正数")
	}

	log.Printf("k6p-agent %s starting: server=%s max-vu=%d labels=%q", version, *server, *maxVU, *labels)

	// TODO(P0): register -> 心跳上报资源水位 -> 拉任务 -> ready 屏障 -> 拉起 k6
	ticker := time.NewTicker(*interval)
	defer ticker.Stop()

	for range ticker.C {
		// 占位：后续在此上报 CPU / 内存 / 网卡 / TIME_WAIT / fd 与 k6 进程数。
	}
}
