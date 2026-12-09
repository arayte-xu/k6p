package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/arayte-xu/k6p/internal/store"
)

// 采样 WAL：先把点追加到本机文件，再批量落库。
//
// 为什么要多一层：采样是「每 2 秒 × 4 条序列」，而 SQLite 只有一个写者。
// 同一时刻还在写心跳、执行状态、审计、分片状态。写锁冲突时 AddSamples 会失败，
// 现在的代码只是打一条 Warn 然后把这点数据扔掉——
// 于是 timeline 上出现空洞，soak 判据（后段比前段慢多少）在两段里各少几个点，
// 重建报告时也不知道该不该信这条曲线。
//
// WAL 把「不可丢的东西」和「不可靠的写入」分开：
//   - 追加写本机文件：只依赖本地磁盘，几乎不会失败；
//   - 落库：按批重试，失败就留在文件里，下一个周期接着写；
//   - 进程被杀：文件还在，下次启动按 run 目录重放。
//
// 这不是数据库意义上的 WAL（没有页、没有事务日志），只是「采样点先落盘」。
// 名字借的是同一个意思：写下去的不会因为后面失败而消失。

// SampleSink 是 WAL 落库需要的最小接口：*store.Store 满足它，
// 测试也可以塞一个会失败/会记数的实现，用来验证「写库失败不丢点」。
type SampleSink interface {
	AddSamples(ctx context.Context, samples []store.Sample) error
}

// SampleWAL 是一次执行的采样日志文件。
//
// 并发模型：一个 run 一个 WAL，Append 与 Flush 都可能来自采样循环与收尾路径，
// 所以内部加锁；文件句柄在 Close 之前一直有效。
type SampleWAL struct {
	path string
	mu   sync.Mutex
	f    *os.File
	// flushed 已经成功落库的字节偏移。重试时从这里往后读，历史点不会重复插入。
	flushed int64
}

// sampleLine 是 WAL 里的一行。只存必要字段：run 目录已经确定了这个 run。
type sampleLine struct {
	Series string  `json:"s"`
	TsMs   int64   `json:"t"`
	Value  float64 `json:"v"`
	Unit   string  `json:"u"`
}

// WALPath 是某次执行的 WAL 文件路径：work/<runID>/samples.wal。
//
// 放在 run 目录里而不是单独的 WAL 目录：执行目录本来就跟着 run 的生命周期走，
// 清理执行时一起清掉，不会留下孤儿文件。
func WALPath(workDir, runID string) string {
	return filepath.Join(workDir, runID, "samples.wal")
}

// OpenSampleWAL 打开（或创建）某次执行的 WAL。
func OpenSampleWAL(workDir, runID string) (*SampleWAL, error) {
	path := WALPath(workDir, runID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("wal: mkdir: %w", err)
	}
	// 不用 O_APPEND：Windows 上以追加方式打开的文件不允许 Truncate（Access is denied），
	// 而清空已落库的历史是这个 WAL 必须做的事。改成显式 Seek 到末尾再写。
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("wal: open: %w", err)
	}
	return &SampleWAL{path: path, f: f}, nil
}

// Append 追加一批点。写失败只返回错误，不影响调用方的压测主流程。
func (w *SampleWAL) Append(points []store.Sample) error {
	if w == nil || len(points) == 0 {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return errors.New("wal: closed")
	}
	buf := make([]byte, 0, len(points)*64)
	for _, p := range points {
		b, err := json.Marshal(sampleLine{Series: p.Series, TsMs: p.TsMs, Value: p.Value, Unit: p.Unit})
		if err != nil {
			return fmt.Errorf("wal: marshal: %w", err)
		}
		buf = append(buf, b...)
		buf = append(buf, '\n')
	}
	if _, err := w.f.Seek(0, io.SeekEnd); err != nil {
		return fmt.Errorf("wal: seek end: %w", err)
	}
	if _, err := w.f.Write(buf); err != nil {
		return fmt.Errorf("wal: write: %w", err)
	}
	return nil
}

