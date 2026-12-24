# Changelog

## [Unreleased]

## [0.7.1] - 2026-12-24

- 抬 `requires_kore` 上界至 `<0.3.0`，兼容内核 0.2.0；按 RELEASE.md §1 因 `info.json` 改变 dist sha 做 patch bump。

## [0.7.0] - 2026-12-01

### 新增

- **告警工作流（feat → minor）**：补齐 shape-audit-1 判定的 P0 缺口——留存管理、通知闭环、告警工作流。新增 10 个业务方法（`info.json` 同步 17 条 `method_capabilities` 与 `methods` 清单）：
  - 通知通道：`monitor.notifyChannelList` / `notifyChannelSet` / `notifyTest`，支持 Webhook / 邮件(SMTP) / 企业微信 / 钉钉 / 飞书。凭据只落 0600 文件，**对外结果只回 `masked_url`（scheme://host）与 `has_credential` 布尔**，日志与错误消息均不含密钥。测试消息失败给可读原因；邮件通道**不连真实 SMTP 服务器**，`notifyTest` 显式 skip 并说明处置。
  - 告警规则：`monitor.alertRuleList` / `alertRuleSet` / `alertRuleDelete`，指标 cpu/mem/disk/load + 比较符（`>= > <= < ==`）+ 阈值 + 持续时长 + 静默期 + 启用；`monitor.alertEventList`（触发值/时间/状态/处置，环形保留最近 200 条）；`monitor.alertAck`（确认/静默）。
  - 留存：`monitor.retentionGet` / `retentionSet`，采样间隔 + 保留天数 + 容量估算（点数/字节）与真实占用；超出 720 点环形上限时给「把间隔改成 N 秒才能真留 N 天」的可执行建议，不静默许诺。
- **去抖设计（一次告警只落一条事件）**：规则状态机 `pending → firing → (恢复) pending`，`firing/acked` 期间即使每跳都命中也不重复触发；`duration_s` 内只累计计时不触发，`silence_s` 作为额外抑制窗口。状态随 `rules.json` 落盘，主壳重启后接续。评估发生在 `monitor.system` 采样点内，**插件内仍是零 ticker / 零常驻 goroutine**（G-19）。
- **通知失败重试上限**：单次投递最多 3 次（HTTP 5xx / 429 / 网络错误可重试；4xx 与 IM 网关 `errcode≠0` 不重试），失败后落一条 `status=failed` 事件并附可读原因；重试次数与总时长受 `notifyTimeout` 约束。
- **留存成为历史容量单一真源**：用户显式保存过 `retention.json` 后，环形缓冲的点数与间隔由它换算（`effectiveHistoryBudget`），避免「页面改了留存、曲线还是旧容量」的假生效。
- **前端**（`kore/web/monitor.js`）：新增「告警规则」「告警事件」「通知通道」「留存设置」四块面板——规则表支持增删改 + 启用/停用，事件列表带「确认」按钮与状态筛选，通道面板含「发送测试」与凭据脱敏展示，留存面板显示容量估算/实际占用/截断建议。全部触摸目标 ≥44px，错误提示给「怎么办」，无轮询（沿用单次刷新）。

### 测试

- 新增 `internal/monitor/workflow_test.go`（14 个用例）：凭据脱敏与 0600 落盘、httptest 重试成功（500×2 → 200，attempts=3）、3 次失败后停并落 failed 事件、邮件显式 skip、去抖（不重复触发 / 恢复后可再触发）、确认与状态筛选、规则触发真投递、留存估算与截断建议、G-33 A1 零参数写、规则参数校验。
- `method_capabilities_test.go` 期望表新增 `workflowMethods` 10 条（含能力值与「不得 E_NOTFOUND」接线断言），并断言 `info.json.methods` 与「采集 + 工作流 + 配置契约」三组一一对齐。

### 兼容性

