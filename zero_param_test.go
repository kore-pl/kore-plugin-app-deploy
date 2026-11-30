package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/pengtang1024/kore-plugin-app-deploy/internal/apop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestDeployZeroParam 是 G-33 A1 的 in-process 回归用例（写操作零参数不得返回 E_INVALID）。
//
// 诚实说明「零参数」的边界：
//   - 本插件五个写方法（deploy / remove / upload / deployFromArtifact / upgrade）都必须先有
//     寻址参数 name（deploy 还要内置 template id）。传真正的空参数 {} 时五个方法一律回
//     E_INVALID（name 不能为空 / name 非法）——这是校验层的正确行为，不是 A1 要治的病。
//     若硬让 {} 不回 E_INVALID，就得改掉生产校验语义，既不诚实也会让调用方写出「不知道
//     改谁」的写操作（UX 事故）。
//   - 因此本用例取「最小不可再约参数 + 零值可选项」：template=nginx-static（内置预设，
//     无必填 env）、name=kore-app-zero-param（满足强制的 kore-app- 命名空间前缀），
//     ports / env / volumes 全部省略（零值）。这是用户真的能一键部署的最小输入。
//
// 证明口径：
//   - 走 package main 的 dispatch()（内部 → apop.Runtime.Call()），全程 in-process；
//   - 执行面注入仓库已有的 stubExecutor（内存假替身，不碰真实 docker / 系统 / 网络 / root）；
//   - stubExecutor.seq 递增 + 其假容器 ID 回填进结果，证明执行面（docker run）真被走到；
//   - 断言不返回 E_INVALID（此处进一步断言成功，因为假执行面下 nginx-static 无外部依赖）。
func TestDeployZeroParam(t *testing.T) {
	const (
		method = "app-deploy.deploy"
		name   = "kore-app-zero-param"
	)

	stub := &stubExecutor{} // 复用 methods_test.go 已有的内存执行面替身；记录 run 次数并回假 ID
	dir := t.TempDir()      // 仅测试临时目录，不写插件真实状态目录
	rt := apop.NewRuntime(apop.Options{
		Root:      dir,
		StateDir:  dir + "/state",
		GOOS:      "linux",
		PortProbe: func(int) bool { return true }, // 端口探测也走内存替身，不真绑定
	}, stub)

	// 最小不可再约参数：预设模板 + 命名空间内名称；所有可选项零值（省略）。
	req := &pluginapi.Request{
		Type:   pluginapi.TypeRequest,
		ID:     "zp-id",
		ReqID:  "zp-req",
		Method: method,
		Params: json.RawMessage(`{"template":"nginx-static","name":"kore-app-zero-param"}`),
	}
	resp, shutdown := dispatch(req, testConfig(), rt, testLogger())
	if shutdown {
		t.Fatalf("%s 不应触发 shutdown", method)
	}

	// A1 硬约束：不得返回 E_INVALID。假执行面下应当完全成功，任何错误都判失败。
	if resp.Error != nil {
		t.Fatalf("%s 最小参数调用返回协议错误 code=%q message=%q（G-33 A1 禁止 E_INVALID）",
			method, resp.Error.Code, resp.Error.Message)
	}

	// 证明执行面真被走到：stub 记录了 docker run 调用，且其假 ID 回填进部署结果。
	wantCalls := 1 // nginx-static 是单服务模板，一次 run
	if stub.seq != wantCalls {
		t.Fatalf("执行面调用次数=%d，期望 %d（没有走到 docker run 就不算执行过写操作）", stub.seq, wantCalls)
	}
	var result apop.DeployResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("解析部署结果失败: %v（原文=%s）", err, resp.Result)
	}
	if !result.Deployed {
		t.Fatalf("部署结果 deployed=false: %s", resp.Result)
	}
	if result.Name != name || result.Template != "nginx-static" {
		t.Fatalf("部署结果 name/template=%q/%q，期望 %q/nginx-static", result.Name, result.Template, name)
	}
	wantID := fmt.Sprintf("%012x", wantCalls) + strings.Repeat("b", 52)
	if result.ContainerID != wantID {
		t.Fatalf("容器 ID=%q，期望 stubExecutor 回填的 %q（证明结果来自假执行面）", result.ContainerID, wantID)
	}
}
