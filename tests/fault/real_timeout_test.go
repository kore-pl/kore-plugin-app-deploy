//go:build linux

// 真实超时用例（task-160）：docker CLI 替身是生产 deploy → exec.CommandContext 真实
// 拉起的子进程（exec sleep 5）；超时预算取内核协议允许的最小值
// （pluginapi.MinTimeoutMS = 1000ms = 1s）。
//
// 生产 deploy 的默认预算 DefaultTimeout 是 300s 常量（internal/apop/types.go，单条
// docker 命令超时，首次 docker run 可能拉镜像），直接等 300s 不可行。本用例按
// backup 0.6.2 的 task-153 先例，用 `go test -overlay` 只在**测试构建**里把该常量
// 覆盖为最小预算，仓库文件不动、断言不放宽：
//  1. 替身对 docker ps 快照立即成功返回空列表，预算耗尽落在真正的部署命令 docker run
//     上：1s 到点后 os/exec 终止真实子进程，生产 Wait 回收（kill(pid,0)=ESRCH）；
//  2. app-deploy.deploy 返回 E_UPSTREAM「docker 命令超时（1s），已终止：docker run」，
//     是 internal/apop/docker.go run() 的 context 超时分支，而不是「docker 命令失败」
//     退出码/信号分支，也不是静默成功；
//  3. 无半成品：写部署记录在 docker run 成功之后，run 超时后 deployments.json 不得含
//     本部署记录；runService 的 0600 环境变量文件不得残留；list 仍是 0 个容器。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收（ADR-0072 判据②）。
package fault

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-app-deploy/internal/apop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realTimeoutChildEnv 标记「当前进程是父用例用 -overlay 最小预算拉起的子进程」。
	// 只有父用例设置它，避免父/子用例互相递归。
	realTimeoutChildEnv = "KORE_APPD_REAL_TIMEOUT_CHILD"

	// realTimeoutMinBudget 是内核协议允许的最小超时预算（pluginapi.MinTimeoutMS=1000ms）。
	// 生产 deploy 的默认预算 DefaultTimeout 是 300s 常量，本用例仅在测试构建里覆盖为该值。
	realTimeoutMinBudget = time.Duration(pluginapi.MinTimeoutMS) * time.Millisecond

	// realTimeoutSleep 是替身自然退出的时长；超时必须远早于它发生。
	realTimeoutSleep = 5 * time.Second

	// realTimeoutElapsedLimit 是「预算已生效」的耗时上界（1s 预算 + 进程启动余量，
	// 远小于替身 5s 自然退出）。
	realTimeoutElapsedLimit = 4 * time.Second
)

// fakeDockerRunSleepThroughBudget 是 docker CLI 替身：docker ps 快照立即成功返回空
// 列表，让预算耗尽落在真正的部署命令 docker run 上——先登记自身 PID（证明生产 runner
// 真的拉起了真实子进程），再 exec sleep 5 等待生产最小预算到点把它杀掉。exec 保证
// 被终止的 PID 就是生产 runner 启动并 Wait 回收的那个 PID，而不是孙进程。
const fakeDockerRunSleepThroughBudget = `#!/bin/sh
case "$1" in
	ps)
		# 快照成功返回空列表：预算耗尽必须发生在 docker run（真正的部署命令）上。
		exit 0
		;;
	run)
		echo "替身 docker run 已启动，等待生产最小超时预算" >&2
		printf '%s\n' "$$" > "$(dirname "$0")/runner.pid"
		exec sleep 5
		;;
	*)
		echo "替身 docker 未预期的子命令: $1" >&2
		exit 64
		;;
esac
`

// deployDefaultTimeoutLine 匹配生产默认超时常量赋值行（只用于测试构建的预算覆盖）。
var deployDefaultTimeoutLine = regexp.MustCompile(`(?m)^([ \t]*DefaultTimeout = )[^\n]+$`)