- 既有 5 个采集方法与 `config.get/set` 的行为、默认值、错误码均未改变；`monitor.system` 结果新增 `workflow` 字段（零值即空数组，不影响旧消费者）。
- 告警工作流不依赖 `/proc`，在任意平台可用（先于平台判定分发）；采集方法仍在非 Linux/macOS/Windows 平台显式 `E_UNSUPPORTED`。

## [0.6.0] - 2026-11-27

### 新增

- **`monitor.sample` 连续采样入口（feat → minor）**：新增只读方法，薄包装复用 `Executor.System`——真实采集与 `recordHistory` 历史落点全部沿用现有实现，**不新增 `Executor` 接口方法**（避免替身/期望表涟漪）、**插件内零定时器**（G-19）。周期由用户自建内核 scheduler 任务提供（`plugin=monitor` / `method=monitor.sample` / `interval_s≥30`）；默认不建任务时行为完全不变。出参 `monitor.sample.v1` 显式结构：`sampled_at` / `source` / `appended` / `history`（列式曲线，含 `interval_s`）/`warnings`，无 `object`/`any`（G-24）。`history.interval_s` 回带供前端与任务周期核对。
- **配置注入与间隔匹配引导**：`configDefaultsFor` 为 `monitor.sample` 注入 `history_points` / `history_interval_s`（与 `monitor.system` 同一份配置，请求值优先）；`history_interval_s` 的中文 help 明确写出关键坑——scheduler 任务间隔必须 ≥ 历史间隔（相等最省），否则多数周期调用不落点。代码默认值保持 60 点 × 60s 不变（不破坏"刷新即见"）。
- **`info.json` 方法级声明**：新增 `monitor.sample: system:read`；`manifest.json` 版本同步 0.6.0。

### 测试

- `method_capabilities_test.go` 期望表加 `monitor.sample` 并标注其委托 `System`；`recordingExecutor` 不需新方法；`config_contract_test.go` / 新增 `sample_test.go` 覆盖零参路径、配置注入与显式参数优先、非法间隔 E_INVALID、全名/裸名归一；`call_unsupported_test.go` 覆盖不支持平台显式 `E_UNSUPPORTED`。
- e2e `TestSampleAppends` 真 `/proc` 断言：首点落点 → 未到间隔不落点 → 跨间隔落点且点数增长；`KORE_STATE_DIR` 指向 `t.TempDir()`，不碰运行态历史文件（G-29）。

### 边界

- 默认档代码不动：连续采样需用户显式创建 scheduler 任务；本轮未改内核调度配置、未注册任何默认启用的监控周期任务（G-19/G-10）。降权 `kore-monitor` 对 `<KORE_STATE_DIR>/history.json` 的写权限留 P3 隔离真机验证（未验证，不假设通过）。

## v0.5.1 (oss-standard) — 2026-11-25

### Docs / 配置（patch）

- 完善开源工程标准化：新增简体中文 / English / Español / Français / Deutsch / Русский / Português 七语言文档（`docs/DETAIL*.md`、`locale/*.json`），README 顶部加语言切换行；新增 `SECURITY.en.md`、`.github/dependabot.yml`、`.github/CODEOWNERS`。
- 补充 Git Flow 分支模型与 SSH 签名 tag 约定（`CONTRIBUTING.md`），创建本地 `develop` 分支（不推送）。
- 本地配置 SSH 签名并打 `v0.5.1` 签名 tag；历史 tag 不改动、不重签、不推送。

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.5.0] - 2026-11-25

### 新增

