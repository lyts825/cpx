// project_entry.go 为构建、运行与 IDE 配置命令统一解析工程入口，
// 在 cpx 清单工作区与 CMake 工程模式之间做出选择。
//
// project_entry.go resolves a unified project entry point for build, run, and IDE setup commands,
// selecting between cpx manifest workspaces and CMake project modes.

package cli

import (
	"errors"
	"os"
	"path/filepath"

	"kaede/internal/model"
)

// projectEntry 将实际构建系统、源码目录和所属工作区分开记录。
// 独立 CMake 工程可以有源码目录而没有工作区根。
// projectEntry records the resolved build system, source directory, and owning workspace separately.
// A standalone CMake project may have a source directory without a kaede workspace root.
type projectEntry struct {
	mode   string // 生效的入口模式：cpx、cmake-native、cmake-external 或 env。 / Effective entry mode: cpx, cmake-native, cmake-external, or env.
	source string // 工程源码目录（CMake 工程为 CMakeLists.txt 所在目录）。 / Project source directory (directory containing CMakeLists.txt for CMake projects).
	root   string // 所属 cpx 工作区根目录；独立 CMake 工程或目录时为空。 / Owning kaede workspace root; empty for standalone CMake projects or directories.
	member string // 在工作区成员目录内调用时推导出的成员包名。 / Member package name inferred when invoked inside a workspace member directory.
}

// selectProjectEntry 为命令行构建与 IDE 配置选择共同的工程入口。
// 自动模式优先采用工作区根清单声明的构建系统，即使调用来自成员目录也遵循该选择。
// selectProjectEntry chooses the shared project entry for CLI builds and IDE configuration.
// Auto mode honors the build system declared in the workspace root manifest even when invoked from a member directory.
func selectProjectEntry(start, mode string) (projectEntry, error) {
	projectStart := start
	// 若直接传入 CMakeLists.txt 文件路径，先校验其为普通文件，再取所在目录作为工程起点。
	// If a CMakeLists.txt file path is passed directly, validate that it is a regular file and start from its parent directory.
	if filepath.Base(start) == "CMakeLists.txt" {
		info, err := os.Stat(start)
		if err != nil {
			return projectEntry{}, err
		}
		if !info.Mode().IsRegular() {
			return projectEntry{}, usageError("%q 应为普通文件", start)
		}
		projectStart = filepath.Dir(start)
	}
	root, member, missing := projectContext(projectStart)
	// 只有未发现清单且未强制使用 cpx 时才允许继续尝试其他入口，读取失败等错误应直接反馈。
	// Only fall back to other entry modes when no manifest exists and cpx was not forced; surface read/parse errors immediately.
	if missing != nil && (!errors.Is(missing, errNoProject) || mode == model.BuildSystemCPX) {
		return projectEntry{}, missing
	}
	entry := projectEntry{mode: mode, source: root, root: root, member: member}
	if mode == "auto" && root != "" {
		manifest, err := model.LoadManifest(root)
		if err != nil {
			return projectEntry{}, phase("MANIFEST_INVALID", err)
		}
		entry.mode = model.BuildSystemCPX
		if manifest.Project != nil && manifest.Project.BuildSystem != nil {
			entry.mode = *manifest.Project.BuildSystem
		}
		start = root // 清单指定的 CMake 入口以清单所在根目录为准。 / Manifest-configured CMake entries resolve relative to the manifest root.
	}
	switch entry.mode {
	case model.BuildSystemCPX, "env":
		return entry, nil
	case "auto":
		// 自动模式下两类工程都不存在时保留原来的缺少工程错误，调用方可据此判断是否支持独立环境。
		// Preserve the original errNoProject when neither project type exists so callers can decide whether a standalone env is allowed.
		source, err := findCMakeSource(start, root)
		if errors.Is(err, errNoCMake) {
			return projectEntry{}, missing
		}
		entry.mode, entry.source = model.BuildSystemCMakeNative, source
		return entry, err
	default:
		source, err := findCMakeSource(start, root)
		entry.source = source
		return entry, phase("USAGE", err)
	}
}
