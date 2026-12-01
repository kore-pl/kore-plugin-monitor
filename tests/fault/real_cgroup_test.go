//go:build linux

// 真实 cgroup 内存超限用例：monitor 的生产执行面是 /proc 采集器（不读 cgroup 统计），
// 因此 cgroup 故障落在「被监控进程被真实内核 OOM 收尸」这一可观察事实上：
//  1. systemd 用户瞬时 scope 施加 MemoryMax=32M + MemorySwapMax=0 + OOMPolicy=continue；
//  2. 替身在 scope 内起 python3 触碰 128 MiB → 内核 OOM killer 以 SIGKILL 终止它；
//  3. 生产 monitor.processes 在替身存活时能采样到该 PID，scope 结束后该 PID 消失（无幽灵行）；
//  4. 内核事实可查：memory.max=33554432、memory.swap.max=0、memory.events oom_kill≥1、
//     hog 退出状态 137、瞬时 scope 无残留。
//
// 环境不具备（systemd 用户会话 / cgroup v2 / python3）时 skip 并打印复现命令与原文——
// skip 不是通过，真实注入由 `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	// realCgroupMemoryMax 是瞬时 scope 的内存上限（与任务口径一致）。
	realCgroupMemoryMax = "32M"
	// realCgroupMemoryBytes 是 32M 的字节数，用于核对 scope 内 memory.max 实际生效值。
	realCgroupMemoryBytes = 32 << 20
	// realCgroupHogBytes 是替身触碰的匿名内存：远大于 32M 限额，保证触发内核 OOM。
	realCgroupHogBytes = 128 << 20
	// realCgroupKilledStatus 是 shell 观察到的「子进程被 SIGKILL 终止」退出状态（128+9）。
	realCgroupKilledStatus = 137
	// realCgroupScopeBudget 是等待瞬时 scope 结束的上限。
	realCgroupScopeBudget = 30 * time.Second
)

// realCgroupSupport 是 cgroup 用例依赖的用户态命令绝对路径。
type realCgroupSupport struct {
	systemdRun string
}

// realCgroupWrapperBody 是 scope 内的替身：先记录自身 cgroup 与限额（证明它在 scope 内），
// 停留 3s 给生产采样留窗口，再起 python3 触碰 128 MiB 触发内核 OOM，最后把子进程退出
// 状态与 memory.events 落盘，并以该状态退出——scope 回到调用方时必须是一次失败。
const realCgroupWrapperBody = `#!/bin/sh
evidence="$1"
cgroup_path=$(sed -n 's/^0:://p' /proc/self/cgroup)
{
  echo "pid=$$"
  echo "cgroup=$cgroup_path"
  echo "memory.max=$(cat "/sys/fs/cgroup$cgroup_path/memory.max" 2>/dev/null)"
  echo "memory.swap.max=$(cat "/sys/fs/cgroup$cgroup_path/memory.swap.max" 2>/dev/null)"
} >> "$evidence"
sleep 3
python3 -c 'a = b"x" * (128 << 20)' &
hog_pid=$!
echo "hog_pid=$hog_pid" >> "$evidence"
wait "$hog_pid"
hog_status=$?
{
  echo "hog_status=$hog_status"
  cat "/sys/fs/cgroup$cgroup_path/memory.events" 2>/dev/null
} >> "$evidence"
exit "$hog_status"
`

