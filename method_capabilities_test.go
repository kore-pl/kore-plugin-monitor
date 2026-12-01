package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/pengtang1024/kore-plugin-monitor/internal/monitor"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// infoManifest 是 info.json 中本测试关心的字段（方法级能力声明）。
type infoManifest struct {
	ID                 string            `json:"id"`
	Version            string            `json:"version"`
	Capabilities       []string          `json:"capabilities"`
	MethodCapabilities map[string]string `json:"method_capabilities"`
	Methods            []string          `json:"methods"`
}

// implementedMethod 是采集器已实现的方法及其最小合法参数。
// delegatesTo 非空表示该方法薄包装复用另一个执行面方法（monitor.sample → System），
// 替身记录的调用名会是后者而不是方法名本身。
type implementedMethod struct {
	method      string
	params      string
	delegatesTo string
}

// implementedMethods 是采集器（monitor.Call）分发分支的方法清单；新增采集方法必须同步 info.json 与本表。
// config.get / config.set 由 dispatch 层实现，不属于采集器分支，单独在 config 契约测试里断言（PLUGIN-CONFIG §1）。
var implementedMethods = []implementedMethod{
	{"monitor.system", `{}`, ""},
	// monitor.sample 是薄包装：内部调 Executor.System（已含 recordHistory），不新增接口方法。
	{"monitor.sample", `{}`, "monitor.system"},
	{"monitor.processes", `{"limit":1}`, ""},
	{"monitor.disks", `{}`, ""},
	{"monitor.temperature", `{}`, ""},
}

// workflowMethods 是告警工作流方法（通道 / 规则 / 事件 / 留存）：它们不经过 Executor，
// 由 internal/monitor.CallWorkflow 分发，只读写 <KORE_STATE_DIR>/alerts 下的 0600 JSON。
// 每个方法配最小合法参数与期望的 method_capabilities 值（只读 read / 写入 admin）。
var workflowMethods = []struct {
	method     string
	params     string
	capability string
}{
	{"monitor.notifyChannelList", `{}`, "system:read"},
	{"monitor.notifyChannelSet", `{"kind":"webhook","name":"通道","url":"https://example.com/hook"}`, "system:admin"},
	{"monitor.notifyTest", `{"id":"ch-none"}`, "system:admin"},
	{"monitor.alertRuleList", `{}`, "system:read"},
	{"monitor.alertRuleSet", `{"metric":"cpu","operator":">=","threshold":90,"duration_s":60}`, "system:admin"},
	{"monitor.alertRuleDelete", `{"id":"rule-none"}`, "system:admin"},
	{"monitor.alertEventList", `{"limit":10}`, "system:read"},
	{"monitor.alertAck", `{"event_id":"ev-none"}`, "system:admin"},
	{"monitor.retentionGet", `{}`, "system:read"},
	{"monitor.retentionSet", `{"sample_interval_s":60,"retention_days":1}`, "system:admin"},
}

// configMethods 是 dispatch 层配置契约方法的期望能力（PLUGIN-CONFIG §1 + PROTOCOL §3.1.2.1）。
var configMethods = map[string]string{
	"monitor.config.get": "system:read",
	"monitor.config.set": "system:admin",
}

// recordingExecutor 记录被分发到的方法，用于证明 info.json 声明的方法在采集器里有对应分支。
type recordingExecutor struct{ called string }

func (r *recordingExecutor) System(monitor.Context, monitor.SystemParams) (monitor.SystemResult, error) {
	r.called = "monitor.system"
	return monitor.SystemResult{}, nil
}

func (r *recordingExecutor) Processes(monitor.Context, monitor.ProcessParams) (monitor.ProcessesResult, error) {
	r.called = "monitor.processes"
	return monitor.ProcessesResult{}, nil
}

func (r *recordingExecutor) Disks(monitor.Context, monitor.DisksParams) (monitor.DisksResult, error) {
	r.called = "monitor.disks"
	return monitor.DisksResult{}, nil
}

func (r *recordingExecutor) Temperature(monitor.Context) (monitor.TemperatureResult, error) {
	r.called = "monitor.temperature"
	return monitor.TemperatureResult{}, nil
}

// loadInfo 读取并解析仓根 info.json。
func loadInfo(t *testing.T) infoManifest {
	t.Helper()
	data, err := os.ReadFile("info.json")
	if err != nil {
		t.Fatalf("读取 info.json: %v", err)
	}
	var info infoManifest
	if err := json.Unmarshal(data, &info); err != nil {
		t.Fatalf("解析 info.json: %v", err)
	}
	return info
}

