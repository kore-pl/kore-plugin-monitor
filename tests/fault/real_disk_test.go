//go:build linux

// 真实 ENOSPC 用例：monitor 唯一的持久化写入面是历史曲线
// <KORE_STATE_DIR>/history.json（internal/monitor/history.go：CreateTemp → Write →
// Chmod → Rename，失败只落 warning、不中断本次采集）。本用例在 64 KiB tmpfs 上走这条
// 生产落盘路径，由内核返回真实 ENOSPC，断言「可读降级 + 不丢内存样本 + 无半成品残留」。
//
// 挂 64 KiB tmpfs 需要 CAP_SYS_ADMIN，因此父用例用 `unshare -rm` 复跑本测试二进制、
// 只执行子用例；父进程只做环境探测与结论转述，子进程里的断言全是硬失败（不 skip），
// 避免「子进程 skip、父进程 exit 0」的假通过。
package fault

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/pengtang1024/kore-plugin-monitor/internal/monitor"
)

const (
	// realENOSPCChildDirEnv 把「已在 user+mount 命名空间内」传达给复用的测试二进制：
	// 值为挂了 64 KiB tmpfs 的数据根目录。
	realENOSPCChildDirEnv = "KORE_MON_REAL_ENOSPC_DIR"

	// realENOSPCTmpfsSize 是 tmpfs 容量：远小于一次性写入量。
	realENOSPCTmpfsSize = "64k"

	// realENOSPCFloodKiB 是控制组写出的 KiB 数（400 KiB ≫ 64 KiB 限额）。
	realENOSPCFloodKiB = 400

	// realENOSPCProbeDir 是 tmpfs 内为历史文件预留的状态目录名。
	realENOSPCStateDirName = "state"
)

// TestRealENOSPCHistoryWriteWarning 真实 ENOSPC：64 KiB tmpfs 上 monitor.system 的
// 历史落盘必须失败为可读 warning（含内核 errno 原文 no space left on device），
// 本次采样点仍保留在返回结果中（降级不丢数据），且不留下 .history-*.tmp 半成品。
func TestRealENOSPCHistoryWriteWarning(t *testing.T) {
	requireRealFault(t)
	if dir := os.Getenv(realENOSPCChildDirEnv); dir != "" {
		requireRealENOSPCHistoryWarning(t, dir)
		return
	}

	unshare := requireRealBin(t, "unshare",
		"复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=400'`")
	sh := requireRealBin(t, "sh",
		"复现命令 `sh -c 'dd if=/dev/zero of=/dev/full bs=1024 count=1'`")
	requireRealBin(t, "mount", "复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir>'`")
	requireRealBin(t, "dd", "复现命令 `dd if=/dev/zero of=<dir>/x bs=1024 count=400`")

	binary, err := os.Executable()
	if err != nil {
		t.Fatalf("定位测试二进制失败：%v", err)
	}
	dir := t.TempDir()

	// 环境探测：同一命名空间里挂 64 KiB tmpfs 并写 400 KiB，必须拿到内核 ENOSPC。
	// 不具备 user namespace / tmpfs 限额的宿主在这里 skip，并打印可复现命令与原文。
	probe := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
mkdir -p "$1/` + realENOSPCStateDirName + `" || exit 98
dd if=/dev/zero of="$1/probe.bin" bs=1024 count=` + fmt.Sprint(realENOSPCFloodKiB) + ` 2>&1
status=$?
rm -f "$1/probe.bin"
exit $status`
	probeOut, probeErr := exec.Command(unshare, "-rm", sh, "-c", probe, "sh", dir).CombinedOutput()
	if probeErr == nil || !strings.Contains(string(probeOut), "No space left on device") {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：user+mount 命名空间或 tmpfs 限额不可用（退出：%v；原文：%s）；"+
				"复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=%s tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=%d'`",
			probeErr, lastRealLine(string(probeOut)), realENOSPCTmpfsSize, realENOSPCFloodKiB))
	}

	// 子用例：同一二进制在新命名空间内只跑本用例，断言落在生产历史落盘路径上。
	child := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