- **macOS / Windows 真实采集**（竞品清单条目 14 / P1）：monitor 插件不再对非 Linux 一律返回 `E_UNSUPPORTED`。macOS 走 `sysctl kern.cp_time` / `vm_stat` / `df -kP` / `netstat -ib` / `ps` / `powermetrics`；Windows 走 `powershell.exe -NoProfile -Command` 调 WMI/CIM（`Win32_OperatingSystem` / `Win32_LogicalDisk` / `Win32_PerfFormattedData_*` / `MSAcpi_ThermalZoneTemperature`）。全部平台专有命令固定在 `system_darwin.go` / `system_windows.go`，通用调度在 `shell.go`，平台解析器在 `darwin_parse_text.go` / `windows_parse_text.go`，不进 `kore/internal/core`（G-16）。
- **显式降级矩阵**：命令缺失/失败时只写 `warnings[]` 并保留真实读到的值；温度不可读返回 `available=false` 且 warning 说明原因，CPU/内存/磁盘失败不填 0 冒充实测。前端 `web/monitor.js` 从 `result.source` 显示真实采集来源（Linux 系统文件 / macOS 系统命令 / Windows 系统信息），并把首条 warning 呈现给用户。
- **交叉验证**：`GOOS=darwin GOARCH=arm64 go build` / `go vet` 与 `GOOS=windows GOARCH=amd64 go build` / `go vet` 全绿；`darwin_parse_text.go` / `windows_parse_text.go` 用 fixture 单测在 Linux 上验证算法；Linux 原 `/proc` 路径与全部旧测试保持绿。

### 边界

- 本机是 Linux，macOS / Windows 仅做交叉编译 + fixture 单测，**真机未验证**（命令存在性 / 权限 / 输出格式差异需实机复核），不编造运行结果。

## [0.4.0] - 2026-11-24

### 新增

- **配置契约 `monitor.config.get` / `monitor.config.set`**（PLUGIN-CONFIG §1/§2）：让 monitor 在统一配置面板里拥有自己的设置表单。`config.get` 返回 `{schema,values,source}`，schema 固定 `title` + `fields`，8 个可配置字段全部显式类型（`int` / `select`）、中文 label/help、int 带 min/max、select 带非空 options，禁 `object` / `any`（G-24）。可配项全部锚定本仓真实能力：历史曲线保留点数与采样间隔、CPU/内存/磁盘告警阈值（0=关闭）、进程列表默认条数与排序、请求内两次采样间隔（不是后台 ticker，G-19）。本仓无凭据类字段，故未声明 `sensitive` 字段；通用掩码能力由 `internal/plugincfg` 按 schema 驱动保留并测试覆盖（G-30）。
- **`config.set` 校验 → 原子写 → 更新内存**：配置落 `<KORE_STATE_DIR>/config.json`（0600，同目录临时文件 → fsync → rename → fsync 目录），非法值回 `E_INVALID` 且旧配置不变。全部可配项为请求内读取，保存后下一次 `monitor.*` 调用即用新值，`restart_required=false`，`warnings` 给出热生效提示。优先级 `config.json` > `KORE_MONITOR_*` 环境变量 > 代码默认值；`config.get` 的 `source` 随来源正确切换（file/env/default）。`kore.reload` 重新从文件加载。
- **`info.json` 方法级声明**：新增 `monitor.config.get: system:read` / `monitor.config.set: system:admin`，插件级 `capabilities` 增列 `system:admin`（PROTOCOL §3.1.2.1）。`manifest.json` 同步版本。dispatch 支持全名与裸名（`monitor.config.get` / `config.get`）两种命中路径。
- **契约测试**：schema 逐条核对（§2 类型枚举/必填项/中文 label/min-max/options/默认值）、set 校验（非法值 E_INVALID 且内存不变）、持久化（0600 + 值一致 + source=file）、热生效（业务入参注入 + config.get 反映新值）、优先级（file 覆盖 env、env 兜底）、敏感占位机制与非法 schema 拒绝。
- **回归防护**：参数默认注入只处理合法 JSON 对象，`"x"` 这类非法入参原样交回底层校验，避免被悄悄规整成 `{}` 而绕过 `E_INVALID`。

### 测试

- `go test ./...`、`go test -race ./...` 全绿（含新增契约测试），`go vet ./...` 通过。

## [0.3.1] - 2026-11-24

### Changed