// TestRealTimeoutDeployMinimalBudget 是真实超时的父用例：把生产默认预算常量在测试构建
// 里覆盖为最小预算，再拉起子进程跑生产 app-deploy.deploy，断言超时/回收/零半成品。
func TestRealTimeoutDeployMinimalBudget(t *testing.T) {
	requireRealFault(t)
	if os.Getenv(realTimeoutChildEnv) == "1" {
		skipRealFault(t, "当前进程是父用例拉起的 -overlay 最小预算子进程，父用例负责断言")
	}
	goBin := requireRealBin(t, "go", "复现命令：用 -overlay 把 internal/apop/types.go 的 "+
		"DefaultTimeout 覆盖为 1s 后，`KORE_REAL_FAULT=1 KORE_APPD_REAL_TIMEOUT_CHILD=1 "+
		"go test -run '^TestRealTimeoutDeployMinimalBudgetChild$' ./tests/fault/`")

	packageDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("读取测试工作目录失败：%v", err)
	}
	repoRoot := filepath.Dir(filepath.Dir(packageDir)) // <repo>/tests/fault → <repo>
	sourcePath := filepath.Join(repoRoot, "internal", "apop", "types.go")
	source, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("读取生产默认预算源文件 %s 失败：%v", sourcePath, err)
	}
	patched, err := withMinimalDeployTimeout(source, realTimeoutMinBudget)
	if err != nil {
		t.Fatalf("覆盖生产默认预算失败：%v", err)
	}

	workDir := t.TempDir()
	patchedPath := filepath.Join(workDir, "types.go")
	if err := os.WriteFile(patchedPath, patched, 0o644); err != nil {
		t.Fatalf("写入最小预算源文件失败：%v", err)
	}
	overlayPath := filepath.Join(workDir, "overlay.json")
	overlayJSON, err := json.Marshal(map[string]map[string]string{
		"Replace": {sourcePath: patchedPath},
	})
	if err != nil {
		t.Fatalf("编码 -overlay 配置失败：%v", err)
	}
	if err := os.WriteFile(overlayPath, overlayJSON, 0o644); err != nil {
		t.Fatalf("写入 -overlay 配置失败：%v", err)
	}

	cmd := exec.Command(goBin, "test", "-overlay="+overlayPath, "-count=1", "-v", "-timeout=120s",
		"-run", "^TestRealTimeoutDeployMinimalBudgetChild$", "./tests/fault/")
	cmd.Dir = repoRoot
	env := os.Environ()
	if os.Getenv("GOWORK") == "" {
		env = append(env, "GOWORK=off")
	}
	cmd.Env = append(env, realTimeoutChildEnv+"=1")
	output, runErr := cmd.CombinedOutput()
	text := string(output)
	if runErr != nil {
		t.Fatalf("最小预算真实超时子进程失败：%v\n%s", runErr, text)
	}
	// 退出码 0 不足以证明实跑：必须命中子用例且没被 skip（-run 未命中也是 exit 0）。
	if strings.Contains(text, "--- SKIP") ||
		!strings.Contains(text, "--- PASS: TestRealTimeoutDeployMinimalBudgetChild") ||
		!strings.Contains(text, "真实超时证据") {
		t.Fatalf("子进程未真实执行超时用例（skip 或未命中）：\n%s", text)
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "真实超时证据") {
			t.Log(strings.TrimSpace(line))
		}
	}
	// 生产零改动：-overlay 只作用于子进程的测试构建，仓库源文件必须字节不变。
	after, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("复读生产默认预算源文件失败：%v", err)
	}
	if string(after) != string(source) {
		t.Fatalf("生产源文件 %s 被 -overlay 流程改动（生产零改动被破坏）", sourcePath)
	}
	t.Logf("真实超时父进程核对：-overlay 仅作用于子进程测试构建；生产源文件 %s 字节不变", sourcePath)
}

