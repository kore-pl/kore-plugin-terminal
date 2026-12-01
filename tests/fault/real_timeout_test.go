//go:build linux && (amd64 || arm64 || riscv64 || loong64)

// 真实超时用例（task-171）：PTY 从端无读者时，内核写缓冲打满 → 生产 write 循环在
// writeWaitTimeout（100ms）内等不到可写 → 回域错误 ErrTimeout。这是真实内核背压，
// 不经过任何注入桩：生产 Create 拉起的 shell 替身 exec sleep（从不读 stdin），
// 测试持续向 master 写入直到生产路径报超时。
//
// 断言链：
//  1. 部分写契约：超时前已成功写入 >0 字节（生产 Write 返回 written+ErrTimeout）；
//  2. 收敛：ErrTimeout 在预算内出现（不挂死、不无限重试）；
//  3. 错误可读：ErrTimeout 文本是「terminal: 操作超时」（域错误，非裸 syscall）；
//  4. 会话仍可关闭：close 后替身进程被生产 Wait 回收（不留残留 shell）。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-terminal/internal/terminal"
)

// realTimeoutStandinBody 是无 stdin 读者的替身：exec sleep 后再也不读 PTY 从端，
// 让内核写缓冲被真实打满。
const realTimeoutStandinBody = `#!/bin/sh
exec sleep 300
`

// realTimeoutWriteCap 是写入上限（8 MiB）：超过仍不报超时说明内核背压未生效，
// 按硬失败处理，不无限写下去。
const realTimeoutWriteCap = 8 << 20

// realTimeoutChunk 是单次写入的块大小。
const realTimeoutChunk = 4096

// TestRealTimeoutPTYBufferFullBackpressure 真实超时：从端无读者 → 生产 write 循环
// 到点回 ErrTimeout，部分写契约成立，会话可正常回收。
func TestRealTimeoutPTYBufferFullBackpressure(t *testing.T) {
	requireRealFault(t)
	requireRealBin(t, "sh", "复现命令 `sh -c 'exec sleep 300'`（生产 Create 以真实 PTY 启动后持续写入触发内核背压）")

	scriptDir := t.TempDir()
	standin := writeRealScript(t, scriptDir+"/real-timeout-standin.sh", realTimeoutStandinBody)

	manager := newManager(t, 2)
	info, err := manager.Create(context.Background(), "", standin, 80, 24)
	if err != nil {
		t.Fatalf("生产 Create 拉起 shell 替身失败：%v", err)
	}

	// 持续写入直到生产路径报超时：ErrTimeout 是预期出口，其它错误硬失败。
	chunk := make([]byte, realTimeoutChunk)
	total := 0
	start := time.Now()
	var lastErr error
	for time.Since(start) < realCallBudget && total+realTimeoutChunk <= realTimeoutWriteCap {
		n, werr := manager.Write(context.Background(), "", info.SessionID, chunk)
		total += n
		if werr != nil {
			lastErr = werr
			break
		}
	}
	elapsed := time.Since(start)

	if lastErr == nil {
		t.Fatalf("写入 %d 字节后生产路径仍未报超时（PTY 背压未生效，无法验证超时契约）", total)
	}
	if !errors.Is(lastErr, terminal.ErrTimeout) {
		t.Fatalf("生产 Write 错误=%v，期望 ErrTimeout", lastErr)
	}
	if !strings.Contains(lastErr.Error(), "操作超时") {
		t.Fatalf("生产 Write 错误文本不可读（应说明操作超时）：%q", lastErr.Error())
	}
	if total <= 0 {
		t.Fatalf("部分写契约被破坏：超时前已写入字节数=%d", total)
	}
	if elapsed >= realCallBudget {
		t.Fatalf("生产 write 循环 %s 未收敛（挂死）", elapsed)
	}

	// 会话仍可关闭：close 后替身进程被生产 Wait 回收（不留残留 shell）。
	if err := manager.Close(context.Background(), "", info.SessionID); err != nil {
		t.Fatalf("超时后生产 Close 失败：%v", err)
	}
	waitPidGone(t, info.PID, 3*time.Second)
	if listed := manager.List(""); len(listed) != 0 {
		t.Fatalf("close 后仍有会话：%+v", listed)
	}

	t.Logf("真实超时证据：从端无读者（替身 exec sleep 300），生产持续写入 %d 字节后内核写缓冲打满；"+
		"生产 write 循环 %s 内到点回可读域错误 %q（部分写 %d 字节）；Close 后替身 pid=%d 被生产 Wait 回收",
		total, elapsed, lastErr.Error(), total, info.PID)
}
