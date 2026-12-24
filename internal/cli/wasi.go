package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"

	"kaede/internal/wasirun"
)

// vmOptions 检查是否设置运行时限制或 WASI 专属选项，
// 用于排除与仅构建、脚本执行等模式冲突的参数。
func (o options) vmOptions() bool {
	return o.timeout > 0 || o.wasiOnlyOptions()
}

// wasiOnlyOptions 识别只有 WASI 引擎才能处理的参数。超时另行判断，
// 因为本机测试同样支持限时。
func (o options) wasiOnlyOptions() bool {
	return o.values["engine"] != "" || o.maxThreads > 0 || o.hasGrants()
}

// hasGrants 汇总环境变量和各级目录授权，任意一类非空就需要按显式权限请求处理。
func (o options) hasGrants() bool {
	return len(o.grants.Env)+len(o.grants.Read)+len(o.grants.Write)+len(o.grants.Manage) > 0
}

// runWASI 直接运行已有 WASM 文件并透传程序参数、授权和策略文件，
// 失败时附上运行器识别的目标及文件名。
func runWASI(ctx context.Context, file string, o options, out, errOut io.Writer) error {
	target, err := wasirun.RunTarget(ctx, file, wasirun.Options{
		Engine: wasirun.Engine(o.values["engine"]),
		Args:   o.forward, Stdin: os.Stdin, Stdout: out, Stderr: errOut, Timeout: o.timeout, MaxThreads: o.maxThreads, Grants: o.grants, PolicyFile: os.Getenv("KAEDE_WASI_POLICY"),
	})
	if err != nil {
		return &TargetError{Triple: target, Subject: filepath.Base(file), cause: err}
	}
	return nil
}
