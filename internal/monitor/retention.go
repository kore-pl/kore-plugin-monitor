package monitor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// 留存管理：采样间隔 + 保留天数，并给出容量估算与真实占用。
//
// 设计取舍（如实披露）：历史缓冲是固定点数的环形文件（history.go），
// 「保留 N 天」只能通过「采样间隔 × 点数」表达——因此 retentionSet 会把
// 保留天数换算成所需点数，超过 MaxHistoryPoints 时钳到上限并给出
// 「要真保留 N 天，间隔至少要 M 秒」的可执行建议，不静默许诺做不到的事。
const (
	retentionFileName = "retention.json"
	minRetentionDays  = 1
	maxRetentionDays  = 365
	secondsPerDay     = 86400
	retentionFileVer  = 1
	bytesPerHistoryPt = 96 // 单个采样点在 JSON 里的近似字节数（5 个字段 + 键名）
)

// retentionMu 串行化留存文件的读改写。
var retentionMu sync.Mutex

// RetentionSettings 是留存设置（对外形状）。
type RetentionSettings struct {
	Schema          string `json:"schema"`
	SampleIntervalS int    `json:"sample_interval_s"`
	RetentionDays   int    `json:"retention_days"`
	EffectivePoints int    `json:"effective_points"`
	MaxPoints       int    `json:"max_points"`
	MinIntervalS    int    `json:"min_interval_s"`
	MaxIntervalS    int    `json:"max_interval_s"`
	MinDays         int    `json:"min_days"`
	MaxDays         int    `json:"max_days"`
	Source          string `json:"source"`
}

// retentionFileOnDisk 是 retention.json 的磁盘形状。
type retentionFileOnDisk struct {
	Version         int    `json:"version"`
	SampleIntervalS int    `json:"sample_interval_s"`
	RetentionDays   int    `json:"retention_days"`
	UpdatedAt       string `json:"updated_at"`
}

// RetentionResult 是 retentionGet 的结果：设置 + 容量估算 + 当前占用。
type RetentionResult struct {
	Schema   string            `json:"schema"`
	Settings RetentionSettings `json:"settings"`
	Estimate RetentionEstimate `json:"estimate"`
	Usage    RetentionUsage    `json:"usage"`
	Warnings []string          `json:"warnings"`
}

// RetentionEstimate 是按设置推算的容量。
type RetentionEstimate struct {
	SamplesPerDay    int    `json:"samples_per_day"`
	SamplesForWindow int    `json:"samples_for_window"`
	BytesPerSample   int    `json:"bytes_per_sample"`
	EstimatedBytes   int64  `json:"estimated_bytes"`
	EstimatedHuman   string `json:"estimated_human"`
	// Truncated 为 true 表示「保留天数 × 采样间隔」超出环形缓冲上限，实际只留 effective_points 个点。
	Truncated       bool    `json:"truncated"`
	ActualKeptHours float64 `json:"actual_kept_hours"`
	Advice          string  `json:"advice"`
}

// RetentionUsage 是磁盘上的真实占用。
type RetentionUsage struct {
	HistoryBytes     int64  `json:"history_bytes"`
	HistoryHuman     string `json:"history_human"`
	HistoryPoints    int    `json:"history_points"`
	AlertsBytes      int64  `json:"alerts_bytes"`
	AlertsHuman      string `json:"alerts_human"`
	AlertEvents      int    `json:"alert_events"`
	TotalBytes       int64  `json:"total_bytes"`
	TotalHuman       string `json:"total_human"`
	StateDirWritable bool   `json:"state_dir_writable"`
}

// defaultRetention 返回默认留存：间隔沿用历史默认 60 秒、保留 1 天（720 点上限下最大窗口约 12 小时）。
func defaultRetention() RetentionSettings {
	interval := DefaultHistoryInterval
	return RetentionSettings{
		SampleIntervalS: interval, RetentionDays: 1,
		EffectivePoints: effectivePointsFor(interval, 1),
		MaxPoints:       MaxHistoryPoints,
		MinIntervalS:    MinHistoryInterval, MaxIntervalS: MaxHistoryInterval,
		MinDays: minRetentionDays, MaxDays: maxRetentionDays,
		Source: "default",
	}
}

// effectivePointsFor 把「保留天数 × 采样间隔」换算成环形缓冲点数，并钳到上限。
func effectivePointsFor(intervalS, days int) int {
	if intervalS <= 0 || days <= 0 {
		return DefaultHistoryPoints
	}
	needed := days * secondsPerDay / intervalS
	if needed < MinHistoryPoints {
		needed = MinHistoryPoints
	}
	if needed > MaxHistoryPoints {
		needed = MaxHistoryPoints
	}
	return needed
}

