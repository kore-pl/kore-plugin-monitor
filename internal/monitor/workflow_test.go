package monitor

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 告警工作流单测全部使用 t.TempDir + httptest，不连任何真实邮件服务器 / 外部网络。
// 时钟通过 alertClock 注入固定值，避免任何定时器或 time.Sleep 长尾（G-19）。

func workflowState(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("KORE_STATE_DIR", dir)
	return dir
}

func fixedClock(t *testing.T, start time.Time) *time.Time {
	t.Helper()
	clock := start
	original := alertClock
	alertClock = func() time.Time { return clock }
	t.Cleanup(func() { alertClock = original })
	return &clock
}

func callWorkflow(t *testing.T, method string, params string, out any) {
	t.Helper()
	raw, perr := Call(method, json.RawMessage(params), nil, Context{})
	if perr != nil {
		t.Fatalf("%s 失败: code=%s message=%s", method, perr.Code, perr.Message)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s 解码失败: %v (%s)", method, err, raw)
		}
	}
}

// TestNotifyChannelMaskAndNoSecret 验证凭据脱敏：对外列表只留 scheme://host + 布尔，
// 磁盘文件确实保存了 secret，且对外 JSON 里搜不到密钥与完整 URL。
func TestNotifyChannelMaskAndNoSecret(t *testing.T) {
	stateDir := workflowState(t)
	const secret = "super-secret-token-12345"
	callWorkflow(t, "monitor.notifyChannelSet", `{"kind":"dingtalk","name":"机器人","url":"https://oapi.dingtalk.com/robot/send?access_token=ABCDEFGHIJK","secret":"`+secret+`"}`, nil)

	var list notifyChannelsResult
	callWorkflow(t, "monitor.notifyChannelList", `{}`, &list)
	if list.Count != 1 || len(list.Channels) != 1 {
		t.Fatalf("通道数量错误: %+v", list)
	}
	channel := list.Channels[0]
	if channel.MaskedURL != "https://oapi.dingtalk.com" {
		t.Fatalf("URL 未脱敏: %q", channel.MaskedURL)
	}
	if !channel.HasCredential {
		t.Fatal("has_credential 应为 true")
	}
	raw, perr := Call("monitor.notifyChannelList", json.RawMessage(`{}`), nil, Context{})
	if perr != nil || strings.Contains(string(raw), secret) || strings.Contains(string(raw), "access_token=") {
		t.Fatalf("对外结果泄漏凭据: result=%s perr=%v", raw, perr)
	}
	data, err := os.ReadFile(filepath.Join(stateDir, alertsDirName, channelsFile))
	if err != nil || !strings.Contains(string(data), secret) {
		t.Fatalf("0600 文件未持久化凭据: data=%s err=%v", data, err)
	}
	info, err := os.Stat(filepath.Join(stateDir, alertsDirName, channelsFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("通道文件权限应为 0600: perm=%v err=%v", info, err)
	}
}

// TestNotifyTestHTTPSSuccessAndRetry 验证 Webhook 测试消息用 httptest 真发一次，
// 500 两次后 200 → attempts=3 且 sent=true（重试上限 3）。
func TestNotifyTestHTTPSSuccessAndRetry(t *testing.T) {
	workflowState(t)
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	var created notifySetResult
	callWorkflow(t, "monitor.notifyChannelSet",
		fmt.Sprintf(`{"kind":"webhook","name":"测试钩子","url":%q}`, server.URL), &created)
	callWorkflow(t, "monitor.notifyChannelSet",
		fmt.Sprintf(`{"id":%q,"enabled":true}`, created.Channel.ID), nil)

	var result notifyTestResult
	callWorkflow(t, "monitor.notifyTest", fmt.Sprintf(`{"id":%q}`, created.Channel.ID), &result)
	if !result.Delivery.Sent || result.Delivery.Attempts != 3 || attempts.Load() != 3 {
		t.Fatalf("重试语义不符: %+v, 服务端收到 %d 次", result.Delivery, attempts.Load())
	}
}

// TestNotifyRetryLimitAndFailureEvent 验证 3 次失败后停止，并落一条 failed 事件（可读原因）。
func TestNotifyRetryLimitAndFailureEvent(t *testing.T) {
	workflowState(t)
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	var created notifySetResult
	callWorkflow(t, "monitor.notifyChannelSet",
		fmt.Sprintf(`{"kind":"webhook","name":"失败钩子","url":%q}`, server.URL), &created)

	var result notifyTestResult
	callWorkflow(t, "monitor.notifyTest", fmt.Sprintf(`{"id":%q}`, created.Channel.ID), &result)
	if result.Delivery.Sent || result.Delivery.Attempts != maxNotifyTries || attempts.Load() != maxNotifyTries {
		t.Fatalf("重试上限不符: %+v attempts=%d", result.Delivery, attempts.Load())
	}
	if !strings.Contains(result.Delivery.Reason, "重试") {
		t.Fatalf("失败原因不可读: %q", result.Delivery.Reason)
	}
	var events alertEventListResult
	callWorkflow(t, "monitor.alertEventList", `{"status":"failed"}`, &events)
	if events.Count != 1 || !strings.Contains(events.Events[0].Reason, "HTTP 500") {
		t.Fatalf("失败事件未落盘: %+v", events)
	}
}

// TestEmailTestSkipsRealSMTP 验证邮件通道 notifyTest 显式 skip，零出站。
func TestEmailTestSkipsRealSMTP(t *testing.T) {
	workflowState(t)
	var created notifySetResult
	callWorkflow(t, "monitor.notifyChannelSet",
		`{"kind":"email","name":"告警邮箱","host":"smtp.example.com","port":465,"from":"ops@example.com","to":["dev@example.com"]}`, &created)
	var result notifyTestResult
	callWorkflow(t, "monitor.notifyTest", fmt.Sprintf(`{"id":%q}`, created.Channel.ID), &result)
	if !result.Delivery.Skipped || result.Delivery.Sent || result.Delivery.Attempts != 0 {
		t.Fatalf("邮件测试应显式跳过: %+v", result.Delivery)
	}
	if !strings.Contains(result.Delivery.Reason, "不连接真实邮件服务器") {
		t.Fatalf("跳过原因不可读: %q", result.Delivery.Reason)
	}
}

// TestAlertRuleDebounce 验证去抖核心：连续命中只触发一次；恢复后重新计时才能再触发。
func TestAlertRuleDebounce(t *testing.T) {
	workflowState(t)
	clock := fixedClock(t, time.Unix(1_700_000_000, 0))
	var created alertRuleSetResult
	callWorkflow(t, "monitor.alertRuleSet",
		`{"metric":"cpu","operator":">=","threshold":80,"duration_s":10,"silence_s":0}`, &created)
	hot := RuleSample{CPU: 95}
	fired, events, warning := evaluateRules(os.Getenv("KORE_STATE_DIR"), hot)
	if warning != "" || len(fired) != 0 || len(events) != 0 {
		t.Fatalf("刚命中未持续 10 秒不应触发: fired=%d events=%d warning=%s", len(fired), len(events), warning)
	}
	*clock = clock.Add(10 * time.Second)
	fired, events, _ = evaluateRules(os.Getenv("KORE_STATE_DIR"), hot)
	if len(fired) != 1 || len(events) != 1 || events[0].Value != 95 || events[0].Status != eventStatusFiring {
		t.Fatalf("持续 10 秒应触发一次: fired=%d events=%+v", len(fired), events)
	}
	for i := 0; i < 5; i++ {
		*clock = clock.Add(time.Second)
		fired, events, _ = evaluateRules(os.Getenv("KORE_STATE_DIR"), hot)
		if len(fired) != 0 || len(events) != 0 {
			t.Fatalf("firing 状态连续命中不得重复触发（第 %d 次）: fired=%d", i, len(fired))
		}
	}
	// 恢复 → 重新开始计时 → 再命中满持续时长 → 第二次触发。
	evaluateRules(os.Getenv("KORE_STATE_DIR"), RuleSample{CPU: 10})
	*clock = clock.Add(time.Second)
	if fired, _, _ = evaluateRules(os.Getenv("KORE_STATE_DIR"), hot); len(fired) != 0 {
		t.Fatalf("恢复后刚开始计时不得立刻触发: fired=%d", len(fired))
	}
	*clock = clock.Add(10 * time.Second)
	fired, events, _ = evaluateRules(os.Getenv("KORE_STATE_DIR"), hot)
	if len(fired) != 1 || len(events) != 1 {
		t.Fatalf("恢复后重新持续命中应再触发一次: fired=%d events=%d", len(fired), len(events))
	}
	var list alertEventListResult
	callWorkflow(t, "monitor.alertEventList", `{}`, &list)
	if list.Count != 2 {
		t.Fatalf("应落 2 条事件，实际 %d", list.Count)
	}
}

// TestAlertAckAndEventList 验证确认按钮把 firing 事件改成 acked，并同步规则状态。
func TestAlertAckAndEventList(t *testing.T) {
	stateDir := workflowState(t)
	fixedClock(t, time.Unix(1_700_000_000, 0))
	callWorkflow(t, "monitor.alertRuleSet", `{"metric":"mem","operator":">=","threshold":70,"duration_s":0}`, nil)
	_, events, _ := evaluateRules(stateDir, RuleSample{Memory: 88})
	if len(events) != 1 {
		t.Fatalf("应触发 1 条事件: %+v", events)
	}
	var before alertEventListResult
	callWorkflow(t, "monitor.alertEventList", `{"status":"firing"}`, &before)
	if before.Count != 1 {
		t.Fatalf("firing 事件数错误: %+v", before)
	}
	callWorkflow(t, "monitor.alertAck", fmt.Sprintf(`{"event_id":%q,"silence_s":60}`, events[0].ID), nil)
	var after alertEventListResult
	callWorkflow(t, "monitor.alertEventList", `{"status":"acked"}`, &after)
	if after.Count != 1 || after.Events[0].SilenceS != 60 {
		t.Fatalf("确认后事件状态错误: %+v", after)
	}
}

// TestRuleNotificationDispatch 验证规则绑定通道后触发会真投递到 httptest（事件驱动，无轮询）。
func TestRuleNotificationDispatch(t *testing.T) {
	stateDir := workflowState(t)
	fixedClock(t, time.Unix(1_700_000_000, 0))
	var received atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	var channel notifySetResult
	callWorkflow(t, "monitor.notifyChannelSet",
		fmt.Sprintf(`{"kind":"webhook","name":"规则钩子","url":%q,"enabled":true}`, server.URL), &channel)
	callWorkflow(t, "monitor.alertRuleSet",
		fmt.Sprintf(`{"metric":"load","operator":">=","threshold":2,"duration_s":0,"notify_channels":[%q]}`, channel.Channel.ID), nil)
	fired, _, warning := evaluateRules(stateDir, RuleSample{Load1: 5})
	if warning != "" || len(fired) != 1 {
		t.Fatalf("规则未触发: fired=%d warning=%s", len(fired), warning)
	}
	deliveries := dispatchRuleNotifications(stateDir, fired, RuleSample{Load1: 5})
	if len(deliveries) != 1 || !deliveries[0].Sent || received.Load() != 1 {
		t.Fatalf("规则通知未投递: deliveries=%+v received=%d", deliveries, received.Load())
	}
}

// TestRetentionSetGetEstimate 验证留存设置落盘、容量估算、截断建议与真实占用。
func TestRetentionSetGetEstimate(t *testing.T) {
	workflowState(t)
	var result RetentionResult
	callWorkflow(t, "monitor.retentionSet", `{"sample_interval_s":60,"retention_days":1}`, &result)
	if result.Settings.SampleIntervalS != 60 || result.Settings.RetentionDays != 1 ||
		result.Settings.EffectivePoints != 720 {
		t.Fatalf("留存设置不符: %+v", result.Settings)
	}
	var got RetentionResult
	callWorkflow(t, "monitor.retentionGet", `{}`, &got)
	if got.Settings.Source != "file" || got.Estimate.EstimatedBytes <= 0 || !got.Usage.StateDirWritable {
		t.Fatalf("retentionGet 结果不完整: %+v", got)
	}
	// 1 秒采样 × 30 天 → 需要 2592000 点，超过上限 720，必须给「改间隔」建议。
	var huge RetentionResult
	callWorkflow(t, "monitor.retentionSet", `{"sample_interval_s":1,"retention_days":30}`, &huge)
	if !huge.Estimate.Truncated || !strings.Contains(huge.Estimate.Advice, "采样间隔") {
		t.Fatalf("截断建议缺失: %+v", huge.Estimate)
	}
}

// TestWorkflowZeroParamNoInvalid 覆盖 G-33 A1：写操作零参数不得回 E_INVALID。
func TestWorkflowZeroParamNoInvalid(t *testing.T) {
	workflowState(t)
	for _, method := range []string{
		"monitor.notifyChannelSet", "monitor.notifyTest", "monitor.alertRuleSet",
		"monitor.alertRuleDelete", "monitor.alertAck", "monitor.retentionSet",
	} {
		t.Run(method, func(t *testing.T) {
			for _, params := range []string{`{}`, `null`} {
				raw, perr := Call(method, json.RawMessage(params), nil, Context{})
				if perr != nil {
					t.Fatalf("零参数 %s 返回错误: code=%s message=%s", method, perr.Code, perr.Message)
				}
				if !json.Valid(raw) || !strings.Contains(string(raw), "schema") {
					t.Fatalf("零参数回执不合法: %s", raw)
				}
			}
		})
	}
}

// TestRuleParamValidation 验证非法参数给「怎么办」而不是静默降级。
func TestRuleParamValidation(t *testing.T) {
	workflowState(t)
	for _, tc := range []struct{ params, want string }{
		{`{"metric":"swap"}`, "监控项"},
		{`{"metric":"cpu","operator":"~="}`, "比较符"},
		{`{"metric":"cpu","threshold":-1}`, "不能为负"},
		{`{"metric":"cpu","duration_s":99999}`, "持续时长"},
	} {
		_, perr := Call("monitor.alertRuleSet", json.RawMessage(tc.params), nil, Context{})
		if perr == nil || perr.Code != "E_INVALID" || !strings.Contains(perr.Message, tc.want) {
			t.Fatalf("params=%s 错误=%v，期望 E_INVALID 含 %q", tc.params, perr, tc.want)
		}
	}
}
