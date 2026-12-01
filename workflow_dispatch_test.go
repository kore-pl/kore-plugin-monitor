package main

import (
	"encoding/json"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestWorkflowDispatchReachable 是「声明了但调不到」的回归护栏：
// 告警工作流方法在 info.json 与 monitor.Call 都登记了，但最终到内核要经 dispatch →
// normalizeMethod。这里用 invoke() 走完整 dispatch 路径，断言每一个新方法都能被分发
// （不回 E_NOTFOUND）。未知目标 id 允许回可读的 E_INVALID，但那不是 E_NOTFOUND。
func TestWorkflowDispatchReachable(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("KORE_STATE_DIR", stateDir)
	cases := []struct {
		method string
		params string
	}{
		{"monitor.notifyChannelList", `{}`},
		{"monitor.alertRuleList", `{}`},
		{"monitor.alertEventList", `{}`},
		{"monitor.retentionGet", `{}`},
		{"monitor.notifyChannelSet", `{"kind":"webhook","name":"通道","url":"https://example.com/hook"}`},
		{"monitor.alertRuleSet", `{"metric":"cpu","operator":">=","threshold":90,"duration_s":60}`},
		{"monitor.retentionSet", `{"sample_interval_s":60,"retention_days":1}`},
		// 写方法给未知目标 id：只允许回可读错误，绝不允许 E_NOTFOUND（那才意味着没接线）。
		{"monitor.notifyTest", `{"id":"ch-none"}`},
		{"monitor.alertRuleDelete", `{"id":"rule-none"}`},
		{"monitor.alertAck", `{"event_id":"ev-none"}`},
	}
	for _, c := range cases {
		r := invoke(t, c.method, "wf-"+c.method, json.RawMessage(c.params))
		if r.Error != nil && r.Error.Code == pluginapi.E_NOTFOUND {
			t.Fatalf("%s 经 dispatch 回了 E_NOTFOUND：normalizeMethod 漏登记该动词", c.method)
		}
	}
}

// TestWorkflowBareVerbDispatch 证明裸动词（不带 monitor. 前缀）也能被 normalizeMethod 归一。
func TestWorkflowBareVerbDispatch(t *testing.T) {
	t.Setenv("KORE_STATE_DIR", t.TempDir())
	for _, verb := range []string{"notifyChannelList", "alertRuleList", "retentionGet"} {
		r := invoke(t, verb, "bare-"+verb, json.RawMessage(`{}`))
		if r.Error != nil && r.Error.Code == pluginapi.E_NOTFOUND {
			t.Fatalf("裸动词 %s 未归一: %+v", verb, r.Error)
		}
	}
}
