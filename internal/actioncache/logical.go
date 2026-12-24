package actioncache

import (
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
)

// 逻辑路径只用于描述动作身份，实际执行仍使用本机路径。
// 无法归入已知根的路径保留 native 标记，避免与映射后的路径混淆。
const (
	WorkspacePath    = "/cpx-src"
	ToolchainPath    = "/cpx-toolchain"
	DependencyPath   = "/cpx-dep/"
	StagingPath      = "/cpx-stage"
	cachePath        = "/kaede-cache"
	nativePathPrefix = "native:"
)

// LogicalArguments 按动作键相同的规则规范化编译参数，供构建方生成可比较的命令记录。
func LogicalArguments(a Action) []string {
	a.paths = pathMappings(a)
	return a.keyArguments()
}

// LogicalEnvironment 仅替换已知环境变量中的路径，保留其他值及 PATH 中各目录的优先级。
func LogicalEnvironment(a Action) []string {
	a.paths = pathMappings(a)
	return a.keyEnvironment()
}

// pathMapping 关联一个本机根目录与其在动作记录中的稳定名称。
type pathMapping struct {
	disk    string
	logical string
}

// pathMappings 按物理根路径长度降序匹配，
// 让工作区内部的暂存目录和依赖树优先使用自己的逻辑名。
func pathMappings(a Action) []pathMapping {
	paths := make([]pathMapping, 0, len(a.ImmutableRoots)+2)
	for _, root := range a.ImmutableRoots {
		if root.LogicalPath != "" {
			paths = append(paths, pathMapping{root.Path, root.LogicalPath})
		}
	}
	paths = append(paths, pathMapping{a.Workspace, WorkspacePath})
	if a.StagingRoot != "" {
		paths = append(paths, pathMapping{a.StagingRoot, StagingPath})
	}
	if a.CacheDir != "" && pathID(a.CacheDir) != pathID(a.Workspace) {
		paths = append(paths, pathMapping{a.CacheDir, cachePath})
	}
	slices.SortStableFunc(paths, func(a, b pathMapping) int { return len(b.disk) - len(a.disk) })
	return paths
}

// logicalPath 将属于已知根的路径转换为斜杠分隔的逻辑路径，跨卷或位于根外时保留本机身份。
func (a Action) logicalPath(disk string) string {
	for _, mapping := range a.paths {
		relative, err := filepath.Rel(mapping.disk, disk)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			continue
		}
		if relative == "." {
			return mapping.logical
		}
		return mapping.logical + "/" + filepath.ToSlash(relative)
	}
	return nativePathPrefix + disk
}

// physicalPath 用当前动作的根目录还原持久化路径。还原后再映射一次，
// 只有逻辑名完全一致才接受，防止路径在另一台主机上指向不同的目录范围。
func (a Action) physicalPath(logical string) (string, bool) {
	if disk, ok := strings.CutPrefix(logical, nativePathPrefix); ok {
		return disk, filepath.IsAbs(disk) && a.logicalPath(disk) == logical
	}
	for _, mapping := range a.paths {
		if logical == mapping.logical {
			return mapping.disk, a.logicalPath(mapping.disk) == logical
		}
		relative, ok := strings.CutPrefix(logical, mapping.logical+"/")
		if !ok || !fs.ValidPath(relative) {
			continue
		}
		tail, err := filepath.Localize(relative)
		if err != nil {
			return "", false
		}
		disk := filepath.Join(mapping.disk, tail)
		return disk, a.logicalPath(disk) == logical
	}
	return "", false
}

// keyArguments 保持编译器参数顺序，只在确定是路径的位置替换绝对路径。
// 内部用 NUL 标记已转换的值，避免与用户传入的普通文本碰撞。
func (a Action) keyArguments() []string {
	args := slices.Clone(a.Args)
	for i, arg := range args {
		if filepath.IsAbs(arg) && cleanArgumentPath(arg) {
			args[i] = "\x00" + a.logicalPath(arg)
			continue
		}
		// 前缀映射只转换等号左侧的本机路径，保留末尾分隔符和右侧的目标拼写。
		if rest, ok := strings.CutPrefix(arg, "-ffile-prefix-map="); ok {
			if from, to, ok := strings.Cut(rest, "="); ok && filepath.IsAbs(from) {
				native := filepath.FromSlash(from)
				clean := filepath.Clean(native)
				if native == clean || native == clean+string(filepath.Separator) {
					logical := a.logicalPath(clean)
					if strings.HasSuffix(native, string(filepath.Separator)) {
						logical += "/"
					}
					args[i] = "-ffile-prefix-map=\x00" + logical + "=" + to
				}
			}
			continue
		}
		for _, prefix := range []string{"--sysroot=", "--ld-path=", "-resource-dir=", "-isystem", "-iquote", "-idirafter", "-I", "-L"} {
			if disk, ok := strings.CutPrefix(arg, prefix); ok && filepath.IsAbs(disk) && cleanArgumentPath(disk) {
				args[i] = prefix + "\x00" + a.logicalPath(disk)
				break
			}
		}
	}
	return args
}

// cleanArgumentPath 仅接受无需折叠目录分量的路径，避免规范化步骤改变编译器实际遍历的路径。
func cleanArgumentPath(disk string) bool {
	return filepath.Clean(disk) == filepath.FromSlash(disk)
}

// keyEnvironment 按宿主规则处理环境变量名。PATH 逐段映射，
// 临时目录和 Zig 缓存变量按单一路径映射。
func (a Action) keyEnvironment() []string {
	environment := slices.Clone(a.Environment)
	for i, entry := range environment {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch pathID(key) {
		case pathID("PATH"):
			parts := strings.Split(value, string(filepath.ListSeparator))
			for j, disk := range parts {
				if filepath.IsAbs(disk) && cleanArgumentPath(disk) {
					parts[j] = "\x00" + a.logicalPath(disk)
				}
			}
			environment[i] = key + "=" + strings.Join(parts, string(filepath.ListSeparator))
		case pathID("TMPDIR"), pathID("TMP"), pathID("TEMP"), pathID("ZIG_GLOBAL_CACHE_DIR"), pathID("ZIG_LOCAL_CACHE_DIR"):
			if filepath.IsAbs(value) && cleanArgumentPath(value) {
				environment[i] = key + "=\x00" + a.logicalPath(value)
			}
		}
	}
	return environment
}
