package bundle

import (
	"fmt"
	"path"
	"strings"

	"kaede/internal/bininspect"
	osplatform "kaede/internal/platform"
)

// platform 将编译目标归并为使用相同分发布局、装载规则和命名规则的平台。
type platform int

// 根据最终产物平台选取运行库布局和启动方式，保留未知值，避免未识别的目标误用宿主规则。
const (
	unknown platform = iota
	windows
	linux
	wasi
)

// platformFor 区分 Windows、Linux 和 WASI，未实现装载策略的目标不能直接套用宿主布局。
func platformFor(target string) (platform, error) {
	switch target {
	case osplatform.WindowsTarget, osplatform.MSVCTarget:
		return windows, nil
	case osplatform.LinuxTarget:
		return linux, nil
	case osplatform.WASITarget, osplatform.WASIThreadsTarget:
		return wasi, nil
	default:
		return unknown, fmt.Errorf("unsupported bundle target %q", target)
	}
}

// key 按目标而非宿主的大小写规则生成索引键，使交叉打包也能发现 Windows 文件名冲突。
func (p platform) key(name string) string {
	if p == windows {
		return strings.ToLower(name)
	}
	return name
}

// target 返回供二进制检查使用的代表性目标，共享相同装载格式的目标使用同一组规则。
func (p platform) target() string {
	switch p {
	case windows:
		return osplatform.WindowsTarget
	case linux:
		return osplatform.LinuxTarget
	case wasi:
		return osplatform.WASITarget
	default:
		return ""
	}
}

// isSystem 判断该导入是否属于目标系统提供的基线库，可从随包复制的依赖集合中排除。
func (p platform) isSystem(name string) bool {
	return bininspect.SystemImport(p.target(), name)
}

// inspect 依据目标平台检查实际二进制，提取打包所需的装载信息。
func (p platform) inspect(filename string, executable bool) (binaryInfo, error) {
	info, err := bininspect.Inspect(p.target(), filename, executable)
	return binaryInfo{imports: info.Imports, search: info.Search, identity: info.Identity,
		glibc: info.GLIBC, signature: info.Signature}, err
}

// validateSearch 要求文件声明的每个装载搜索目录都能在允许的分发布局内解析。
func (p platform) validateSearch(file *bundledFile) error {
	for _, entry := range file.info.search {
		if _, ok := p.searchDir(entry, file); !ok {
			return fmt.Errorf("%s declares a loader search path outside the bundle layout: %q", file.source, entry)
		}
	}
	return nil
}

// validateBaseline 对照工具链的部署目标，检查当前二进制是否需要更高版本的系统运行库。
func (p platform) validateBaseline(file *bundledFile, compilerTarget string) error {
	return bininspect.ValidateBaseline(p.target(), compilerTarget, file.source,
		bininspect.Image{GLIBC: file.RequiredGLIBC})
}

// searchDir 以引用文件所在目录展开 Linux 的 ORIGIN 标记，只接受规范后缀和约定的包内目录。
func (p platform) searchDir(entry string, from *bundledFile) (string, bool) {
	token, suffix, _ := strings.Cut(entry, "/")
	if suffix != "" && (path.IsAbs(suffix) || path.Clean(suffix) != suffix) {
		return "", false
	}
	if p != linux || (token != "$ORIGIN" && token != "${ORIGIN}") {
		return "", false
	}
	dir := path.Join(path.Dir(from.Path), suffix)
	return dir, dir == "." || dir == "bin" || dir == "lib"
}

// location 将直接导入映射到分发位置。Windows 使用纯 DLL 名，
// Linux 要求引用方自己的搜索路径能够到达 lib。
func (p platform) location(dependency string, from *bundledFile) (name, layout string, err error) {
	if p == windows {
		if !validLeaf(dependency) {
			return "", "", fmt.Errorf("DLL import must be a file name")
		}
		return dependency, dependency, nil
	}
	if p == linux {
		if !validLeaf(dependency) {
			return "", "", fmt.Errorf("ELF dependency must be a relocatable soname")
		}
		for _, entry := range from.info.search {
			if dir, ok := p.searchDir(entry, from); ok && dir == "lib" {
				return dependency, path.Join(dir, dependency), nil
			}
		}
		return "", "", fmt.Errorf("ELF search path must reach the bundle lib directory for each direct dependency")
	}
	return "", "", fmt.Errorf("unsupported bundle platform")
}
