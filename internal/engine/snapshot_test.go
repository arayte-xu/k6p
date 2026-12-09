package engine

import (
	"encoding/json"
	"testing"
)

// 真实 k6 v0.54 的 /v1/metrics 形状：JSON:API，样本在 attributes.sample 里。
const realK6Snapshot = `{
  "data": [
    {"type":"metrics","id":"http_reqs","attributes":{"type":"counter","contains":"default",
      "sample":{"count":9380,"rate":1172.5}}},
    {"type":"metrics","id":"http_req_duration","attributes":{"type":"trend","contains":"time",
      "sample":{"avg":1.07,"min":0,"med":0,"max":2.0,"p(90)":1.5,"p(95)":1.75}}},
    {"type":"metrics","id":"http_req_failed","attributes":{"type":"rate","contains":"default",
      "sample":{"rate":0.04}}},
    {"type":"metrics","id":"vus","attributes":{"type":"gauge","contains":"default",
      "sample":{"value":10}}},
    {"type":"metrics","id":"dropped_iterations","attributes":{"type":"counter","contains":"default",
      "sample":{"count":3}}}
  ]
}`

// mockk6 与旧版本形状：values 在顶层。
const legacySnapshot = `{
  "data": [
    {"id":"http_reqs","values":{"count":500,"rate":100}},
    {"id":"http_req_duration","values":{"p(95)":122}},
    {"id":"http_req_failed","values":{"rate":0.1}},
    {"id":"vus","values":{"value":20}}
  ]
}`

func TestParseSnapshotJSONAPI(t *testing.T) {
	snap, err := parseSnapshot([]byte(realK6Snapshot))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Requests != 9380 {
		t.Errorf("requests = %d", snap.Requests)
	}
	if snap.RPS != 1172.5 {
		t.Errorf("rps = %v", snap.RPS)
	}
	if snap.P95 != 1.75 {
		t.Errorf("p95 = %v", snap.P95)
	}
	if snap.ErrorRate != 0.04 {
		t.Errorf("errorRate = %v", snap.ErrorRate)
	}
	if snap.VUs != 10 {
		t.Errorf("vus = %d", snap.VUs)
	}
	if snap.DroppedIterations != 3 {
		t.Errorf("dropped = %d", snap.DroppedIterations)
	}
	if snap.At.IsZero() {
		t.Error("At should be set")
	}
}

func TestParseSnapshotLegacy(t *testing.T) {
	snap, err := parseSnapshot([]byte(legacySnapshot))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Requests != 500 || snap.P95 != 122 || snap.VUs != 20 {
		t.Fatalf("legacy parse wrong: %+v", snap)
	}
}

// 快照会被原样发到 SSE 与前端，字段名改了就断了下游。
func TestSnapshotJSONKeys(t *testing.T) {
	b, err := json.Marshal(Snapshot{Requests: 1, P95: 2})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`"requests":1`, `"p95":2`, `"errorRate":0`}
	for _, w := range want {
		if !containsStr(string(b), w) {
			t.Errorf("missing %s in %s", w, b)
		}
	}
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
