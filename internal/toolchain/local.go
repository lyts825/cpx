package toolchain

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"kaede/internal/platform"
)

// Candidate 记录一套完整的本机编译、归档和链接工具。发现阶段按路径识别，
// 驱动参数由 cpx 决定，不接受项目或 PATH 中附带的参数。
type Candidate struct {
	ID     string `json:"id"`
	Family string `json:"family"`
	Target string `json:"target"`
	CC     string `json:"cc"`
	CXX    string `json:"cxx"`
	AR     string `json:"ar"`
	Linker string `json:"linker"`
}

// nativeFile 检查候选程序是否为非空常规文件。非 Windows 平台还要求至少存在一个执行权限位。
func nativeFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0 &&
		(runtime.GOOS == "windows" || info.Mode()&0111 != 0)
}

// paths 固定 C、C++、归档器和链接器的遍历顺序，
// 确保候选标识与后续内容摘要按相同次序处理工具。
func (c Candidate) paths() []string { return []string{c.CC, c.CXX, c.AR, c.Linker} }

// identity 用工具家族、目标和四个规范化路径生成短标识。
// 原路径与解析链接后的路径都不得落在工程内，此标识只用于定位候选安装。
func (c Candidate) identity(project, realProject string) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s", c.Family, c.Target)
	for _, p := range c.paths() {
		if !filepath.IsAbs(p) || !nativeFile(p) {
			return "", fmt.Errorf("编译工具缺失或不可执行 %q", p)
		}
		real, err := platform.CanonicalPath(p)
		if err != nil {
			return "", err
		}
		if compilerInside(project, p) || compilerInside(realProject, real) {
			return "", fmt.Errorf("不能使用工程目录中的编译工具 %q", p)
		}
		if runtime.GOOS == "windows" {
			real = strings.ToLower(real)
		}
		fmt.Fprintf(h, "\x00%s", real)
	}
	return fmt.Sprintf("%s-%x", c.Family, h.Sum(nil)[:8]), nil
}

// compilerInside 判断工具路径是否位于工程目录内。
// 未指定工程或工程本身是卷根时跳过这一层筛选。
func compilerInside(project, path string) bool {
	if project == "" || filepath.Dir(project) == project {
		return false
	}
	rel, err := filepath.Rel(project, path)
	return err == nil && filepath.IsLocal(rel)
}

// sameToolName 按宿主的名称比较规则匹配驱动，Windows 还接受大小写不同的等价名称。
func sameToolName(a, b string) bool {
	return a == b || runtime.GOOS == "windows" && strings.EqualFold(a, b)
}

// compilerPreference 按 CC、CXX 与已识别驱动的匹配数评分。
// 环境变量可指定程序名或绝对路径，始终作为单个提示值处理，不按 shell 命令拆分。
func compilerPreference(c Candidate, cc, cxx string) int {
	matches := func(path, hint string) bool {
		if hint == "" {
			return false
		}
		if filepath.IsAbs(hint) {
			return sameToolName(path, filepath.Clean(hint))
		}
		name := filepath.Base(path)
		return sameToolName(name, hint) || runtime.GOOS == "windows" && sameToolName(name, hint+".exe")
	}
	score := 0
	if matches(c.CC, cc) {
		score++
	}
	if matches(c.CXX, cxx) {
		score++
	}
	return score
}

// Discover 按稳定顺序查找本机安装，不递归扫描用户目录，也不运行候选编译器来识别类型。
func Discover(ctx context.Context, project string) ([]Candidate, error) {
	return discover(ctx, project, "")
}

// DiscoverAt 将结果限制为 C 或 C++ 驱动路径与指定值匹配的完整工具组合，
// 仍执行常规路径和来源检查。
func DiscoverAt(ctx context.Context, project, path string) ([]Candidate, error) {
	return discover(ctx, project, path)
}

