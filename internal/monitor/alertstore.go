package monitor

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// 告警工作流的持久化落盘：通道 / 规则 / 事件三份独立 JSON，全部 0600 原子写。
// 目录布局 <KORE_STATE_DIR>/alerts/{channels,rules,events}.json。
// 与 history.go 同纪律：无 ticker、无常驻 goroutine，只在业务方法调用内读改写。
const (
	alertsDirName  = "alerts"
	channelsFile   = "channels.json"
	rulesFile      = "rules.json"
	eventsFile     = "events.json"
	alertsFileVer  = 1
	maxChannels    = 20
	maxRules       = 50
	maxEvents      = 200
	maxNotifyTries = 3
)

// alertsDir 返回告警工作流目录；KORE_STATE_DIR 未设置时返回空串（只读调用退化为空列表）。
func alertsDir(stateDir string) string {
	dir := strings.TrimSpace(stateDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, alertsDirName)
}

// alertsPath 返回某个工作流文件的路径；目录为空时返回空串。
func alertsPath(stateDir, name string) string {
	dir := alertsDir(stateDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, name)
}

// readAlertsJSON 读取工作流文件：不存在返回 found=false；损坏返回可读错误（不 panic）。
func readAlertsJSON(path string, target any) (bool, error) {
	if path == "" {
		return false, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("读取 %s 失败: %w", filepath.Base(path), err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		return true, fmt.Errorf("%s 不是合法 JSON: %w", filepath.Base(path), err)
	}
	return true, nil
}

// writeAlertsJSON 原子写工作流文件：同目录临时文件 → 0600 → rename。
func writeAlertsJSON(path string, payload any) error {
	if path == "" {
		return errors.New("状态目录未设置，无法保存告警配置")
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("序列化告警配置: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建告警目录 %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".alerts-*.tmp")
	if err != nil {
		return fmt.Errorf("创建告警临时文件: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		cleanup()
		return fmt.Errorf("写告警临时文件: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("设置告警文件权限: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("关闭告警临时文件: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("替换告警文件: %w", err)
	}
	return nil
}

// newAlertID 生成稳定可读的短 ID：前缀 + Unix 毫秒 + 序号，避免引入 UUID 依赖。
func newAlertID(prefix string, seq int, nowMS int64) string {
	return fmt.Sprintf("%s-%d-%02d", prefix, nowMS, seq)
}
