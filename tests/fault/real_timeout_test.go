//go:build linux

// 真实超时用例（task-159）：monitor 的 Linux 生产执行面是只读 /proc、/sys 采集器，
// 自身不拉起外部命令（shell.go 仅供 darwin/windows），因此真实超时的落点是
// 「真实慢数据源 + 生产最小请求预算」，生产代码零改动：
//  1. 真实慢数据源：procRoot 指向 fixture 目录，/proc/stat 是真实 FIFO（syscall.Mkfifo），
//     写端是真实 sh 子进程（Setpgid 整组隔离，首份快照延迟 400ms、之后每 100ms 送达一份）——
//     任何无预算的消费者都会真实阻塞 ≥400ms，上游是真的慢，不是进程内旗标；
//  2. 生产最小预算：ctx.Deadline 按 methods.go 的 timeout_ms 语义构造（UnixNano），
//     无预算 sanity 调用等待真实慢上游送达（≥400ms），把 100ms 请求预算在真实流逝中耗尽；
//  3. 生产超时契约（internal/monitor collector.go 的 window()，唯一请求级超时执行点）：
//     预算已耗尽的请求必须在采样窗口入口被拒绝——errCallTimeout →
//     E_UPSTREAM「执行面故障: 调用在采样窗口内到达 deadline（剩余 -X）」，
//     立即返回、不阻塞在慢上游上（system 与 processes 同路径各断言一次）；
//  4. 无半写：KORE_STATE_DIR 指向隔离状态目录，超时前后 history.json 字节一致，
//     且无 .history-*.tmp 半成品（超时路径不触达历史落盘）；
//  5. 进程回收：真实慢上游子进程整组 SIGKILL 后 Wait 收尸，kill(pid,0)=ESRCH（无僵尸）。
//
// skip 不是通过：未开 KORE_REAL_FAULT=1 时打印原因后跳过，真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-monitor/internal/monitor"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realTimeoutBudget 是生产最小请求预算（对应请求 timeout_ms 语义）。
	realTimeoutBudget = 100 * time.Millisecond

	// realTimeoutUpstreamFirstDelay 是真实慢上游首份快照的延迟（≫ 请求预算）。
	realTimeoutUpstreamFirstDelay = 400 * time.Millisecond

	// realTimeoutUpstreamCycle 是慢上游后续快照的送达周期。
	realTimeoutUpstreamCycle = 100 * time.Millisecond
)