mkdir -p "$1/` + realENOSPCStateDirName + `" || exit 98
dd if=/dev/zero of="$1/fill" bs=4096 count=400 >/dev/null 2>&1 || true
exec "$2" -test.run='^TestRealENOSPCHistoryWriteWarning$' -test.v -test.timeout=120s`
	cmd := exec.Command(unshare, "-rm", sh, "-c", child, "sh", dir, binary)
	cmd.Env = append(os.Environ(),
		realFaultGate+"=1",
		realENOSPCChildDirEnv+"="+dir,
		"KORE_STATE_DIR="+filepath.Join(dir, realENOSPCStateDirName))
	childOut, childErr := cmd.CombinedOutput()
	if childErr != nil {
		t.Fatalf("真实 ENOSPC 子用例失败（退出 %v）：\n%s", childErr, childOut)
	}
	if !strings.Contains(string(childOut), "真实 ENOSPC 证据") {
		t.Fatalf("子用例退出 0 但没有 ENOSPC 证据标记（skip 不等于通过）：\n%s", childOut)
	}
	for _, line := range strings.Split(string(childOut), "\n") {
		if strings.Contains(line, "真实 ENOSPC 证据") {
			t.Logf("子用例证据：%s", strings.TrimSpace(line))
		}
	}
	t.Logf("真实 ENOSPC 父进程核对：子用例在 unshare -rm 命名空间内 exit 0 且带证据标记；末行：%s",
		lastRealLine(string(childOut)))
}

// requireRealENOSPCHistoryWarning 是命名空间内的子用例：在已写满的 64 KiB tmpfs 上
// 走真实 monitor.system 历史落盘路径，断言内核 ENOSPC 被降级为可读 warning。
func requireRealENOSPCHistoryWarning(t *testing.T, root string) {
	t.Helper()

	// 证据 0：数据根容量确实是 64 KiB（tmpfs 限额已生效，不是普通目录）。
	var stat syscall.Statfs_t
	if err := syscall.Statfs(root, &stat); err != nil {
		t.Fatalf("statfs %s 失败：%v", root, err)
	}
	totalBytes := stat.Blocks * uint64(stat.Bsize)
	if totalBytes == 0 || totalBytes > 128<<10 {
		t.Fatalf("数据根容量 = %d 字节，期望 ≤128 KiB 的 tmpfs 限额（限额未生效）", totalBytes)
	}

	// 证据 1：控制组——内核对本目录的 400 KiB 写入真的返回 ENOSPC。
	probePath := filepath.Join(root, "kernel-probe.bin")
	writeErr := os.WriteFile(probePath, make([]byte, realENOSPCFloodKiB<<10), 0o600)
	_ = os.Remove(probePath)
	if !errors.Is(writeErr, syscall.ENOSPC) {
		t.Fatalf("控制组：写 %d KiB 未返回 ENOSPC，而是 %v", realENOSPCFloodKiB, writeErr)
	}

	// 证据 2：生产历史落盘路径。KORE_STATE_DIR 指向 tmpfs 内已创建的状态目录，
	// 首次采样必然追加一个点并尝试落盘 → 内核 ENOSPC。
	stateDir := os.Getenv("KORE_STATE_DIR")
	if stateDir == "" {
		t.Fatalf("KORE_STATE_DIR 未指向 tmpfs 状态目录")
	}
	outcome := realCall(t, "monitor.system", `{"history_points":2,"history_interval_s":1}`)
	if outcome.perr != nil {
		t.Fatalf("历史落盘 ENOSPC 不应中断采集，但 monitor.system 返回 %s: %s",
			outcome.perr.Code, outcome.perr.Message)
	}
	if outcome.raw == nil {
		t.Fatalf("monitor.system 返回空结果体")
	}
	var result monitor.SystemResult
	if err := json.Unmarshal(outcome.raw, &result); err != nil {
		t.Fatalf("解析 monitor.system 结果失败：%v", err)
	}
	if !result.History.Appended || result.History.Count != 1 {
		t.Fatalf("ENOSPC 后内存采样点丢失：appended=%t count=%d（期望首次调用追加 1 点）",
			result.History.Appended, result.History.Count)
	}
	warningText := strings.Join(result.Warnings, "\n")
	for _, want := range []string{"保存历史曲线失败", "no space left on device"} {
		if !strings.Contains(warningText, want) {
			t.Fatalf("warning 未含 %q；实际 warnings：%v", want, result.Warnings)
		}
	}

	// 证据 3：原子写的临时文件已清理，历史文件未落地半成品。
	if _, err := os.Stat(filepath.Join(stateDir, "history.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ENOSPC 后 history.json 不应存在（半成品落盘），stat=%v", err)
	}
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		t.Fatalf("读取状态目录 %s 失败：%v", stateDir, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".history-") && strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("ENOSPC 后遗留半成品临时文件：%s", entry.Name())
		}
	}

	t.Logf("真实 ENOSPC 证据：tmpfs 容量 %d 字节；控制组 %d KiB 写入 → ENOSPC；"+
		"monitor.system 成功返回且 warning 含 errno 原文「no space left on device」；"+
		"内存采样点 count=%d appended=%t；history.json 未落地、.history-*.tmp 残留 0",
		totalBytes, realENOSPCFloodKiB, result.History.Count, result.History.Appended)
}
