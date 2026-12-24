package build

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"kaede/internal/model"
)

// moduleSource 标识某个构建单元内的一份源码，路径相同但编译环境不同的文件分别扫描。
type moduleSource struct {
	unit *unit
	path string
}

// String 将目标键与适合展示的源路径组合起来，便于定位模块声明或导入错误。
func (src moduleSource) String() string {
	return src.unit.key + "/" + progressSource(src.unit.dir, src.path)
}

// moduleUnit 保存一个翻译单元提供的模块名、直接导入列表和接口属性。
// 纯消费方的 provides 为空。
type moduleUnit struct {
	source   moduleSource
	provides string
	requires []string
	exported bool
}

// moduleGraph 同时按源文件和模块名建立索引，order 中每个提供者都先于使用它的翻译单元。
type moduleGraph struct {
	sources   map[moduleSource]*moduleUnit
	providers map[string]*moduleUnit
	order     []*moduleUnit
}

// moduleExtension 判断扩展名是否明确表示模块接口，
// 即使项目标准不足也需进入扫描流程报告错误。
func moduleExtension(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".cppm", ".ixx":
		return true
	}
	return false
}

// modulePlanCandidate 通过接口扩展名或 C++20 及以上源码中的关键词，
// 判断计划是否需要完整模块扫描。
func modulePlanCandidate(p *plan) bool {
	for _, u := range p.units {
		for _, src := range u.sources {
			if moduleExtension(src) || sourceLanguage(src) == "c++" && model.CXXLevel(u.standard) >= 2020 && moduleHint(src) {
				return true
			}
		}
	}
	return false
}

// moduleHint 分块查找可能的模块关键词以减少无关扫描。命中仅作提示，
// 注释与条件编译交给后续扫描区分。
func moduleHint(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	for {
		part, err := reader.ReadSlice('\n')
		if bytes.Contains(part, []byte("module")) || bytes.Contains(part, []byte("import")) {
			return true
		}
		if err != nil && err != bufio.ErrBufferFull {
			return false
		}
	}
}

// scanModules 用实际编译配置扫描计划内符合语言要求的 C++ 文件，
// 仅将提供或使用模块的单元加入依赖图。
func (b executor) scanModules(ctx context.Context, p *plan) (*moduleGraph, error) {
	var units []*moduleUnit
	for _, u := range p.units {
		for _, path := range u.sources {
			if sourceLanguage(path) != "c++" {
				continue
			}
			src := moduleSource{u, path}
			if model.CXXLevel(u.standard) < 2020 {
				if moduleExtension(path) {
					return nil, fmt.Errorf("MODULE_UNSUPPORTED: %s requires C++20 or newer", src)
				}
				continue
			}
			tool, flags := b.nativeCompileFlags(p, u, path)
			flags = pchTextualFlags(u, path, flags)
			found, err := b.scanModuleSource(ctx, src, tool, scanFlags(flags))
			if err != nil {
				return nil, fmt.Errorf("MODULE_SCAN_FAILED: %s: %w", src, err)
			}
			if found.provides != "" || len(found.requires) != 0 {
				found.source = src
				units = append(units, &found)
			}
		}
	}
	return orderModuleGraph(units)
}

// scanModuleSource 直接解析已预处理的 SDK 源码。其他文件优先用已验证的扫描器，
// 条件不满足时读取预处理输出。
func (b executor) scanModuleSource(ctx context.Context, src moduleSource, compiler string, flags []string) (moduleUnit, error) {
	if module, _ := src.unit.sdkModule(src.path); module.Preprocessed {
		file, err := os.Open(src.path)
		if err != nil {
			return moduleUnit{}, err
		}
		defer file.Close()
		return scanPreprocessedModule(file)
	}
	if !zigToolchain(b.opt.Tools) && inlineModuleScan(compiler, src.path, flags) {
		for _, executable := range []string{"bin/clang-scan-deps", "bin/clang-scan-deps.exe"} {
			if scanner, ok := b.opt.Tools.VerifiedFile(executable); ok {
				return b.scanP1689(ctx, src, scanner, compiler, flags)
			}
		}
	}
	// 通过管道边预处理边解析。解析失败时关闭读端以解除写入阻塞，最终优先报告解析错误。
	reader, writer := io.Pipe()
	type result struct {
		record moduleUnit
		err    error
	}
	parsed := make(chan result, 1)
	go func() {
		record, err := scanPreprocessedModule(reader)
		_ = reader.CloseWithError(err)
		parsed <- result{record, err}
	}()
	args := append(slices.Clone(flags), "-E", filepath.ToSlash(src.path))
	toolErr := b.commandOutput(ctx, src.unit.dir, compiler, args, writer)
	_ = writer.Close()
	scan := <-parsed
	if scan.err != nil {
		return moduleUnit{}, scan.err
	}
	return scan.record, toolErr
}

// inlineModuleScan 判断能否把整条编译命令直接放在扫描器的参数列表中。
func inlineModuleScan(compiler, source string, flags []string) bool {
	if runtime.GOOS != "windows" {
		return true
	}
	// 扫描器的 -- 边界不采用编译驱动的响应文件格式。
	// Windows 长命令改走支持响应文件的离线预处理。
	size := len(compiler) + len(source)
	for _, flag := range flags {
		size += len(flag) + 1
	}
	return size <= responseThreshold
}

