package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/pengtang1024/kore-plugin-monitor/internal/plugincfg"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestConfigSetZeroParamWrite 是 G-33 判据 A1 的 in-process 回归用例：
// 「写操作零参数不得返回 E_INVALID」。
//
// 覆盖的写方法：monitor.config.set / config.set（info.json 声明为 system:admin，
// 经 dispatch() 真正调用 configSet → plugincfg.Store.Write 原子落盘）。
//
// 零参数语义：monitor 没有 create/delete/kill 这类需要用户显式指定目标对象的写方法
// （全部业务方法 system/processes/disks/temperature 都是只读采集）。本插件唯一真实写
// 路径就是保存自己的配置；{"values":{}} 表示「没有任何配置项要改」的幂等空补丁，
// 是该方法最诚实的最小入参——configSet 以当前值为基线合并空对象、校验默认值合法后
// 原子写回 <KORE_STATE_DIR>/config.json，回 saved/applied=true。强行给一个虚构的
// 业务目标（例如猜一个 PID 去操作）既不存在对应方法，也会制造「替用户乱猜目标」
// 的 UX 事故；因此选 config.set 的空补丁作为 A1 目标，而不是编造参数。
//
// 全程 in-process、fake 级替身：直接调 dispatch()；store 指向 t.TempDir()，
// 不碰真实系统状态（无 /proc 采集、无网络、无 root、不动 KORE_STATE_DIR 运行态，
// G-29）。执行面命中由「隔离目录下 config.json 真实落盘 + saved/applied=true」证明。
// A1 允许 success / E_NEED_ROOT / E_UNAVAILABLE / E_CONFIRM_REQUIRED；
// 本插件零参数写的真实契约是成功，任何 E_INVALID 都是回归。
func TestConfigSetZeroParamWrite(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("KORE_STATE_DIR", stateDir) // fake 级：配置写入隔离目录，不碰运行态
	cfg := testConfig(t)
	cfg.store = plugincfg.NewStore(stateDir) // 执行面替身：只写 t.TempDir()

	// 两个别名都走 dispatch() 的 config.set 写分支，逐一证明零参数写不回 E_INVALID。
	for _, method := range []string{"monitor.config.set", "config.set"} {
		t.Run(method, func(t *testing.T) {
			req := &pluginapi.Request{
				Type: pluginapi.TypeRequest, ID: "zp-" + method, ReqID: "zp-" + method,
				Method: method,
				Params: json.RawMessage(`{"values":{}}`), // 零参数：没有任何配置项要设置
			}
			resp, shutdown := dispatch(req, cfg, testLogger())
			if shutdown {
				t.Fatal("零参数写操作不应触发 kore.shutdown")
			}
			if resp == nil {
				t.Fatal("dispatch 返回 nil 响应")
			}
			if resp.Error != nil {
				if resp.Error.Code == pluginapi.E_INVALID {
					t.Fatalf("零参数写返回 E_INVALID（违反 G-33 A1）: %s", resp.Error.Message)
				}
				if resp.Error.Code != pluginapi.E_NEED_ROOT &&
					resp.Error.Code != "E_UNAVAILABLE" &&
					resp.Error.Code != "E_CONFIRM_REQUIRED" { // E_UNAVAILABLE/E_CONFIRM_REQUIRED 在 v0.1.3 SDK 无导出常量，按协议字符串比较
					t.Fatalf("零参数写返回不允许的错误: code=%s message=%s", resp.Error.Code, resp.Error.Message)
				}
				t.Logf("零参数写返回允许的环境性错误 code=%s message=%s", resp.Error.Code, resp.Error.Message)
				return
			}
			var result plugincfg.SetResult
			if err := json.Unmarshal(resp.Result, &result); err != nil {
				t.Fatalf("解析零参数写结果失败: %v (%s)", err, resp.Result)
			}
			if !result.Saved || !result.Applied {
				t.Fatalf("零参数写应幂等成功 saved=true/applied=true，实际 %+v", result)
			}
		})
	}

	// 证实执行面真的被走到（不是空口 success）：配置落在隔离的 KORE_STATE_DIR，
	// 且内容与默认基线一致——空补丁不应改变任何配置值。
	path := filepath.Join(stateDir, plugincfg.ConfigFileName)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("零参数写未落盘到隔离的 KORE_STATE_DIR: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("配置文件权限=%o，期望 600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读隔离配置文件: %v", err)
	}
	var onDisk fileValues
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("解析隔离配置文件失败: %v (%s)", err, raw)
	}
	if want := defaultValues(); onDisk != want {
		t.Fatalf("空补丁改了配置值: onDisk=%+v want defaults=%+v", onDisk, want)
	}
}
