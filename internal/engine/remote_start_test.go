package engine

import (
	"strings"
	"testing"
)

// 分片起不来时，只有「exit status 104」等于没说：104 是脚本配置错，
// 106 才是端口被占，真正的原因在 stderr 里。错误信息要带上 k6 自己说的话。
func TestStartFailTextCarriesK6Stderr(t *testing.T) {
	st := &agentStatus{
		ExitCode: 104,
		Error:    "exit status 104",
		Stderr: "time=2026-12-09T13:25:45+08:00 level=error msg=\"There were problems with the specified script configuration:\n" +
			"\t- scenario main has configuration errors: the number of VUs must be more than 0\"\n",
	}
	got := startFailText(st)
	if !strings.Contains(got, "exit status 104") {
		t.Errorf("应保留原始退出信息，得到 %q", got)
	}
	if !strings.Contains(got, "the number of VUs must be more than 0") {
		t.Errorf("应带上 k6 的根因，得到 %q", got)
	}
	if strings.Contains(got, "\n") {
		t.Errorf("应压成一行，得到 %q", got)
	}
}

// 没有 stderr 时不能拼出一行悬空的冒号。
func TestStartFailTextWithoutStderr(t *testing.T) {
	if got := startFailText(&agentStatus{ExitCode: -1}); got != "exit code -1" {
		t.Errorf("got %q", got)
	}
	if got := startFailText(&agentStatus{ExitCode: 1, Error: "exit status 1"}); got != "exit status 1" {
		t.Errorf("got %q", got)
	}
}

// 超长 stderr 会撑爆 run.error 这一列，得截断。
func TestStartFailTextTruncates(t *testing.T) {
	st := &agentStatus{ExitCode: 1, Error: "boom", Stderr: strings.Repeat("x", 1000)}
	got := startFailText(st)
	if len(got) > 400 {
		t.Errorf("太长：%d 字节", len(got))
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("应带省略号，得到 %q", got[len(got)-5:])
	}
}
