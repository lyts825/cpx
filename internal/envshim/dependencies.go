package envshim

import (
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"kaede/internal/platform"
)

// driverLinks 识别仅查询、预处理、扫描和编译的驱动调用，
// 避免向这些命令加入链接库及运行时参数。
func driverLinks(user []string) bool {
	if len(user) == 1 && user[0] == "-v" {
		return false
	}
	for _, arg := range user {
		switch arg {
		case "-c", "-E", "-S", "-M", "-MM", "-fsyntax-only", "--version", "-###", "-dumpmachine":
			return false
		}
		if strings.HasPrefix(arg, "-print-") {
			return false
		}
	}
	return true
}

// DependencyFlags 根据直接组件的公开接口推导头文件、宏和最低 C++ 标准，
// 只有需要链接时才展开库依赖并返回后置参数。
func DependencyFlags(root string, m Metadata, installation Installation, cxx bool, user []string) (compile, link []string, err error) {
	index := Index(installation)
	standard := 0
	seen := make(map[string]bool)
	add := func(flag string, args ...string) {
		if !seen[flag] {
			compile = append(compile, args...)
			seen[flag] = true
		}
	}
	for _, c := range PublicClosure(index, m.DirectComponents) {
		i := c.Interface
		for _, dir := range i.IncludeDirs {
			add("I:"+dir, "-isystem", filepath.Join(root, filepath.FromSlash(dir)))
		}
		for _, define := range i.Defines {
			add("D:"+define, "-D"+define)
		}
		standard = max(standard, i.CXXStandard)
	}
	// 用户显式选择的语言标准优先，缺省时才按所有可见组件中最高的要求补充。
	if cxx && standard != 0 && !slices.ContainsFunc(user, func(s string) bool { return strings.HasPrefix(s, "-std=") }) {
		compile = append(compile, "-std=c++"+strconv.Itoa(standard%100))
	}
	if m.Toolchain.Flavor != "msvc" && strings.Contains(m.Target, "windows") && m.CXXRuntime == "static" && !slices.Contains(user, "-shared") {
		compile = append(compile, "-static", "-Wno-unused-command-line-argument")
	}
	if !driverLinks(user) {
		return compile, nil, nil
	}
	order, whole, err := linkOrder(index, m.DirectComponents)
	if err != nil {
		return nil, nil, err
	}
	linux := strings.Contains(m.Target, "linux")
	shared := m.CXXRuntime == "shared"
	for _, id := range order {
		i := index[id].Interface
		shared = shared || i.Kind == "sharedlib"
		if file := cmp.Or(i.ImportLibrary, i.Library); file != "" {
			name := filepath.Join(root, filepath.FromSlash(file))
			if !whole[id] {
				link = append(link, name)
			} else if m.Toolchain.Flavor == "msvc" {
				link = append(link, "-Xlinker", "/wholearchive:"+name)
			} else {
				link = append(link, "-Wl,--whole-archive", name, "-Wl,--no-whole-archive")
			}
		}
		for _, lib := range i.SystemLibraries {
			if platform.IsWASI(m.Target) && !platform.WASISystemLibrary(m.Target, lib) {
				return nil, nil, fmt.Errorf("TARGET_UNSUPPORTED: system library %s is unavailable on %s", lib, m.Target)
			}
			if m.Toolchain.Flavor == "msvc" {
				link = append(link, "-Xlinker", "/defaultlib:"+lib+".lib")
			} else {
				link = append(link, "-l"+lib)
			}
		}
	}
	// Linux 共享库需要能从环境 lib 目录装载。指定共享 C++ 运行库时，避免驱动再链接默认实现。
	if linux && shared {
		link = append(link, "-Xlinker", "-rpath", "-Xlinker", filepath.Join(root, "lib"))
		if m.CXXRuntime == "shared" {
			link = append(link, "-nostdlib++", filepath.Join(root, "lib", "libcpx-cxx.so"))
		}
	}
	return compile, link, nil
}

// linkOrder 按消费方先于被依赖库的顺序排列链接输入，同时合并所有入边提出的整库链接要求。
func linkOrder(index map[string]Component, roots []string) ([]string, map[string]bool, error) {
	var order []string
	whole := make(map[string]bool)
	state := make(map[string]int)
	var visit func(string) error
	visit = func(id string) error {
		switch state[id] {
		case 1:
			return fmt.Errorf("库组件依赖环 %s", id)
		case 2:
			return nil
		}
		state[id] = 1
		i := index[id].Interface
		// 共享库已自行链接私有依赖，其他库还要把私有依赖传递到最终链接命令。
		edges := i.Public
		if i.Kind != "sharedlib" {
			edges = slices.Concat(edges, i.Private)
		}
		// 逆序访问依赖和根节点，最后反转后序遍历结果，在满足依赖约束的同时尽量保留声明顺序。
		for j := len(edges) - 1; j >= 0; j-- {
			edge := edges[j]
			whole[edge.ID()] = whole[edge.ID()] || edge.WholeArchive
			if err := visit(edge.ID()); err != nil {
				return err
			}
		}
		order = append(order, id)
		state[id] = 2
		return nil
	}
	for j := len(roots) - 1; j >= 0; j-- {
		if err := visit(roots[j]); err != nil {
			return nil, nil, err
		}
	}
	slices.Reverse(order)
	return order, whole, nil
}
