//go:build linux

// 真实 cgroup 内存软限用例（软限节流，不斩杀）：资源红线是目标，不是斩杀线。
//
// 旧实现用 systemd 用户瞬时 scope（MemoryMax=32M + MemorySwapMax=0）制造真实
// 内核 OOM（python 被 SIGKILL），与「被动被杀在任何情况下都不允许」冲突。
//
// 新实现只施加 memory.high 软限（公共基础设施见 cgroup_softlimit_test.go）：
//  1. 在当前进程所属 cgroup 的可写祖先上直接建委派子树（不经 systemd 瞬时 scope），
//     memory.max / memory.swap.max 显式钉在 max——内核没有可执行的斩杀线；
//  2. 启动器脚本先把自己登记进子树，再把 memory.high 设为「当前用量 + 4 MiB」，
//     然后 exec 真实 python3：分配并触碰约 8 MiB，落 ready 标记后 sleep；
//  3. 生产 monitor.processes 在软限期间能采样到该 pid（本仓生产面是 /proc 采集器）；
//     观测到 memory.events.high ≥ 1 后把软限放宽（仍无硬限），随后 SIGTERM 收尾；
//  4. 断言 high ≥ 1、oom = oom_kill = 0、软限期间进程存活、结束后无残留 pid / 幽灵行。
//
// 环境不具备 cgroup v2 委派子树时 createFaultCgroup 显式 Skip，不伪造结果。
// 真实注入仍由 KORE_REAL_FAULT=1 门控，单独验收命令：
// `KORE_REAL_FAULT=1 go test -count=1 -run TestRealCgroup ./tests/fault/`
package fault

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	// realCgroupSoftHeadroom 是软限余量：python 解释器一启动就会越过它，必然触发
	// 高水位节流，但 memory.high 不会杀进程。
	realCgroupSoftHeadroom = 4 << 20
	// realCgroupHogBytes 是替身触碰的匿名内存：确定性地把用量推过软限。
	realCgroupHogBytes = 8 << 20
	// realCgroupSettleSeconds 是触碰完成后替身的驻留时长（秒），给观测留窗口。
	realCgroupSettleSeconds = 30
	// realCgroupReadyBudget 是等待替身完成一次越过软限的分配并落 ready 标记的上限。
	realCgroupReadyBudget = 30 * time.Second
	// realCgroupHighBudget 是等待内核高水位事件的上限。
	realCgroupHighBudget = 20 * time.Second
)

// realCgroupHogProgram 是替身的 python 正文：分配 8 MiB 并逐页触碰（真正落页），
// 落 ready 标记后驻留，等待测试观测软限事件与生产采样。
const realCgroupHogProgram = `import sys, time
buf = bytearray(%d)
for offset in range(0, len(buf), 4096):
    buf[offset] = 1
with open(sys.argv[1], "a") as evidence:
    evidence.write("ready=1\n")
time.sleep(%d)
`

// writeSoftLimitLauncher 写启动器：先把自身登记进委派子树、收紧 memory.high，
// 再 exec 真实 python3。子进程从 exec 前就在软限内，测试无需改任何生产 argv。
func writeSoftLimitLauncher(t *testing.T, dir, cgroupDir, python3, evidence string) string {
	t.Helper()
	program := filepath.Join(dir, "hog.py")
	if err := os.WriteFile(program, []byte(fmt.Sprintf(realCgroupHogProgram,
		realCgroupHogBytes, realCgroupSettleSeconds)), 0o644); err != nil {
		t.Fatalf("写入 python 替身 %s 失败：%v", program, err)
	}
	body := fmt.Sprintf(`#!/bin/sh
printf 'pid=%%s\n' "$$" >> %s
printf '%%s\n' "$$" > %s
if [ "$(cat %s)" = "max" ]; then
  current=$(cat %s)
  echo $((current + %d)) > %s
fi
exec %s %s %s
`,
		shellQuote(evidence),
		shellQuote(filepath.Join(cgroupDir, "cgroup.procs")),
		shellQuote(filepath.Join(cgroupDir, "memory.high")),
		shellQuote(filepath.Join(cgroupDir, "memory.current")),
		realCgroupSoftHeadroom,
		shellQuote(filepath.Join(cgroupDir, "memory.high")),
		shellQuote(python3),
		shellQuote(program),
		shellQuote(evidence),
	)
	return writeRealExecutable(t, filepath.Join(dir, "softlimit-launcher.sh"), body)
}

