package observe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/arayte-xu/k6p/internal/store"
	"github.com/arayte-xu/k6p/pkg/model"
)

type memSink struct {
	mu      sync.Mutex
	samples []store.Sample
}

func (m *memSink) AddSamples(_ context.Context, s []store.Sample) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.samples = append(m.samples, s...)
	return nil
}

func (m *memSink) all() []store.Sample {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]store.Sample(nil), m.samples...)
}

// fakeProm 返回固定值，并记录被查询的表达式。
func fakeProm(t *testing.T, value string) (*httptest.Server, *[]string) {
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		mu.Lock()
		asked = append(asked, r.URL.Query().Get("query"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000.123,"` + value + `"]}]}}`))
	}))
	return srv, &asked
}

func TestCollectorWritesSamples(t *testing.T) {
	srv, asked := fakeProm(t, "0.42")
	defer srv.Close()

	sink := &memSink{}
	c := New("run_1", &model.Observe{
		Prometheus:  srv.URL,
		IntervalSec: 1,
		Queries: []model.ObserveQuery{
			{Name: "cpu", Expr: "rate(cpu[1m])", Unit: "core"},
			{Name: "qps", Expr: "sum(rate(req[1m]))", Unit: "req/s"},
		},
	}, sink, nil)
	if c == nil {
		t.Fatal("collector should be non-nil")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	c.Run(ctx)

	got := sink.all()
	if len(got) < 2 {
		t.Fatalf("samples = %d, want >= 2", len(got))
	}
	for _, s := range got {
		if s.Value != 0.42 || s.RunID != "run_1" {
			t.Fatalf("bad sample: %+v", s)
		}
		// 时间戳来自 Prometheus 返回的 ts（秒 → 毫秒）
		if s.TsMs != 1700000000123 {
			t.Fatalf("ts = %d", s.TsMs)
		}
	}
	if len(*asked) < 2 {
		t.Fatalf("queries issued = %v", *asked)
	}
}

func TestCollectorDisabled(t *testing.T) {
	if New("r", nil, &memSink{}, nil) != nil {
		t.Fatal("nil config should disable collector")
	}
	if New("r", &model.Observe{Prometheus: "http://x"}, &memSink{}, nil) != nil {
		t.Fatal("no queries should disable collector")
	}
	if New("r", &model.Observe{Queries: []model.ObserveQuery{{Name: "a"}}}, &memSink{}, nil) != nil {
		t.Fatal("missing prometheus should disable collector")
	}
}

func TestEmptyResultIsNotError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	defer srv.Close()

	sink := &memSink{}
	c := New("run_1", &model.Observe{
		Prometheus: srv.URL,
		Queries:    []model.ObserveQuery{{Name: "cpu", Expr: "x"}},
	}, sink, nil)

	v, ts, err := c.query(context.Background(), "x")
	if err != nil {
		t.Fatalf("empty result should not error: %v", err)
	}
	if v != 0 || ts != 0 {
		t.Fatalf("want zeroes, got %v %v", v, ts)
	}
}

func TestParseErrorSurfaces(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"status":"error","error":"bad query"}`))
	}))
	defer srv.Close()

	c := New("run_1", &model.Observe{
		Prometheus: srv.URL,
		Queries:    []model.ObserveQuery{{Name: "cpu", Expr: "x"}},
	}, &memSink{}, nil)

	if _, _, err := c.query(context.Background(), "x"); err == nil {
		t.Fatal("expected error on 400")
	}
}

func TestIntervalFloor(t *testing.T) {
	c := New("r", &model.Observe{
		Prometheus:  "http://x",
		IntervalSec: 0,
		Queries:     []model.ObserveQuery{{Name: "a", Expr: "b"}},
	}, &memSink{}, nil)
	if c.Interval() != DefaultInterval {
		t.Fatalf("default interval = %v", c.Interval())
	}

	c2 := New("r", &model.Observe{
		Prometheus:  "http://x",
		IntervalSec: -3,
		Queries:     []model.ObserveQuery{{Name: "a", Expr: "b"}},
	}, &memSink{}, nil)
	if c2.Interval() != DefaultInterval {
		t.Fatalf("negative interval should fall back: %v", c2.Interval())
	}
}
