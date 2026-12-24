package model

import (
	"fmt"
	"maps"
	"path"
	"strings"
	"unicode"

	"kaede/internal/platform"
)

// validateTargets 分两遍校验。先收集所有库目标并检查名称冲突，再验证引用，
// 允许目标引用后声明的库。
func validateTargets(m *Manifest, port bool) error {
	names := make(map[string]string, len(m.Targets))
	libraries := make(map[string]bool)
	for i, t := range m.Targets {
		if t.ConsumerTest && (port || t.Kind != "test") {
			return fmt.Errorf("targets.%s.consumer-test is only supported on project test targets", t.Name)
		}
		if !ValidName(t.Name) {
			return fmt.Errorf("targets[%d].name %q is invalid", i, t.Name)
		}
		key := strings.ToLower(t.Name)
		if previous, ok := names[key]; ok {
			return fmt.Errorf("targets[%d].name %q conflicts with %q", i, t.Name, previous)
		}
		names[key] = t.Name
		switch t.Kind {
		case "bin", "test":
		case "staticlib", "sharedlib", "header-only", "lib":
			libraries[t.Name] = true
		default:
			return fmt.Errorf("targets.%s.kind %q is unsupported", t.Name, t.Kind)
		}
	}
	// 只有测试目标能看到开发依赖。合并前复制映射，避免扩大普通目标的依赖范围。
	testDeps := m.Dependencies
	if len(m.DevDependencies) != 0 {
		testDeps = make(map[string]Dependency, len(m.Dependencies)+len(m.DevDependencies))
		maps.Copy(testDeps, m.Dependencies)
		maps.Copy(testDeps, m.DevDependencies)
	}
	abi := m.Package.ABI
	if port {
		abi = m.Port.ABI
	}
	for _, t := range m.Targets {
		prebuilt := port && m.Build.Driver == "prebuilt"
		if err := validatePrebuiltTarget(t, prebuilt); err != nil {
			return fmt.Errorf("targets.%s: %w", t.Name, err)
		}
		if err := ValidateCABI(abi, t); err != nil {
			return err
		}
		deps := m.Dependencies
		if t.Kind == "test" {
			deps = testDeps
		}
		if err := validateTarget(t, deps, libraries, prebuilt); err != nil {
			return fmt.Errorf("targets.%s: %w", t.Name, err)
		}
		if port && m.Build.Driver == "header-only" && t.Kind != "header-only" {
			return fmt.Errorf("targets.%s: the header-only driver requires kind = %q", t.Name, "header-only")
		}
	}
	return nil
}

// validateTarget 依据目标种类和预编译状态检查资源、生成步骤、编译选项与链接依赖的组合。
func validateTarget(t Target, deps map[string]Dependency, libraries map[string]bool, prebuilt bool) error {
	if t.Embedded != nil {
		if prebuilt || t.Kind != "bin" && t.Kind != "test" {
			return fmt.Errorf("embedded assets require a bin or test target")
		}
		if err := t.Embedded.validate(); err != nil {
			return err
		}
	}
	if t.WASI != nil {
		if t.Kind != "bin" && t.Kind != "test" {
			return fmt.Errorf("wasi permissions require bin or test")
		}
		if err := t.WASI.Validate(); err != nil {
			return err
		}
	}
	if err := ValidateTargetExport(t.Export); err != nil {
		return err
	}
	if t.Export != nil && (t.Kind == "bin" || t.Kind == "test") {
		return fmt.Errorf("export metadata requires a library target")
	}
	if t.PCH != "" {
		if t.Kind == "header-only" || prebuilt {
			return fmt.Errorf("pch requires a native target that compiles sources")
		}
		if err := validatePath(t.PCH, false, false); err != nil {
			return fmt.Errorf("pch: %w", err)
		}
		if t.PCH == "." || path.Clean(t.PCH) != t.PCH || strings.ContainsAny(t.PCH, "[]") {
			return fmt.Errorf("pch must name a single package-relative header")
		}
	}
	if err := validateConfigurations(t.Configure); err != nil {
		return err
	}
	if err := validateHeaderMap(t.PublicHeaderMap); err != nil {
		return err
	}
	if err := validateSynthesis(t.Kind, t.Synthesize); err != nil {
		return err
	}
	if err := validateGenerators(t); err != nil {
		return err
	}
	if err := validateConditions(t.When, false); err != nil {
		return fmt.Errorf("when: %w", err)
	}
	if err := validatePaths("sources", t.Sources, true); err != nil {
		return err
	}
	if err := validateAssets(t.Assets); err != nil {
		return err
	}
	if err := validatePaths("exclude", t.Exclude, true); err != nil {
		return err
	}
	if err := validateCompileOptions(t.CStandard, t.DebugInfo); err != nil {
		return err
	}
	if err := validateNativeOptions(t.CXXStandard, t.Optimization, t.Warnings); err != nil {
		return err
	}
	switch t.Visibility {
	case "", "default", "hidden":
	default:
		return fmt.Errorf("visibility %q must be default or hidden", t.Visibility)
	}
	if t.Subsystem != "" && (t.Kind != "bin" || t.Subsystem != "console" && t.Subsystem != "windows") {
		return fmt.Errorf("subsystem must be console or windows on a bin target")
	}
	if err := validatePaths("public-headers", t.PublicHeaders, false); err != nil {
		return err
	}
	if err := validateIncludesAndFlags(t.IncludeDirs, t.Defines, t.PublicDefines, t.SystemLibraries); err != nil {
		return err
	}
	if err := validateTargetDeps(t.Name, t.Dependencies, t.LocalDependencies, deps, libraries); err != nil {
		return err
	}
	// 这里统计声明中可能产生的源码，包含合成单元、生成器输出和各平台分支。
	// 当前平台实际编译哪些文件要等条件求值和文件匹配完成后才能确定。
	sourceCount := len(t.Sources) + len(t.Synthesize)
	for _, generator := range t.Generate {
		for _, output := range generator.Outputs {
			if GeneratedSource(output) {
				sourceCount++
			}
		}
	}
	for i, platform := range t.Platform {
		if err := validatePlatform(t.Name, platform, deps, libraries); err != nil {
			return fmt.Errorf("platform[%d]: %w", i, err)
		}
		sourceCount += len(platform.Sources)
	}
	if t.Kind == "header-only" && sourceCount != 0 {
		return fmt.Errorf("header-only targets cannot have sources")
	}
	if prebuilt && (sourceCount != 0 || len(t.Configure) != 0 || len(t.Generate) != 0) {
		return fmt.Errorf("prebuilt targets cannot compile sources or generate files")
	}
	if t.Kind != "header-only" && sourceCount == 0 && !prebuilt {
		return fmt.Errorf("a target of kind %q requires sources", t.Kind)
	}
	return nil
}

