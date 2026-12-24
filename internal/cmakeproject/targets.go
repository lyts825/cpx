package cmakeproject

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/model"
)

// usage 保存头文件目录、预处理宏和最低语言标准，同一结构分别表示自身与消费方的需求。
type usage struct {
	includes, defines []string
	c, cxx            string
}

// link 暂存链接项、声明位置和可见性，等全部目标声明完成后再解析别名和引用。
type link struct {
	decl        command
	name, scope string
}

// target 关联原始声明和原生目标，将编译本目标所需的配置与传给下游的公开接口分开。
type target struct {
	decl    command
	model   model.Target
	compile usage
	public  usage
	links   []link
}

// addTarget 注册可执行目标、库或指向已声明目标的别名，
// 按显式库类型或 BUILD_SHARED_LIBS 确定链接方式。
func (p *project) addTarget(c command, dir string, args []string, scope map[string]string) error {
	if len(args) == 0 {
		return c.invalid("需要目标名")
	}
	name, rest := args[0], args[1:]
	if _, exists := p.aliases[name]; exists || p.targets[name] != nil {
		return c.invalid("目标 %q 已存在", name)
	}
	if len(rest) > 0 && rest[0] == "ALIAS" {
		if len(rest) != 2 || p.targets[rest[1]] == nil {
			return c.invalid("ALIAS 需要已声明的目标")
		}
		p.aliases[name] = rest[1]
		return nil
	}
	if !model.ValidName(name) {
		return c.unsupported("目标名 %q", name)
	}
	kind := "bin"
	if c.name == "add_library" {
		kind = "staticlib"
		if value, _ := p.lookup(scope, "BUILD_SHARED_LIBS"); truth(value) {
			kind = "sharedlib"
		}
		if len(rest) != 0 {
			switch rest[0] {
			case "STATIC", "SHARED", "INTERFACE":
				kind = map[string]string{"STATIC": "staticlib", "SHARED": "sharedlib", "INTERFACE": "header-only"}[rest[0]]
				rest = rest[1:]
			}
		}
	}
	if len(rest) != 0 && slices.Contains([]string{"WIN32", "EXCLUDE_FROM_ALL", "IMPORTED", "OBJECT", "MODULE", "UNKNOWN"}, rest[0]) {
		return c.unsupported("目标类型或选项 %q", rest[0])
	}
	t := &target{decl: c, model: model.Target{Name: name, Kind: kind}}
	// 在目标声明处捕获默认语言标准，后续作用域变化不应回写已建立的目标。
	if kind != "header-only" {
		var err error
		if standard, exists := p.lookup(scope, "CMAKE_C_STANDARD"); exists && standard != "" {
			err = t.compile.standard("c_std_" + standard)
		}
		if standard, exists := p.lookup(scope, "CMAKE_CXX_STANDARD"); err == nil && exists && standard != "" {
			err = t.compile.standard("cxx_std_" + standard)
		}
		if err != nil {
			return c.unsupported("%s", err)
		}
	}
	for _, source := range rest {
		if err := p.addSource(t, c, dir, source); err != nil {
			return err
		}
	}
	p.targets[name], p.order = t, append(p.order, t)
	return nil
}

// addSource 只把可编译的源文件加入目标，并将其规范为项目相对路径。
// 纯接口库不允许带编译单元。
func (p *project) addSource(t *target, c command, dir, source string) error {
	file, err := p.path(c, dir, source, false)
	if err != nil {
		return err
	}
	if file == t.decl.file {
		return c.invalid("项目文件不可作为源码 %q", source)
	}
	switch strings.ToLower(filepath.Ext(file)) {
	case ".h", ".hh", ".hpp", ".hxx", ".inl":
		return nil // 头文件由包含依赖发现，无需单独编译。
	case ".c", ".cc", ".cpp", ".cxx", ".c++", ".cp":
		if t.model.Kind == "header-only" {
			return c.unsupported("INTERFACE 库的可编译源码")
		}
	default:
		return c.unsupported("源文件类型 %q", source)
	}
	rel, _ := filepath.Rel(p.root, file)
	t.model.Sources = append(t.model.Sources, filepath.ToSlash(rel))
	return nil
}

