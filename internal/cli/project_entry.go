package cli

import (
	"errors"
	"os"
	"path/filepath"

	"cpx/internal/model"
)

// projectEntry 将实际构建系统、源码目录和所属工作区分开记录。
// 独立 CMake 工程可以有源码目录而没有工作区根。
type projectEntry struct {
	mode, source, root, member string
}

// selectProjectEntry 为命令行构建与 IDE 配置选择共同的工程入口。
// 自动模式优先采用工作区根清单声明的构建系统，即使调用来自成员目录也遵循该选择。
func selectProjectEntry(start, mode string) (projectEntry, error) {
	projectStart := start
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
		start = root // 清单指定的 CMake 入口以清单所在根目录为准。
	}
	switch entry.mode {
	case model.BuildSystemCPX, "env":
		return entry, nil
	case "auto":
		// 自动模式下两类工程都不存在时保留原来的缺少工程错误，调用方可据此判断是否支持独立环境。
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