// loadRetention 读取留存文件；不存在返回默认值 + source=default。
func loadRetention(stateDir string) (RetentionSettings, string) {
	settings := defaultRetention()
	path := alertsPath(stateDir, retentionFileName)
	raw := retentionFileOnDisk{}
	found, err := readAlertsJSON(path, &raw)
	if err != nil {
		return settings, err.Error()
	}
	if !found {
		return settings, ""
	}
	if raw.Version != retentionFileVer {
		return settings, fmt.Sprintf("留存设置文件版本 %d 与当前 %d 不一致，已忽略旧内容", raw.Version, retentionFileVer)
	}
	if raw.SampleIntervalS > 0 {
		settings.SampleIntervalS = raw.SampleIntervalS
	}
	if raw.RetentionDays > 0 {
		settings.RetentionDays = raw.RetentionDays
	}
	settings.Source = "file"
	settings.EffectivePoints = effectivePointsFor(settings.SampleIntervalS, settings.RetentionDays)
	return settings, ""
}

// retentionEstimate 按设置推算容量与「实际能留多久」。
func retentionEstimate(settings RetentionSettings) RetentionEstimate {
	perDay := secondsPerDay / settings.SampleIntervalS
	if perDay < 1 {
		perDay = 1
	}
	needed := settings.RetentionDays * perDay
	truncated := needed > MaxHistoryPoints
	keptPoints := needed
	if truncated {
		keptPoints = MaxHistoryPoints
	}
	bytes := int64(keptPoints) * bytesPerHistoryPt
	minutesKept := float64(keptPoints) * float64(settings.SampleIntervalS) / 60.0
	estimate := RetentionEstimate{
		SamplesPerDay: perDay, SamplesForWindow: needed, BytesPerSample: bytesPerHistoryPt,
		EstimatedBytes: bytes, EstimatedHuman: humanBytes(bytes),
		Truncated: truncated, ActualKeptHours: minutesKept / 60.0,
	}
	if truncated {
		minInterval := settings.RetentionDays * secondsPerDay / MaxHistoryPoints
		if minInterval < MinHistoryInterval {
			minInterval = MinHistoryInterval
		}
		estimate.Advice = fmt.Sprintf(
			"当前采样间隔 %d 秒 × 保留 %d 天需要 %d 个点，超过环形缓冲上限 %d 点：实际只保留约 %.1f 小时。要真保留 %d 天，请把采样间隔改成不少于 %d 秒。",
			settings.SampleIntervalS, settings.RetentionDays, needed, MaxHistoryPoints,
			estimate.ActualKeptHours, settings.RetentionDays, minInterval)
	} else {
		estimate.Advice = fmt.Sprintf("按 %d 秒采样、保留 %d 天，环形缓冲需 %d 个点，占用约 %s。",
			settings.SampleIntervalS, settings.RetentionDays, keptPoints, estimate.EstimatedHuman)
	}
	return estimate
}

// retentionUsage 统计真实占用：history.json 大小/点数、alerts 目录大小/事件数。
func retentionUsage(stateDir string) RetentionUsage {
	usage := RetentionUsage{}
	historyPath := filepath.Join(stateDir, historyFileName)
	if info, err := os.Stat(historyPath); err == nil {
		usage.HistoryBytes = info.Size()
		usage.HistoryHuman = humanBytes(info.Size())
	}
	if file, _ := loadHistoryFile(historyPath); len(file.Samples) > 0 {
		usage.HistoryPoints = len(file.Samples)
	}
	dir := alertsDir(stateDir)
	if dir != "" {
		if entries, err := os.ReadDir(dir); err == nil {
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				if info, statErr := entry.Info(); statErr == nil {
					usage.AlertsBytes += info.Size()
				}
			}
			usage.AlertsHuman = humanBytes(usage.AlertsBytes)
		}
	}
	if events, _ := loadAlertEvents(alertsPath(stateDir, eventsFile)); len(events) > 0 {
		usage.AlertEvents = len(events)
	}
	usage.TotalBytes = usage.HistoryBytes + usage.AlertsBytes
	usage.TotalHuman = humanBytes(usage.TotalBytes)
	if stateDir == "" {
		usage.StateDirWritable = false
	} else if err := os.MkdirAll(stateDir, 0o700); err == nil {
		probe, err := os.CreateTemp(stateDir, ".retention-*.probe")
		if err == nil {
			_ = probe.Close()
			_ = os.Remove(probe.Name())
			usage.StateDirWritable = true
		}
	}
	return usage
}

