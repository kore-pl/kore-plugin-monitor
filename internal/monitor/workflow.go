package monitor

import (
	"encoding/json"
	"fmt"
	"strings"
)

// WorkflowResult 是告警工作流方法在 monitor.system 采样结果里的回执：
// 本跳触发的规则、写入的事件与投递记录（供前端「告警事件」面板直接刷新）。
type WorkflowResult struct {
	Fired      []AlertRule      `json:"fired"`
	Events     []AlertEvent     `json:"events"`
	Deliveries []NotifyDelivery `json:"deliveries"`
	Warning    string           `json:"warning"`
}

// emptyWorkflow 返回全空切片的工作流回执（JSON 里是 [] 而不是 null）。
func emptyWorkflow() WorkflowResult {
	return WorkflowResult{Fired: []AlertRule{}, Events: []AlertEvent{}, Deliveries: []NotifyDelivery{}}
}

// evaluateWorkflow 在采样点内驱动告警工作流：评估规则 → 写事件 → 给绑定通道发通知。
// 无规则 / 状态目录未设置时是零成本空操作（不建文件、不出站），不改变采集主路径语义。
func evaluateWorkflow(stateDir string, sample RuleSample) WorkflowResult {
	result := emptyWorkflow()
	if stateDir == "" {
		return result
	}
	fired, events, warning := evaluateRules(stateDir, sample)
	result.Fired, result.Events, result.Warning = fired, events, warning
	if len(fired) > 0 {
		result.Deliveries = dispatchRuleNotifications(stateDir, fired, sample)
	}
	return result
}

// CallWorkflow 是告警工作流方法的统一分发入口（通道 / 规则 / 事件 / 留存）。
// 返回 (result, perr, handled)：handled=false 表示不是工作流方法，交回采集分支。
//
// 与采集方法的分工：工作流方法只读写 <KORE_STATE_DIR>/alerts 下的 0600 JSON 与
// 用户显式动作触发的出站，不做任何后台轮询（G-19），状态目录未设置时给可读错误。
func CallWorkflow(method string, raw json.RawMessage) (json.RawMessage, error, bool) {
	verb := strings.TrimPrefix(method, "monitor.")
	stateDir := stateDirFromEnv()
	switch verb {
	case "notifyChannelList":
		result, err := notifyListResult(stateDir)
		if err != nil {
			return nil, err, true
		}
		return encodeWorkflow(result), nil, true
	case "notifyChannelSet":
		var params notifySetParams
		if err := decodeWorkflowParams(raw, &params); err != nil {
			return nil, err, true
		}
		result, err := applyNotifySet(stateDir, params)
		if err != nil {
			return nil, err, true
		}
		return encodeWorkflow(result), nil, true
	case "notifyTest":
		var params struct {
			ID string `json:"id"`
		}
		if err := decodeWorkflowParams(raw, &params); err != nil {
			return nil, err, true
		}
		result, err := deliverTest(stateDir, params.ID)
		if err != nil {
			return nil, err, true
		}
		return encodeWorkflow(result), nil, true
	case "alertRuleList":
		rules, warning := loadAlertRules(alertsPath(stateDir, rulesFile))
		result := alertRuleListResult{
			Schema: "monitor.alertRules.v1", Count: len(rules), Rules: rules, Warnings: []string{},
		}
		if warning != "" {
			result.Warnings = append(result.Warnings, warning)
		}
		if stateDir == "" {
			result.Warnings = append(result.Warnings, "状态目录未设置（KORE_STATE_DIR）：规则无法持久化，重启后丢失")
		}
		return encodeWorkflow(result), nil, true
	case "alertRuleSet":
		var params alertRuleSetParams
		if err := decodeWorkflowParams(raw, &params); err != nil {
			return nil, err, true
		}
		result, err := applyAlertRuleSet(stateDir, params)
		if err != nil {
			return nil, err, true
		}
		return encodeWorkflow(result), nil, true
	case "alertRuleDelete":
		var params struct {
			ID string `json:"id"`
		}
		if err := decodeWorkflowParams(raw, &params); err != nil {
			return nil, err, true
		}
		payload, err := applyAlertRuleDelete(stateDir, params.ID)
		if err != nil {
			return nil, err, true
		}
		return payload, nil, true
	case "alertEventList":
		params := alertEventListParams{}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &params); err != nil {
				return nil, fmt.Errorf("alertEventList 参数解析失败: %w", err), true
			}
		}
		result, err := alertEventList(stateDir, params)
		if err != nil {
			return nil, err, true
		}
		return encodeWorkflow(result), nil, true
	case "alertAck":
		var params struct {
			EventID  string `json:"event_id"`
			ID       string `json:"id"`
			SilenceS *int   `json:"silence_s"`
		}
		if err := decodeWorkflowParams(raw, &params); err != nil {
			return nil, err, true
		}
		target := params.EventID
		if target == "" {
			target = params.ID
		}
		payload, err := acknowledgeEvent(stateDir, target, params.SilenceS)
		if err != nil {
			return nil, err, true
		}
		return payload, nil, true
	case "retentionGet":
		result, err := retentionGet(stateDir)
		if err != nil {
			return nil, err, true
		}
		return encodeWorkflow(result), nil, true
	case "retentionSet":
		var params retentionSetParams
		if err := decodeWorkflowParams(raw, &params); err != nil {
			return nil, err, true
		}
		result, err := retentionSet(stateDir, params)
		if err != nil {
			return nil, err, true
		}
		return encodeWorkflow(result), nil, true
	}
	return nil, nil, false
}

// decodeWorkflowParams 要求参数是 JSON 对象（缺省/null 视为空对象）。
func decodeWorkflowParams(raw json.RawMessage, target any) error {
	if err := requireObject(raw); err != nil {
		return err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return fmt.Errorf("参数解析失败: %w", err)
	}
	return nil
}

// encodeWorkflow 序列化工作流结果；失败回 E_INTERNAL 由调用方包装。
func encodeWorkflow(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(fmt.Sprintf(`{"schema":"monitor.error.v1","message":%q}`, "结果序列化失败: "+err.Error()))
	}
	return data
}
