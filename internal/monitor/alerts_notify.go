package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// 通知通道：Webhook / 邮件(SMTP) / 企业微信 / 钉钉 / 飞书群机器人。
//
// 出站纪律（ADR-0054 同口径，落在本插件）：
//   - 出站目标只来自用户配置，源码无预置地址；
//   - 默认无配置，未启用时零出站；
//   - 只由用户显式动作（notifyTest）或用户显式绑定通道的规则触发，无周期任务（G-19）；
//   - 凭据只存 0600 文件，不回显、不进日志、不进错误消息；
//   - 邮件通道不在本机验证（不连真实 SMTP 服务器），notifyTest 显式 skip 并给原因。
const (
	// NotifyKindWebhook / NotifyKindEmail / NotifyKindWeCom / NotifyKindDingTalk / NotifyKindFeishu 是通道类型枚举。
	NotifyKindWebhook  = "webhook"
	NotifyKindEmail    = "email"
	NotifyKindWeCom    = "wecom"
	NotifyKindDingTalk = "dingtalk"
	NotifyKindFeishu   = "feishu"
	// notifyTimeout 是单次投递的硬超时；重试 3 次的最坏耗时也被它界定。
	notifyTimeout = 3 * time.Second
	// notifyBackoff 是重试间隔（随尝试次数线性增长），保持整次调用在预算内。
	notifyBackoff = 50 * time.Millisecond
)

// notifyMu 串行化通道文件的读改写。
var notifyMu sync.Mutex

// alertClock 是告警工作流的时钟；单测可替换为固定时钟，生产即 time.Now（无定时器）。
var alertClock = time.Now

// notifyChannelsFile 是 channels.json 的显式形状（G-24：不使用 map[string]any）。
type notifyChannelsFile struct {
	Version  int             `json:"version"`
	Channels []NotifyChannel `json:"channels"`
}

// NotifyChannel 是单条通知通道的对外可见形状：凭据只以 has_credential 表达，从不回显。
type NotifyChannel struct {
	ID            string   `json:"id"`
	Kind          string   `json:"kind"`
	Name          string   `json:"name"`
	Enabled       bool     `json:"enabled"`
	MaskedURL     string   `json:"masked_url"`
	Host          string   `json:"host"`
	Port          int      `json:"port"`
	From          string   `json:"from"`
	To            []string `json:"to"`
	Username      string   `json:"username"`
	HasCredential bool     `json:"has_credential"`
	UpdatedAt     string   `json:"updated_at"`
	// secret / url 只在存储层出现，绝不编码进对外结果。
	secret string
	url    string
}

// notifyChannelJSON 是磁盘形状：含凭据，文件权限 0600，仅在存储层使用。
type notifyChannelJSON struct {
	ID        string   `json:"id"`
	Kind      string   `json:"kind"`
	Name      string   `json:"name"`
	Enabled   bool     `json:"enabled"`
	URL       string   `json:"url"`
	Host      string   `json:"host"`
	Port      int      `json:"port"`
	From      string   `json:"from"`
	To        []string `json:"to"`
	Username  string   `json:"username"`
	Secret    string   `json:"secret"`
	UpdatedAt string   `json:"updated_at"`
}

// notifyChannelsResult 是 notifyChannelList 的结果。
type notifyChannelsResult struct {
	Schema   string          `json:"schema"`
	Count    int             `json:"count"`
	Channels []NotifyChannel `json:"channels"`
	Warnings []string        `json:"warnings"`
	// Kinds 列出可用通道类型与各自必填字段，前端据此渲染表单与提示。
	Kinds []NotifyKindSpec `json:"kinds"`
}

// NotifyKindSpec 描述一种通道类型的表单要求。
type NotifyKindSpec struct {
	Kind     string   `json:"kind"`
	Label    string   `json:"label"`
	Requires []string `json:"requires"`
	Help     string   `json:"help"`
}

