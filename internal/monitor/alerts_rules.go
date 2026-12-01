package monitor

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// 告警规则：指标 / 比较符 / 阈值 / 持续时长 / 静默期 / 启用状态。
// 评估在 monitor.system 采样点内进行（零 ticker，G-19）；去抖由
// 「持续时长 + 状态机（pending/firing）+ 静默期」落盘实现。
const (
	// rulePending / ruleFiring / ruleAcked 是规则内部触发状态（磁盘持久化，非对外枚举泄露）。
	rulePending = "pending"
	ruleFiring  = "firing"
	ruleAcked   = "acked"
	// 规则去抖边界。
	minDurationS  = 0
	maxDurationS  = 3600
	minSilenceS   = 0
	maxSilenceS   = 86400
	defaultKind   = "cpu"
	defaultOp     = ">="
	defaultRuleOn = true
)

// ruleMu 串行化规则与事件文件的读改写。
var ruleMu sync.Mutex

// alertRulesFile 是 rules.json 的显式形状。
type alertRulesFile struct {
	Version int         `json:"version"`
	Rules   []AlertRule `json:"rules"`
}

// AlertRule 是单条告警规则的对外形状。
type AlertRule struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Metric         string   `json:"metric"`
	Operator       string   `json:"operator"`
	Threshold      float64  `json:"threshold"`
	DurationS      int      `json:"duration_s"`
	SilenceS       int      `json:"silence_s"`
	Enabled        bool     `json:"enabled"`
	NotifyChannels []string `json:"notify_channels"`
	CreatedAt      string   `json:"created_at"`
	UpdatedAt      string   `json:"updated_at"`
	// 内部状态（持久化，不参与对外结果）。
	state      string `json:"-"`
	firstHitMS int64  `json:"-"`
	lastFireMS int64  `json:"-"`
}

// alertRuleJSON 是磁盘形状（含内部状态字段）。
type alertRuleJSON struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Metric         string   `json:"metric"`
	Operator       string   `json:"operator"`
	Threshold      float64  `json:"threshold"`
	DurationS      int      `json:"duration_s"`
	SilenceS       int      `json:"silence_s"`
	Enabled        bool     `json:"enabled"`
	NotifyChannels []string `json:"notify_channels"`
	CreatedAt      string   `json:"created_at"`
	UpdatedAt      string   `json:"updated_at"`
	State          string   `json:"state"`
	FirstHitMS     int64    `json:"first_hit_ms"`
	LastFireMS     int64    `json:"last_fire_ms"`
}

// alertRulesFileOnDisk 是 rules.json 顶层磁盘形状。
type alertRulesFileOnDisk struct {
	Version int             `json:"version"`
	Rules   []alertRuleJSON `json:"rules"`
}

// alertRuleListResult 是 alertRuleList 的结果。
type alertRuleListResult struct {
	Schema   string      `json:"schema"`
	Count    int         `json:"count"`
	Rules    []AlertRule `json:"rules"`
	Warnings []string    `json:"warnings"`
}

// loadAlertRules 读取规则文件；不存在返回空集合，损坏返回可读 warning。
func loadAlertRules(path string) ([]AlertRule, string) {
	raw := alertRulesFileOnDisk{}
	found, err := readAlertsJSON(path, &raw)
	if err != nil {
		return nil, err.Error()
	}
	if !found {
		return []AlertRule{}, ""
	}
	if raw.Version != alertsFileVer {
		return nil, fmt.Sprintf("告警规则文件版本 %d 与当前 %d 不一致，已忽略旧内容", raw.Version, alertsFileVer)
	}
	rules := make([]AlertRule, 0, len(raw.Rules))
	for _, item := range raw.Rules {
		rules = append(rules, item.toPublic())
	}
	return rules, ""
}

// saveAlertRules 落盘规则集合（含内部状态）。
func saveAlertRules(path string, rules []AlertRule) error {
	raw := alertRulesFileOnDisk{Version: alertsFileVer, Rules: make([]alertRuleJSON, 0, len(rules))}
	for _, item := range rules {
		raw.Rules = append(raw.Rules, item.toDisk())
	}
	return writeAlertsJSON(path, raw)
}