// targetCommand 解析 target_* 命令中可重复切换的作用域，
// 按属性类型分别登记源码、包含目录、宏、标准和链接项。
func (p *project) targetCommand(c command, dir string, args []string) error {
	if len(args) == 0 || p.targets[args[0]] == nil {
		return c.invalid("需要已声明的目标")
	}
	t := p.targets[args[0]]
	if len(args) < 2 {
		return c.invalid("需要目标属性")
	}
	scope := ""
	if c.name == "target_link_libraries" && !visibility(args[1]) {
		scope = "PUBLIC" // 未写作用域的形式默认向下游传递链接依赖。
	}
	for _, value := range args[1:] {
		if visibility(value) {
			scope = value
			continue
		}
		if scope == "" {
			return c.unsupported("选项 %q，预期 PRIVATE、PUBLIC 或 INTERFACE", value)
		}
		if t.model.Kind == "header-only" && scope != "INTERFACE" {
			return c.invalid("INTERFACE 库需要 INTERFACE 作用域")
		}
		// 本次只规划源码树内的构建，跳过安装接口，展开构建接口，其他未实现的生成器表达式报错。
		if c.name == "target_include_directories" && strings.HasPrefix(value, "$<INSTALL_INTERFACE:") && strings.HasSuffix(value, ">") {
			continue
		}
		if c.name == "target_include_directories" && strings.HasPrefix(value, "$<BUILD_INTERFACE:") && strings.HasSuffix(value, ">") {
			value = strings.TrimSuffix(strings.TrimPrefix(value, "$<BUILD_INTERFACE:"), ">")
		}
		if strings.Contains(value, "$<") {
			return c.unsupported("生成器表达式 %q", value)
		}
		switch c.name {
		case "target_sources":
			if scope != "PRIVATE" {
				return c.unsupported("传播给下游目标的源码")
			}
			if err := p.addSource(t, c, dir, value); err != nil {
				return err
			}
		case "target_link_libraries":
			if scope == "INTERFACE" && t.model.Kind != "header-only" {
				return c.unsupported("非 INTERFACE 库的纯接口链接依赖")
			}
			if value == "debug" || value == "optimized" || value == "general" || !model.ValidName(value) && !strings.Contains(value, "::") {
				return c.unsupported("链接项 %q", value)
			}
			t.links = append(t.links, link{c, value, scope})
		case "target_include_directories":
			dir, err := p.path(c, dir, value, true)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(p.root, dir)
			t.applyUsage(scope, func(u *usage) { u.includes = append(u.includes, filepath.ToSlash(rel)) })
		case "target_compile_definitions":
			value = strings.TrimPrefix(value, "-D")
			key, _, _ := strings.Cut(value, "=")
			if !variableName(key) || strings.ContainsAny(value, "\r\n\x00") {
				return c.unsupported("宏定义 %q", value)
			}
			t.applyUsage(scope, func(u *usage) { u.defines = append(u.defines, value) })
		case "target_compile_features":
			if err := (&usage{}).standard(value); err != nil {
				return c.unsupported("%s", err)
			}
			t.applyUsage(scope, func(u *usage) { _ = u.standard(value) })
		}
	}
	return nil
}

// visibility 识别可以切换后续目标属性传播范围的三个关键字。
func visibility(value string) bool {
	return value == "PRIVATE" || value == "PUBLIC" || value == "INTERFACE"
}

// applyUsage 将 PRIVATE 属性用于本目标，将 INTERFACE 属性传给消费方，
// PUBLIC 同时作用于两侧。
func (t *target) applyUsage(scope string, apply func(*usage)) {
	if scope != "INTERFACE" {
		apply(&t.compile)
	}
	if scope != "PRIVATE" {
		apply(&t.public)
	}
}

// cStandards 按标准演进顺序排列支持的 C 语言版本，空串代表尚未指定。
var cStandards = []string{"", "c90", "c99", "c11", "c17", "c23"}

// standard 接受语言标准形式的编译特性，重复声明时为 C 与 C++ 分别保留最高要求。
func (u *usage) standard(value string) error {
	if version, ok := strings.CutPrefix(value, "cxx_std_"); ok && model.CXXLevel("c++"+version) != 0 {
		if model.CXXLevel("c++"+version) > model.CXXLevel(u.cxx) {
			u.cxx = "c++" + version
		}
		return nil
	}
	if version, ok := strings.CutPrefix(value, "c_std_"); ok && slices.Contains(cStandards, "c"+version) {
		if slices.Index(cStandards, "c"+version) > slices.Index(cStandards, u.c) {
			u.c = "c" + version
		}
		return nil
	}
	return fmt.Errorf("编译特性 %q", value)
}