// validatePlatform 要求每个条件分支声明非空的 when，分支内的路径和依赖沿用主体的校验规则。
func validatePlatform(name string, p Platform, deps map[string]Dependency, libraries map[string]bool) error {
	if len(p.When) == 0 {
		return fmt.Errorf("when must specify at least one condition")
	}
	if err := validateConditions(p.When, false); err != nil {
		return fmt.Errorf("when: %w", err)
	}
	if err := validatePaths("sources", p.Sources, true); err != nil {
		return err
	}
	if err := validateAssets(p.Assets); err != nil {
		return err
	}
	if err := validatePaths("exclude", p.Exclude, true); err != nil {
		return err
	}
	if err := validateIncludesAndFlags(p.IncludeDirs, p.Defines, p.PublicDefines, p.SystemLibraries); err != nil {
		return err
	}
	return validateTargetDeps(name, p.Dependencies, p.LocalDependencies, deps, libraries)
}

// validateTargetDeps 解析目标引用的命名边界。表形式只能指向本地库，
// 同名外部依赖、本地自引用和未声明的引用都需要在构建前报错。
func validateTargetDeps(target string, refs []string, local map[string]bool, deps map[string]Dependency, libraries map[string]bool) error {
	if err := validateNames(refs); err != nil {
		return fmt.Errorf("dependencies: %w", err)
	}
	for _, ref := range refs {
		_, external := deps[ref]
		if _, table := local[ref]; table && !libraries[ref] {
			return fmt.Errorf("dependencies: table for %q must name a library in the same package", ref)
		}
		if libraries[ref] && external {
			return fmt.Errorf("dependencies: %q matches a local library and a package dependency", ref)
		}
		if libraries[ref] && ref == target {
			return fmt.Errorf("dependencies: target %q cannot link itself", ref)
		}
		if !libraries[ref] && !external {
			return fmt.Errorf("dependencies: %q is not a library target or package dependency", ref)
		}
	}
	return nil
}

// validateAssets 逐项校验分发资源，在错误中保留清单数组下标。
func validateAssets(assets []Asset) error {
	for i, asset := range assets {
		if err := asset.Validate(); err != nil {
			return fmt.Errorf("assets[%d]: %w", i, err)
		}
	}
	return nil
}

// validatePaths 将同一字段的路径按统一规则检查，调用方决定是否接受文件匹配模式。
func validatePaths(field string, paths []string, glob bool) error {
	for i, p := range paths {
		if err := validatePath(p, glob, false); err != nil {
			return fmt.Errorf("%s[%d]: %w", field, i, err)
		}
	}
	return nil
}

// validateIncludesAndFlags 校验包含目录及宏，并按平台层认可的系统库语法检查链接输入。
func validateIncludesAndFlags(includes, defines, publicDefines, libraries []string) error {
	if err := validatePaths("includes", includes, false); err != nil {
		return err
	}
	if err := validateDefines("defines", defines); err != nil {
		return err
	}
	if err := validateDefines("public-defines", publicDefines); err != nil {
		return err
	}
	for i, library := range libraries {
		if _, ok := platform.ParseSystemLibrary(library); !ok {
			return fmt.Errorf("system-libraries[%d]: invalid library name %q", i, library)
		}
	}
	return nil
}

// validateDefines 只把首个等号之前的部分当作宏名，值可以包含等号，但整项不能带控制字符。
func validateDefines(field string, defines []string) error {
	for i, define := range defines {
		name, _, _ := strings.Cut(define, "=")
		if !macroName.MatchString(name) || strings.ContainsFunc(define, unicode.IsControl) {
			return fmt.Errorf("%s[%d]: invalid preprocessor definition %q", field, i, define)
		}
	}
	return nil
}