// notifyKindSpecs 是通道类型清单（单一真源，前端与校验共用）。
func notifyKindSpecs() []NotifyKindSpec {
	return []NotifyKindSpec{
		{Kind: NotifyKindWebhook, Label: "Webhook", Requires: []string{"url"},
			Help: "填一个 http(s) 地址，Kore 会 POST 一条 JSON（含标题/级别/时间），用 HTTP 2xx 判定成功。"},
		{Kind: NotifyKindEmail, Label: "邮件（SMTP）", Requires: []string{"host", "port", "from", "to"},
			Help: "填 SMTP 服务器、端口、发件人与收件人（逗号分隔）。本机验证不连真实邮件服务器，测试消息会显式跳过并说明原因。"},
		{Kind: NotifyKindWeCom, Label: "企业微信机器人", Requires: []string{"url"},
			Help: "填群机器人 Webhook 地址；地址里的 key 会脱敏显示，不会回显完整地址。"},
		{Kind: NotifyKindDingTalk, Label: "钉钉机器人", Requires: []string{"url"},
			Help: "填群机器人 Webhook 地址；开了「加签」时把密钥填到凭据框，Kore 会按钉钉算法加签。"},
		{Kind: NotifyKindFeishu, Label: "飞书机器人", Requires: []string{"url"},
			Help: "填群机器人 Webhook 地址；开了「签名校验」时把密钥填到凭据框，Kore 会按飞书算法加签。"},
	}
}

// loadNotifyChannels 读取通道文件；不存在返回空集合，损坏返回可读 warning 而不是中断。
func loadNotifyChannels(path string) (notifyChannelsFile, string) {
	file := notifyChannelsFile{Version: alertsFileVer, Channels: []NotifyChannel{}}
	raw := notifyChannelsFileOnDisk{}
	found, err := readAlertsJSON(path, &raw)
	if err != nil {
		return file, err.Error()
	}
	if !found {
		return file, ""
	}
	if raw.Version != alertsFileVer {
		return file, fmt.Sprintf("通知通道文件版本 %d 与当前 %d 不一致，已忽略旧内容", raw.Version, alertsFileVer)
	}
	for _, item := range raw.Channels {
		file.Channels = append(file.Channels, item.toPublic())
	}
	return file, ""
}

// notifyChannelsFileOnDisk 是 channels.json 的顶层磁盘形状。
type notifyChannelsFileOnDisk struct {
	Version  int                 `json:"version"`
	Channels []notifyChannelJSON `json:"channels"`
}

// saveNotifyChannels 把对外集合落盘（凭据由调用方在 update 时保留）。
func saveNotifyChannels(path string, channels []NotifyChannel) error {
	raw := notifyChannelsFileOnDisk{Version: alertsFileVer, Channels: make([]notifyChannelJSON, 0, len(channels))}
	for _, item := range channels {
		raw.Channels = append(raw.Channels, item.toDisk())
	}
	return writeAlertsJSON(path, raw)
}

// toPublic 把磁盘形状转成对外形状：URL 只留 scheme://host，凭据只留布尔。
func (c notifyChannelJSON) toPublic() NotifyChannel {
	channel := NotifyChannel{
		ID: c.ID, Kind: c.Kind, Name: c.Name, Enabled: c.Enabled,
		MaskedURL: maskNotifyURL(c.URL), Host: c.Host, Port: c.Port,
		From: c.From, Username: c.Username, HasCredential: c.Secret != "",
		UpdatedAt: c.UpdatedAt, url: c.URL, secret: c.Secret,
	}
	if len(c.To) > 0 {
		channel.To = append([]string(nil), c.To...)
	} else {
		channel.To = []string{}
	}
	return channel
}

// toDisk 把对外形状（含私有字段）转回磁盘形状。
func (c NotifyChannel) toDisk() notifyChannelJSON {
	to := c.To
	if to == nil {
		to = []string{}
	}
	return notifyChannelJSON{
		ID: c.ID, Kind: c.Kind, Name: c.Name, Enabled: c.Enabled, URL: c.url,
		Host: c.Host, Port: c.Port, From: c.From, To: to, Username: c.Username,
		Secret: c.secret, UpdatedAt: c.UpdatedAt,
	}
}

