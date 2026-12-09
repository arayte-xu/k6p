package engine

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Agent 重启后 job 表是空的，会回 404。控制面必须立刻判分片丢失，
// 而不是等 poll 的 6 小时上限——否则一次执行会挂到天荒地老。
func TestRemoteHandleFailsFastOnGoneJob(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"job not found"}`))
	}))
	defer srv.Close()

	h := &RemoteHandle{
		agent:   AgentTarget{ID: "10.0.0.11:9090", URL: srv.URL},
		client:  srv.Client(),
		jobID:   "job_missing",
		exited:  make(chan struct{}),
		started: time.Now(),
	}
	go h.poll()

	select {
	case <-h.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("404 should terminate the shard immediately, not wait for poll timeout")
	}

	res := h.Wait()
	if res == nil || res.Err == nil {
		t.Fatalf("result = %+v, want error", res)
	}
	if res.ExitCode != -1 {
		t.Errorf("exit code = %d, want -1", res.ExitCode)
	}
}

// 5xx 是临时性的：不能误判成「任务没了」，否则一次抖动的 Agent 会毁掉整次执行。
func TestRemoteHandleKeepsPollingOnServerError(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	h := &RemoteHandle{
		agent:   AgentTarget{ID: "a", URL: srv.URL},
		client:  srv.Client(),
		jobID:   "job_x",
		exited:  make(chan struct{}),
		started: time.Now(),
	}
	go h.poll()

	select {
	case <-h.Done():
		t.Fatal("500 must not end the shard")
	case <-time.After(1200 * time.Millisecond):
	}
	if hits < 2 {
		t.Errorf("hits = %d, want continuous polling", hits)
	}
}
