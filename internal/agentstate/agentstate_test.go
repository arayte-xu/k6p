package agentstate

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRegistryPersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.json")

	r, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if len(r.List()) != 0 {
		t.Fatal("fresh registry should be empty")
	}
	if err := r.Add(Entry{ShardID: "shd_a", RunID: "run_1", PID: 100, Port: 6565, StartedAt: time.Now()}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if err := r.Add(Entry{ShardID: "shd_b", RunID: "run_1", PID: 101, Port: 6566, StartedAt: time.Now()}); err != nil {
		t.Fatalf("add: %v", err)
	}

	// 模拟进程重启：重新打开必须能看到上一次的现场。
	r2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got := len(r2.List()); got != 2 {
		t.Fatalf("entries = %d, want 2", got)
	}

	if err := r2.Remove("shd_a"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	r3, _ := Open(path)
	if got := len(r3.List()); got != 1 || r3.List()[0].ShardID != "shd_b" {
		t.Errorf("after remove = %+v", r3.List())
	}

	if err := r3.Clear(); err != nil {
		t.Fatalf("clear: %v", err)
	}
	r4, _ := Open(path)
	if len(r4.List()) != 0 {
		t.Errorf("after clear = %+v", r4.List())
	}
}

func TestRegistryToleratesBrokenFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := Open(path)
	if err == nil {
		t.Fatal("expected decode error to be reported")
	}
	// 关键：文件坏了也要能返回一个可用对象，不能让 Agent 起不来。
	if r == nil || len(r.List()) != 0 {
		t.Fatalf("registry should still be usable, got %+v", r)
	}
	if err := r.Add(Entry{ShardID: "x", Port: 1}); err != nil {
		t.Fatalf("add after broken file: %v", err)
	}
}

// fakeK6Proc 模拟一个还活着的 k6：收到 stopped 之后过一会儿才关端口。
type fakeK6Proc struct {
	mu      sync.Mutex
	hits    int
	stopped bool
	srv     *httptest.Server
}

func newFakeK6Proc(t *testing.T) *fakeK6Proc {
	t.Helper()
	f := &fakeK6Proc{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		if r.Method == http.MethodPatch {
			f.hits++
			f.stopped = true
			f.mu.Unlock()
			_, _ = io.WriteString(w, `{}`)
			// 真 k6 收到 graceful stop 后会跑完 handleSummary 然后退出、关端口。
			go func() {
				time.Sleep(150 * time.Millisecond)
				f.srv.Close()
			}()
			return
		}
		f.mu.Unlock()
		_, _ = io.WriteString(w, `{"data":{"type":"status","attributes":{"paused":false}}}`)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeK6Proc) port(t *testing.T) int {
	t.Helper()
	u := f.srv.URL
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(u, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	p := 0
	for _, c := range portStr {
		p = p*10 + int(c-'0')
	}
	return p
}

func TestStopLeftoversStopsLiveProcess(t *testing.T) {
	proc := newFakeK6Proc(t)
	port := proc.port(t)

	res := StopLeftovers(context.Background(), nil, []Entry{{ShardID: "shd_x", Port: port, StartedAt: time.Now()}})
	if res.Total != 1 {
		t.Fatalf("total = %d", res.Total)
	}
	proc.mu.Lock()
	hits := proc.hits
	proc.mu.Unlock()
	if hits == 0 {
		t.Fatalf("expected a stop request, notes=%v", res.Notes)
	}
	if res.Stopped != 1 {
		t.Errorf("stopped = %d, want 1 (notes %v)", res.Stopped, res.Notes)
	}
}

func TestStopLeftoversSkipsDeadPort(t *testing.T) {
	// 拿一个刚释放的端口，保证没人监听。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	res := StopLeftovers(context.Background(), nil, []Entry{{ShardID: "shd_dead", Port: port}})
	if res.Gone != 1 || res.Stopped != 0 {
		t.Errorf("gone=%d stopped=%d, want gone=1 stopped=0", res.Gone, res.Stopped)
	}
	if len(res.Notes) != 1 || !strings.Contains(res.Notes[0], "已退出") {
		t.Errorf("notes = %v", res.Notes)
	}
}
