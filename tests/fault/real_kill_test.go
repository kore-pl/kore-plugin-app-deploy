//go:build linux

// 真实 SIGKILL 用例：docker CLI 替身是真实 OS 子进程，测试从外部 kill -9（等价于
// 内核 OOM killer / 运维强杀），断言生产 DockerClient 不会把「进程被杀」当成成功。
//
// 分两层取证：
//   - 方法级（TestRealKill9NoSilentSuccess）：走 apop.Call 的生产 Runtime，断言协议错误
//     E_UPSTREAM + 无结果体 + 错误里保留 "signal: killed"；
//   - 归因级（TestRealKill9SignalEvidence）：直接驱动生产 DockerClient，断言它看到的
//     原生错误是 "signal: killed"（os/exec 对 SIGKILL 的固定文本），并核对进程已回收。
//
// 替身用 exec 进长驻 sleep，保证「被杀的 PID」就是生产 runner 启动并 Wait 的那个 PID。
package fault

import (
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-app-deploy/internal/apop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// realDockerWaitToBeKilled 是 docker CLI 替身：先把自身 PID 落到脚本同目录的
// runner.pid，再 exec 进长驻 sleep 等待外部 kill -9。
const realDockerWaitToBeKilled = `#!/bin/sh
printf '%s\n' "$$" > "$(dirname "$0")/runner.pid"
exec sleep 30
`

// TestRealKill9NoSilentSuccess 真实 SIGKILL（方法级契约）：生产 deploy 的第一次
// 执行面调用（docker ps 快照）被外部 kill -9 后，方法必须返回可读 E_UPSTREAM，
// 且不得返回结果体（无静默成功）。
func TestRealKill9NoSilentSuccess(t *testing.T) {
	requireRealFault(t)
	requireRealBin(t, "sleep", "复现命令 `sh -c 'exec sleep 30'` + `kill -9 <pid>`")

	dir := t.TempDir()
	bin := writeRealExecutable(t, dir+"/docker-kill-standin.sh", realDockerWaitToBeKilled)
	opts := realRuntimeOptions(t, bin)

	out := realCallAsync(opts, "app-deploy.deploy", `{"template":"nginx-static","name":"kore-app-real-kill"}`)
	pid := waitRealPIDFile(t, dir+"/runner.pid")
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill -9 真实子进程 pid=%d 失败：%v", pid, err)
	}

	outcome := awaitRealCall(t, out)
	requireRealFailure(t, outcome, pluginapi.E_UPSTREAM, "docker 命令失败", "signal: killed")
	if strings.Contains(outcome.perr.Message, "超时") {
		t.Fatalf("错误落到超时分支，说明子进程不是被 SIGKILL 终止的：%q", outcome.perr.Message)
	}
	requireRealProcessReaped(t, pid)
	t.Logf("真实 SIGKILL 证据（方法级）：真实替身 pid=%d 被 kill -9；"+
		"app-deploy.deploy 返回 %s（%q）；结果体为空；kill(pid,0)=ESRCH",
		pid, outcome.perr.Code, outcome.perr.Message)
}

// TestRealKill9SignalEvidence 真实 SIGKILL（归因级证据）：直接驱动生产 DockerClient，
// 断言它上报的错误文本含 os/exec 对 SIGKILL 的固定归因 "signal: killed"，
// 并核对被杀的 PID 已被 Wait 回收——证明这是真信号，而不是测试伪造的 error 字符串。
func TestRealKill9SignalEvidence(t *testing.T) {
	requireRealFault(t)
	requireRealBin(t, "sleep", "复现命令 `sh -c 'exec sleep 30'` + `kill -9 <pid>`")

	dir := t.TempDir()
	bin := writeRealExecutable(t, dir+"/docker-kill-standin.sh", realDockerWaitToBeKilled)
	client := apop.NewDockerClient(bin, 60*time.Second)

	done := make(chan error, 1)
	go func() {
		_, err := client.ListContainers()
		done <- err
	}()

	pid := waitRealPIDFile(t, dir+"/runner.pid")
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill -9 真实子进程 pid=%d 失败：%v", pid, err)
	}

	var err error
	select {
	case err = <-done:
	case <-time.After(realCallBudget):
		t.Fatalf("kill -9 后生产 DockerClient 在 %s 内未返回（挂住）", realCallBudget)
	}
	if err == nil {
		t.Fatal("真实子进程被 SIGKILL 后 DockerClient.ListContainers 返回成功（静默成功）")
	}
	if !strings.Contains(err.Error(), "signal: killed") {
		t.Fatalf("DockerClient 错误 %q 未含 SIGKILL 归因 \"signal: killed\"", err.Error())
	}
	requireRealProcessReaped(t, pid)
	t.Logf("真实 SIGKILL 归因证据：pid=%d 被 SIGKILL；生产 DockerClient 返回 %q；kill(pid,0)=ESRCH",
		pid, err.Error())
}
