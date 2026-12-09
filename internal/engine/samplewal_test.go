package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/arayte-xu/k6p/internal/store"
)

// flakySink 前 fail 次写库都失败，之后才成功。用来验证「写库失败点还在文件里」。
type flakySink struct {
	fail  int
	calls int
	got   []store.Sample
}

func (f *flakySink) AddSamples(_ context.Context, samples []store.Sample) error {
	f.calls++
	if f.calls <= f.fail {
		return errors.New("database is locked")
	}
	f.got = append(f.got, samples...)
	return nil
}

// WAL 的价值就一句话：写库失败时点还在磁盘上。
//
// 这条测试把「SQLite 忙」做成确定的失败：第一次 Flush 必然报错，
// 文件不能被吃掉、偏移不能推进；第二次 Flush 成功后点全到。
func TestSampleWALSurvivesSinkFailure(t *testing.T) {
	dir := t.TempDir()
	w, err := OpenSampleWAL(dir, "run_a")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer w.Close()

	pts := []store.Sample{
		{Series: store.SeriesClientRPS, TsMs: 1000, Value: 10, Unit: "req/s"},
		{Series: store.SeriesClientP95, TsMs: 1000, Value: 5, Unit: "ms"},
	}
	if err := w.Append(pts); err != nil {
		t.Fatalf("append: %v", err)
	}

	sink := &flakySink{fail: 1}
	ctx := context.Background()
	if _, err := w.Flush(ctx, sink, "run_a"); err == nil {
		t.Fatal("第一次落库应该失败")
	}
	if st, err := os.Stat(WALPath(dir, "run_a")); err != nil || st.Size() == 0 {
		t.Fatalf("落库失败后 WAL 不该被清空: size=%v err=%v", st, err)
	}

	n, err := w.Flush(ctx, sink, "run_a")
	if err != nil {
		t.Fatalf("第二次落库: %v", err)
	}
	if n != 2 || len(sink.got) != 2 {
		t.Fatalf("补写点数不对: n=%d got=%d", n, len(sink.got))
	}
	if sink.got[0].RunID != "run_a" {
		t.Fatalf("RunID 没回填: %q", sink.got[0].RunID)
	}

	// 读空之后文件要清掉，否则一次 30 分钟的执行会攒出一整份重复历史。
	if n, err := w.Flush(ctx, sink, "run_a"); err != nil || n != 0 {
		t.Fatalf("读空后应返回 0: n=%d err=%v", n, err)
	}
	if st, err := os.Stat(WALPath(dir, "run_a")); err != nil || st.Size() != 0 {
		t.Fatalf("清空后文件应为空: %v %v", st, err)
	}
}

// Flush 只落「还没落库的那一段」，不能把已经写过的历史再插一遍。
func TestSampleWALFlushIsIncremental(t *testing.T) {
	dir := t.TempDir()
	w, err := OpenSampleWAL(dir, "run_b")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer w.Close()

	sink := &flakySink{}
	ctx := context.Background()

	_ = w.Append([]store.Sample{{Series: "client.rps", TsMs: 1, Value: 1, Unit: "req/s"}})
	if n, _ := w.Flush(ctx, sink, "run_b"); n != 1 {
		t.Fatalf("第一批应是 1 个点, got %d", n)
	}
	_ = w.Append([]store.Sample{{Series: "client.rps", TsMs: 2, Value: 2, Unit: "req/s"}})
	if n, _ := w.Flush(ctx, sink, "run_b"); n != 1 {
		t.Fatalf("第二批只该落新增的 1 个点, got %d", n)
	}
	if len(sink.got) != 2 {
		t.Fatalf("总共应写 2 个点, got %d", len(sink.got))
	}
}

// 进程被硬杀：文件里还压着没落库的点，重启时按 run 目录重放回来，然后清空。
func TestReplaySampleWALs(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(t.TempDir(), "wal.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.CreateRun(ctx, &store.Run{ID: "run_c", ScenarioID: "s", Status: store.RunRunning}); err != nil {
		t.Fatalf("create run: %v", err)
	}

	// 模拟「写了 3 跳、一次都没来得及落库就被杀了」。
	w, err := OpenSampleWAL(dir, "run_c")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for i := 0; i < 3; i++ {
		ts := int64(1000 + i*2000)
		if err := w.Append([]store.Sample{
			{Series: store.SeriesClientRPS, TsMs: ts, Value: float64(i), Unit: "req/s"},
			{Series: store.SeriesClientVUs, TsMs: ts, Value: 2, Unit: "vu"},
		}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	_ = w.Close()

	n, runs, err := ReplaySampleWALs(ctx, st, dir)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if n != 6 || len(runs) != 1 || runs[0] != "run_c" {
		t.Fatalf("重放点数/执行不对: n=%d runs=%v", n, runs)
	}
	got, err := st.ListSamples(ctx, "run_c")
	if err != nil || len(got) != 6 {
		t.Fatalf("库里应补回 6 个点: %d %v", len(got), err)
	}

	// 重放清空文件后，第二次启动不该再补一遍（否则点数会翻倍）。
	n2, _, err := ReplaySampleWALs(ctx, st, dir)
	if err != nil || n2 != 0 {
		t.Fatalf("第二次重放应为 0: n=%d err=%v", n2, err)
	}
	if got, _ := st.ListSamples(ctx, "run_c"); len(got) != 6 {
		t.Fatalf("重放幂等被破坏, 现有 %d 个点", len(got))
	}
}

// 读到半行（写到一半被杀）不能把整个文件判死：跳过坏行，好行照样落库。
func TestSampleWALSkipsTornLine(t *testing.T) {
	dir := t.TempDir()
	path := WALPath(dir, "run_d")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"s":"client.rps","t":1000,"v":1,"u":"req/s"}` + "\n" + `{"s":"client.rp`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "torn.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.CreateRun(ctx, &store.Run{ID: "run_d", ScenarioID: "s", Status: store.RunRunning}); err != nil {
		t.Fatalf("create run: %v", err)
	}

	n, _, err := ReplaySampleWALs(ctx, st, dir)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if n != 1 {
		t.Fatalf("应只补回 1 个完整点, got %d", n)
	}
}