// moduleScannerExecutable 识别独立的依赖扫描器，
// 避免对它的整条参数列表套用编译器的引用规则。
func moduleScannerExecutable(path string) bool {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(path)), ".exe") == "clang-scan-deps"
}

// p1689Unit 映射 P1689 中用于判别具名模块、接口和头文件单元的字段。
type p1689Unit struct {
	LogicalName    string `json:"logical-name"`
	IsInterface    bool   `json:"is-interface"`
	UniqueOnSource bool   `json:"unique-on-source-path"`
	LookupMethod   string `json:"lookup-method"`
}

// scanP1689 让 clang-scan-deps 按本翻译单元的实际参数输出一份 P1689 依赖规则。
func (b executor) scanP1689(ctx context.Context, src moduleSource, scanner, compiler string, flags []string) (moduleUnit, error) {
	// P1689 需要主输出名。扫描不会写出这个对象文件，真实路径要等验证后由调度器分配。
	args := append([]string{"-format=p1689", "--", compiler}, flags...)
	args = append(args, "-c", filepath.ToSlash(src.path), "-o", "cpx-module-scan.o")
	var stdout bytes.Buffer
	if err := b.commandOutput(ctx, src.unit.dir, scanner, args, &stdout); err != nil {
		return moduleUnit{}, err
	}
	return readP1689(&stdout)
}

// readP1689 仅接受单个翻译单元的指定版本规则。限制每份源码最多提供一个具名模块，
// 拒绝头文件单元。
func readP1689(input io.Reader) (moduleUnit, error) {
	var document struct {
		Version  int `json:"version"`
		Revision int `json:"revision"`
		Rules    []struct {
			Provides []p1689Unit `json:"provides"`
			Requires []p1689Unit `json:"requires"`
		} `json:"rules"`
	}
	dec := json.NewDecoder(input)
	if err := dec.Decode(&document); err != nil {
		return moduleUnit{}, err
	}
	if dec.Decode(new(any)) != io.EOF || document.Version != 1 || document.Revision != 0 || len(document.Rules) != 1 {
		return moduleUnit{}, fmt.Errorf("expected one P1689 version 1, revision 0 translation unit")
	}
	rule := document.Rules[0]
	var unit moduleUnit
	for _, provide := range rule.Provides {
		if unit.provides != "" || provide.UniqueOnSource || !validModuleName(provide.LogicalName) {
			return moduleUnit{}, fmt.Errorf("invalid or multiple named module providers in P1689 output")
		}
		unit.provides, unit.exported = provide.LogicalName, provide.IsInterface
	}
	for _, require := range rule.Requires {
		if !validModuleName(require.LogicalName) || require.UniqueOnSource || (require.LookupMethod != "" && require.LookupMethod != "by-name") {
			return moduleUnit{}, fmt.Errorf("MODULE_UNSUPPORTED: header-unit imports are unsupported")
		}
		unit.requires = append(unit.requires, require.LogicalName)
	}
	unit.requires = unique(unit.requires)
	return unit, nil
}

// orderModuleGraph 检查提供者唯一性、导入可见性和依赖环，
// 再按深度优先遍历的完成顺序排列模块。
func orderModuleGraph(units []*moduleUnit) (*moduleGraph, error) {
	g := &moduleGraph{sources: make(map[moduleSource]*moduleUnit), providers: make(map[string]*moduleUnit)}
	for _, u := range units {
		g.sources[u.source] = u
		if u.provides == "" {
			continue
		}
		if previous := g.providers[u.provides]; previous != nil {
			return nil, fmt.Errorf("MODULE_DUPLICATE: %q provided by %s and %s", u.provides, previous.source, u.source)
		}
		g.providers[u.provides] = u
	}
	// active 标识当前递归栈，done 标识已经排好序的单元。只有回到前者才构成环。
	active := make(map[*moduleUnit]bool)
	done := make(map[*moduleUnit]bool)
	var stack []*moduleUnit
	var visit func(*moduleUnit) error
	visit = func(u *moduleUnit) error {
		if done[u] {
			return nil
		}
		if active[u] {
			start := slices.Index(stack, u)
			cycle := make([]string, 0, len(stack)-start+1)
			for _, at := range stack[start:] {
				cycle = append(cycle, at.provides)
			}
			return fmt.Errorf("MODULE_CYCLE: %s", strings.Join(append(cycle, u.provides), " -> "))
		}
		active[u] = true
		stack = append(stack, u)
		// 计划中存在同名提供者还不够，导入方必须能通过自己的编译依赖访问它。
		visible := map[*unit]bool{u.source.unit: true}
		u.source.unit.visitCompileDependencies(func(dep *unit) { visible[dep] = true })
		for _, name := range u.requires {
			provider := g.providers[name]
			if provider == nil {
				return fmt.Errorf("MODULE_MISSING: %s imports %q, which has no provider", u.source, name)
			}
			if !visible[provider.source.unit] {
				return fmt.Errorf("MODULE_MISSING: %s imports %q from %s without a visible dependency", u.source, name, provider.source)
			}
			if err := visit(provider); err != nil {
				return err
			}
		}
		stack = stack[:len(stack)-1]
		delete(active, u)
		done[u] = true
		g.order = append(g.order, u)
		return nil
	}
	for _, u := range units {
		if err := visit(u); err != nil {
			return nil, err
		}
	}
	return g, nil
}