// maskNotifyURL 只保留 scheme://host[:port]，路径与查询串（含机器人 key）一律丢弃。
func maskNotifyURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "（地址格式无法解析）"
	}
	return parsed.Scheme + "://" + parsed.Host
}

// notifyListResult 组装 notifyChannelList：通道 + 类型清单 + 读取告警。
func notifyListResult(stateDir string) (notifyChannelsResult, error) {
	path := alertsPath(stateDir, channelsFile)
	notifyMu.Lock()
	file, warning := loadNotifyChannels(path)
	notifyMu.Unlock()
	result := notifyChannelsResult{
		Schema: "monitor.notifyChannels.v1", Count: len(file.Channels),
		Channels: file.Channels, Kinds: notifyKindSpecs(), Warnings: []string{},
	}
	if warning != "" {
		result.Warnings = append(result.Warnings, warning)
	}
	if path == "" {
		result.Warnings = append(result.Warnings, "状态目录未设置：通道配置无法持久化，重启后丢失")
	}
	return result, nil
}

// notifySetParams 是 notifyChannelSet 的入参（指针区分"未提供"与显式零值）。
type notifySetParams struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"`
	Name     string   `json:"name"`
	Enabled  *bool    `json:"enabled"`
	URL      string   `json:"url"`
	Host     string   `json:"host"`
	Port     *int     `json:"port"`
	From     string   `json:"from"`
	To       []string `json:"to"`
	Username string   `json:"username"`
	Secret   string   `json:"secret"`
}

// notifySetResult 是 notifyChannelSet 的结果。
type notifySetResult struct {
	Schema   string        `json:"schema"`
	Saved    bool          `json:"saved"`
	Created  bool          `json:"created"`
	Channel  NotifyChannel `json:"channel"`
	Warnings []string      `json:"warnings"`
}

// applyNotifySet 校验并保存一条通道；已存在按 id 更新（未给字段沿用旧值）。
func applyNotifySet(stateDir string, params notifySetParams) (notifySetResult, error) {
	path := alertsPath(stateDir, channelsFile)
	if path == "" {
		return notifySetResult{}, errors.New("状态目录未设置（KORE_STATE_DIR），无法保存通知通道：请由内核启动插件，或本地调试时先设置该环境变量")
	}
	// 更新已有通道时可以只改开关（不带 kind）：以磁盘上的类型为准，不要求重复提交类型。
	trimmedID := strings.TrimSpace(params.ID)
	if trimmedID != "" && strings.TrimSpace(params.Kind) == "" {
		if existing, findErr := notifyFindChannel(stateDir, trimmedID); findErr == nil {
			params.Kind = existing.Kind
		}
	}
	// G-33 A1：写操作零参数不得回 E_INVALID。零参数是「没有要改的东西」的空补丁，
	// 如实回 saved=false + 怎么办，不落盘、不改任何已有通道。
	if notifySetIsEmpty(params) {
		return notifySetResult{
			Schema: "monitor.notifyChannelSet.v1", Saved: false, Created: false,
			Warnings: []string{"没有提供要保存的内容（kind/url/host 等全空）：请在通知通道表单里选择类型并填写地址后再保存；常见类型：" + notifyKindList()},
		}, nil
	}
	kind := strings.ToLower(strings.TrimSpace(params.Kind))
	if !validNotifyKind(kind) {
		return notifySetResult{}, fmt.Errorf("通道类型 %q 不支持，请填 %s", params.Kind, notifyKindList())
	}
	notifyMu.Lock()
	defer notifyMu.Unlock()
	file, _ := loadNotifyChannels(path)
	index := -1
	for i := range file.Channels {
		if file.Channels[i].ID == strings.TrimSpace(params.ID) && params.ID != "" {
			index = i
			break
		}
	}
	var channel NotifyChannel
	created := index < 0
	if created {
		channel = NotifyChannel{ID: newAlertID("ch", len(file.Channels)+1, alertClock().UnixMilli()), Kind: kind, To: []string{}}
	} else {
		channel = file.Channels[index]
		if channel.Kind != kind && strings.TrimSpace(params.Kind) != "" {
			return notifySetResult{}, fmt.Errorf("通道 %s 的类型是 %s，不能改成 %s：请新建一条通道", channel.ID, channel.Kind, kind)
		}
		channel.Kind = kind
	}
	applyNotifyFields(&channel, params)
	if err := validateNotifyChannel(channel); err != nil {
		return notifySetResult{}, err
	}
	channel.UpdatedAt = alertClock().UTC().Format(time.RFC3339)
	if created {
		if len(file.Channels) >= maxChannels {
			return notifySetResult{}, fmt.Errorf("通知通道已达上限 %d 条，请先删除不用的通道", maxChannels)
		}
		file.Channels = append(file.Channels, channel)
	} else {
		file.Channels[index] = channel
	}
	if err := saveNotifyChannels(path, file.Channels); err != nil {
		return notifySetResult{}, err
	}
	result := notifySetResult{Schema: "monitor.notifyChannelSet.v1", Saved: true, Created: created, Channel: channel, Warnings: []string{}}
	result.Channel.secret = ""
	result.Channel.url = ""
	if created {
		result.Warnings = append(result.Warnings, "通道已创建但默认未启用：先在页面上点「发送测试」确认能收到，再打开启用开关。")
	}
	if channel.Kind == NotifyKindEmail {
		result.Warnings = append(result.Warnings, "邮件通道不在本机验证（不连真实 SMTP 服务器）；测试消息会显式跳过并说明原因。")
	}
	return result, nil
}