// retentionGet 组装 retentionGet 结果。
func retentionGet(stateDir string) (RetentionResult, error) {
	settings, warning := loadRetention(stateDir)
	result := RetentionResult{
		Schema: "monitor.retention.v1", Settings: settings,
		Estimate: retentionEstimate(settings), Usage: retentionUsage(stateDir), Warnings: []string{},
	}
	if warning != "" {
		result.Warnings = append(result.Warnings, warning)
	}
	if stateDir == "" {
		result.Warnings = append(result.Warnings, "状态目录未设置（KORE_STATE_DIR）：留存设置与历史都无法落盘，重启后丢失")
	}
	return result, nil
}

// retentionSetParams 是 retentionSet 的入参（指针区分"未提供"）。
type retentionSetParams struct {
	SampleIntervalS *int `json:"sample_interval_s"`
	RetentionDays   *int `json:"retention_days"`
}

// retentionSet 校验并保存留存设置，返回设置 + 新估算 + 可执行提示。
func retentionSet(stateDir string, params retentionSetParams) (RetentionResult, error) {
	path := alertsPath(stateDir, retentionFileName)
	if path == "" {
		return RetentionResult{}, errors.New("状态目录未设置（KORE_STATE_DIR），无法保存留存设置：请由内核启动插件，或本地调试时先设置该环境变量")
	}
	settings, _ := loadRetention(stateDir)
	if params.SampleIntervalS == nil && params.RetentionDays == nil {
		// G-33 A1：零参数 = 空补丁，回当前设置 + 怎么办，不落盘。
		result, err := retentionGet(stateDir)
		if err != nil {
			return RetentionResult{}, err
		}
		result.Warnings = append(result.Warnings,
			"没有提供要修改的内容：请至少填采样间隔（秒）或保留天数，再点保存")
		return result, nil
	}
	if params.SampleIntervalS != nil {
		if *params.SampleIntervalS < MinHistoryInterval || *params.SampleIntervalS > MaxHistoryInterval {
			return RetentionResult{}, fmt.Errorf("采样间隔 %d 秒不合法，请填 %d 到 %d 秒之间的整数（常用 60 / 300 / 3600）",
				*params.SampleIntervalS, MinHistoryInterval, MaxHistoryInterval)
		}
		settings.SampleIntervalS = *params.SampleIntervalS
	}
	if params.RetentionDays != nil {
		if *params.RetentionDays < minRetentionDays || *params.RetentionDays > maxRetentionDays {
			return RetentionResult{}, fmt.Errorf("保留天数 %d 不合法，请填 %d 到 %d 之间的整数",
				*params.RetentionDays, minRetentionDays, maxRetentionDays)
		}
		settings.RetentionDays = *params.RetentionDays
	}
	settings.EffectivePoints = effectivePointsFor(settings.SampleIntervalS, settings.RetentionDays)
	settings.Source = "file"
	retentionMu.Lock()
	err := writeAlertsJSON(path, retentionFileOnDisk{
		Version: retentionFileVer, SampleIntervalS: settings.SampleIntervalS,
		RetentionDays: settings.RetentionDays,
		UpdatedAt:     alertClock().UTC().Format("2006-01-02T15:04:05Z07:00"),
	})
	retentionMu.Unlock()
	if err != nil {
		return RetentionResult{}, err
	}
	result := RetentionResult{
		Schema: "monitor.retention.v1", Settings: settings,
		Estimate: retentionEstimate(settings), Usage: retentionUsage(stateDir), Warnings: []string{},
	}
	if result.Estimate.Truncated {
		result.Warnings = append(result.Warnings, result.Estimate.Advice)
	}
	return result, nil
}

// retentionDefaults 返回供 configDefaultsFor 注入的 history_points / history_interval_s。
// 留存文件存在时以它为准（单一真源），否则返回 false 表示沿用 config.json 的值。
func retentionDefaults(stateDir string) (points int, interval int, ok bool) {
	settings, _ := loadRetention(stateDir)
	if settings.Source != "file" {
		return 0, 0, false
	}
	return settings.EffectivePoints, settings.SampleIntervalS, true
}

// retentionSummary 是一行人类可读摘要，供其它方法（如 system）在 warnings 里提示。
func retentionSummary(settings RetentionSettings) string {
	return fmt.Sprintf("留存：每 %d 秒采样、保留 %d 天（%d 点，约 %s）",
		settings.SampleIntervalS, settings.RetentionDays, settings.EffectivePoints,
		humanBytes(int64(settings.EffectivePoints)*bytesPerHistoryPt))
}