func (r alertRuleJSON) toPublic() AlertRule {
	channels := r.NotifyChannels
	if channels == nil {
		channels = []string{}
	}
	return AlertRule{
		ID: r.ID, Name: r.Name, Metric: r.Metric, Operator: r.Operator, Threshold: r.Threshold,
		DurationS: r.DurationS, SilenceS: r.SilenceS, Enabled: r.Enabled,
		NotifyChannels: channels, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		state: r.State, firstHitMS: r.FirstHitMS, lastFireMS: r.LastFireMS,
	}
}

func (r AlertRule) toDisk() alertRuleJSON {
	channels := r.NotifyChannels
	if channels == nil {
		channels = []string{}
	}
	return alertRuleJSON{
		ID: r.ID, Name: r.Name, Metric: r.Metric, Operator: r.Operator, Threshold: r.Threshold,
		DurationS: r.DurationS, SilenceS: r.SilenceS, Enabled: r.Enabled,
		NotifyChannels: channels, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		State: r.state, FirstHitMS: r.firstHitMS, LastFireMS: r.lastFireMS,
	}
}

// ruleMetricList 返回支持的指标枚举。
func ruleMetricList() string { return "cpu / mem / disk / load" }

// ruleOperatorList 返回支持的比较符枚举。
func ruleOperatorList() string { return ">= / > / <= / < / ==" }

// validRuleMetric 校验指标。
func validRuleMetric(metric string) bool {
	switch strings.ToLower(metric) {
	case "cpu", "mem", "disk", "load":
		return true
	}
	return false
}

// validRuleOperator 校验比较符。
func validRuleOperator(operator string) bool {
	switch operator {
	case ">=", ">", "<=", "<", "==":
		return true
	}
	return false
}

// alertRuleSetParams 是 alertRuleSet 的入参。
type alertRuleSetParams struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Metric         string   `json:"metric"`
	Operator       string   `json:"operator"`
	Threshold      *float64 `json:"threshold"`
	DurationS      *int     `json:"duration_s"`
	SilenceS       *int     `json:"silence_s"`
	Enabled        *bool    `json:"enabled"`
	NotifyChannels []string `json:"notify_channels"`
}

// alertRuleSetResult 是 alertRuleSet 的结果。
type alertRuleSetResult struct {
	Schema   string    `json:"schema"`
	Saved    bool      `json:"saved"`
	Created  bool      `json:"created"`
	Rule     AlertRule `json:"rule"`
	Warnings []string  `json:"warnings"`
}