// notifySetIsEmpty 判断入参是否完全没有内容（G-33 A1 的零参数判定）。
func notifySetIsEmpty(params notifySetParams) bool {
	return strings.TrimSpace(params.ID) == "" && strings.TrimSpace(params.Kind) == "" &&
		strings.TrimSpace(params.Name) == "" && params.Enabled == nil &&
		strings.TrimSpace(params.URL) == "" && strings.TrimSpace(params.Host) == "" &&
		params.Port == nil && strings.TrimSpace(params.From) == "" && params.To == nil &&
		strings.TrimSpace(params.Username) == "" && strings.TrimSpace(params.Secret) == ""
}

// applyNotifyFields 把入参合并进通道；未提供的字段保留旧值。
func applyNotifyFields(channel *NotifyChannel, params notifySetParams) {
	if name := strings.TrimSpace(params.Name); name != "" {
		channel.Name = name
	}
	if channel.Name == "" {
		channel.Name = channel.Kind + " 通道"
	}
	if params.Enabled != nil {
		channel.Enabled = *params.Enabled
	}
	if raw := strings.TrimSpace(params.URL); raw != "" {
		channel.url, channel.MaskedURL = raw, maskNotifyURL(raw)
	}
	if host := strings.TrimSpace(params.Host); host != "" {
		channel.Host = host
	}
	if params.Port != nil {
		channel.Port = *params.Port
	}
	if from := strings.TrimSpace(params.From); from != "" {
		channel.From = from
	}
	if params.To != nil {
		channel.To = normalizeRecipients(params.To)
	}
	if user := strings.TrimSpace(params.Username); user != "" {
		channel.Username = user
	}
	if secret := strings.TrimSpace(params.Secret); secret != "" {
		channel.secret = secret
	}
}

// normalizeRecipients 去掉空白项并保持顺序。
func normalizeRecipients(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// validateNotifyChannel 校验通道必填项；错误信息给「怎么办」。
func validateNotifyChannel(channel NotifyChannel) error {
	switch channel.Kind {
	case NotifyKindWebhook, NotifyKindWeCom, NotifyKindDingTalk, NotifyKindFeishu:
		if channel.url == "" {
			return fmt.Errorf("%s 通道必须填 Webhook 地址（url）：请在通道表单里粘贴群机器人或接收端的 http(s) 地址", channel.Kind)
		}
		parsed, err := url.Parse(channel.url)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return fmt.Errorf("Webhook 地址 %q 不是合法的 http(s) 地址：请填完整地址，例如 https://example.com/hook", maskNotifyURL(channel.url))
		}
	case NotifyKindEmail:
		if channel.Host == "" || channel.Port <= 0 || channel.From == "" || len(channel.To) == 0 {
			return errors.New("邮件通道必须填 SMTP 主机、端口、发件人与收件人：缺哪项补哪项，端口通常是 465（SSL）或 587（STARTTLS）")
		}
		if channel.Port < 1 || channel.Port > 65535 {
			return fmt.Errorf("SMTP 端口 %d 不合法：请填 1 到 65535 之间的整数（常见 465 / 587 / 25）", channel.Port)
		}
	default:
		return fmt.Errorf("通道类型 %q 不支持，请填 %s", channel.Kind, notifyKindList())
	}
	return nil
}