// waitRealMarker 轮询证据文件直到出现 "<prefix><value>" 行，返回 value。
// 与 waitRealField 的区别是预算可调：软限下的分配会被节流放慢，需要更宽的窗口。
func waitRealMarker(t *testing.T, path, prefix string, budget time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		if data, err := os.ReadFile(path); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, prefix) {
					return strings.TrimPrefix(line, prefix)
				}
			}
		}
		if time.Now().After(deadline) {
			data, _ := os.ReadFile(path)
			t.Fatalf("等待真实标记 %q 超时（%s）：证据=%q", prefix, budget, string(data))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// shellQuote 把路径单引号转义，嵌入 sh 命令时保持字面量。
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// TestRealCgroupMemoryHighSoftLimit 真实 cgroup 内存软限：委派子树内先收紧
// memory.high，替身越过软限但全程存活；生产 monitor.processes 如实采样其存在与消失。
func TestRealCgroupMemoryHighSoftLimit(t *testing.T) {
	requireRealFault(t)
	python3 := requireRealBin(t, "python3", "复现命令 `python3 -c 'b=bytearray(8<<20)'`")
	sh := requireRealBin(t, "sh", "复现命令 `sh -c 'echo $$ > <cgroupDir>/cgroup.procs'`")
	cgroupDir := createFaultCgroup(t, "monitor")

	dir := t.TempDir()
	evidence := filepath.Join(dir, "evidence.txt")
	launcher := writeSoftLimitLauncher(t, dir, cgroupDir, python3, evidence)

	var output strings.Builder
	cmd := exec.Command(sh, launcher)
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动真实软限替身失败：%v", err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})

	// 替身已在 exec 前登记进子树；exec 后 python3 继承同一 PID 与 cgroup。
	pidText := waitRealMarker(t, evidence, "pid=", realWaitTimeout)
	pid, err := strconv.Atoi(pidText)
	if err != nil || pid <= 0 {
		t.Fatalf("软限替身 PID 非法：%q（%v）；输出=%s", pidText, err, output.String())
	}
	// ready 说明替身在软限内完成了一次越过 high 的分配且仍存活。
	waitRealMarker(t, evidence, "ready=", realCgroupReadyBudget)

	appliedHigh := strings.TrimSpace(readCgroupFile(t, filepath.Join(cgroupDir, "memory.high")))
	if appliedHigh == "max" {
		t.Fatalf("启动器未收紧 memory.high（仍为 max）：软限未施加；输出=%s", output.String())
	}

	// 生产面观测：替身存活时 monitor.processes 必须采样到该 PID。
	aliveItems := realProcesses(t, "mem", 500)
	if _, ok := findRealPID(aliveItems.Items, pid); !ok {
		t.Fatalf("软限替身 pid=%d 存活，但生产 monitor.processes（limit=500, sort=mem, total=%d）未返回该 PID；输出=%s",
			pid, aliveItems.Total, output.String())
	}

	// 内核事实：软限真的触发（节流 / 回收），期间进程必须存活。
	events := waitCgroupHigh(t, cgroupDir, 1, realCgroupHighBudget)
	requireProcessAlive(t, pid, output.String())
	if events.OOM != 0 || events.OOMKill != 0 {
		t.Fatalf("软限期间出现 OOM 事件（违反资源红线）：oom=%d oom_kill=%d\n%s",
			events.OOM, events.OOMKill, events.raw)
	}

	// 撤销软限（置 max，仍无硬限），再可控收尾替身。
	relaxMemoryHighToMax(t, cgroupDir)
	stopPluginGracefully(t, cmd)

	// 收尾证据：子树无残留进程、PID 已回收、生产采样无幽灵行。
	if pids := cgroupPids(cgroupDir); len(pids) != 0 {
		t.Fatalf("软限替身结束后子树仍有残留进程：%v", pids)
	}
	requireRealPIDReaped(t, pid, "软限替身")
	afterItems := realProcesses(t, "mem", 500)
	if ghost, ok := findRealPID(afterItems.Items, pid); ok {
		t.Fatalf("软限替身结束后 monitor.processes 仍返回幽灵行：%+v", ghost)
	}

	final := readCgroupEvents(t, cgroupDir)
	if final.OOM != 0 || final.OOMKill != 0 {
		t.Fatalf("软限用例收尾时出现 OOM 事件：oom=%d oom_kill=%d\n%s",
			final.OOM, final.OOMKill, final.raw)
	}
	t.Logf("软限事实：memory.max=%s memory.swap.max=%s memory.high(施加)=%s；"+
		"memory.events high=%d（节流次数）oom=%d oom_kill=%d；替身 pid=%d 全程存活，"+
		"结束后子树无残留、kill(pid,0)=ESRCH、monitor.processes 不再返回（无幽灵行）",
		strings.TrimSpace(readCgroupFile(t, filepath.Join(cgroupDir, "memory.max"))),
		strings.TrimSpace(readCgroupFile(t, filepath.Join(cgroupDir, "memory.swap.max"))),
		appliedHigh, final.High, final.OOM, final.OOMKill, pid)
}

// readCgroupFile 读取 cgroup 控制文件原文（仅用于断言/日志）。
func readCgroupFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s 失败：%v", path, err)
	}
	return string(data)
}