// TestRealTimeoutDeployMinimalBudgetChild 在 -overlay 最小预算的测试构建里跑生产
// app-deploy.deploy：真实 docker run 替身必须被 1s 生产预算终止并回收，失败可读且零半成品。
func TestRealTimeoutDeployMinimalBudgetChild(t *testing.T) {
	requireRealFault(t)
	if os.Getenv(realTimeoutChildEnv) != "1" {
		skipRealFault(t, "该子用例只由父用例 TestRealTimeoutDeployMinimalBudget 以 "+
			"-overlay 最小预算拉起；直接验收请运行 KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...")
	}
	requireRealBin(t, "sleep", fmt.Sprintf("复现命令 `sh -c 'printf \"%%s\\n\" \"$$\" > runner.pid; exec sleep %d'` "+
		"+ %s 生产最小超时预算", int(realTimeoutSleep/time.Second), realTimeoutMinBudget))

	dir := t.TempDir()
	scriptDir := t.TempDir()
	dockerBin := writeRealExecutable(t, filepath.Join(scriptDir, "docker-timeout-standin.sh"),
		fakeDockerRunSleepThroughBudget)
	// Timeout 故意留零：走生产 normalize → DefaultTimeout（-overlay 已覆盖为最小预算），
	// 证明是生产默认预算路径触发的超时，而不是测试自选的预算值。
	opts := apop.Options{
		Root:      filepath.Join(dir, "root"),
		StateDir:  filepath.Join(dir, "state"),
		DockerBin: dockerBin,
		GOOS:      "linux",
		PortProbe: func(int) bool { return true },
	}

	deployName := "kore-app-real-timeout"
	started := time.Now()
	out := realCallAsync(opts, "app-deploy.deploy",
		fmt.Sprintf(`{"template":"nginx-static","name":%q}`, deployName))
	pid := waitRealPIDFile(t, filepath.Join(scriptDir, "runner.pid"))
	outcome := awaitRealCall(t, out)
	elapsed := time.Since(started)

	wantMessage := "docker 命令超时（" + realTimeoutMinBudget.String() + "），已终止：docker run"
	requireRealFailure(t, outcome, pluginapi.E_UPSTREAM, "docker 命令超时", wantMessage)
	if strings.Contains(outcome.perr.Message, "signal") {
		t.Fatalf("超时被归因成信号/退出码分支（不是生产 context 超时）：%q", outcome.perr.Message)
	}
	if elapsed < realTimeoutMinBudget {
		t.Fatalf("调用耗时 %s 短于生产最小预算 %s：超时不是预算到点触发的", elapsed, realTimeoutMinBudget)
	}
	if elapsed >= realTimeoutElapsedLimit {
		t.Fatalf("调用耗时 %s ≥ %s：真实子进程未被预算终止（可能等到了替身自然退出）",
			elapsed, realTimeoutElapsedLimit)
	}
	requireRealProcessReaped(t, pid)

	// 无半成品 ①：写部署记录在 docker run 成功之后，run 超时后记录不得存在。
	data, readErr := os.ReadFile(filepath.Join(opts.StateDir, apop.DeploymentsFile))
	switch {
	case errors.Is(readErr, os.ErrNotExist):
		// 期望：部署记录文件尚未创建。
	case readErr != nil:
		t.Fatalf("读取部署记录失败：%v", readErr)
	default:
		if strings.Contains(string(data), deployName) {
			t.Fatalf("docker run 超时后 %s 仍含本部署记录：%s", apop.DeploymentsFile, data)
		}
	}
	// 无半成品 ②：runService 的 0600 环境变量文件必须被 defer 清理。
	entries, err := os.ReadDir(opts.StateDir)
	if err != nil {
		t.Fatalf("读取状态目录失败：%v", err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".env-") {
			t.Fatalf("docker run 超时后残留环境变量文件：%s", entry.Name())
		}
	}
	// 无半成品 ③：容器快照仍是 0——run 从未返回容器 ID，也没有任何容器被留下。
	listed, listPerr := apop.Call("app-deploy.list", json.RawMessage(`{}`), opts, nil)
	if listPerr != nil {
		t.Fatalf("失败后 app-deploy.list 失败：%v", listPerr)
	}
	if !strings.Contains(string(listed), `"count":0`) {
		t.Fatalf("失败后 list 应为 0 个容器：%s", listed)
	}

	t.Logf("真实超时证据：生产 runner 拉起真实子进程 pid=%d（docker ps 成功后 exec sleep %d），"+
		"生产最小预算 %s 到点后由 os/exec 终止并由生产 Wait 回收；app-deploy.deploy 返回 %s（%q）；"+
		"耗时 %s（< %s）；kill(pid,0)=ESRCH；%s 无本部署记录、.env 残留 0、list count=0",
		pid, int(realTimeoutSleep/time.Second), realTimeoutMinBudget, outcome.perr.Code,
		outcome.perr.Message, elapsed.Round(time.Millisecond), realTimeoutElapsedLimit,
		apop.DeploymentsFile)
}

// withMinimalDeployTimeout 把生产源文件里的默认超时常量替换成给定预算；用于 -overlay
// 测试构建。匹配不到或匹配多处都直接失败，避免生产常量形状变化后用例悄悄失去约束。
func withMinimalDeployTimeout(source []byte, budget time.Duration) ([]byte, error) {
	matches := deployDefaultTimeoutLine.FindAllSubmatchIndex(source, -1)
	if len(matches) != 1 {
		return nil, fmt.Errorf("生产默认超时常量 DefaultTimeout 命中 %d 处，期望 1 处"+
			"（internal/apop/types.go 的常量形状变化时需同步更新本用例）", len(matches))
	}
	seconds := int64(budget / time.Second)
	if seconds <= 0 {
		return nil, fmt.Errorf("预算 %s 不足 1s，不能作为 DefaultTimeout 的整秒覆盖值", budget)
	}
	replacement := []byte(fmt.Sprintf("${1}time.Duration(%d) * time.Second", seconds))
	return deployDefaultTimeoutLine.ReplaceAll(source, replacement), nil
}