// requireRealCgroupSupport 做真实注入前的环境探测：门控、命令、用户会话变量、cgroup v2，
// 并在一个一次性 scope 上核对 MemoryMax=32M 确实生效。任何一项不满足都 skip 并打印
// 原因与复现命令，不把环境缺失伪装成通过。
func requireRealCgroupSupport(t *testing.T) realCgroupSupport {
	t.Helper()
	requireRealFault(t)
	support := realCgroupSupport{
		systemdRun: requireRealBin(t, "systemd-run",
			"复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- python3 -c 'a=b\"x\"*(128<<20)'`"),
	}
	requireRealBin(t, "sh", "复现命令 `sh -c 'cat /sys/fs/cgroup$(sed -n \"s/^0:://p\" /proc/self/cgroup)/memory.max'`")
	requireRealBin(t, "python3", "复现命令 `python3 -c 'a=b\"x\"*(128<<20)'`")

	if strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")) == "" || strings.TrimSpace(os.Getenv("DBUS_SESSION_BUS_ADDRESS")) == "" {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：缺少 systemd 用户会话变量（XDG_RUNTIME_DIR=%q，DBUS_SESSION_BUS_ADDRESS=%q）；"+
				"复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- true`",
			os.Getenv("XDG_RUNTIME_DIR"), os.Getenv("DBUS_SESSION_BUS_ADDRESS")))
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs("/sys/fs/cgroup", &stat); err != nil || stat.Type != 0x63677270 {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：/sys/fs/cgroup 不是 cgroup v2（err=%v，type=%#x）；本用例依赖 cgroup v2 的 memory.max 与 memory.events",
			err, stat.Type))
	}

	// 预检：用户管理器可达，且 scope 上两个内存属性真的落进 cgroup。
	probeUnit := fmt.Sprintf("kore-mon-cgroup-probe-%d-%d", os.Getpid(), time.Now().UnixNano())
	probe := `cgroup_path=$(sed -n 's/^0:://p' /proc/self/cgroup); cat "/sys/fs/cgroup$cgroup_path/memory.max"`
	out, err := exec.Command(support.systemdRun, "--user", "--quiet", "--collect", "--scope",
		"--unit="+probeUnit, "-p", "MemoryMax="+realCgroupMemoryMax, "-p", "MemorySwapMax=0",
		"-p", "OOMPolicy=continue", "--", "sh", "-c", probe).CombinedOutput()
	if err != nil {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：systemd-run --user --scope 预检失败（退出 %v；原文：%s）；"+
				"复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- sh -c 'cat /sys/fs/cgroup$(sed -n \"s/^0:://p\" /proc/self/cgroup)/memory.max'`",
			err, lastRealLine(string(out))))
	}
	if got := strings.TrimSpace(string(out)); got != strconv.Itoa(realCgroupMemoryBytes) {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：瞬时 scope 的 memory.max=%q，期望 %d（限额未生效）；原文：%s",
			got, realCgroupMemoryBytes, lastRealLine(string(out))))
	}
	return support
}