// Flush 把「还没落库」的部分写进 store，成功后推进偏移并在读空后清空文件。
//
// 落库失败时偏移不动：这些点还在文件里，下一次 Flush 会重来。
// 因为 AddSamples 是 upsert（同 run/series/ts 覆盖），重复写同一批点是安全的。
func (w *SampleWAL) Flush(ctx context.Context, sink SampleSink, runID string) (int, error) {
	if w == nil {
		return 0, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return 0, errors.New("wal: closed")
	}

	size, err := w.f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, fmt.Errorf("wal: size: %w", err)
	}
	if size <= w.flushed {
		return 0, nil
	}

	// 从头读会重复解析很久以前的行，所以按偏移定位。
	if _, err := w.f.Seek(w.flushed, io.SeekStart); err != nil {
		return 0, fmt.Errorf("wal: seek: %w", err)
	}
	pts, err := readLines(w.f)
	if err != nil {
		return 0, err
	}
	if len(pts) == 0 {
		w.flushed = size
		return 0, nil
	}
	for i := range pts {
		pts[i].RunID = runID
	}
	if err := sink.AddSamples(ctx, pts); err != nil {
		return 0, fmt.Errorf("wal: flush to store: %w", err)
	}
	// 落库成功后清空文件。清不掉（只读文件系统之类）也不算错：
	// 偏移已经推到末尾，下一次从这里往后读，历史不会被重复提交。
	w.flushed = size
	if _, err := w.f.Seek(0, io.SeekStart); err == nil {
		if err := w.f.Truncate(0); err == nil {
			w.flushed = 0
		}
	}
	return len(pts), nil
}

func readLines(r io.Reader) ([]store.Sample, error) {
	out := make([]store.Sample, 0, 64)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var l sampleLine
		if err := json.Unmarshal(line, &l); err != nil {
			// 半行（写到一半被杀）不算错误：跳过它，其余的点照样要落库。
			continue
		}
		out = append(out, store.Sample{Series: l.Series, TsMs: l.TsMs, Value: l.Value, Unit: l.Unit})
	}
	return out, sc.Err()
}

// Close 刷盘并关文件。留着的未落库点不删：下次启动会重放。
func (w *SampleWAL) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Sync()
	if cerr := w.f.Close(); cerr != nil && err == nil {
		err = cerr
	}
	w.f = nil
	return err
}

// ReplaySampleWALs 在启动时把残留的 WAL 全部落库，返回补回的点数与涉及的执行。
//
// 上一次如果是被 kill -9、OOM 或者断电带走的，最后几个采样点就停在文件里。
// 它们不影响执行结论（结论来自分片摘要），但 timeline 与 soak 要它们。
func ReplaySampleWALs(ctx context.Context, sink SampleSink, workDir string) (int, []string, error) {
	entries, err := os.ReadDir(workDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil, nil
		}
		return 0, nil, fmt.Errorf("wal: read work dir: %w", err)
	}
	total := 0
	var runs []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		path := filepath.Join(workDir, e.Name(), "samples.wal")
		f, err := os.OpenFile(path, os.O_RDWR, 0o644)
		if err != nil {
			continue
		}
		pts, err := readLines(f)
		_ = f.Close()
		if err != nil || len(pts) == 0 {
			continue
		}
		for i := range pts {
			pts[i].RunID = e.Name()
		}
		// 按时间排序：文件是追加写的，本来就基本有序，但半个分片的乱序也不值得信。
		sort.SliceStable(pts, func(a, b int) bool { return pts[a].TsMs < pts[b].TsMs })
		if err := sink.AddSamples(ctx, pts); err != nil {
			return total, runs, fmt.Errorf("wal: replay %s: %w", e.Name(), err)
		}
		total += len(pts)
		runs = append(runs, e.Name())
		if err := os.Truncate(path, 0); err != nil {
			return total, runs, fmt.Errorf("wal: truncate %s: %w", path, err)
		}
	}
	return total, runs, nil
}
