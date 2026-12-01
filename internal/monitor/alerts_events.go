package monitor

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// 告警事件：触发值 / 时间 / 状态 / 处置。同时承担「通知失败事件」的记录职责
// （失败重试上限 3 次后落一条 status=failed 的事件，reason 给可读原因）。
// 事件文件是 append + 环形裁剪（保留最近 maxEvents 条），不引入无限增长。
const (
	eventStatusFiring   = "firing"
	eventStatusAcked    = "acked"
	eventStatusResolved = "resolved"
	eventStatusFailed   = "failed"
	maxEventListLimit   = 200
	defaultEventLimit   = 50
)

// eventMu 串行化事件文件的读改写（与 ruleMu 分开，避免规则评估与事件查询互相阻塞）。
var eventMu sync.Mutex

// AlertEvent 是单条告警事件的对外形状。
type AlertEvent struct {
	ID        string  `json:"id"`
	RuleID    string  `json:"rule_id"`
	RuleName  string  `json:"rule_name"`
	Metric    string  `json:"metric"`
	Value     float64 `json:"value"`
	Threshold float64 `json:"threshold"`
	Operator  string  `json:"operator"`
	Level     string  `json:"level"`
	Status    string  `json:"status"`
	At        string  `json:"at"`
	// AckedAt / AckedBy 记录确认与静默处置。
	AckedAt  string `json:"acked_at"`
	AckedBy  string `json:"acked_by"`
	SilenceS int    `json:"silence_s"`
	// Reason 是非触发类事件（如通知失败）的可读原因；触发事件留空。
	Reason    string `json:"reason"`
	ChannelID string `json:"channel_id"`
	// Notified 表示本事件是否已成功投递到至少一条通知通道。
	Notified bool `json:"notified"`
}

// alertEventsFileOnDisk 是 events.json 的磁盘形状。
type alertEventsFileOnDisk struct {
	Version int          `json:"version"`
	Events  []AlertEvent `json:"events"`
}

// alertEventListResult 是 alertEventList 的结果。
type alertEventListResult struct {
	Schema   string       `json:"schema"`
	Count    int          `json:"count"`
	Total    int          `json:"total"`
	Limit    int          `json:"limit"`
	Events   []AlertEvent `json:"events"`
	Warnings []string     `json:"warnings"`
}

// alertEventListParams 是 alertEventList 的入参。
type alertEventListParams struct {
	Limit  *int   `json:"limit"`
	Status string `json:"status"`
	RuleID string `json:"rule_id"`
}

// loadAlertEvents 读取事件文件；不存在返回空集合，损坏返回可读 warning。
func loadAlertEvents(path string) ([]AlertEvent, string) {
	raw := alertEventsFileOnDisk{}
	found, err := readAlertsJSON(path, &raw)
	if err != nil {
		return nil, err.Error()
	}
	if !found {
		return []AlertEvent{}, ""
	}
	if raw.Version != alertsFileVer {
		return nil, fmt.Sprintf("告警事件文件版本 %d 与当前 %d 不一致，已忽略旧内容", raw.Version, alertsFileVer)
	}
	if raw.Events == nil {
		return []AlertEvent{}, ""
	}
	return raw.Events, ""
}

// appendAlertEvents 追加事件并做环形裁剪（保留最近 maxEvents 条），返回错误供调用方降级。
func appendAlertEvents(stateDir string, events []AlertEvent) error {
	path := alertsPath(stateDir, eventsFile)
	eventMu.Lock()
	defer eventMu.Unlock()
	existing, warning := loadAlertEvents(path)
	if warning != "" {
		existing = []AlertEvent{}
	}
	existing = append(existing, events...)
	if len(existing) > maxEvents {
		existing = append([]AlertEvent(nil), existing[len(existing)-maxEvents:]...)
	}
	return writeAlertsJSON(path, alertEventsFileOnDisk{Version: alertsFileVer, Events: existing})
}

// recordNotifyFailure 落一条通知失败事件：带通道 id、原因与重试次数，便于用户排查。
func recordNotifyFailure(stateDir string, channel NotifyChannel, reason string, attempted int) {
	path := alertsPath(stateDir, eventsFile)
	if path == "" {
		return // 状态目录未设置：失败只回给调用方，不伪造落盘
	}
	event := AlertEvent{
		ID:        newAlertID("ev", 9, alertClock().UnixMilli()),
		RuleName:  fmt.Sprintf("通知通道「%s」投递失败", channel.Name),
		Metric:    "notify",
		Operator:  ">=",
		Level:     "warning",
		Status:    eventStatusFailed,
		At:        alertClock().UTC().Format("2006-01-02T15:04:05Z07:00"),
		Reason:    truncateText(reason, 300),
		ChannelID: channel.ID,
		Notified:  false,
	}
	eventMu.Lock()
	defer eventMu.Unlock()
	existing, warning := loadAlertEvents(path)
	if warning != "" {
		existing = []AlertEvent{}
	}
	existing = append(existing, event)
	if len(existing) > maxEvents {
		existing = append([]AlertEvent(nil), existing[len(existing)-maxEvents:]...)
	}
	_ = writeAlertsJSON(path, alertEventsFileOnDisk{Version: alertsFileVer, Events: existing})
	_ = attempted
}

