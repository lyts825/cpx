package model

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Generator 描述一个目标内的生成步骤。Inputs 和 Outputs 列出文件边界，
// DependsOn 列出需要先执行的其他生成器。
type Generator struct {
	Name      string            `toml:"name"`
	Kind      string            `toml:"kind"`
	Inputs    []string          `toml:"inputs"`
	Outputs   []string          `toml:"outputs"`
	DependsOn []string          `toml:"depends-on,omitempty"`
	Public    bool              `toml:"public,omitempty"`
	Symbol    string            `toml:"symbol,omitempty"`
	Variables map[string]string `toml:"variables,omitempty"`
	Module    string            `toml:"module,omitempty"`
	Tool      string            `toml:"tool,omitempty"`
	Args      []string          `toml:"args,omitempty"`
}

// generatorIdentifier 约束嵌入资源的符号名和生成器变量名，
// 避免在生成源码时把任意文本当成标识符。
var generatorIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// GeneratorArgument 只识别独占整个参数的输入或输出引用。这里检查引用语法和路径，
// 文件是否属于该生成器的声明集合由 validateGenerator 核对。
func GeneratorArgument(arg string) (kind, name string, reference bool) {
	if !strings.HasPrefix(arg, "${") || !strings.HasSuffix(arg, "}") {
		return "", "", false
	}
	kind, name, ok := strings.Cut(arg[2:len(arg)-1], ":")
	return kind, name, ok && (kind == "input" || kind == "output") && validateGeneratedPath(name) == nil
}

// GeneratedHeader 判断输出能否用作头文件，公开生成结果时也使用这份扩展名列表。
func GeneratedHeader(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".h", ".hh", ".hpp", ".hxx", ".h++", ".inc", ".inl":
		return true
	}
	return false
}

// GeneratedSource 标识应计入编译单元的生成文件，包括汇编源码和 C++ 模块接口。
func GeneratedSource(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".c", ".cc", ".cpp", ".cxx", ".c++", ".cp", ".s", ".cppm", ".ixx", ".mpp":
		return true
	}
	return false
}

// OrderGenerators 按依赖关系先排生产者，再排使用方。从清单顺序依次访问各项，
// 避免映射遍历顺序影响彼此独立的步骤。
func OrderGenerators(generators []Generator) ([]Generator, error) {
	byName := make(map[string]Generator, len(generators))
	for _, generator := range generators {
		if _, duplicate := byName[generator.Name]; duplicate || !ValidName(generator.Name) {
			return nil, fmt.Errorf("invalid or repeated generator name %q", generator.Name)
		}
		byName[generator.Name] = generator
	}
	state := make(map[string]uint8, len(generators))
	ordered := make([]Generator, 0, len(generators))
	var visit func(string) error
	visit = func(name string) error {
		generator, exists := byName[name]
		if !exists {
			return fmt.Errorf("unknown generator %q", name)
		}
		// 未访问的状态为 0。再次遇到访问中的节点表示出现环，已排入结果的共享依赖无需重复处理。
		switch state[name] {
		case 1:
			return fmt.Errorf("generator dependency cycle at %q", name)
		case 2:
			return nil
		}
		state[name] = 1
		for _, dependency := range generator.DependsOn {
			if err := visit(dependency); err != nil {
				return fmt.Errorf("generator %q depends on %q: %w", name, dependency, err)
			}
		}
		state[name] = 2
		ordered = append(ordered, generator)
		return nil
	}
	for _, generator := range generators {
		if err := visit(generator.Name); err != nil {
			return nil, err
		}
	}
	return ordered, nil
}

// generatorPath 同时保留声明时的准确拼写和生产者，便于从输入追溯必需的依赖边。
type generatorPath struct{ name, owner string }