// TestMethodCapabilitiesMatchCollector 是「声明 vs 实现」一致性门禁：
// 读 info.json 的采集器方法清单，逐个断言 Call 有对应分支，且反向无遗漏。
// 配置契约方法不在采集器表里，由 TestConfigMethodsDeclared 单独断言。
func TestMethodCapabilitiesMatchCollector(t *testing.T) {
	info := loadInfo(t)
	if len(info.MethodCapabilities) == 0 {
		t.Fatal("info.json 缺少 method_capabilities 声明")
	}
	params := make(map[string]string, len(implementedMethods))
	for _, item := range implementedMethods {
		params[item.method] = item.params
	}
	for _, item := range implementedMethods {
		method := item.method
		capability, ok := info.MethodCapabilities[method]
		if !ok {
			t.Fatalf("采集器实现了 %q，但 info.json 未声明方法级 capability", method)
		}
		if capability != "system:read" {
			t.Fatalf("%s 的 capability=%q，只读方法必须声明 system:read", method, capability)
		}
		if !strings.HasPrefix(method, info.ID+".") {
			t.Fatalf("方法键 %q 必须以插件 id %q 为域", method, info.ID)
		}
		exec := &recordingExecutor{}
		result, perr := monitor.Call(method, json.RawMessage(item.params), exec, monitor.Context{})
		if perr != nil {
			t.Fatalf("%s 分发失败: code=%s message=%s", method, perr.Code, perr.Message)
		}
		wantCall := item.delegatesTo
		if wantCall == "" {
			wantCall = method
		}
		if result == nil || exec.called != wantCall {
			t.Fatalf("%s 未命中采集器分支（实际分发到 %q，期望 %q）", method, exec.called, wantCall)
		}
		if !contains(info.Capabilities, capability) {
			t.Fatalf("插件级 capabilities 未包含 %q（方法 %s 声明了它）", capability, method)
		}
	}
	for _, item := range workflowMethods {
		capability, ok := info.MethodCapabilities[item.method]
		if !ok {
			t.Fatalf("告警工作流实现了 %q，但 info.json 未声明方法级 capability", item.method)
		}
		if capability != item.capability {
			t.Fatalf("%s 的 capability=%q，期望 %q", item.method, capability, item.capability)
		}
		if !contains(info.Capabilities, capability) {
			t.Fatalf("插件级 capabilities 未包含 %q（方法 %s 声明了它）", capability, item.method)
		}
		dataDir := t.TempDir()
		t.Setenv("KORE_STATE_DIR", dataDir)
		if _, perr := monitor.Call(item.method, json.RawMessage(item.params), &recordingExecutor{}, monitor.Context{}); perr != nil {
			// 未知目标（ch-none / rule-none / ev-none）允许返回可读的 E_INVALID，但不允许 E_NOTFOUND：
			// E_NOTFOUND 意味着方法没接线，那才是真回归。
			if perr.Code == pluginapi.E_NOTFOUND {
				t.Fatalf("%s 未接线（E_NOTFOUND）", item.method)
			}
		}
	}

	// info.json 的 methods 清单必须与「采集方法 + 工作流方法 + 配置契约方法」一一对齐。
	wantMethods := make(map[string]bool, len(implementedMethods)+len(workflowMethods)+len(configMethods))
	for _, item := range implementedMethods {
		wantMethods[item.method] = true
	}
	for _, item := range workflowMethods {
		wantMethods[item.method] = true
	}
	for method := range configMethods {
		wantMethods[method] = true
	}
	if len(info.Methods) != len(wantMethods) {
		t.Fatalf("info.json methods 条数=%d，期望 %d（采集+工作流+配置契约）", len(info.Methods), len(wantMethods))
	}
	for _, method := range info.Methods {
		if !wantMethods[method] {
			t.Fatalf("info.json methods 含未实现方法 %q", method)
		}
		delete(wantMethods, method)
	}
	if len(wantMethods) != 0 {
		t.Fatalf("info.json methods 漏声明: %v", wantMethods)
	}

	manifest := loadManifest(t)
	if manifest.Version != info.Version {
		t.Fatalf("manifest.json 版本 %q 与 info.json %q 不一致", manifest.Version, info.Version)
	}
	if len(info.Capabilities) != 2 || !contains(info.Capabilities, "system:read") || !contains(info.Capabilities, "system:admin") {
		t.Fatalf("capabilities 需同时声明 system:read 与 system:admin，实际 %v", info.Capabilities)
	}
}

// TestConfigMethodsDeclared 断言 info.json 声明了 config.get=system:read / config.set=system:admin，
// 且插件级 capabilities 覆盖这两个值；dispatch 命中由 config_contract_test.go 验证。
func TestConfigMethodsDeclared(t *testing.T) {
	info := loadInfo(t)
	for method, want := range configMethods {
		capability, ok := info.MethodCapabilities[method]
		if !ok {
			t.Fatalf("info.json 缺少配置契约方法声明 %s", method)
		}
		if capability != want {
			t.Fatalf("%s 的 capability=%q，期望 %q", method, capability, want)
		}
		if !strings.HasPrefix(method, info.ID+".") {
			t.Fatalf("方法键 %q 必须以插件 id %q 为域", method, info.ID)
		}
		if !contains(info.Capabilities, capability) {
			t.Fatalf("插件级 capabilities 未包含 %q（方法 %s 声明了它）", capability, method)
		}
	}
}

// TestUnknownMethodNotImplemented 确保测试表之外的方法不会被误判为已实现。
func TestUnknownMethodNotImplemented(t *testing.T) {
	_, perr := monitor.Call("monitor.nope", json.RawMessage(`{}`), &recordingExecutor{}, monitor.Context{})
	if perr == nil || perr.Code != pluginapi.E_NOTFOUND {
		t.Fatalf("未知方法错误码=%v，期望 E_NOTFOUND", perr)
	}
}

// manifestInfo 是 manifest.json 的握手字段子集。
type manifestInfo struct {
	ID           string   `json:"id"`
	Version      string   `json:"version"`
	Capabilities []string `json:"capabilities"`
}

// loadManifest 读取随二进制内嵌的 manifest.json。
func loadManifest(t *testing.T) manifestInfo {
	t.Helper()
	data, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatalf("读取 manifest.json: %v", err)
	}
	var manifest manifestInfo
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("解析 manifest.json: %v", err)
	}
	return manifest
}

// contains 判断字符串切片是否包含目标值。
func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
