//go:build linux

// 真实 ENOSPC 用例：app-deploy 的包落盘路径（upload → 解压到数据根）是插件真实的
// 文件写入面。本用例在一个 64 KiB tmpfs 上执行该路径，由内核返回真实 ENOSPC。
//
// 契约修正（0.4.3）：0.4.2 及以前 extractInto 把所有解压错误统一映射 E_INVALID，
// 本用例当时断言 E_INVALID 是**记录缺陷**、不是契约——磁盘满是宿主资源耗尽，不是
// 调用方包非法。0.4.3 起 ENOSPC → E_INTERNAL +「磁盘空间不足」+ 可操作提示，本用例
// 断言同步收紧（保留 errno 原文与无半成品两条硬证据，并新增文案/建议片段），不是
// 放宽验收。
//
// 挂 64 KiB tmpfs 需要 CAP_SYS_ADMIN，因此父用例用 `unshare -rm` 复跑本测试二进制、
// 只执行子用例；父进程只做环境探测与结论转述，子进程里的断言全是硬失败（不 skip），
// 避免「子进程 skip、父进程 exit 0」的假通过。
package fault

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/pengtang1024/kore-plugin-app-deploy/internal/apop"
)

const (
	// realENOSPCChildDirEnv 把「已在 user+mount 命名空间内」传达给复用的测试二进制：
	// 值为挂了 64 KiB tmpfs 的数据根目录。
	realENOSPCChildDirEnv = "KORE_APPD_REAL_ENOSPC_DIR"

	// realENOSPCTmpfsSize 是 tmpfs 容量：放得下暂存目录项，远小于一次 128 KiB 写入。
	realENOSPCTmpfsSize = "64k"

	// realENOSPCFloodKiB 是控制组写出的 KiB 数（400 KiB ≫ 64 KiB 限额）。
	realENOSPCFloodKiB = 400

	// realENOSPCArtifactKiB 是生产路径解压写出的单文件大小（128 KiB > 64 KiB 限额）。
	realENOSPCArtifactKiB = 128
)

// TestRealENOSPCReadableFailure 真实 ENOSPC：64 KiB tmpfs 上，app-deploy.upload 的
// 解压落盘必须返回可读失败（E_INTERNAL +「磁盘空间不足」+ 建议，含内核 errno 原文
// no space left on device），且不留下半成品应用目录或 .staging-* 暂存目录。
func TestRealENOSPCReadableFailure(t *testing.T) {
	requireRealFault(t)
	if dir := os.Getenv(realENOSPCChildDirEnv); dir != "" {
		requireRealENOSPCUpload(t, dir)
		return
	}

	unshare := requireRealBin(t, "unshare",
		"复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=400'`")
	sh := requireRealBin(t, "sh",
		"复现命令 `sh -c 'dd if=/dev/zero of=/dev/full bs=1024 count=1'`")
	requireRealBin(t, "mount", "复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir>'`")
	requireRealBin(t, "dd", "复现命令 `dd if=/dev/zero of=<dir>/x bs=1024 count=400`")

	binary, err := os.Executable()
	if err != nil {
		t.Fatalf("定位测试二进制失败：%v", err)
	}
	dir := t.TempDir()

	// 环境探测：同一命名空间里挂 64 KiB tmpfs 并写 400 KiB，必须拿到内核 ENOSPC。
	// 不具备 user namespace / tmpfs 限额的宿主在这里 skip，并打印可复现命令与原文。
	probe := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
dd if=/dev/zero of="$1/probe.bin" bs=1024 count=` + fmt.Sprint(realENOSPCFloodKiB) + ` 2>&1
status=$?
rm -f "$1/probe.bin"
exit $status`
	probeOut, probeErr := exec.Command(unshare, "-rm", sh, "-c", probe, "sh", dir).CombinedOutput()
	if probeErr == nil || !strings.Contains(string(probeOut), "No space left on device") {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：user+mount 命名空间或 tmpfs 限额不可用（退出：%v；原文：%s）；"+
				"复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=%s tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=%d'`",
			probeErr, lastRealLine(string(probeOut)), realENOSPCTmpfsSize, realENOSPCFloodKiB))
	}

	// 子用例：同一二进制在新命名空间内只跑本用例，断言落在生产落盘路径上。
	child := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