// discover 合并环境变量、PATH、平台常用目录和 Visual Studio 候选。先按用户偏好稳定排序，
// 再按规范路径标识去重。
func discover(ctx context.Context, project, path string) ([]Candidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	realProject := ""
	if project != "" {
		var err error
		realProject, err = platform.CanonicalPath(project)
		if err != nil {
			return nil, err
		}
	}
	cc, cxx := os.Getenv("CC"), os.Getenv("CXX")
	var dirs []string
	for _, file := range []string{cc, cxx} {
		if filepath.IsAbs(file) && !strings.HasPrefix(file, "\\\\") {
			dirs = append(dirs, filepath.Dir(file))
		}
	}
	dirs = append(dirs, filepath.SplitList(os.Getenv("PATH"))...)
	dirs = append(dirs, localToolDirs()...)
	if path != "" {
		dirs = []string{filepath.Dir(path)}
	}
	var result []Candidate
	seen := map[string]bool{}
	add := func(c Candidate) {
		if path != "" && !sameToolName(c.CC, path) && !sameToolName(c.CXX, path) {
			return
		}
		id, err := c.identity(project, realProject)
		if err != nil {
			return
		}
		c.ID = id
		result = append(result, c)
	}
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !filepath.IsAbs(dir) || strings.HasPrefix(dir, "\\\\") {
			continue
		}
		dir = filepath.Clean(dir)
		key := dir
		if runtime.GOOS == "windows" {
			key = strings.ToLower(dir)
		}
		if seen[key] || compilerInside(project, dir) {
			continue
		}
		seen[key] = true
		for _, candidate := range compilerPairs(dir) {
			add(candidate)
		}
	}
	if runtime.GOOS == "windows" {
		for _, candidate := range studioCandidates(ctx) {
			add(candidate)
		}
	}
	if cc != "" || cxx != "" {
		slices.SortStableFunc(result, func(a, b Candidate) int {
			return compilerPreference(b, cc, cxx) - compilerPreference(a, cc, cxx)
		})
	}
	// 同一驱动可能同时有版本名和链接别名。排序后保留排在前面的写法，使用户选中的名称优先。
	result = slices.DeleteFunc(result, func(c Candidate) bool {
		duplicate := seen[c.ID]
		seen[c.ID] = true
		return duplicate
	})
	return result, ctx.Err()
}

// compilerName 识别带目标前缀或版本后缀的驱动名。由同一个匹配结果构造 C++ 驱动路径，
// 避免混用不同版本的安装。
var compilerName = regexp.MustCompile(`^((?:x86_64-(?:w64-mingw32|linux-gnu)-)?)(gcc|clang)(-[0-9]+(?:\.[0-9]+)*)?$`)

