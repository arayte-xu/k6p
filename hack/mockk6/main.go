// Command mockk6 是一个假的 k6，用来在没有真实 k6 的环境里验证编排链路。
//
// 它只实现编排器真正用到的那部分：
//
//	k6 version
//	k6 run --address 127.0.0.1:PORT --summary-export path [--paused] script.js
//
// 以及控制端口上的 /v1/status（GET/PATCH）与 /v1/metrics。
// 施压行为是模拟的：每秒固定 RPS，p95 在 120ms 附近抖动。
//
// 用法：
//
//	go build -o mockk6 ./hack/mockk6
//	K6_BIN=<绝对路径>/mockk6 k6p run -f docs/examples/local-smoke.json
package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "version" {
		fmt.Println("k6 v0.54.0 (commit/mock, go1.23, windows/amd64)")
		return
	}
	if len(args) == 0 || args[0] != "run" {
		fmt.Fprintln(os.Stderr, "mockk6: only `version` and `run` are supported")
		os.Exit(2)
	}

	var addr, summary string
	paused := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--address":
			if i+1 < len(args) {
				i++
				addr = args[i]
			}
		case "--summary-export":
			if i+1 < len(args) {
				i++
				summary = args[i]
			}
		case "--paused":
			paused = true
		}
	}
	// 真实 k6 由脚本里的 handleSummary 写摘要，路径通过 SUMMARY_OUT 传入。
	if summary == "" {
		summary = os.Getenv("SUMMARY_OUT")
	}
	if addr == "" {
		addr = "127.0.0.1:6565"
	}

	dur := 6 * time.Second
	if v := os.Getenv("MOCKK6_DURATION"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			dur = d
		}
	}
	rps := 50
	if v := os.Getenv("MOCKK6_RPS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			rps = n
		}
	}

	m := &mock{paused: paused, rps: rps, steps: mockSteps(), started: time.Now()}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", m.status)
	mux.HandleFunc("/v1/metrics", m.metrics)
	srv := &http.Server{Addr: addr, Handler: mux}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			fmt.Fprintln(os.Stderr, "mockk6: listen:", err)
			os.Exit(2)
		}
	}()

	// 每 100ms 累加一次，模拟持续施压。
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for range ticker.C {
		m.tick()
		if m.finished(dur) {
			break
		}
	}

	if summary != "" {
		if err := os.WriteFile(summary, m.summaryJSON(dur), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "mockk6: write summary:", err)
			os.Exit(1)
		}
	}
}

type mock struct {
	mu      sync.Mutex
	paused  bool
	rps     int
	steps   []string
	started time.Time
	ranFor  time.Duration

	requests   int64
	failed     int64
	stepReqs   map[string]int64
	stepFailed map[string]int64
	stepDur    map[string][]float64
	iterations int64
}

func mockSteps() []string {
	if v := os.Getenv("MOCKK6_STEPS"); v != "" {
		var out []string
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return []string{"root"}
}

func (m *mock) tick() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.paused {
		return
	}
	m.ranFor += 100 * time.Millisecond

	add := int64(m.rps) / 10
	if add < 1 {
		add = 1
	}
	m.requests += add
	m.iterations += add
	for _, s := range m.steps {
		if m.stepReqs == nil {
			m.stepReqs = map[string]int64{}
			m.stepFailed = map[string]int64{}
			m.stepDur = map[string][]float64{}
		}
		m.stepReqs[s] += add
		// 2% 的请求失败，用于验证错误率是按计数合并的。
		if m.requests%50 == 0 {
			m.failed++
			m.stepFailed[s]++
		}
		m.stepDur[s] = append(m.stepDur[s], 118+float64(time.Now().UnixNano()%20))
	}
}

func (m *mock) finished(dur time.Duration) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.paused && m.ranFor >= dur
}