- **依赖升级：`pkg/pluginapi` v0.1.1 → v0.1.3**（`go.mod` / `go.sum`）。v0.1.3 新增约 2300 行
  （含 `rootpolicy.go` 737 行静态表），编进二进制的只读表从 `.rodata` 迁到 `.data`，包体因此
  增长（0.3.0 的 1344418 B → 0.3.1 实测见索引 `size_bytes`）。**业务源码零改动**：
  `main.go` / `internal/**` 一行未动，四个方法（`system` / `processes` / `disks` / `temperature`）
  的入参与返回契约与 0.3.0 完全一致。
- 同版本必须对应唯一 dist sha（RELEASE §0/§1.1）：依赖升级改变包字节，故以 0.3.1 承载，不覆盖
  `v0.3.0` 的 release 资产与索引记录。

### Added

- **四类边界用例**（`tests/boundary/`，仅测试，不进 dist）：异常输入、并发、权限、资源耗尽。
- **开源资产九件套**（`CONTRIBUTING` / `SECURITY` / `CODE_OF_CONDUCT` / `AGENTS.md` /
  `.github` issue、PR 模板与 CI 少触发）：仅仓库治理文件，不进 dist。

## [0.3.0] - 2026-11-23

### Added

- **方法级 capability 声明**（PLUGIN-MATURITY §3.5 #12）：`info.json` 新增 `method_capabilities`，
  `monitor.system` / `monitor.processes` / `monitor.disks` / `monitor.temperature` 四条只读方法
  全部声明 `system:read`，内核可按方法粒度鉴权与审计；`manifest.json` 同步版本号。
- **历史曲线（短期环形缓冲，零 ticker）**：`monitor.system` 结果新增 `history`——
  `timestamps`（Unix 毫秒）+ `cpu_percent[]` / `memory_percent[]` / `load1[]` / `disk_percent[]`
  列式数组，可直接画折线。默认保留最近 60 点、采样间隔 60s，可用
  `history_points`（2..720）与 `history_interval_s`（1..3600）调整；只在「距上次采样 ≥ 间隔」时
  追加，不做任何后台采集。缓冲以 **0600** 原子落盘到 `<KORE_STATE_DIR>/history.json`，
  进程 / 主壳重启后自动接续；文件损坏只写 warning 并重建，不影响采集。
- **阈值告警**：`monitor.system` 结果新增 `alerts[]`，可配 CPU% / 内存% / 磁盘% 阈值
  （缺省 90/90/90，0 表示关闭），`current ≥ threshold` 即标注
  `{metric,current,threshold,level,hint}`；超出 ≥10 个百分点记 `critical`，否则 `warning`，
  hint 给出下一步命令。插件只回传不发送通知（通知归主壳告警中心，不出网、不违 G-10）。
- **进程 TOP 契约补全**：`monitor.processes` 的 `items[]` 新增 `name`（与 `comm` 相同）与
  `mem_percent`（VmRSS / MemTotal），仍支持 `sort` ∈ `cpu`/`mem` 与 `limit` ∈ [1,500]；
  `mem_percent` 分母读取失败只降级为 0 + warning。
- 测试：声明 vs 实现一致性（读 `info.json` 方法清单逐项断言 `Call` 有分发分支）、历史缓冲
  （追加 / 环形覆盖 / 容量裁剪 / 重启接续 / 间隔未到 / 损坏重建）、阈值边界（等于 / 超出 /
  远离 / 关闭 / 多指标）、TOP 排序（CPU / 内存 / 同值 pid）与 `g19_test.go` 零 ticker 静态门禁；
  非 Linux 以 `!linux` 构建标签断言四个方法均显式 `E_UNSUPPORTED`。

### Changed

- `monitor.system` 新增可选参数 `history_points` / `history_interval_s` / `thresholds`，
  越界参数回 `E_INVALID`；原有 `per_cpu` / `include_loopback` 与返回字段保持不变（向后兼容）。
- 历史曲线与阈值告警都是请求内计算，`lifecycle` 保持 `lazy`，零 ticker / 零 goroutine / 零出网。

## [0.2.1] - 2026-11-23

### Fixed