exec "$2" -test.run="^TestRealENOSPCReadableFailure$" -test.v -test.timeout=120s`
	cmd := exec.Command(unshare, "-rm", sh, "-c", child, "sh", dir, binary)
	cmd.Env = append(os.Environ(), realFaultGate+"=1", realENOSPCChildDirEnv+"="+dir)
	childOut, childErr := cmd.CombinedOutput()
	if childErr != nil {
		t.Fatalf("真实 ENOSPC 子用例失败（退出 %v）：\n%s", childErr, childOut)
	}
	if !strings.Contains(string(childOut), "真实 ENOSPC 证据") {
		t.Fatalf("子用例退出 0 但没有 ENOSPC 证据标记（skip 不等于通过）：\n%s", childOut)
	}
	for _, line := range strings.Split(string(childOut), "\n") {
		if strings.Contains(line, "证据") {
			t.Logf("子用例证据：%s", strings.TrimSpace(line))
		}
	}
	t.Logf("真实 ENOSPC 父进程核对：子用例在 unshare -rm 命名空间内 exit 0 且带证据标记；末行：%s",
		lastRealLine(string(childOut)))
}

// requireRealENOSPCUpload 是命名空间内的子用例：在已挂 64 KiB tmpfs 的数据根上走
// 真实 upload 解压路径，断言内核 ENOSPC 被读成可读错误且无半成品残留。
func requireRealENOSPCUpload(t *testing.T, root string) {
	t.Helper()

	// 证据 0：数据根容量确实是 64 KiB（tmpfs 限额已生效，不是普通目录）。
	var stat syscall.Statfs_t
	if err := syscall.Statfs(root, &stat); err != nil {
		t.Fatalf("statfs %s 失败：%v", root, err)
	}
	totalBytes := stat.Blocks * uint64(stat.Bsize)
	if totalBytes == 0 || totalBytes > 128<<10 {
		t.Fatalf("数据根容量 = %d 字节，期望 ≤128 KiB 的 tmpfs 限额（限额未生效）", totalBytes)
	}

	// 证据 1：控制组——内核对本目录的 400 KiB 写入真的返回 ENOSPC。
	probePath := filepath.Join(root, "kernel-probe.bin")
	writeErr := os.WriteFile(probePath, make([]byte, realENOSPCFloodKiB<<10), 0o600)
	_ = os.Remove(probePath)
	if !errors.Is(writeErr, syscall.ENOSPC) {
		t.Fatalf("控制组：写 %d KiB 未返回 ENOSPC，而是 %v", realENOSPCFloodKiB, writeErr)
	}

	// 证据 2：生产落盘路径。128 KiB 包条目解压到 64 KiB tmpfs 触发内核 ENOSPC，
	// 错误必须可读且保留 errno 原文；不能返回结果体（静默成功）。
	// 契约（0.4.3）：ENOSPC 归 E_INTERNAL +「磁盘空间不足」+ 可操作提示。
	stateDir := t.TempDir()
	rt := apop.NewRuntime(apop.Options{
		Root:      root,
		StateDir:  stateDir,
		GOOS:      "linux",
		PortProbe: func(int) bool { return true },
	}, &okExecutor{})
	params := artifactParamsJSON(t, "enospc-app", zipArtifact(t, map[string]string{
		"big.bin": strings.Repeat("x", realENOSPCArtifactKiB<<10),
	}))
	result, perr := rt.Call("app-deploy.upload", params)
	if perr == nil {
		t.Fatalf("tmpfs 已满但 app-deploy.upload 返回成功（静默成功），结果体：%s", result)
	}
	if result != nil {
		t.Fatalf("失败时不得返回结果体：%s", result)
	}
	if perr.Code != "E_INTERNAL" {
		t.Fatalf("错误码 = %q，期望 E_INTERNAL（ENOSPC 属宿主资源耗尽，不是调用方输入错误），message=%q", perr.Code, perr.Message)
	}
	// 文案必须同时给出：内核 errno 原文（证据）、故障类别、可操作建议、可定位的数据根。
	for _, want := range []string{
		"no space left on device",
		"磁盘空间不足",
		"清理磁盘空间",
		"KORE_APP_DEPLOY_ROOT",
	} {
		if !strings.Contains(perr.Message, want) {
			t.Fatalf("错误信息 %q 未含 %q", perr.Message, want)
		}
	}

	// 证据 3：无半成品——目标应用目录未创建，暂存目录已清理。
	if _, err := os.Stat(filepath.Join(root, "enospc-app")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("解压失败后仍留下应用目录 enospc-app：stat err=%v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("读取数据根失败：%v", err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "staging") {
			t.Fatalf("解压失败后残留暂存目录：%s", entry.Name())
		}
	}

	t.Logf("真实 ENOSPC 证据：tmpfs 容量 %d 字节；控制组 %d KiB 写入 → ENOSPC；"+
		"app-deploy.upload 返回 %s（%q）；应用目录未创建、暂存残留 0 项；"+
		"契约=E_INTERNAL+磁盘空间不足+清理建议",
		totalBytes, realENOSPCFloodKiB, perr.Code, perr.Message)
}