// validateGenerators 先检查依赖图，再为生成文件和目录登记名称。
// 输出不得与其他生成器、公开头别名或配置头同名。
func validateGenerators(target Target) error {
	if len(target.Generate) == 0 {
		return nil
	}
	if _, err := OrderGenerators(target.Generate); err != nil {
		return err
	}
	outputs := make(map[string]generatorPath)
	directories := make(map[string]string)
	paths := make(map[string]bool)
	for name := range target.PublicHeaderMap {
		paths[strings.ToLower(name)] = true
	}
	for _, config := range target.Configure {
		paths[strings.ToLower(config.Header)] = true
	}
	for _, generator := range target.Generate {
		if err := validateGenerator(generator); err != nil {
			return fmt.Errorf("generate.%s: %w", generator.Name, err)
		}
		for _, output := range generator.Outputs {
			key := strings.ToLower(output)
			if _, found := outputs[key]; found || paths[key] {
				return fmt.Errorf("generate.%s: output %q conflicts with another generated file", generator.Name, output)
			}
			if directory := directories[key]; directory != "" {
				return fmt.Errorf("generate.%s: output %q conflicts with generated directory %q", generator.Name, output, directory)
			}
			for dir := path.Dir(output); dir != "."; dir = path.Dir(dir) {
				key := strings.ToLower(dir)
				if file, found := outputs[key]; found {
					return fmt.Errorf("generate.%s: output %q has another generated file %q as a parent", generator.Name, output, file.name)
				}
				if previous := directories[key]; previous != "" && previous != dir {
					return fmt.Errorf("generate.%s: generated directory %q conflicts with %q", generator.Name, dir, previous)
				}
				directories[key] = dir
			}
			outputs[key] = generatorPath{name: output, owner: generator.Name}
		}
	}
	// 等所有输出登记完再检查使用方，允许引用后声明的生产者。
	// 输入必须逐字匹配输出，且使用方需要显式声明对生产者的依赖。
	for _, generator := range target.Generate {
		for _, input := range generator.Inputs {
			if output, found := outputs[strings.ToLower(input)]; found &&
				(input != output.name || !slices.Contains(generator.DependsOn, output.owner)) {
				return fmt.Errorf("generate.%s: input %q must name the exact %q output and declare depends-on = [%q]", generator.Name, input, output.name, output.owner)
			}
		}
	}
	return nil
}

// validateGenerator 校验单个生成器的文件集合和专属选项。公开输出限于头文件，
// 内置转换要求单输入单输出，外部工具还需标明模块或构建依赖。
func validateGenerator(g Generator) error {
	if len(g.Outputs) == 0 {
		return fmt.Errorf("outputs must declare at least one file")
	}
	if err := validateNames(g.DependsOn); err != nil {
		return fmt.Errorf("depends-on: %w", err)
	}
	for _, group := range []struct {
		name  string
		paths []string
	}{{"inputs", g.Inputs}, {"outputs", g.Outputs}} {
		seen := make(map[string]bool, len(group.paths))
		for _, name := range group.paths {
			if err := validateGeneratedPath(name); err != nil {
				return fmt.Errorf("%s: %w", group.name, err)
			}
			key := strings.ToLower(name)
			if seen[key] {
				return fmt.Errorf("%s: repeated path %q", group.name, name)
			}
			seen[key] = true
		}
	}
	for _, output := range g.Outputs {
		if g.Public && !GeneratedHeader(output) {
			return fmt.Errorf("public outputs must be headers, got %q", output)
		}
	}
	if g.Kind != "embed" && g.Symbol != "" || g.Kind != "template" && g.Variables != nil ||
		g.Kind != "wasi" && g.Module != "" || g.Kind != "wasi" && g.Kind != "tool" && (g.Tool != "" || g.Args != nil) {
		return fmt.Errorf("generator contains fields for a different kind")
	}
	switch g.Kind {
	case "embed", "template":
		if len(g.Inputs) != 1 || len(g.Outputs) != 1 {
			return fmt.Errorf("%s requires exactly one input and one output", g.Kind)
		}
		if g.Kind == "embed" && (!generatorIdentifier.MatchString(g.Symbol) || !GeneratedHeader(g.Outputs[0])) {
			return fmt.Errorf("embed requires a C identifier symbol and a header output")
		}
		for _, key := range sortedKeys(g.Variables) {
			if !generatorIdentifier.MatchString(key) || strings.ContainsRune(g.Variables[key], 0) ||
				slices.Contains([]string{"PACKAGE_NAME", "PACKAGE_VERSION", "TARGET", "PROFILE"}, key) {
				return fmt.Errorf("invalid or reserved template variable %q", key)
			}
		}
	case "wasi":
		if validateGeneratedPath(g.Module) != nil || strings.ToLower(path.Ext(g.Module)) != ".wasm" || g.Tool != "" && !ValidName(g.Tool) {
			return fmt.Errorf("wasi requires a portable .wasm module and an optional build dependency alias as tool")
		}
	case "tool":
		alias, bin, ok := strings.Cut(g.Tool, "/")
		if !ok || !ValidName(alias) || !ValidName(bin) {
			return fmt.Errorf("tool requires a build-dependency alias and binary target as alias/target")
		}
	default:
		return fmt.Errorf("unsupported generator kind %q", g.Kind)
	}
	// 普通参数原样保留。包含占位符时只接受已声明的文件引用，不能把路径嵌进任意文本。
	for _, arg := range g.Args {
		if strings.ContainsAny(arg, "\x00\r\n") {
			return fmt.Errorf("args must not contain NUL or a newline")
		}
		if !strings.Contains(arg, "${") {
			continue
		}
		kind, name, ref := GeneratorArgument(arg)
		if !ref || kind == "input" && !slices.Contains(g.Inputs, name) || kind == "output" && !slices.Contains(g.Outputs, name) {
			return fmt.Errorf("invalid or undeclared file argument %q", arg)
		}
	}
	return nil
}