// applyAlertRuleSet 校验并保存一条规则；已存在按 id 更新。
func applyAlertRuleSet(stateDir string, params alertRuleSetParams) (alertRuleSetResult, error) {
	path := alertsPath(stateDir, rulesFile)
	if path == "" {
		return alertRuleSetResult{}, errors.New("状态目录未设置（KORE_STATE_DIR），无法保存告警规则：请由内核启动插件，或本地调试时先设置该环境变量")
	}
	// G-33 A1：零参数 = 没有要改的东西，回 saved=false + 怎么办，不落盘、不新建规则。
	if alertRuleSetIsEmpty(params) {
		return alertRuleSetResult{
			Schema: "monitor.alertRuleSet.v1", Saved: false, Created: false,
			Warnings: []string{"没有提供要保存的内容：请至少选择监控项（" + ruleMetricList() + "）并填阈值，再保存规则"},
		}, nil
	}
	metric := strings.ToLower(strings.TrimSpace(params.Metric))
	if !validRuleMetric(metric) {
		return alertRuleSetResult{}, fmt.Errorf("监控项 %q 不支持，请填 %s", params.Metric, ruleMetricList())
	}
	ruleMu.Lock()
	defer ruleMu.Unlock()
	rules, _ := loadAlertRules(path)
	index := -1
	for i := range rules {
		if rules[i].ID == strings.TrimSpace(params.ID) && params.ID != "" {
			index = i
			break
		}
	}
	created := index < 0
	var rule AlertRule
	if created {
		rule = AlertRule{
			ID: newAlertID("rule", len(rules)+1, alertClock().UnixMilli()), Metric: metric,
			Operator: defaultOp, Enabled: defaultRuleOn, NotifyChannels: []string{}, state: rulePending,
		}
	} else {
		rule = rules[index]
		rule.Metric = metric
	}
	if name := strings.TrimSpace(params.Name); name != "" {
		rule.Name = name
	}
	if rule.Name == "" {
		rule.Name = ruleLabel(rule.Metric, rule.Operator, rule.Threshold)
	}
	if params.Operator != "" {
		if !validRuleOperator(params.Operator) {
			return alertRuleSetResult{}, fmt.Errorf("比较符 %q 不支持，请填 %s", params.Operator, ruleOperatorList())
		}
		rule.Operator = params.Operator
	}
	if params.Threshold != nil {
		if *params.Threshold < 0 {
			return alertRuleSetResult{}, fmt.Errorf("阈值不能为负，请填非负数（%s 的阈值单位按监控项）", metric)
		}
		rule.Threshold = *params.Threshold
	}
	if params.DurationS != nil {
		if *params.DurationS < minDurationS || *params.DurationS > maxDurationS {
			return alertRuleSetResult{}, fmt.Errorf("持续时长 %d 秒不合法，请填 %d 到 %d 之间的整数", *params.DurationS, minDurationS, maxDurationS)
		}
		rule.DurationS = *params.DurationS
	}
	if params.SilenceS != nil {
		if *params.SilenceS < minSilenceS || *params.SilenceS > maxSilenceS {
			return alertRuleSetResult{}, fmt.Errorf("静默期 %d 秒不合法，请填 %d 到 %d 之间的整数", *params.SilenceS, minSilenceS, maxSilenceS)
		}
		rule.SilenceS = *params.SilenceS
	}
	if params.Enabled != nil {
		rule.Enabled = *params.Enabled
	}
	if params.NotifyChannels != nil {
		rule.NotifyChannels = normalizeRecipients(params.NotifyChannels)
	}
	rule.UpdatedAt = alertClock().UTC().Format(time.RFC3339)
	if rule.CreatedAt == "" {
		rule.CreatedAt = rule.UpdatedAt
	}
	// 关键参数变化重置去抖状态，避免旧 pending 残留导致误触发。
	rule.state = rulePending
	rule.firstHitMS = 0
	if created {
		if len(rules) >= maxRules {
			return alertRuleSetResult{}, fmt.Errorf("告警规则已达上限 %d 条，请先删除不用的规则", maxRules)
		}
		rules = append(rules, rule)
	} else {
		rules[index] = rule
	}
	if err := saveAlertRules(path, rules); err != nil {
		return alertRuleSetResult{}, err
	}
	result := alertRuleSetResult{Schema: "monitor.alertRuleSet.v1", Saved: true, Created: created, Rule: rule, Warnings: []string{}}
	if created && len(rule.NotifyChannels) == 0 {
		result.Warnings = append(result.Warnings, "规则已创建但未绑定通知通道：请在通知通道里绑定一条已启用的通道，触发时才会推送。")
	}
	return result, nil
}

// alertRuleSetIsEmpty 判断规则入参是否完全没有内容（G-33 A1 的零参数判定）。
func alertRuleSetIsEmpty(params alertRuleSetParams) bool {
	return strings.TrimSpace(params.ID) == "" && strings.TrimSpace(params.Name) == "" &&
		strings.TrimSpace(params.Metric) == "" && strings.TrimSpace(params.Operator) == "" &&
		params.Threshold == nil && params.DurationS == nil && params.SilenceS == nil &&
		params.Enabled == nil && params.NotifyChannels == nil
}

// applyAlertRuleDelete 按 id 删除一条规则。
func applyAlertRuleDelete(stateDir, id string) (json.RawMessage, error) {
	path := alertsPath(stateDir, rulesFile)
	if path == "" {
		return nil, errors.New("状态目录未设置（KORE_STATE_DIR），无法删除告警规则")
	}
	if strings.TrimSpace(id) == "" {
		// G-33 A1：未指定目标不是参数非法，回可读回执且不删除任何东西。
		return json.RawMessage(`{"schema":"monitor.alertRuleDelete.v1","deleted":false,"reason":"未指定规则 id：请在告警规则列表里点某条规则的「删除」"}`), nil
	}
	ruleMu.Lock()
	defer ruleMu.Unlock()
	rules, _ := loadAlertRules(path)
	index := -1
	for i := range rules {
		if rules[i].ID == strings.TrimSpace(id) {
			index = i
			break
		}
	}
	if index < 0 {
		return nil, fmt.Errorf("找不到规则 %q：可能已被删除，请刷新列表", id)
	}
	rules = append(rules[:index], rules[index+1:]...)
	if err := saveAlertRules(path, rules); err != nil {
		return nil, err
	}
	return json.RawMessage(fmt.Sprintf(`{"schema":"monitor.alertRuleDelete.v1","deleted":true,"id":%q}`, id)), nil
}