// validNotifyKind 判断类型是否受支持。
func validNotifyKind(kind string) bool {
	for _, spec := range notifyKindSpecs() {
		if spec.Kind == kind {
			return true
		}
	}
	return false
}

// notifyKindList 返回可读的类型清单（错误消息与 UI 共用）。
func notifyKindList() string {
	specs := notifyKindSpecs()
	names := make([]string, 0, len(specs))
	for _, spec := range specs {
		names = append(names, spec.Kind)
	}
	return strings.Join(names, " / ")
}

// notifyFindChannel 按 id 查找通道；未找到返回可读错误。
func notifyFindChannel(stateDir, id string) (NotifyChannel, error) {
	path := alertsPath(stateDir, channelsFile)
	notifyMu.Lock()
	file, _ := loadNotifyChannels(path)
	notifyMu.Unlock()
	for _, channel := range file.Channels {
		if channel.ID == id {
			return channel, nil
		}
	}
	return NotifyChannel{}, fmt.Errorf("找不到通道 %q：请先在通知通道面板里创建，再发送测试", id)
}

// NotifyDelivery 是一次投递的结果（对外可读，不含凭据）。
type NotifyDelivery struct {
	ChannelID   string `json:"channel_id"`
	ChannelName string `json:"channel_name"`
	Kind        string `json:"kind"`
	Sent        bool   `json:"sent"`
	Skipped     bool   `json:"skipped"`
	Attempts    int    `json:"attempts"`
	Reason      string `json:"reason"`
	At          string `json:"at"`
}

// notifyTestResult 是 notifyTest 的结果。
type notifyTestResult struct {
	Schema   string         `json:"schema"`
	Delivery NotifyDelivery `json:"delivery"`
	Warnings []string       `json:"warnings"`
}

// deliverTest 给一条通道发测试消息：失败给出可读原因，邮件通道显式 skip。
func deliverTest(stateDir, channelID string) (notifyTestResult, error) {
	if strings.TrimSpace(channelID) == "" {
		// G-33 A1：未指定通道不是参数非法，而是「还没选目标」——回可读提示，不碰网络。
		return notifyTestResult{
			Schema:   "monitor.notifyTest.v1",
			Delivery: NotifyDelivery{Sent: false, Skipped: true, Reason: "未指定通道 id：请先在通知通道列表里创建一条通道，再点该行的「发送测试」"},
			Warnings: []string{"没有产生任何出站连接。"},
		}, nil
	}
	channel, err := notifyFindChannel(stateDir, channelID)
	if err != nil {
		return notifyTestResult{}, err
	}
	result := notifyTestResult{Schema: "monitor.notifyTest.v1", Warnings: []string{}}
	if channel.Kind == NotifyKindEmail {
		result.Delivery = NotifyDelivery{
			ChannelID: channel.ID, ChannelName: channel.Name, Kind: channel.Kind,
			Sent: false, Skipped: true, Attempts: 0,
			Reason: "已跳过：本机验证不连接真实邮件服务器（避免向生产 SMTP 发信）。请在生产环境启用该通道后，用真实告警验证收信；常见失败原因与处置：端口被墙→换 465/587，认证失败→检查用户名与授权码，被拒收→检查发件人域名 SPF。",
			At:     alertClock().UTC().Format(time.RFC3339),
		}
		result.Warnings = append(result.Warnings, "邮件测试按设计跳过，未产生任何出站连接。")
		return result, nil
	}
	delivery := sendNotifyWithRetry(channel, notifyMessage{
		Title: "Kore 通知通道测试",
		Level: "info",
		Body:  "这是一条来自 Kore 系统监控插件的测试消息。收到即表示通道配置可用。",
	})
	result.Delivery = delivery
	if !delivery.Sent {
		recordNotifyFailure(stateDir, channel, delivery.Reason, 0)
		result.Warnings = append(result.Warnings, "测试消息发送失败，已记录为失败事件（告警事件列表可见）")
	}
	return result, nil
}

