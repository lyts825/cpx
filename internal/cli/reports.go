package cli

import (
	"encoding/json"
	"fmt"
	"io"

	"kaede/internal/build"
	"kaede/internal/resolve"
	"kaede/internal/toolchain"
)

// writeJSON 以带结尾换行的一条 JSON 值输出命令结果，并将编码或写入失败返回给命令入口。
func writeJSON(out io.Writer, value any) error {
	return json.NewEncoder(out).Encode(value)
}

// buildResult 为构建、同步、导出和缓存解释共用的结果结构，
// 按命令补充产物、工具链、兼容性判断或耗时分解。
type buildResult struct {
	Timings         map[string]float64    `json:"timings_ms,omitempty"`
	Compiler        *toolchain.Candidate  `json:"compiler,omitempty"`
	ToolchainDigest string                `json:"toolchain_digest,omitempty"`
	Compatibility   []compatibilityRecord `json:"compatibility,omitempty"`
	Command         string                `json:"command"`
	Mode            string                `json:"mode"`
	Target          string                `json:"target,omitempty"`
	Profile         string                `json:"profile,omitempty"`
	Path            string                `json:"path,omitempty"`
	Message         string                `json:"message,omitempty"`
	DurationMs      int64                 `json:"duration_ms,omitempty"`
	Products        []buildProductResult  `json:"products"`
}

// buildProductResult 通过包名和目标名区分同一工作区的产物，路径指向本次实际交付的位置。
type buildProductResult struct {
	Package string `json:"package"`
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Path    string `json:"path,omitempty"`
}

// dependencyResult 描述一次依赖或锁文件操作的包级差异。
// 预览时 DryRun 标明这些变更尚未落盘。
type dependencyResult struct {
	Command       string                   `json:"command"`
	Path          string                   `json:"path"`
	TotalPackages int                      `json:"total_packages,omitempty"`
	Added         []resolve.PackageSummary `json:"added,omitempty"`
	Removed       []resolve.PackageSummary `json:"removed,omitempty"`
	Updated       []resolve.PackageUpdate  `json:"updated,omitempty"`
	LockChanged   bool                     `json:"lock_changed,omitempty"`
	DryRun        bool                     `json:"dry_run,omitempty"`
	DurationMs    int64                    `json:"duration_ms,omitempty"`
}

// writeDependencyResult 在依赖编辑成功后输出结构化差异或终端摘要。
// 操作已经失败时直接保留原始错误。
func writeDependencyResult(out, errOut io.Writer, o options, command, path string, report resolve.ResolutionReport, err error) error {
	if err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, dependencyResult{
			Command:       command,
			Path:          path,
			TotalPackages: report.TotalPackages,
			Added:         report.Added,
			Removed:       report.Removed,
			Updated:       report.Updated,
			LockChanged:   report.LockChanged,
			DurationMs:    report.Duration.Milliseconds(),
		})
	}
	if o.showProgress() {
		writeResolutionSummary(errOut, o.color, report, false)
	}
	return nil
}

// writeLockResult 输出锁检查、更新或预览结果。预览时额外区分检测到变更与实际写入，
// 避免用户误以为锁文件已更新。
func writeLockResult(out, errOut io.Writer, o options, path string, report resolve.ResolutionReport, checkOnly bool, err error) error {
	if err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, dependencyResult{
			Command:       "lock",
			DryRun:        o.values["dry-run"] != "",
			Path:          path,
			TotalPackages: report.TotalPackages,
			Added:         report.Added,
			Removed:       report.Removed,
			Updated:       report.Updated,
			LockChanged:   report.LockChanged,
			DurationMs:    report.Duration.Milliseconds(),
		})
	}
	if o.showProgress() {
		writeResolutionSummary(errOut, o.color, report, checkOnly)
		if o.values["dry-run"] != "" {
			if report.LockChanged {
				fmt.Fprintln(errOut, "预演发现锁文件变更，未写入 kaede.lock")
			} else {
				fmt.Fprintln(errOut, "预演未发现锁文件变更")
			}
		}
	}
	return nil
}

// newCommandResult 未指定子模式时采用命令名，显式初始化空产物数组，
// 让无产物的 JSON 结果保持相同字段类型。
func newCommandResult(command, mode, target, profile string) buildResult {
	if mode == "" {
		mode = command
	}
	return buildResult{Command: command, Mode: mode, Target: target, Profile: profile, Products: []buildProductResult{}}
}

// productResult 从构建产物提取稳定身份，允许调用方用最终分发路径替换原始构建路径。
func productResult(p build.Product, path string) buildProductResult {
	return buildProductResult{Package: p.Package, Name: p.Name, Kind: p.Kind, Path: path}
}
