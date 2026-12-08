package engine

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// LocateK6 找到 k6 可执行文件。查找顺序：K6_BIN 环境变量 → PATH → 常见安装路径。
func LocateK6() (string, error) {
	if p := os.Getenv("K6_BIN"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("K6_BIN points to a missing file: %s", p)
	}
	if p, err := exec.LookPath("k6"); err == nil {
		return p, nil
	}
	candidates := []string{
		"/usr/local/bin/k6",
		"/usr/bin/k6",
		"/opt/k6/current/k6",
		`C:\Program Files\k6\k6.exe`,
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c, nil
		}
	}
	return "", fmt.Errorf("k6 not found: install it (https://k6.io/docs/get-started/installation/) or set K6_BIN")
}

// K6Version 返回 k6 版本号，例如 0.54.0。
func K6Version(ctx context.Context, bin string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	out, err := exec.CommandContext(ctx, bin, "version").Output()
	if err != nil {
		return "", fmt.Errorf("engine: k6 version: %w", err)
	}
	// 输出形如 "k6 v0.54.0 (commit/..., go1.22.5, linux/amd64)"
	fields := strings.Fields(string(out))
	for _, f := range fields {
		if strings.HasPrefix(f, "v") && strings.Count(f, ".") >= 2 {
			return strings.TrimPrefix(f, "v"), nil
		}
	}
	return strings.TrimSpace(string(out)), nil
}

// ---------------------------------------------------------------- pipeline

// Pipeline 是一串顺序执行的命令，统一上下文、超时与输出捕获。
type Pipeline struct {
	Dir   string
	Steps [][]string // 每条是一次 exec
}

// RunPipeline 顺序执行命令，任一步失败即中止。
func RunPipeline(ctx context.Context, p Pipeline) (string, error) {
	var out strings.Builder
	for _, step := range p.Steps {
		if len(step) == 0 {
			continue
		}
		cmd := exec.CommandContext(ctx, step[0], step[1:]...)
		cmd.Dir = p.Dir
		b, err := cmd.CombinedOutput()
		out.Write(b)
		if err != nil {
			return out.String(), fmt.Errorf("engine: %s: %w", strings.Join(step, " "), err)
		}
	}
	return out.String(), nil
}

// WriteScript 把编译产物落到工作目录，返回脚本路径。
func WriteScript(dir, script string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("engine: create work dir: %w", err)
	}
	p := filepath.Join(dir, "script.js")
	if err := os.WriteFile(p, []byte(script), 0o644); err != nil {
		return "", fmt.Errorf("engine: write script: %w", err)
	}
	return p, nil
}

// WriteDataFile 写入参数化数据文件，k6 通过 DATA_FILE 读取。
func WriteDataFile(dir string, content []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p := filepath.Join(dir, "data.json")
	if err := os.WriteFile(p, content, 0o644); err != nil {
		return "", fmt.Errorf("engine: write data file: %w", err)
	}
	return p, nil
}
