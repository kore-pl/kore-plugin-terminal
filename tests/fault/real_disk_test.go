//go:build linux && (amd64 || arm64 || riscv64 || loong64)

// 真实 ENOSPC 用例（task-171）：插件自有落盘面（命令历史 History.writeFile：同目录
// 临时文件 → fsync → rename）被真实写满 → 真实内核 ENOSPC。
//
// 挂 64 KiB tmpfs 需要 CAP_SYS_ADMIN，因此父用例用 `unshare -rm` 复跑本测试二进制、
// 只执行子用例；父进程只做环境探测与结论转述，子进程里的断言全是硬失败（不 skip），
// 避免「子进程 skip、父进程 exit 0」的假通过。
//
// 子用例断言（生产路径，命令历史落盘面）：
//  1. 控制组：statfs 容量 ≤128 KiB 且对满载文件系统的新建小文件写入必得 ENOSPC
//     （证明限额真实生效，不是目录权限之类的旁路）；
//  2. 故障前基线：第一次 write 的输入已成功落盘（session-<id>.json 恰好 1 条记录）；
//  3. 满载后第二次 write：终端输入不受阻（best-effort 契约——生产 Write 返回成功、
//     不拒绝输入），但 History.Status 必须如实披露 errno 原文
//     "no space left on device"，不得静默丢历史；
//  4. 零半写：session-<id>.json 一个字节不变（临时文件+rename 原子写契约），
//     目录无 .session-*.tmp 残留；
//  5. 会话关闭时的 Flush 同样失败且继续如实披露，文件保持不变。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-terminal/internal/terminal"
)

const (
	// realENOSPCChildEnv 把「已在 user+mount 命名空间内」传达给复用的测试二进制：
	// 值为挂了 64 KiB tmpfs 的状态目录（其下 history/ 是命令历史目录）。
	realENOSPCChildEnv = "KORE_REAL_TERMINAL_ENOSPC_DIR"

	// realENOSPCChildCase 是子用例过滤表达式：父进程复跑同一二进制时只跑它。
	realENOSPCChildCase = "^TestRealENOSPCHistoryWriteNoHalfWrite$"

	// realENOSPCTmpfsSize 是 tmpfs 容量：放得下目录项与夹具文件，远小于一次填充写入。
	realENOSPCTmpfsSize = "64k"
)

// TestRealENOSPCHistoryWriteNoHalfWrite 真实 ENOSPC：64 KiB tmpfs 被真实写满后，
// 生产命令历史落盘撞上内核 ENOSPC → Status 如实披露 + 终端输入不受阻 + 零半写。
func TestRealENOSPCHistoryWriteNoHalfWrite(t *testing.T) {
	requireRealFault(t)
	if stateDir := os.Getenv(realENOSPCChildEnv); stateDir != "" {
		requireENOSPCHistoryWrites(t, stateDir)
		return
	}

	unshare := requireRealBin(t, "unshare", "复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=512'`")
	sh := requireRealBin(t, "sh", "复现命令 `dd if=/dev/zero of=/dev/full bs=1024 count=1`")
	binary, err := os.Executable()
	if err != nil {
		t.Fatalf("定位测试二进制失败：%v", err)
	}
	dir := t.TempDir()

	// 环境探测：同一命名空间里挂 64 KiB tmpfs 并写 512 KiB，必须拿到内核 ENOSPC。
	// 不具备 user namespace / tmpfs 限额的宿主在这里 skip，并打印可复现命令与原文。
	probe := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
dd if=/dev/zero of="$1/probe.bin" bs=1024 count=512 2>/dev/null
if echo x > "$1/probe.txt" 2>/dev/null; then rm -f "$1/probe.txt"; echo PROBE-NOT-FULL; exit 99; fi
echo PROBE-ENOSPC-OK`
	probeOut, probeErr := exec.Command(unshare, "-rm", sh, "-c", probe, "sh", dir).CombinedOutput()
	// 探测脚本口径：tmpfs 挂载 + 写满 + 控制组写入被内核拒绝后打印 PROBE-ENOSPC-OK
	// 并 exit 0；任何其它退出或缺少标记都是环境不可用。
	if probeErr != nil || !strings.Contains(string(probeOut), "PROBE-ENOSPC-OK") {
		skipRealFault(t, "不可用环境：user+mount 命名空间或 tmpfs 限额不可用（退出："+
			realErrText(probeErr)+"；原文："+realLastLine(string(probeOut))+
			"）；复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=512'`")
	}

	// 子用例：同一二进制在新命名空间内只跑本用例，断言落在生产落盘路径上。
	child := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