// ruleLabel 生成规则默认名称。
func ruleLabel(metric, operator string, threshold float64) string {
	name := map[string]string{"cpu": "CPU", "mem": "内存", "disk": "磁盘", "load": "负载"}[metric]
	if name == "" {
		name = metric
	}
	return fmt.Sprintf("%s%s%.0f", name, operator, threshold)
}

// ruleValue 从一次采样结果里取指定指标当前值。
func ruleValue(metric string, sample RuleSample) float64 {
	switch metric {
	case "cpu":
		return sample.CPU
	case "mem":
		return sample.Memory
	case "disk":
		return sample.Disk
	case "load":
		return sample.Load1
	}
	return 0
}

// RuleSample 是评估规则所需的一次采样输入。
type RuleSample struct {
	CPU    float64
	Memory float64
	Disk   float64
	Load1  float64
}

// compareRule 按比较符判定一次采样是否越过阈值。
func compareRule(operator string, value, threshold float64) bool {
	switch operator {
	case ">=":
		return value >= threshold
	case ">":
		return value > threshold
	case "<=":
		return value <= threshold
	case "<":
		return value < threshold
	case "==":
		return value == threshold
	}
	return false
}

// evaluateRules 对一次采样评估全部启用规则，返回本次「新触发」的规则与事件。
//
// 去抖状态机（一次告警一次事件，恢复后重新计时）：
//
//	pending --(持续命中满 duration_s)--> firing  → 发事件 + 通知
//	firing  --(本跳不再命中)--> pending         → 恢复，清零计时
//	firing  --(alertAck 确认)--> acked          → 静默期内在不再发通知
//	acked   --(不再命中)--> pending
//
// 因此「持续时长内不重复触发」由状态机保证：firing/acked 期间即使每跳都命中，
// 也不会重复发事件；只有先恢复（不再命中）再重新满足持续时长才会再触发一次。
// silence_s 作为额外抑制：距上次触发不足 silence_s 秒时，命中也不推进到 firing。
func evaluateRules(stateDir string, sample RuleSample) ([]AlertRule, []AlertEvent, string) {
	path := alertsPath(stateDir, rulesFile)
	ruleMu.Lock()
	defer ruleMu.Unlock() // 与 appendAlertEvents 的 eventMu 形成固定顺序：ruleMu → eventMu
	rules, loadWarning := loadAlertRules(path)
	nowMS := alertClock().UnixMilli()
	fired := make([]AlertRule, 0)
	changed := false
	for i := range rules {
		if !rules[i].Enabled {
			continue
		}
		value := ruleValue(rules[i].Metric, sample)
		hit := compareRule(rules[i].Operator, value, rules[i].Threshold)
		if !hit {
			// 恢复：任何状态都回到 pending 并清零持续计时。
			if rules[i].state != rulePending || rules[i].firstHitMS != 0 {
				rules[i].state = rulePending
				rules[i].firstHitMS = 0
				changed = true
			}
			continue
		}
		if rules[i].state == ruleFiring || rules[i].state == ruleAcked {
			continue // 已在本轮告警中：不重复触发，等恢复
		}
		// pending + 命中：开始/继续累计持续时长。
		if rules[i].firstHitMS == 0 {
			rules[i].firstHitMS = nowMS
			changed = true
			if rules[i].DurationS > 0 {
				continue // 还没满持续时长
			}
		}
		if nowMS-rules[i].firstHitMS < int64(rules[i].DurationS)*1000 {
			continue
		}
		// 静默期抑制：距上次触发不足 silence_s 秒则保持 pending，不进入 firing。
		if rules[i].SilenceS > 0 && rules[i].lastFireMS > 0 &&
			nowMS-rules[i].lastFireMS < int64(rules[i].SilenceS)*1000 {
			continue
		}
		rules[i].state = ruleFiring
		rules[i].lastFireMS = nowMS
		changed = true
		fired = append(fired, rules[i])
	}
	warning := loadWarning
	if changed && path != "" {
		if err := saveAlertRules(path, rules); err != nil {
			warning = fmt.Sprintf("保存规则去抖状态失败: %v", err)
		}
	}
	events := make([]AlertEvent, 0, len(fired))
	for index, rule := range fired {
		value := ruleValue(rule.Metric, sample)
		events = append(events, AlertEvent{
			ID:     newAlertID("ev", index+1, nowMS),
			RuleID: rule.ID, RuleName: rule.Name, Metric: rule.Metric,
			Value: value, Threshold: rule.Threshold, Operator: rule.Operator,
			Level:  ruleLevel(value, rule.Threshold, rule.Operator),
			Status: eventStatusFiring, At: alertClock().UTC().Format("2006-01-02T15:04:05Z07:00"),
		})
	}
	if path != "" && len(events) > 0 {
		if err := appendAlertEvents(stateDir, events); err != nil {
			warning = joinWarning(warning, fmt.Sprintf("记录告警事件失败: %v", err))
		}
	}
	return fired, events, warning
}