// compilerPairs 在候选目录中配对 GCC 或 Clang 驱动，并为每一对找到可用的归档器和链接器。
// 任一工具缺失即跳过该组合。
func compilerPairs(dir string) []Candidate {
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
		// Windows 只暂存具有明确安装根的工具链，不能把任意 PATH 目录整体当作 MinGW 前缀。
		if !strings.EqualFold(filepath.Base(dir), "bin") {
			return nil
		}
		prefix := filepath.Dir(dir)
		if filepath.Dir(prefix) == prefix {
			return nil
		}
		if !hasMinGWHeaders(prefix) {
			if c, ok := standaloneLLVM(dir); ok {
				return []Candidate{c}
			}
			return nil
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	names := []string{"gcc", "clang"}
	for _, entry := range entries {
		name := entry.Name()
		if runtime.GOOS == "windows" {
			name = strings.ToLower(name)
		}
		if strings.HasSuffix(name, suffix) {
			name = strings.TrimSuffix(name, suffix)
			if name != "gcc" && name != "clang" && compilerName.MatchString(name) {
				names = append(names, name)
			}
		}
	}
	var found []Candidate
	for _, name := range names {
		match := compilerName.FindStringSubmatch(name)
		if match == nil {
			continue
		}
		prefix, family, version := match[1], match[2], match[3]
		if prefix != "" && (runtime.GOOS == "windows") != strings.Contains(prefix, "mingw") {
			continue
		}
		cxx := "g++"
		if family == "clang" {
			cxx = "clang++"
		}
		c := Candidate{Family: family, Target: HostTarget(), CC: filepath.Join(dir, name+suffix), CXX: filepath.Join(dir, prefix+cxx+version+suffix)}
		if !nativeFile(c.CC) || !nativeFile(c.CXX) {
			continue
		}
		// 优先采用驱动所在目录的配套工具。非 Windows 安装还可从固定系统目录补齐归档器和链接器。
		find := func(options ...string) string {
			for _, base := range []string{dir, "/usr/bin", "/bin"} {
				if base != dir && runtime.GOOS == "windows" {
					break
				}
				for _, option := range options {
					path := filepath.Join(base, option+suffix)
					if nativeFile(path) {
						return path
					}
				}
			}
			return ""
		}
		if family == "clang" {
			c.AR = find("llvm-ar"+version, "llvm-ar", prefix+"ar", "ar")
			c.Linker = find("ld.lld"+version, "ld.lld", prefix+"ld", "ld")
		} else {
			c.AR = find(prefix+"ar", "ar", prefix+"gcc-ar"+version, "gcc-ar")
			c.Linker = find(prefix+"ld", "ld")
		}
		if c.AR != "" && c.Linker != "" {
			found = append(found, c)
		}
	}
	return found
}

// standaloneLLVM 检查能否将独立 LLVM 与另行安装的 Visual C++ 工具集及 SDK 组合。
// 除 Clang 外仍须同时具备归档器和 COFF 链接器。
func standaloneLLVM(bin string) (Candidate, bool) {
	c := Candidate{Family: "clang-msvc", Target: platform.MSVCTarget,
		CC: filepath.Join(bin, "clang.exe"), CXX: filepath.Join(bin, "clang.exe"),
		AR: filepath.Join(bin, "llvm-ar.exe"), Linker: filepath.Join(bin, "lld-link.exe")}
	return c, nativeFile(c.CC) && nativeFile(c.AR) && nativeFile(c.Linker)
}

// hasMinGWHeaders 查找几种常见目录布局中的 _mingw.h，用以区分 MinGW 前缀和独立 LLVM 安装。
func hasMinGWHeaders(prefix string) bool {
	for _, rel := range []string{"include/_mingw.h", "x86_64-w64-mingw32/include/_mingw.h", "x86_64-w64-windows-gnu/include/_mingw.h"} {
		if info, err := os.Stat(filepath.Join(prefix, rel)); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// OpenLocal 每次打开都重新核对已绑定的路径。绑定记录不能注入命令参数，
// 改变 PATH 顺序也不会替换已选程序。
func OpenLocal(ctx context.Context, cache, project string, c Candidate) (*Tools, error) {
	return OpenLocalSnapshot(ctx, cache, project, c, false)
}

// OpenLocalSnapshot 重新验证工具组合并生成内容身份。MSVC 可按 repair 要求重建私有快照，
// 宿主安装保持不变。
func OpenLocalSnapshot(ctx context.Context, cache, project string, c Candidate, repair bool) (*Tools, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	realProject, err := platform.CanonicalPath(project)
	if err != nil {
		return nil, err
	}
	id, err := c.identity(project, realProject)
	if err != nil {
		return nil, err
	}
	if id != c.ID {
		return nil, fmt.Errorf("编译器路径已变化 %s", c.ID)
	}
	if c.Target == platform.MSVCTarget {
		t, err := openStudio(ctx, cache, c, repair)
		if err != nil {
			return nil, err
		}
		t.Local = &c
		return t, nil
	}
	if c.Target != HostTarget() || !slices.ContainsFunc(compilerPairs(filepath.Dir(c.CC)), func(item Candidate) bool {
		item.ID = id
		return c == item
	}) {
		return nil, fmt.Errorf("本机编译器组合已变化 %s", c.CC)
	}
	// 候选 ID 只描述安装位置。本次使用的工具链摘要还包括每个工具的路径与实际内容，
	// 以识别原地更新。
	h := sha256.New()
	fmt.Fprintf(h, "cpx-local-v1\x00%s", id)
	for _, p := range c.paths() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		file, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		sum := sha256.New()
		_, err = io.Copy(sum, file)
		file.Close()
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(h, "\x00%s\x00%x", p, sum.Sum(nil))
	}
	t := &Tools{Local: &c, Root: filepath.Dir(c.CC), ID: fmt.Sprintf("%x", h.Sum(nil)), Target: c.Target, CompilerTarget: c.Target,
		Flavor: c.Family, CC: c.CC, CXX: c.CXX, AR: c.AR, Linker: c.Linker}
	if runtime.GOOS == "windows" {
		t.Root = filepath.Dir(t.Root)
		if c.Family == "clang" {
			t.CCArgs = []string{"--target=" + platform.WindowsTarget, "--sysroot=" + t.Root, "-no-canonical-prefixes", "-fintegrated-cc1", "-gen-reproducer=off"}
			t.CXXArgs = slices.Clone(t.CCArgs)
		}
	}
	return t, nil
}