- **生命周期声明由 `resident` 改为 `lazy`**（P1 事故）：`MaxSlots=3` 下 monitor 作为第 3 个常驻插件
  占满槽位，而 resident 永不驱逐，导致 db-mysql / file / logs / cron / ssl / process / discover /
  container / backup / firewall / redis 共 11 个 lazy 插件唤醒时全部 `429 E_RATELIMIT`（常驻槽位已满）。
- 改为 lazy 后按需冷启、空闲自动退出，不再占据常驻槽位；采集能力不变——`monitor.system` /
  `monitor.processes` / `monitor.disks` / `monitor.temperature` 仍为请求内真实读 `/proc` 与 `/sys`，
  插件本身零 ticker（G-19），lazy 化不引入任何后台轮询。
- `manifest.json` 同步版本号（该文件只含握手字段，不含 `lifecycle`）。

## [0.2.0] - 2026-11-23

### Added

- `monitor.system`：真实读取 `/proc/stat` 两次（间隔 200ms）计算 CPU 使用率（可选 `per_cpu` 分核），
  并汇总 `/proc/meminfo`、`/proc/loadavg`、`/proc/uptime`、`/proc/mounts`（`statfs` 容量）、
  `/proc/net/dev`；单个文件读取失败只写 `warnings[]`，不中断整次调用。
- `monitor.processes {limit,sort}`：两次扫描 `/proc/<pid>/stat` + `status` 求 CPU tick 差分，
  返回 top N 的 `{pid, comm, state, cpu_percent, mem_rss_bytes, threads}`。
- `monitor.disks {path?}`：挂载点容量 + inode 使用率 + `/proc/diskstats` 累计读写；
  `path` 取最长前缀匹配挂载点。
- `monitor.temperature`：读取 `/sys/class/thermal/thermal_zone*/temp`，无 zone 时
  `available=false` + 空数组，不报错。
- 单元测试（CPU delta / meminfo / loadavg / mounts 过滤 / net/dev / processes 排序与 delta /
  thermal 缺失 / 部分文件缺失降级）与 `tests/e2e/` 真实 Linux E2E（含两次 CPU% 不同、
  单次 RSS 增量 ≤2 MiB、单次耗时 ≤1s）。
- 人类可读字段：所有容量/字节字段附 `*_human`（如 `used_human: "3.2 GiB"`），数值仍为 `int64` 字节。

### Changed

- 执行面由 `placeholderExecutor` 替换为真实 `/proc` + `/sys` 采集；CPU% 零 ticker，
  全部用请求内两次采样 + `time.Sleep(200ms)`。
- 非 Linux 平台 `monitor.*` 显式返回 `E_UNSUPPORTED`。
- `README.md` 同步四方法契约、参数、降级与测试口径。

### Removed

- 移除占位方法 `monitor.sample` 与不落盘的 `monitor.alert.set`（0.x 破坏性变更；
  监控采集契约由上述四个真实方法承载）。

## [0.1.1] - 2026-11-23

- build: 位级可复现打包（stage chmod + tar --mode 归一、size_bytes 收敛），二进制改嵌 manifest.json，消除同版本 sha 漂移

## [0.1.0] - 2026-11-22

### Added

- 系统监控插件骨架：复用 site 协议骨架（hello 握手 + 会话循环 + ping/reload/shutdown）。
- `monitor.sample`：结构化占位采样（cpu/memory/disk），不真读 `/proc`，无副作用。
- `monitor.alert.set`：阈值告警配置，校验 metric/comparator/threshold/rule_id，返回结构化确认。
- 四类故障注入测试（kill/timeout/disk/cgroup），验证方法级错误返回（G-20）。
- 确定性打包 Makefile：显式列条目 + gzip -9n，`size_bytes` 与包体积偏差为 0。

### Design notes

- 硬约束 G-19：插件内零 ticker / AfterFunc / 周期循环；采样由宿主按需调用。
- 依赖白名单：`go.mod` 只依赖 `pluginapi v0.1.1`。
- 单文件 ≤ 200 行。