// merge 合并传递的公开编译要求，目录和宏保留首次出现的次序，标准只升不降。
func (u *usage) merge(v usage) {
	for _, dir := range v.includes {
		if !slices.Contains(u.includes, dir) {
			u.includes = append(u.includes, dir)
		}
	}
	for _, define := range v.defines {
		if !slices.Contains(u.defines, define) {
			u.defines = append(u.defines, define)
		}
	}
	if slices.Index(cStandards, v.c) > slices.Index(cStandards, u.c) {
		u.c = v.c
	}
	if model.CXXLevel(v.cxx) > model.CXXLevel(u.cxx) {
		u.cxx = v.cxx
	}
}

// graphs 在全部目标声明后解析依赖并检测环，分别计算自身编译配置与向下游传播的接口。
// 所有可编译目标共用一个包节点，各自生成一张以本目标为入口的构建图。
func (p *project) graphs(triple string) ([]model.Graph, error) {
	manifest := &model.Manifest{Format: 1, Package: model.Package{Name: p.name, Version: "0.0.0"}}
	var roots []string
	interfaces := make(map[string]usage, len(p.order))
	active := make(map[string]bool)
	var visit func(*target) (usage, error)
	visit = func(t *target) (usage, error) {
		out := t.public
		if cached, exists := interfaces[t.model.Name]; exists {
			return cached, nil
		}
		if active[t.model.Name] {
			return usage{}, t.decl.unsupported("循环链接依赖 %q", t.model.Name)
		}
		active[t.model.Name] = true
		defer delete(active, t.model.Name)
		effective := t.compile
		t.model.LocalDependencies = map[string]bool{}
		for _, link := range t.links {
			name := link.name
			if alias, exists := p.aliases[name]; exists {
				name = alias
			}
			dep := p.targets[name]
			// 未命中本地目标的普通名称可作为系统库，无法解析的命名空间目标不能直接作为库名传给链接器。
			if dep == nil {
				if !model.ValidName(name) {
					return usage{}, link.decl.unsupported("未解析的导入目标 %q", name)
				}
				t.model.SystemLibraries = append(t.model.SystemLibraries, name)
				continue
			}
			if dep.model.Kind == "bin" {
				return usage{}, link.decl.unsupported("将可执行目标 %q 作为库链接", name)
			}
			dependentUsage, err := visit(dep)
			if err != nil {
				return usage{}, err
			}
			// 依赖的公开接口如何使用取决于当前这条边，私有依赖只影响本目标的实际编译。
			if link.scope != "INTERFACE" {
				effective.merge(dependentUsage)
			}
			if link.scope != "PRIVATE" {
				out.merge(dependentUsage)
			}
			t.model.Dependencies = append(t.model.Dependencies, name)
			t.model.LocalDependencies[name] = t.model.LocalDependencies[name] || link.scope != "PRIVATE"
		}
		t.model.IncludeDirs, t.model.Defines = effective.includes, effective.defines
		t.model.CStandard, t.model.CXXStandard = effective.c, effective.cxx
		interfaces[t.model.Name] = out
		return out, nil
	}
	for _, t := range p.order {
		if _, err := visit(t); err != nil {
			return nil, err
		}
		manifest.Targets = append(manifest.Targets, t.model)
		if t.model.Kind != "header-only" {
			if len(t.model.Sources) == 0 {
				return nil, t.decl.invalid("目标 %q 缺少可编译源码", t.model.Name)
			}
			roots = append(roots, t.model.Name)
		}
	}
	if len(roots) == 0 {
		return nil, fmt.Errorf("CMAKE_UNSUPPORTED: %s: 未发现可执行程序或可编译的库", p.root)
	}
	nodes := map[string]*model.Node{p.name: {ID: p.name, Dir: p.root, Manifest: manifest, WorkspaceMember: true}}
	graphs := make([]model.Graph, 0, len(roots))
	for _, name := range roots {
		graphs = append(graphs, model.Graph{Root: p.name, TargetName: name, Nodes: nodes, Host: model.HostTarget(), Target: triple})
	}
	return graphs, nil
}
