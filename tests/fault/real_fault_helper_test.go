//go:build linux && (amd64 || arm64 || riscv64 || loong64)

// 真实故障套件（task-171）的公共夹具：KORE_REAL_FAULT=1 门控、skip 原文打印、
// 生产路径调用与进程回收断言。
//
// terminal 生产执行面是真实 PTY（openPTY → /dev/ptmx，session.go Setsid + Setctty）+
// 命令历史落盘（History.writeFile：同目录临时文件 → fsync → rename）。四类硬检查中
// 该仓可落地的真实注入是三类：
//   - kill：生产 Create 拉起真实 shell 替身（生产 shell 参数），外部 kill -9 杀它，
//     生产 Read 收敛 EOF、Write 回可读域错误 ErrClosed、生产 Wait 回收；
//   - disk：64 KiB tmpfs 写满后生产 History 落盘撞内核 ENOSPC（Status 如实披露 +
//     终端输入不受阻 + 零半写契约）；
//   - timeout：PTY 从端无读者时内核写缓冲打满，生产 write 循环到点回 ErrTimeout
//     （真实内核背压，无注入桩）。
//
// 存量模拟注入用例（InjectFault 面）与本套件互补，继续由门禁实跑。
//
// 门控：未开启时 `go test ./tests/fault/...` 只跑模拟注入用例，真实用例打印 skip 原因
// （含可复现命令）后跳过。skip 不是通过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

const (
	// realFaultGate 是真实故障套件的环境门控：只有值为 "1" 时才真正注入。
	realFaultGate = "KORE_REAL_FAULT"

	// realCallBudget 是注入故障后等待方法收敛的上限：故障方法必须返回，不能挂住。
	realCallBudget = 30 * time.Second

	// realPIDWaitTimeout 是等待替身把自身 PID 写入文件的上限。
	realPIDWaitTimeout = 10 * time.Second
)

// requireRealFault 检查门控；未开启时 skip 并打印原因。
// 原因用 fmt.Printf 主动打印：不加 -v 的 `go test` 不显示 Skip 消息，门控跳过必须在
// 默认输出里可见——否则「静默跳过」和「真的通过」在日志上无法区分。
func requireRealFault(t *testing.T) {
	t.Helper()
	if os.Getenv(realFaultGate) == "1" {
		return
	}
	reason := fmt.Sprintf(
		"环境门控未开启：只有 %s=1 才运行真实故障用例；当前 %s=%q（默认 go test 不碰真实 shell 替身与生产 SIGKILL/内核 ENOSPC/PTY 背压）",
		realFaultGate, realFaultGate, os.Getenv(realFaultGate))
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// skipRealFault 打印 skip 原因（含复现命令与原始输出）并跳过当前用例。
// 只用于「环境确实不具备」的场景（如宿主不支持 user+mount 命名空间），
// 门控未开启不走这里（走 requireRealFault）。
func skipRealFault(t *testing.T, reason string) {
	t.Helper()
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// requireRealBin 返回 PATH 中的可执行文件绝对路径；缺失时 skip 并打印复现命令。
func requireRealBin(t *testing.T, name, hint string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：PATH 中无 %s（%v）；%s", name, err, hint))
	}
	return path
}

// writeRealScript 写一个 0755 的可执行脚本文件，返回其绝对路径。
func writeRealScript(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("写入真实替身脚本 %s 失败：%v", path, err)
	}
	return path
}

// waitRealPIDFile 轮询读取替身登记的 PID 文件，直到超时；PID 文件是替身死前写好的
// 普通文件，进程死亡不影响读取。
func waitRealPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(realPIDWaitTimeout)
	var lastErr error
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			var pid int
			if _, scanErr := fmt.Sscanf(string(data), "%d", &pid); scanErr == nil && pid > 0 {
				return pid
			}
			lastErr = fmt.Errorf("PID 文件内容非法：%q", string(data))
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 %s 超时（%s）：%v", path, realPIDWaitTimeout, lastErr)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// requireRealPIDAlive 断言真实进程在注入前还活着（不是陈旧 PID）。
func requireRealPIDAlive(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("真实进程 pid=%d 在注入前已不存在（%v）", pid, err)
	}
}
