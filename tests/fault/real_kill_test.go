//go:build linux

// 真实 SIGKILL 用例：monitor 的生产执行面是只读 /proc 采集器，本身不拉起外部命令，
// 因此「替身」选一个真实 OS 子进程（shell 死循环，CPU% 稳定 >0，保证落在 top-500 采样窗内）：
//  1. 真子进程存活时，生产 monitor.processes 必须返回该 PID（插件确实在看真实 /proc）；
//  2. 测试从外部 kill -9（等价于运维强杀 / 内核 OOM 收尸），Wait 必须给出内核归因
//     「signaled + SIGKILL」而不是伪造错误串；
//  3. 再采样时该 PID 必须消失（无幽灵行），且 kill(pid,0)=ESRCH 证明进程已被回收；
//
// skip 不是通过：未开 KORE_REAL_FAULT=1 时打印原因后跳过，真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"errors"
	"os/exec"
	"syscall"
	"testing"
)

func TestRealSIGKILLMonitoredProcess(t *testing.T) {
	requireRealFault(t)
	requireRealBin(t, "sh", "复现命令 `sh -c 'while :; do :; done' & pid=$!; kill -9 $pid`")

	cmd := exec.Command("sh", "-c", "while :; do :; done")
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动真实 SIGKILL 替身失败：%v", err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})

	// 证据 1：真实子进程存活时，生产采样面必须看到它（CPU 排序，100% 忙进程稳定进 top-500）。
	before := realProcesses(t, "cpu", 500)
	item, ok := findRealPID(before.Items, pid)
	if !ok {
		t.Fatalf("真实替身 pid=%d 存活，但生产 monitor.processes（limit=500, sort=cpu, total=%d）未返回该 PID",
			pid, before.Total)
	}

	// 证据 2：外部 kill -9，内核归因必须是 SIGKILL（不是测试构造的 error 字符串）。
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill -9 真实子进程 pid=%d 失败：%v", pid, err)
	}
	waitErr := cmd.Wait()
	exitErr, ok := waitErr.(*exec.ExitError)
	if !ok {
		t.Fatalf("真实子进程 pid=%d Wait 返回 %v，期望 *exec.ExitError（被信号终止）", pid, waitErr)
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("真实子进程 pid=%d 的 Wait 状态不是 SIGKILL：%+v（err=%v）", pid, status, waitErr)
	}

	// 证据 3：SIGKILL 后生产采样不得再返回幽灵行；进程已被回收。
	after := realProcesses(t, "cpu", 500)
	if ghost, ok := findRealPID(after.Items, pid); ok {
		t.Fatalf("SIGKILL 后 monitor.processes 仍返回幽灵行：%+v", ghost)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("SIGKILL 后 pid=%d 未被回收（kill(pid,0)=%v，期望 ESRCH）", pid, err)
	}

	t.Logf("真实 SIGKILL 证据：替身 pid=%d comm=%q 外部 kill -9；内核 Wait 状态 signaled=SIGKILL；"+
		"kill(pid,0)=ESRCH；monitor.processes 采样前含该 PID、SIGKILL 后不再返回（无幽灵行）",
		pid, item.Comm)
}