// TestRealCgroupOOMKilledProcessGone 真实 cgroup 内存超限：scope 内替身被内核 OOM 以
// SIGKILL 终止，生产 monitor.processes 采样反映其消失；同时核对 memory.max / swap /
// memory.events / 退出状态 / scope 无残留五条内核事实。
func TestRealCgroupOOMKilledProcessGone(t *testing.T) {
	support := requireRealCgroupSupport(t)

	dir := t.TempDir()
	evidence := filepath.Join(dir, "evidence.txt")
	wrapper := writeRealExecutable(t, filepath.Join(dir, "cgroup-wrapper.sh"), realCgroupWrapperBody)
	unit := fmt.Sprintf("kore-mon-cgroup-%d-%d", os.Getpid(), time.Now().UnixNano())

	cmd := exec.Command(support.systemdRun, "--user", "--quiet", "--collect", "--scope",
		"--unit="+unit, "-p", "MemoryMax="+realCgroupMemoryMax, "-p", "MemorySwapMax=0",
		"-p", "OOMPolicy=continue", "--", wrapper, evidence)
	var scopeOutput strings.Builder
	cmd.Stdout = &scopeOutput
	cmd.Stderr = &scopeOutput
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动真实 cgroup scope 失败：%v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	// 证据 1：替身在 scope 内存活时，生产 monitor.processes 必须采样到该 PID。
	pidText := waitRealField(t, evidence, "pid=")
	pid, err := strconv.Atoi(pidText)
	if err != nil || pid <= 0 {
		t.Fatalf("scope 替身 PID 非法：%q（%v）", pidText, err)
	}
	aliveItems := realProcesses(t, "mem", 500)
	if _, ok := findRealPID(aliveItems.Items, pid); !ok {
		t.Fatalf("scope 替身 pid=%d 存活，但生产 monitor.processes（limit=500, sort=mem, total=%d）未返回该 PID",
			pid, aliveItems.Total)
	}

	// 等待 scope 结束：替身退出码必须是 137（128+SIGKILL）。
	var waitErr error
	select {
	case waitErr = <-done:
	case <-time.After(realCgroupScopeBudget):
		t.Fatalf("真实 cgroup scope 在 %s 内未结束（挂住）：%s", realCgroupScopeBudget, scopeOutput.String())
	}
	exitErr, ok := waitErr.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != realCgroupKilledStatus {
		t.Fatalf("真实 scope 退出状态 = %v（期望 exit %d）：%s", waitErr, realCgroupKilledStatus, scopeOutput.String())
	}

	// 证据 2：内核事实（全部来自 /sys/fs/cgroup 与 shell 的 wait 状态，不是测试构造）。
	fields := readRealEvidence(t, evidence)
	if got := fields["memory.max"]; got != strconv.Itoa(realCgroupMemoryBytes) {
		t.Fatalf("scope 内 memory.max = %q，期望 %d（限额未生效）", got, realCgroupMemoryBytes)
	}
	if got := fields["memory.swap.max"]; got != "0" {
		t.Fatalf("scope 内 memory.swap.max = %q，期望 0（swap 未关闭）", got)
	}
	if got := fields["hog_status"]; got != strconv.Itoa(realCgroupKilledStatus) {
		t.Fatalf("内存 hog 退出状态 = %q，期望 %d（未被 SIGKILL）", got, realCgroupKilledStatus)
	}
	oomKill, err := strconv.Atoi(fields["oom_kill"])
	if err != nil || oomKill < 1 {
		t.Fatalf("memory.events oom_kill = %q（期望 ≥1；证据：%v）", fields["oom_kill"], fields)
	}
	hogPID, err := strconv.Atoi(fields["hog_pid"])
	if err != nil || hogPID <= 0 {
		t.Fatalf("内存 hog PID 非法：%q（%v）", fields["hog_pid"], err)
	}

	// 证据 3：scope 结束后生产采样不得返回幽灵行；两个进程都已被回收。
	afterItems := realProcesses(t, "mem", 500)
	for _, vanished := range []struct {
		label string
		pid   int
	}{{"scope 替身", pid}, {"内存 hog", hogPID}} {
		if ghost, ok := findRealPID(afterItems.Items, vanished.pid); ok {
			t.Fatalf("cgroup OOM 后 monitor.processes 仍返回幽灵行（%s）：%+v", vanished.label, ghost)
		}
		requireRealPIDReaped(t, vanished.pid, vanished.label)
	}

	// 证据 4：瞬时 scope 的 cgroup 目录被 systemd 卸载，无残留。
	cgroupPath := strings.TrimPrefix(strings.TrimSpace(fields["cgroup"]), "/")
	if cgroupPath == "" {
		t.Fatalf("scope 未记录 cgroup 路径：%v", fields)
	}
	waitRealPathGone(t, filepath.Join("/sys/fs/cgroup", cgroupPath))

	t.Logf("真实 cgroup OOM 证据：scope=%s memory.max=%s memory.swap.max=0；"+
		"hog pid=%d 被 SIGKILL（退出状态 %d，memory.events oom_kill=%d）；"+
		"monitor.processes 采样前含替身 pid=%d、scope 结束后替身与 hog 均不再返回且 kill(pid,0)=ESRCH；scope 无残留",
		unit, fields["memory.max"], hogPID, realCgroupKilledStatus, oomKill, pid)
}