// TestRealTimeoutUpstreamBudgetExhausted 真实超时：真实慢上游把请求预算真实耗尽后，
// 生产执行面必须在采样窗口入口以 E_UPSTREAM 超时文案拒绝，且不阻塞、无半写、进程回收。
func TestRealTimeoutUpstreamBudgetExhausted(t *testing.T) {
	requireRealFault(t)
	requireRealBin(t, "sh", "复现命令 `mkfifo <proc>/stat && sh -c 'sleep 0.4; while :; do cat <snapshot> > <proc>/stat; sleep 0.1; done' &`")

	root := t.TempDir()
	procRoot := filepath.Join(root, "proc")
	if err := os.MkdirAll(procRoot, 0o700); err != nil {
		t.Fatalf("创建 fixture procRoot 失败：%v", err)
	}
	fifo := filepath.Join(procRoot, "stat")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("创建真实慢数据源 FIFO 失败：%v", err)
	}
	// /proc/stat 快照：真实 /proc/stat 的 cpu 行形状（parseCPUStat 要求总 cpu 行 ≥5 个计数字段）。
	snapshot := filepath.Join(root, "stat-snapshot")
	if err := os.WriteFile(snapshot, []byte(
		"cpu  120 0 240 840 0 0 0 0 0 0\n"+
			"cpu0 60 0 120 420 0 0 0 0 0 0\n"+
			"intr 4096\nctxt 8192\nbtime 1700000000\n"), 0o600); err != nil {
		t.Fatalf("写入 /proc/stat 快照失败：%v", err)
	}

	// 真实慢上游写端：真实 sh 子进程，首份延迟 400ms、每 100ms 送达一份快照。
	writer := exec.Command("sh", "-c", `sleep 0.4
while :; do
  cat "$2" > "$1" 2>/dev/null || exit 0
  sleep 0.1
done`, "sh", fifo, snapshot)
	writer.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := writer.Start(); err != nil {
		t.Fatalf("启动真实慢上游子进程失败：%v", err)
	}
	writerPID := writer.Process.Pid
	t.Cleanup(func() {
		if writer.ProcessState == nil {
			_ = syscall.Kill(-writerPID, syscall.SIGKILL)
			_, _ = writer.Process.Wait()
		}
	})

	// 隔离状态目录：超时前后的 history.json 字节对比证明无半写。
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("创建状态目录失败：%v", err)
	}
	t.Setenv("KORE_STATE_DIR", stateDir)
	collector := monitor.NewCollector(procRoot, root)

	// 生产最小预算：timeout_ms 语义（methods.go），从此刻起算，随后由真实流逝耗尽。
	deadline := time.Now().Add(realTimeoutBudget).UnixNano()

	// 证据 1：真实慢上游确实慢——无预算的生产调用必须阻塞到上游送达后才成功返回，
	// 同时把 100ms 请求预算在真实流逝中耗尽（sanity 也反证断言不是「永远失败」的假通过）。
	sanityStart := time.Now()
	sanity := callSlowUpstream(t, collector, "monitor.system", `{"history_points":2,"history_interval_s":1}`, monitor.Context{})
	sanityElapsed := time.Since(sanityStart)
	if sanity.perr != nil {
		t.Fatalf("无预算时生产 monitor.system 不应失败（真实慢上游送达后应成功）：%s: %s", sanity.perr.Code, sanity.perr.Message)
	}
	var sanityResult monitor.SystemResult
	if err := json.Unmarshal(sanity.raw, &sanityResult); err != nil {
		t.Fatalf("解析 monitor.system 结果失败：%v", err)
	}
	if sanityResult.SampledAt == "" || !sanityResult.History.Appended || sanityResult.History.Count != 1 {
		t.Fatalf("无预算 sanity 结果异常：SampledAt=%q history.count=%d appended=%t",
			sanityResult.SampledAt, sanityResult.History.Count, sanityResult.History.Appended)
	}
	sanityFloor := realTimeoutUpstreamFirstDelay - 100*time.Millisecond
	if sanityElapsed < sanityFloor {
		t.Fatalf("无预算调用耗时 %s，未体现真实慢上游首份延迟（应 ≥%s）", sanityElapsed, sanityFloor)
	}

	// 基线：sanity 已把首个采样点原子落盘（历史文件存在，是超时对比的基线）。
	historyPath := filepath.Join(stateDir, "history.json")
	baseline, err := os.ReadFile(historyPath)
	if err != nil {
		t.Fatalf("sanity 采样后 history.json 应已存在：%v", err)
	}

	// 证据 2：预算耗尽后，生产执行面在采样窗口入口拒绝（system 与 processes 同路径）。
	for _, m := range []struct{ name, method, params string }{
		{"system", "monitor.system", `{"history_points":2,"history_interval_s":1}`},
		{"processes", "monitor.processes", `{"limit":5}`},
	} {
		t.Run(m.name, func(t *testing.T) {
			refusedStart := time.Now()
			outcome := callSlowUpstream(t, collector, m.method, m.params, monitor.Context{Deadline: deadline})
			refusedElapsed := time.Since(refusedStart)
			if outcome.raw != nil {
				t.Fatalf("预算耗尽后 %s 仍返回结果（应拒绝）：%s", m.method, outcome.raw)
			}
			if outcome.perr == nil {
				t.Fatalf("预算耗尽后 %s 未返回错误（生产窗口未拒绝）", m.method)
			}
			if outcome.perr.Code != pluginapi.E_UPSTREAM {
				t.Fatalf("%s 错误码=%q，期望 E_UPSTREAM（message=%q）", m.method, outcome.perr.Code, outcome.perr.Message)
			}
			for _, want := range []string{"调用在采样窗口内到达 deadline", "剩余 -"} {
				if !strings.Contains(outcome.perr.Message, want) {
					t.Fatalf("%s 超时文案 %q 未含生产契约片段 %q", m.method, outcome.perr.Message, want)
				}
			}
			if refusedElapsed > 500*time.Millisecond {
				t.Fatalf("预算耗尽后 %s 耗时 %s 才拒绝（应立即返回，不阻塞在真实慢上游上）", m.method, refusedElapsed)
			}
			t.Logf("真实超时证据（%s）：预算 %s 于等待真实慢上游时耗尽；拒绝耗时 %s；文案：%s",
				m.method, realTimeoutBudget, refusedElapsed, outcome.perr.Message)
		})
	}

	// 证据 3：无半写——超时路径不触达历史落盘，history.json 与基线字节一致、无临时文件残留。
	after, err := os.ReadFile(historyPath)
	if err != nil {
		t.Fatalf("读取超时后 history.json 失败：%v", err)
	}
	if !bytes.Equal(baseline, after) {
		t.Fatalf("超时后 history.json 被改动（半写）：基线 %d 字节 → 现在 %d 字节", len(baseline), len(after))
	}
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		t.Fatalf("读取状态目录失败：%v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".history-") && strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("超时后遗留半成品临时文件：%s", entry.Name())
		}
	}

	// 证据 4：进程回收——真实慢上游子进程整组 SIGKILL 后 Wait 收尸，kill(pid,0)=ESRCH。
	if err := syscall.Kill(-writerPID, syscall.SIGKILL); err != nil {
		t.Fatalf("回收真实慢上游进程组失败：%v", err)
	}
	waitErr := writer.Wait()
	exitErr, ok := waitErr.(*exec.ExitError)
	if !ok {
		t.Fatalf("真实慢上游子进程 pid=%d Wait 返回 %v，期望 *exec.ExitError", writerPID, waitErr)
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("真实慢上游子进程 pid=%d 的 Wait 状态不是 SIGKILL：%+v（err=%v）", writerPID, status, waitErr)
	}
	requireRealPIDReaped(t, writerPID, "真实慢上游子进程")

	t.Logf("真实超时证据：FIFO=%s；写端 pid=%d（首份延迟 %s / 周期 %s）已整组回收；"+
		"sanity 无预算调用 %s（真实慢上游送达后成功，history.count=1）；预算 %s 在真实流逝中耗尽后 "+
		"system/processes 均立即返回 E_UPSTREAM「调用在采样窗口内到达 deadline」；history.json 与基线字节一致、.history-*.tmp 残留 0",
		fifo, writerPID, realTimeoutUpstreamFirstDelay, realTimeoutUpstreamCycle, sanityElapsed, realTimeoutBudget)
}

// callSlowUpstream 在 goroutine 里对注入真实慢数据源的生产执行面发起一次调用，
// 并强制在 realCallBudget 内收敛；执行面是生产 monitor.Call，仅数据源根目录按
// Collector 的既有注入点（NewCollector）指向 fixture，生产代码零改动。
func callSlowUpstream(t *testing.T, exec monitor.Executor, method, params string, ctx monitor.Context) realCallOutcome {
	t.Helper()
	done := make(chan realCallOutcome, 1)
	go func() {
		raw, perr := monitor.Call(method, json.RawMessage(params), exec, ctx)
		done <- realCallOutcome{raw: raw, perr: perr}
	}()
	select {
	case outcome := <-done:
		return outcome
	case <-time.After(realCallBudget):
		t.Fatalf("真实慢上游 %s 在 %s 内未返回（挂住）", method, realCallBudget)
		return realCallOutcome{}
	}
}