func (m *mock) status(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()

	switch r.Method {
	case http.MethodPatch:
		// 同时接受 k6 的 JSON:API 结构和简化的 {"paused":false}。
		var body struct {
			Paused *bool `json:"paused"`
			Data   struct {
				Attributes struct {
					Paused *bool `json:"paused"`
				} `json:"attributes"`
			} `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		paused := body.Paused
		if paused == nil {
			paused = body.Data.Attributes.Paused
		}
		if paused != nil {
			m.paused = *paused
			if !m.paused {
				m.started = time.Now()
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	default:
		writeJSON(w, map[string]any{"paused": m.paused, "vus": 0})
	}
}

func (m *mock) metrics(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()

	elapsed := m.ranFor.Seconds()
	if elapsed < 0.1 {
		elapsed = 0.1
	}

	writeJSON(w, map[string]any{
		"data": []map[string]any{
			{"id": "http_reqs", "values": map[string]float64{
				"count": float64(m.requests),
				"rate":  float64(m.requests) / elapsed,
			}},
			{"id": "vus", "values": map[string]float64{"value": 20}},
			{"id": "http_req_duration", "values": map[string]float64{
				"p(95)": 120 + float64(m.requests%7),
				"avg":   110,
			}},
			{"id": "http_req_failed", "values": map[string]float64{
				"rate": rateOf(m.failed, m.requests),
			}},
			{"id": "dropped_iterations", "values": map[string]float64{"count": 0}},
		},
	})
}

func (m *mock) summaryJSON(dur time.Duration) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()

	ms := float64(dur.Milliseconds())
	metrics := map[string]any{
		"http_reqs": map[string]any{
			"type": "counter",
			"values": map[string]float64{
				"count": float64(m.requests),
				"rate":  float64(m.requests) / dur.Seconds(),
			},
		},
		"http_req_duration": map[string]any{
			"type": "trend",
			"values": map[string]float64{
				"avg": 110, "min": 95, "med": 112, "max": 240,
				"p(90)": 118, "p(95)": 122, "p(99)": 180,
			},
		},
		"http_req_failed": map[string]any{
			"type": "rate",
			"values": map[string]float64{
				"rate":   rateOf(m.failed, m.requests),
				"passes": float64(m.requests - m.failed),
				"fails":  float64(m.failed),
			},
		},
		"checks": map[string]any{
			"type":   "rate",
			"values": map[string]float64{"rate": 1, "passes": float64(m.requests), "fails": 0},
		},
		"iterations": map[string]any{
			"type":   "counter",
			"values": map[string]float64{"count": float64(m.iterations), "rate": float64(m.iterations) / dur.Seconds()},
		},
		"vus": map[string]any{
			"type":   "gauge",
			"values": map[string]float64{"value": 20, "min": 0, "max": 20},
		},
		"dropped_iterations": map[string]any{
			"type":   "counter",
			"values": map[string]float64{"count": 0, "rate": 0},
		},
	}

	for _, s := range m.steps {
		reqs := m.stepReqs[s]
		metrics["step_"+suffix(s)+"_duration"] = map[string]any{
			"type": "trend",
			"values": map[string]float64{
				"avg": 110, "min": 95, "med": 112, "max": 240,
				"p(90)": 118, "p(95)": 122, "p(99)": 180,
			},
		}
		metrics["step_"+suffix(s)+"_reqs"] = map[string]any{
			"type":   "counter",
			"values": map[string]float64{"count": float64(reqs)},
		}
		metrics["step_"+suffix(s)+"_failed"] = map[string]any{
			"type":   "counter",
			"values": map[string]float64{"count": float64(m.stepFailed[s])},
		}
	}

	out, _ := json.MarshalIndent(map[string]any{
		"metrics": metrics,
		"state":   map[string]any{"testRunDurationMs": ms, "isStdOutTTY": false},
	}, "", "  ")
	return out
}

func suffix(id string) string {
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "step"
	}
	return b.String()
}

func rateOf(fails, total int64) float64 {
	if total == 0 {
		return 0
	}
	return float64(fails) / float64(total)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