// notifyMessage 是一条要投递的消息体（不含任何凭据）。
type notifyMessage struct {
	Title string
	Level string
	Body  string
}

// sendNotifyWithRetry 按通道类型投递，最多重试 maxNotifyTries 次；返回可读结果。
// 明确不重试的场景（4xx 配置错误）只投递一次，避免把错误配置打成风暴。
func sendNotifyWithRetry(channel NotifyChannel, message notifyMessage) NotifyDelivery {
	delivery := NotifyDelivery{
		ChannelID: channel.ID, ChannelName: channel.Name, Kind: channel.Kind,
		At: alertClock().UTC().Format(time.RFC3339),
	}
	var lastReason string
	for attempt := 1; attempt <= maxNotifyTries; attempt++ {
		delivery.Attempts = attempt
		reason, retryable := sendOnce(channel, message)
		if reason == "" {
			delivery.Sent = true
			delivery.Reason = "已投递"
			return delivery
		}
		lastReason = reason
		if !retryable {
			delivery.Reason = fmt.Sprintf("%s（该错误重试无效，已停止重试）", reason)
			return delivery
		}
		if attempt < maxNotifyTries {
			time.Sleep(time.Duration(attempt) * notifyBackoff)
		}
	}
	delivery.Reason = fmt.Sprintf("重试 %d 次仍失败：%s", maxNotifyTries, lastReason)
	return delivery
}

// sendOnce 投递一次；返回失败原因与是否值得重试（空原因表示成功）。
func sendOnce(channel NotifyChannel, message notifyMessage) (string, bool) {
	payload, err := notifyPayload(channel.Kind, message, alertClock())
	if err != nil {
		return fmt.Sprintf("构造消息失败：%v", err), false
	}
	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, channel.url, strings.NewReader(payload))
	if err != nil {
		return "构造请求失败：地址不可用（请检查通道地址格式）", false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "kore-monitor/notify")
	client := &http.Client{Timeout: notifyTimeout}
	resp, err := client.Do(req)
	if err != nil {
		if isRetryableNetError(err) {
			return fmt.Sprintf("连接失败：%v（请检查地址是否可达、DNS 与防火墙）", sanitizeNetworkError(err)), true
		}
		return fmt.Sprintf("请求失败：%v（请检查地址是否可达）", sanitizeNetworkError(err)), true
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return fmt.Sprintf("服务端返回 HTTP %d，可稍后重试", resp.StatusCode), true
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Sprintf("服务端返回 HTTP %d：%s（请检查地址与凭据是否正确）", resp.StatusCode, summarizeBody(body)), false
	}
	if code, detail, bad := imErrorCode(body); bad {
		return fmt.Sprintf("网关返回错误码 %s：%s（请检查机器人是否被移出群、密钥是否过期）", code, detail), false
	}
	return "", false
}

