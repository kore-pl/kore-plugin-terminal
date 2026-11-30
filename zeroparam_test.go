package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-terminal/internal/terminal"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// fakeHistorySessionID 符合 internal/terminal 的历史文件名形状约束 ^t-[0-9a-f]{16}$，
// 只作为假历史条目的归属键，不对应任何真实 PTY 会话。
const fakeHistorySessionID = "t-0123456789abcdef"

// TestHistoryClearZeroParamWriteIsNotInvalid 是 G-33 判据 A1（写操作零参数不得返回
// E_INVALID）的 in-process 回归证明。
//
// 为什么选 terminal.history.clear：
//   - 它是 info.json 声明的 system:admin 写方法（清理命令历史）；
//   - 它的契约里 session_id 与 client_id 都是可选过滤条件——session_id 为空表示
//     「该调用方全部会话」，client_id 为空取 default。因此 {} 不是畸形输入，而是
//     「清空我自己的全部历史」这个真实、完整、无需猜目标的默认动作。
//
// 为什么不用其它写方法：
//   - terminal.create 的 {} 虽被接受，但会真起 PTY/登录 shell（真实系统状态），
//     违反「fake 级替身、不碰真系统」的约束；
//   - terminal.write / resize / close 的 {} 缺少必填 session_id，返回 E_INVALID 是
//     正确的「缺必填字段」提示；强行让它们成功等于替用户猜一个会话目标，属 UX 事故。
//
// 全程 in-process + fake 级替身：直接调与 serve 同一入口的 dispatch()；命令历史存储
// 指向 t.TempDir()（不碰 G-29 运行态 KORE_STATE_DIR），不创建 PTY、不执行命令、
// 不联网、不需要 root。执行面命中由「假历史条目被真实清理且临时文件被删除」证明，
// 而不是空口 success。
//
// A1 允许 success / E_NEED_ROOT / E_UNAVAILABLE / E_CONFIRM_REQUIRED；
// 本用例零参数写的真实契约是成功，任何 E_INVALID 都是回归。
func TestHistoryClearZeroParamWriteIsNotInvalid(t *testing.T) {
	for _, method := range []string{"terminal.history.clear", "history.clear"} {
		t.Run(method, func(t *testing.T) {
			historyDir := t.TempDir()
			manager := terminal.New(terminal.Options{
				History: terminal.HistoryOptions{
					Dir: historyDir,
					// 1ns 强制每次 Append 立即落盘，便于断言执行面真的走到。
					Debounce: time.Nanosecond,
				},
			})
			t.Cleanup(manager.CloseAll)

			history := manager.History()
			if !history.Enabled() {
				t.Fatal("假历史存储未启用，无法证明执行面")
			}
			// 预置一条假历史：由 fake 存储自己记录（不经过 PTY），落在 t.TempDir。
			if err := history.Append(fakeHistorySessionID, "default", []byte("echo fake-history"), time.Now()); err != nil {
				t.Fatalf("预置假历史失败: %v", err)
			}
			historyFile := filepath.Join(historyDir, "session-"+fakeHistorySessionID+".json")
			if _, err := os.Stat(historyFile); err != nil {
				t.Fatalf("假历史未落盘到隔离目录，执行面基线不成立: %v", err)
			}
			before, err := history.Query("default", "", 0)
			if err != nil || len(before) != 1 {
				t.Fatalf("预置后查询历史=%d err=%v，期望 1 条", len(before), err)
			}

			// 与真实请求同一入口：零参数写操作 <method> {}（完全不传字段）。
			req := &pluginapi.Request{
				Type: pluginapi.TypeRequest, ID: "zp-history-clear", ReqID: "zp-history-clear",
				Method: method, Params: json.RawMessage(`{}`),
			}
			resp, shutdown := dispatch(req, testConfig(), manager, testLogger())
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
				switch resp.Error.Code {
				case pluginapi.E_NEED_ROOT, "E_UNAVAILABLE", "E_CONFIRM_REQUIRED":
					t.Logf("零参数写返回允许的环境性错误 code=%s message=%s", resp.Error.Code, resp.Error.Message)
					return
				default:
					t.Fatalf("零参数写返回不允许的错误: code=%s message=%s", resp.Error.Code, resp.Error.Message)
				}
			}

			var result historyClearResult
			if err := json.Unmarshal(resp.Result, &result); err != nil {
				t.Fatalf("解析零参数写结果失败: %v (%s)", err, resp.Result)
			}
			// 执行面命中：假历史条目被真实清理（不是参数校验挡回后的假成功）。
			if result.ClearedSessions != 1 || result.ClearedEntries != 1 {
				t.Fatalf("零参数 clear 应清理 1 会话/1 条历史，实际 %+v", result)
			}
			after, err := history.Query("default", "", 0)
			if err != nil || len(after) != 0 {
				t.Fatalf("清理后查询历史=%d err=%v，期望 0 条", len(after), err)
			}
			if _, err := os.Stat(historyFile); !os.IsNotExist(err) {
				t.Fatalf("假历史文件未被清理（执行面未真正走到）: %v", err)
			}
		})
	}
}
