//go:build linux && (amd64 || arm64 || riscv64 || loong64)

// 真实 SIGKILL 用例（task-171）：把「杀 shell」从旁证升级为——杀生产 Create 拉起的
// shell 替身，并断言可读错误。
//
// 与存量 TestKilledSessionBySignal（默认 /bin/bash 登录 shell，只能观察到 EOF 与
// ErrClosed 的间接旁证）不同，本用例经生产的 shell 参数传入一个受控替身脚本：
// 生产 resolveShell 校验替身、startSession 用真实 PTY（/dev/ptmx + Setsid + Setctty）
// 启动它，替身先把「已启动」横幅打进 PTY 并登记自身 PID，再 exec sleep 等待外部
// kill -9。断言链：
//  1. 身份一致：替身登记的 PID == 生产 Create 返回的 PID（被杀的就是生产拉起的进程）；
//  2. PTY 曾真实工作：替身横幅经生产 Read 路径可读（故障前会话是活的）；
//  3. 真实 kill -9 后：生产 Read 收敛 EOF（PTY EIO → eof 标记），不再有新输出；
//  4. 可读错误：生产 Write 回域错误 ErrClosed，文本是「terminal: 会话已关闭」——
//     不是裸 syscall 错误、不是静默成功、不是 panic；
//  5. 回收：生产 Close 成功、会话清单清空、pid 被生产 wait goroutine 回收（ESRCH）。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"context"
	"errors"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-terminal/internal/terminal"
)

// realKillStandinBanner 是替身打进 PTY 的横幅标记（证明 PTY 曾真实工作）。
const realKillStandinBanner = "terminal-real-kill-standin 已启动"

// TestRealKill9ShellStandinReadableError 真实 SIGKILL：生产 Create 拉起 shell 替身，
// 外部 kill -9 后生产 Read 收敛 EOF、Write 回可读域错误、生产 Wait 回收。
func TestRealKill9ShellStandinReadableError(t *testing.T) {
	requireRealFault(t)
	requireRealBin(t, "sh", "复现命令 `sh -c 'echo 已启动; printf \"%s\\n\" \"$$\" > standin.pid; exec sleep 30'` + `kill -9 <pid>`（由生产 Create 以真实 PTY 启动）")

	scriptDir := t.TempDir()
	standin := writeRealScript(t, scriptDir+"/real-kill-standin.sh", `#!/bin/sh
echo "`+realKillStandinBanner+`"
printf '%s\n' "$$" > "$(dirname "$0")/standin.pid"
exec sleep 30
`)

	// 生产 Create：shell 参数显式传替身——生产 resolveShell 校验它、startSession
	// 用真实 PTY 启动它；历史停用，落盘面不在本用例范围。
	manager := terminal.New(terminal.Options{MaxSessions: 2, IdleTimeout: time.Minute, Shell: "/bin/bash"})
	t.Cleanup(manager.CloseAll)
	info, err := manager.Create(context.Background(), "", standin, 80, 24)
	if err != nil {
		t.Fatalf("生产 Create 拉起 shell 替身失败：%v", err)
	}
	if info.Shell != standin {
		t.Fatalf("生产 Create 未使用传入的替身（shell=%q，期望 %q）", info.Shell, standin)
	}
	if info.PID <= 0 {
		t.Fatalf("生产 Create 未返回会话 pid：%+v", info)
	}

	// 身份一致：替身登记的 PID == 生产返回的 PID（被杀的就是生产拉起的进程）。
	pid := waitRealPIDFile(t, scriptDir+"/standin.pid")
	if pid != info.PID {
		t.Fatalf("替身登记 pid=%d 与生产 Create 返回 pid=%d 不一致", pid, info.PID)
	}
	requireRealPIDAlive(t, pid)

	// PTY 曾真实工作：替身横幅经生产 Read 路径可读（故障前会话是活的）。
	banner := realReadUntilMarker(t, manager, info.SessionID, realKillStandinBanner, 5*time.Second)
	t.Logf("真实 SIGKILL 证据（前半）：生产 Create 以真实 PTY 启动替身 pid=%d（与登记一致）；"+
		"替身横幅经生产 Read 可读：%q", pid, banner)

	// 真实 kill -9：外部信号终止生产拉起的 shell 替身。
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill -9 生产 shell 替身 pid=%d 失败：%v", pid, err)
	}

	// 生产 Read 收敛 EOF：PTY EIO → eof 标记，会话输出已读完。
	waitEOF(t, manager, info.SessionID, 5*time.Second)

	// 可读错误：生产 Write 回域错误 ErrClosed（文本可读），不是裸 syscall、不是静默成功。
	_, werr := manager.Write(context.Background(), "", info.SessionID, []byte("echo after-kill\n"))
	if !errors.Is(werr, terminal.ErrClosed) {
		t.Fatalf("kill 后生产 Write 错误=%v，期望 ErrClosed", werr)
	}
	if !strings.Contains(werr.Error(), "会话已关闭") {
		t.Fatalf("kill 后生产 Write 错误文本不可读（应说明会话已关闭）：%q", werr.Error())
	}

	// 回收：生产 Close 成功、清单清空、pid 被生产 wait goroutine 回收。
	if err := manager.Close(context.Background(), "", info.SessionID); err != nil {
		t.Fatalf("kill 后生产 Close 失败：%v", err)
	}
	if listed := manager.List(""); len(listed) != 0 {
		t.Fatalf("close 后仍有会话：%+v", listed)
	}
	waitPidGone(t, pid, 3*time.Second)

	t.Logf("真实 SIGKILL 证据（后半）：kill -9 pid=%d 后生产 Read 收敛 EOF；生产 Write 回可读域错误 %q；"+
		"生产 Close 成功、会话清单清空、pid 已被生产 wait 回收（ESRCH）",
		pid, werr.Error())
}

// realReadUntilMarker 轮询生产 Read，累计输出直到出现标记；期间任何 Read 错误都硬失败。
func realReadUntilMarker(t *testing.T, manager *terminal.Manager, id, marker string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var output strings.Builder
	for time.Now().Before(deadline) {
		result, err := manager.Read(context.Background(), "", id, nil, 64<<10)
		if err != nil {
			t.Fatalf("读取会话输出失败：%v", err)
		}
		output.Write(result.Data)
		if strings.Contains(output.String(), marker) {
			return output.String()
		}
		if result.EOF {
			t.Fatalf("会话提前 EOF 而未读到标记 %q（已读 %q）", marker, output.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s 内未读到标记 %q（已读 %q）", timeout, marker, output.String())
	return ""
}