// joinWarning 合并两条 warning（都非空时用「；」连接）。
func joinWarning(first, second string) string {
	if first == "" {
		return second
	}
	if second == "" {
		return first
	}
	return first + "；" + second
}

// ruleLevel 按越幅给级别：超阈值 10 个单位以上记 critical，否则 warning。
func ruleLevel(value, threshold float64, operator string) string {
	if value-threshold >= 10 && (operator == ">=" || operator == ">") {
		return "critical"
	}
	return "warning"
}

// acknowledgeRule 确认/静默一条规则：把 firing → acked，直到恢复或下次重新触发。
func acknowledgeRule(stateDir, id string, silenceS *int) (json.RawMessage, error) {
	path := alertsPath(stateDir, rulesFile)
	if path == "" {
		return nil, errors.New("状态目录未设置（KORE_STATE_DIR），无法确认告警")
	}
	if strings.TrimSpace(id) == "" {
		// G-33 A1：未指定目标不是参数非法，回可读回执且不删除任何东西。
		return json.RawMessage(`{"schema":"monitor.alertRuleDelete.v1","deleted":false,"reason":"未指定规则 id：请在告警规则列表里点某条规则的「删除」"}`), nil
	}
	ruleMu.Lock()
	defer ruleMu.Unlock()
	rules, _ := loadAlertRules(path)
	index := -1
	for i := range rules {
		if rules[i].ID == strings.TrimSpace(id) {
			index = i
			break
		}
	}
	if index < 0 {
		return nil, fmt.Errorf("找不到规则 %q：可能已被删除，请刷新列表", id)
	}
	rules[index].state = ruleAcked
	now := alertClock().UnixMilli()
	if silenceS != nil && *silenceS > 0 {
		rules[index].lastFireMS = now + int64(*silenceS)*1000 - int64(rules[index].SilenceS)*1000
		if rules[index].lastFireMS < now {
			rules[index].lastFireMS = now
		}
	}
	if err := saveAlertRules(path, rules); err != nil {
		return nil, err
	}
	return json.RawMessage(fmt.Sprintf(`{"schema":"monitor.alertAck.v1","acked":true,"id":%q}`, id)), nil
}

// dispatchRuleNotifications 给触发规则绑定的已启用通道发通知；返回投递记录。
// sample 是本次触发对应的真实采样值，用于消息体与级别，不用零值凑数。
func dispatchRuleNotifications(stateDir string, rules []AlertRule, sample RuleSample) []NotifyDelivery {
	deliveries := make([]NotifyDelivery, 0)
	channelsPath := alertsPath(stateDir, channelsFile)
	notifyMu.Lock()
	file, _ := loadNotifyChannels(channelsPath)
	notifyMu.Unlock()
	byID := make(map[string]NotifyChannel, len(file.Channels))
	for _, channel := range file.Channels {
		byID[channel.ID] = channel
	}
	for _, rule := range rules {
		value := ruleValue(rule.Metric, sample)
		body := fmt.Sprintf("监控项 %s 触发告警（当前 %.2f，阈值 %.2f %s），规则「%s」。请检查对应资源占用。",
			rule.Metric, value, rule.Threshold, rule.Operator, rule.Name)
		for _, channelID := range rule.NotifyChannels {
			channel, ok := byID[channelID]
			if !ok {
				continue
			}
			if !channel.Enabled {
				continue
			}
			delivery := sendNotifyWithRetry(channel, notifyMessage{
				Title: fmt.Sprintf("Kore 告警：%s", rule.Name),
				Level: ruleLevel(value, rule.Threshold, rule.Operator),
				Body:  body,
			})
			if !delivery.Sent {
				recordNotifyFailure(stateDir, channel, delivery.Reason, 0)
			}
			deliveries = append(deliveries, delivery)
		}
	}
	return deliveries
}
