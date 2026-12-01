//go:build linux

// 真实故障套件（task-147）的公共夹具：环境门控、skip 打印、生产执行面调用与
// 内核/进程证据等待。
//
// 三类真实注入（真 SIGKILL 替身 / 真实内核 ENOSPC / 真实 cgroup OOM）都由
// KORE_REAL_FAULT=1 门控：未开启时 `go test ./tests/fault/...` 只跑既有的进程内
// 合成用例，真实用例打印 skip 原因后跳过——skip 不是通过，真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
//
// 本包的生产执行面是只读 /proc、/sys 采集器（Linux），唯一持久化写入是
// <KORE_STATE_DIR>/history.json。因此真实故障落点分别为：
//   - SIGKILL：真实 OS 子进程被外部 kill -9，生产 monitor.processes 采样不再返回幽灵行；
//   - ENOSPC：64 KiB tmpfs 上历史落盘失败，生产 monitor.system 必须成功返回 + 可读 warning；
//   - cgroup：systemd 用户 scope 的 MemoryMax=32M 触发真实内核 OOM，生产采样如实反映进程消失。
package fault

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-monitor/internal/monitor"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realFaultGate 是真实故障套件的环境门控：只有值为 "1" 时才真正注入。
	realFaultGate = "KORE_REAL_FAULT"

	// realWaitTimeout 是等待真实子进程/内核证据落盘的上限。
	realWaitTimeout = 10 * time.Second

	// realCallBudget 是生产执行面调用的收敛上限：故障注入后方法必须返回，不能挂住。
	realCallBudget = 30 * time.Second
)

// requireRealFault 检查门控；未开启时打印 skip 原因后跳过。
// 原因用 fmt.Printf 主动打印：`go test -v` 才能看到 Skip 消息，门控跳过必须在
// 详细输出里可见——否则「静默跳过」和「真的通过」在日志上无法区分。
func requireRealFault(t *testing.T) {
	t.Helper()
	if os.Getenv(realFaultGate) == "1" {
		return
	}
	reason := fmt.Sprintf(
		"环境门控未开启：只有 %s=1 才运行真实故障用例；当前 %s=%q（默认 go test 不碰真实 SIGKILL/内核 ENOSPC/cgroup OOM）",
		realFaultGate, realFaultGate, os.Getenv(realFaultGate))
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// skipRealFault 打印 skip 原因（含复现命令/原始输出）并跳过当前用例。
func skipRealFault(t *testing.T, reason string) {
	t.Helper()
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// requireRealBin 返回 PATH 中的可执行文件绝对路径；缺失时 skip 并打印复现命令。
func requireRealBin(t *testing.T, name, hint string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：PATH 中无 %s（%v）；%s", name, err, hint))
	}
	return path
}

// writeRealExecutable 写一个 0755 的可执行脚本/替身，返回绝对路径。
func writeRealExecutable(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("写入可执行替身 %s 失败：%v", path, err)
	}
	return path
}

// realCallOutcome 是一次生产方法调用的返回：协议结果与错误二选一。
type realCallOutcome struct {
	raw  json.RawMessage
	perr *pluginapi.Error
}

// realCall 在 goroutine 里跑一次生产 monitor.Call，并强制在预算内收敛。
func realCall(t *testing.T, method, params string) realCallOutcome {
	t.Helper()
	done := make(chan realCallOutcome, 1)
	go func() {
		raw, perr := monitor.Call(method, json.RawMessage(params), monitor.NewExecutor(), monitor.Context{})
		done <- realCallOutcome{raw: raw, perr: perr}
	}()
	select {
	case outcome := <-done:
		return outcome
	case <-time.After(realCallBudget):
		t.Fatalf("真实故障注入后 %s 在 %s 内未返回（挂住）", method, realCallBudget)
		return realCallOutcome{}
	}
}

// realProcesses 走生产 monitor.processes 并解析结果（用于观察真实子进程）。
func realProcesses(t *testing.T, sortKey string, limit int) monitor.ProcessesResult {
	t.Helper()
	outcome := realCall(t, "monitor.processes", fmt.Sprintf(`{"limit":%d,"sort":%q}`, limit, sortKey))
	if outcome.perr != nil {
		t.Fatalf("生产 monitor.processes 调用失败：%s: %s", outcome.perr.Code, outcome.perr.Message)
	}
	var result monitor.ProcessesResult
	if err := json.Unmarshal(outcome.raw, &result); err != nil {
		t.Fatalf("解析 monitor.processes 结果失败：%v", err)
	}
	if len(result.Items) == 0 {
		t.Fatalf("monitor.processes 返回空进程列表（宿主 /proc 不可读？）")
	}
	return result
}

// findRealPID 在进程列表里按 PID 查找，返回命中的行与是否命中。
func findRealPID(items []monitor.ProcessInfo, pid int) (monitor.ProcessInfo, bool) {
	for _, item := range items {
		if item.PID == pid {
			return item, true
		}
	}
	return monitor.ProcessInfo{}, false
}

// waitRealField 轮询证据文件直到出现 "<prefix><value>" 行，返回 value。
func waitRealField(t *testing.T, path, prefix string) string {
	t.Helper()
	deadline := time.Now().Add(realWaitTimeout)
	var lastErr error
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, prefix) {
					return strings.TrimSpace(strings.TrimPrefix(line, prefix))
				}
			}
			lastErr = fmt.Errorf("字段 %q 尚未写入", prefix)
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待真实证据字段 %q 超时（%s）：%v", prefix, realWaitTimeout, lastErr)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// readRealEvidence 解析替身落盘的 key=value / key value 证据（memory.events 两种都覆盖）。
func readRealEvidence(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取真实证据文件 %s 失败：%v", path, err)
	}
	fields := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if key, value, ok := strings.Cut(line, "="); ok {
			fields[strings.TrimSpace(key)] = strings.TrimSpace(value)
			continue
		}
		if key, value, ok := strings.Cut(line, " "); ok {
			fields[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	return fields
}

// requireRealPIDReaped 断言进程已被回收：kill(pid, 0) 必须是 ESRCH。
func requireRealPIDReaped(t *testing.T, pid int, label string) {
	t.Helper()
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("%s pid=%d 未被回收（kill(pid,0)=%v，期望 ESRCH）", label, pid, err)
	}
}

// waitRealPathGone 等待瞬时 scope 的 cgroup 目录被 systemd 卸载。
func waitRealPathGone(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(realWaitTimeout)
	for {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 %s 消失超时（%s）", path, realWaitTimeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// lastRealLine 取多行输出的最后一条非空行（错误里带原文，不刷屏）。
func lastRealLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}