// alertEventList 返回事件列表（默认按时间倒序、最近 50 条），支持状态与规则过滤。
func alertEventList(stateDir string, params alertEventListParams) (alertEventListResult, error) {
	path := alertsPath(stateDir, eventsFile)
	limit := defaultEventLimit
	if params.Limit != nil {
		limit = *params.Limit
	}
	if limit < 1 || limit > maxEventListLimit {
		return alertEventListResult{}, fmt.Errorf("limit %d 不合法，请填 1 到 %d 之间的整数", limit, maxEventListLimit)
	}
	status := strings.ToLower(strings.TrimSpace(params.Status))
	if status != "" {
		switch status {
		case eventStatusFiring, eventStatusAcked, eventStatusResolved, eventStatusFailed:
		default:
			return alertEventListResult{}, fmt.Errorf("状态 %q 不支持，请填 firing / acked / resolved / failed", params.Status)
		}
	}
	ruleID := strings.TrimSpace(params.RuleID)
	eventMu.Lock()
	events, warning := loadAlertEvents(path)
	eventMu.Unlock()
	filtered := make([]AlertEvent, 0, len(events))
	for _, event := range events {
		if status != "" && event.Status != status {
			continue
		}
		if ruleID != "" && event.RuleID != ruleID {
			continue
		}
		filtered = append(filtered, event)
	}
	// 倒序：最新事件在前。事件已按发生顺序 append，同毫秒内按 ID 兜底排序。
	sort.SliceStable(filtered, func(i, j int) bool {
		if filtered[i].At == filtered[j].At {
			return filtered[i].ID > filtered[j].ID
		}
		return filtered[i].At > filtered[j].At
	})
	total := len(filtered)
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}
	result := alertEventListResult{
		Schema: "monitor.alertEvents.v1", Count: len(filtered), Total: total, Limit: limit,
		Events: filtered, Warnings: []string{},
	}
	if warning != "" {
		result.Warnings = append(result.Warnings, warning)
	}
	if path == "" {
		result.Warnings = append(result.Warnings, "状态目录未设置：事件无法持久化，重启后丢失")
	}
	return result, nil
}

// acknowledgeEvent 确认一条事件：把 firing 事件置 acked，并同步规则状态为 acked。
func acknowledgeEvent(stateDir, eventID string, silenceS *int) (json.RawMessage, error) {
	eventID = strings.TrimSpace(eventID)
	if eventID == "" {
		// G-33 A1：未指定目标回可读回执，不确认任何事件。
		return json.RawMessage(`{"schema":"monitor.alertAck.v1","acked":false,"reason":"未指定 event_id：请在告警事件列表里点某条 firing 事件的「确认」按钮"}`), nil
	}
	path := alertsPath(stateDir, eventsFile)
	if path == "" {
		return nil, errors.New("状态目录未设置（KORE_STATE_DIR），无法确认告警")
	}
	// 事件文件段用闭包包住：任何早退路径（找不到 / 状态不符 / 写失败）都由 defer 释放 eventMu，
	// 避免「漏解锁 → 后续所有事件操作永久阻塞」这类只能靠并发才暴露的死锁。
	ruleID, updated, err := updateEventRecord(path, eventID, silenceS)
	if err != nil {
		return nil, err
	}
	if !updated {
		return nil, fmt.Errorf("事件 %s 不存在或不是 firing 状态：只有未处理的告警需要确认，请刷新事件列表", eventID)
	}
	// 同步规则状态：让去抖状态机知道这条已被处置（静默期内不再重复触发）。
	if ruleID != "" {
		if _, err := acknowledgeRule(stateDir, ruleID, silenceS); err != nil && !strings.Contains(err.Error(), "找不到规则") {
			return nil, err
		}
	}
	return json.RawMessage(fmt.Sprintf(`{"schema":"monitor.alertAck.v1","acked":true,"event_id":%q,"status":"acked"}`, eventID)), nil
}

// updateEventRecord 在 eventMu 保护下把一条 firing 事件改成 acked。
// 返回该事件关联的 ruleID（可能为空）与是否真的改了；锁在函数返回前一定释放。
func updateEventRecord(path, eventID string, silenceS *int) (string, bool, error) {
	eventMu.Lock()
	defer eventMu.Unlock()
	events, _ := loadAlertEvents(path)
	index := -1
	for i := range events {
		if events[i].ID == eventID {
			index = i
			break
		}
	}
	if index < 0 || events[index].Status != eventStatusFiring {
		return "", false, nil
	}
	events[index].Status = eventStatusAcked
	events[index].AckedAt = alertClock().UTC().Format("2006-01-02T15:04:05Z07:00")
	events[index].AckedBy = "operator"
	if silenceS != nil && *silenceS > 0 {
		events[index].SilenceS = *silenceS
	}
	if err := writeAlertsJSON(path, alertEventsFileOnDisk{Version: alertsFileVer, Events: events}); err != nil {
		return "", false, err
	}
	return events[index].RuleID, true, nil
}