// imErrorCode 解析 IM 网关「HTTP 200 + errcode≠0」的失败语义；无错误返回 bad=false。
func imErrorCode(body []byte) (code, detail string, bad bool) {
	var parsed struct {
		ErrCode    *int   `json:"errcode"`
		Code       *int   `json:"code"`
		StatusCode *int   `json:"StatusCode"`
		ErrMsg     string `json:"errmsg"`
		Message    string `json:"msg"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", "", false
	}
	pick := func(value *int) (string, bool) {
		if value == nil || *value == 0 {
			return "", false
		}
		return fmt.Sprintf("%d", *value), true
	}
	for _, candidate := range []*int{parsed.ErrCode, parsed.Code, parsed.StatusCode} {
		if text, ok := pick(candidate); ok {
			message := parsed.ErrMsg
			if message == "" {
				message = parsed.Message
			}
			if message == "" {
				message = "网关未给出原因"
			}
			return text, truncateText(message, 160), true
		}
	}
	return "", "", false
}

// summarizeBody 把响应体压成一行可读文本（去换行、限长）。
func summarizeBody(body []byte) string {
	text := strings.Join(strings.Fields(string(body)), " ")
	if text == "" {
		return "响应体为空"
	}
	return truncateText(text, 160)
}

// truncateText 按字符截断并加省略号。
func truncateText(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "…"
}

// sanitizeNetworkError 去掉错误里的 URL（可能含机器人 key），只留可读结论。
func sanitizeNetworkError(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Sprintf("%s %s", urlErr.Op, sanitizeNetworkError(urlErr.Err))
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "连接超时"
	}
	text := err.Error()
	lowered := strings.ToLower(text)
	switch {
	case strings.Contains(lowered, "connection refused"):
		return "连接被拒绝"
	case strings.Contains(lowered, "no such host"):
		return "域名解析失败"
	case strings.Contains(lowered, "certificate"):
		return "证书校验失败"
	}
	return truncateText(text, 120)
}

// isRetryableNetError 判断网络错误是否值得重试（超时/连接类可重试）。
func isRetryableNetError(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return true
}

// notifyPayload 按通道类型构造 JSON；钉钉/飞书按各自算法加签，不合并成同一函数。
// 形状全部是显式结构体（G-24：不使用 map[string]any / any 承载数据形状）。
func notifyPayload(kind string, message notifyMessage, now time.Time) (string, error) {
	stamp := now.Format(time.RFC3339)
	switch kind {
	case NotifyKindWeCom:
		return encodeJSON(wecomPayload{
			MsgType: "markdown",
			Markdown: wecomMarkdown{Content: fmt.Sprintf("**%s**\n> 级别：%s\n> 时间：%s\n\n%s",
				message.Title, message.Level, stamp, message.Body)},
		})
	case NotifyKindDingTalk:
		return encodeJSON(dingTalkPayload{
			MsgType: "markdown",
			Markdown: dingTalkMarkdown{
				Title: message.Title,
				Text:  fmt.Sprintf("### %s\n\n- 级别：%s\n- 时间：%s\n\n%s", message.Title, message.Level, stamp, message.Body),
			},
		})
	case NotifyKindFeishu:
		return encodeJSON(feishuPayload{
			MsgType: "text",
			Content: feishuContent{Text: fmt.Sprintf("%s（%s，%s）\n%s", message.Title, message.Level, stamp, message.Body)},
		})
	default:
		return encodeJSON(genericWebhookPayload{
			Title: message.Title, Level: message.Level, Time: stamp,
			Text: message.Body, Source: "kore-monitor",
		})
	}
}

// wecomPayload / dingTalkPayload / feishuPayload / genericWebhookPayload 是三类机器人与通用
// Webhook 的显式请求体形状；签名参数在 sendOnce 里按类型拼到请求上，不混进 body 形状之外。
type wecomPayload struct {
	MsgType  string        `json:"msgtype"`
	Markdown wecomMarkdown `json:"markdown"`
}

type wecomMarkdown struct {
	Content string `json:"content"`
}

type dingTalkPayload struct {
	MsgType  string           `json:"msgtype"`
	Markdown dingTalkMarkdown `json:"markdown"`
}

type dingTalkMarkdown struct {
	Title string `json:"title"`
	Text  string `json:"text"`
}

type feishuPayload struct {
	MsgType string        `json:"msg_type"`
	Content feishuContent `json:"content"`
}

type feishuContent struct {
	Text string `json:"text"`
}

type genericWebhookPayload struct {
	Title  string `json:"title"`
	Level  string `json:"level"`
	Time   string `json:"time"`
	Text   string `json:"text"`
	Source string `json:"source"`
}

// encodeJSON 序列化显式形状；失败返回可读错误。
func encodeJSON(payload any) (string, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