exec "$2" -test.run="$3" -test.v -test.timeout=120s`
	cmd := exec.Command(unshare, "-rm", sh, "-c", child, "sh", dir, binary, realENOSPCChildCase)
	cmd.Env = append(os.Environ(), realFaultGate+"=1", realENOSPCChildEnv+"="+dir)
	childOut, childErr := cmd.CombinedOutput()
	if childErr != nil {
		t.Fatalf("真实 ENOSPC 子用例失败（退出 %v）：\n%s", childErr, childOut)
	}
	// 退出码 0 不足以证明实跑：必须命中子用例且没被 skip（-run 未命中也是 exit 0）。
	if strings.Contains(string(childOut), "--- SKIP") ||
		!strings.Contains(string(childOut), "--- PASS: "+strings.Trim(realENOSPCChildCase, "^$")) ||
		!strings.Contains(string(childOut), "真实 ENOSPC 证据") {
		t.Fatalf("子用例退出 0 但没有真实 ENOSPC 证据标记（skip 不等于通过）：\n%s", childOut)
	}
	for _, line := range strings.Split(string(childOut), "\n") {
		if strings.Contains(line, "真实 ENOSPC 证据") {
			t.Logf("子用例证据：%s", strings.TrimSpace(line))
		}
	}
	t.Logf("真实 ENOSPC 父进程核对：子用例在 unshare -rm 命名空间内 exit 0 且带证据标记；末行：%s",
		realLastLine(string(childOut)))
}

// requireENOSPCHistoryWrites 是命名空间内的子用例：在已挂 64 KiB tmpfs 的状态目录上
// 走生产命令历史的真实落盘路径，断言内核 ENOSPC 被如实披露、终端输入不受阻、零半写。
func requireENOSPCHistoryWrites(t *testing.T, stateDir string) {
	t.Helper()

	// 证据 0：目录容量确实是 64 KiB（tmpfs 限额已生效，不是普通目录）。
	var stat syscall.Statfs_t
	if err := syscall.Statfs(stateDir, &stat); err != nil {
		t.Fatalf("statfs %s 失败：%v", stateDir, err)
	}
	totalBytes := stat.Blocks * uint64(stat.Bsize)
	if totalBytes == 0 || totalBytes > 128<<10 {
		t.Fatalf("状态目录容量 = %d 字节，期望 ≤128 KiB 的 tmpfs 限额（限额未生效）", totalBytes)
	}

	// 生产管理器：真实 PTY + 命令历史目录指向满载 tmpfs 子目录；Debounce=1ns
	// 强制每次 write 都真实落盘（与 tests/fault 存量夹具同口径）。
	historyDir := filepath.Join(stateDir, "history")
	manager := terminal.New(terminal.Options{
		MaxSessions: 2,
		IdleTimeout: time.Minute,
		Shell:       "/bin/bash",
		History: terminal.HistoryOptions{
			Dir:      historyDir,
			Debounce: time.Nanosecond,
		},
	})
	t.Cleanup(manager.CloseAll)
	info, err := manager.Create(context.Background(), "", "", 80, 24)
	if err != nil {
		t.Fatalf("生产 Create 失败：%v", err)
	}
	sessionFile := filepath.Join(historyDir, "session-"+info.SessionID+".json")

	// 故障前基线：第一次 write 的输入成功落盘（恰好 1 条记录）。
	first := []byte("echo history-before-full\n")
	if n, werr := manager.Write(context.Background(), "", info.SessionID, first); n != len(first) || werr != nil {
		t.Fatalf("故障前 write 失败（n=%d err=%v）", n, werr)
	}
	before := realWaitFileBytes(t, sessionFile, 2*time.Second)
	if got := bytes.Count(before, []byte(`"seq"`)); got != 1 {
		t.Fatalf("基线历史文件应恰好 1 条记录（seq 出现 %d 次）：%s", got, before)
	}

	// 把 tmpfs 写满：追加 4 KiB 块直到内核拒绝，再用「新建小文件必得 ENOSPC」做控制组。
	realFillUntilFull(t, stateDir)
	probePath := filepath.Join(stateDir, "kernel-probe.txt")
	probeErr := os.WriteFile(probePath, []byte("probe"), 0o600)
	_ = os.Remove(probePath)
	if !errors.Is(probeErr, syscall.ENOSPC) {
		t.Fatalf("控制组：满载 tmpfs 上的新建文件写入未返回 ENOSPC，而是 %v", probeErr)
	}

	// 满载后第二次 write：终端输入不受阻（best-effort 契约——生产 Write 返回成功），
	// 但历史落盘失败必须经 History.Status 如实披露 errno 原文。
	second := []byte("echo history-after-full\n")
	if n, werr := manager.Write(context.Background(), "", info.SessionID, second); n != len(second) || werr != nil {
		t.Fatalf("历史落盘失败不得阻断终端输入（n=%d err=%v）", n, werr)
	}
	_, lastErr := manager.History().Status()
	if !strings.Contains(lastErr, "no space left on device") {
		t.Fatalf("History.Status 应如实披露 ENOSPC errno 原文，实际 lastErr=%q", lastErr)
	}

	// 零半写：session 文件一个字节不变；目录无 .session-*.tmp 残留。
	after, err := os.ReadFile(sessionFile)
	if err != nil {
		t.Fatalf("读取会话历史文件失败：%v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("写失败不得半写会话历史（文件内容变化）：%q → %q", before, after)
	}
	if leftovers := realSessionTempNames(t, historyDir); len(leftovers) != 0 {
		t.Fatalf("原子写失败后不得残留 .session-*.tmp 临时文件：%v", leftovers)
	}

	// 会话关闭时的 Flush 同样失败且继续如实披露，文件保持不变。
	manager.CloseAll()
	_, lastErr = manager.History().Status()
	if !strings.Contains(lastErr, "no space left on device") {
		t.Fatalf("CloseAll 后 History.Status 应继续披露 ENOSPC（实际 lastErr=%q）", lastErr)
	}
	afterClose, err := os.ReadFile(sessionFile)
	if err != nil || !bytes.Equal(before, afterClose) {
		t.Fatalf("Flush 失败后文件不得变化：读取=%v 内容是否一致=%v", err, bytes.Equal(before, afterClose))
	}

	t.Logf("真实 ENOSPC 证据：tmpfs 容量 %d 字节；控制组新建文件写入 → ENOSPC；"+
		"满载后生产 Write 输入不受阻（n=%d err=nil），History.Status 披露 %q；"+
		"session 文件零半写、无 .session-*.tmp 残留；CloseAll 的 Flush 同样失败并如实披露",
		totalBytes, len(second), lastErr)
}

// realWaitFileBytes 轮询等待文件出现并返回其内容。
// 循环只有「拿到内容返回」与「超时 t.Fatalf 终止用例」两个出口。
func realWaitFileBytes(t *testing.T, path string, timeout time.Duration) []byte {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		if data, err := os.ReadFile(path); err == nil {
			return data
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 %s 超时（%s）：%v", path, timeout, lastErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// realFillUntilFull 向 tmpfs 追加 4 KiB 块直到内核拒绝写入；上限 64 次（64 KiB / 4 KiB
// 的 8 倍余量），超限说明限额未生效，按硬失败处理。
func realFillUntilFull(t *testing.T, dir string) {
	t.Helper()
	filler := filepath.Join(dir, "filler.bin")
	for attempt := 0; attempt < 64; attempt++ {
		file, err := os.OpenFile(filler, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			if errors.Is(err, syscall.ENOSPC) {
				return // 连新建/打开都被拒绝：文件系统已满
			}
			t.Fatalf("打开填充文件失败：%v", err)
		}
		_, writeErr := file.Write(make([]byte, 4096))
		_ = file.Close()
		if writeErr != nil {
			if errors.Is(writeErr, syscall.ENOSPC) {
				return
			}
			t.Fatalf("填充 tmpfs 失败：%v", writeErr)
		}
	}
	t.Fatalf("追加 64 次 4 KiB 后 tmpfs 仍未写满（限额未生效）")
}

// realSessionTempNames 列出历史目录下残留的 .session-*.tmp 临时文件名。
func realSessionTempNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取历史目录 %s 失败：%v", dir, err)
	}
	names := make([]string, 0, 2)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".session-") && strings.HasSuffix(entry.Name(), ".tmp") {
			names = append(names, entry.Name())
		}
	}
	return names
}

// realErrText 把 error 压成一行，nil 时返回 "nil"（skip 证据不丢）。
func realErrText(err error) string {
	if err == nil {
		return "nil"
	}
	return strings.Join(strings.Fields(err.Error()), " ")
}

// realLastLine 取多行输出的最后一条非空行（错误里带原文，不刷屏）。
func realLastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}
