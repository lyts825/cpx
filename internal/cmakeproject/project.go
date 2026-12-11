package cmakeproject

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"cpx/internal/model"
)

type project struct {
	ctx                   context.Context
	root, name, buildType string
	targets               map[string]*target
	order                 []*target
	aliases               map[string]string
	cache                 map[string]string
	active                map[string]bool
	remaining             int
}

// Load evaluates local project files and builds an in-memory manifest. The
// caller supplies the target and profile used for native compilation.
func Load(ctx context.Context, root, targetTriple, profile string, definitions map[string]string) ([]model.Graph, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	buildType, ok := map[string]string{"debug": "Debug", "release": "Release"}[profile]
	if !ok {
		return nil, fmt.Errorf("CMAKE_UNSUPPORTED: 配置 %q 可选 debug 或 release", profile)
	}
	p := project{ctx: ctx, root: root, buildType: buildType, targets: map[string]*target{}, aliases: map[string]string{},
		cache: map[string]string{}, active: map[string]bool{}, remaining: 50000}
	for key, value := range definitions {
		if err := writableVariable(key); err != nil {
			return nil, fmt.Errorf("CMAKE_UNSUPPORTED: -D%s: %w", key, err)
		}
		if strings.HasSuffix(key, "_EXTENSIONS") && strings.HasPrefix(key, "CMAKE_") && truth(value) {
			return nil, fmt.Errorf("CMAKE_UNSUPPORTED: GNU 扩展模式 %s", key)
		}
		p.cache[key] = value
	}
	if v, exists := p.cache["CMAKE_BUILD_TYPE"]; exists && !strings.EqualFold(v, buildType) {
		return nil, fmt.Errorf("CMAKE_UNSUPPORTED: 用 --profile 选择构建配置（-DCMAKE_BUILD_TYPE=%s）", v)
	}
	p.cache["CMAKE_BUILD_TYPE"] = buildType
	scope := map[string]string{"CMAKE_SOURCE_DIR": filepath.ToSlash(root), "PROJECT_SOURCE_DIR": filepath.ToSlash(root)}
	switch model.OSForTarget(targetTriple) {
	case "windows":
		scope["WIN32"], scope["CMAKE_SYSTEM_NAME"] = "1", "Windows"
	case "linux":
		scope["UNIX"], scope["CMAKE_SYSTEM_NAME"] = "1", "Linux"
	case "macos":
		scope["UNIX"], scope["APPLE"], scope["CMAKE_SYSTEM_NAME"] = "1", "1", "Darwin"
	}
	entry := command{file: filepath.Join(root, "CMakeLists.txt"), line: 1, name: "project"}
	file, err := p.path(entry, root, "CMakeLists.txt", false)
	if err != nil {
		return nil, err
	}
	if err := p.read(file, root, scope, 0); err != nil {
		return nil, err
	}
	if p.name == "" {
		p.name = "cmake-project"
	}
	return p.graphs(targetTriple)
}

func (p *project) read(file, source string, scope map[string]string, depth int) error {
	if depth > 64 || p.active[file] {
		return fmt.Errorf("CMAKE_INVALID: %s: CMake 文件递归过深或循环引用", file)
	}
	p.active[file] = true
	defer delete(p.active, file)
	f, err := os.Open(file)
	if err != nil {
		return fmt.Errorf("CMAKE_INVALID: %w", err)
	}
	const maxListFile = 2 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxListFile+1))
	_ = f.Close()
	if err != nil {
		return fmt.Errorf("CMAKE_INVALID: %w", err)
	}
	if len(data) > maxListFile || !utf8.Valid(data) {
		return fmt.Errorf("CMAKE_INVALID: %s: 文件应为 2 MiB 以内的 UTF-8 文本", file)
	}
	commands, err := parse(file, string(data))
	if err != nil {
		return err
	}
	if len(commands) > p.remaining {
		return fmt.Errorf("CMAKE_UNSUPPORTED: %s: 超出 CMake 命令数量上限", file)
	}
	p.remaining -= len(commands)
	// Includes share the caller's variable scope, but the current file changes.
	for k, value := range map[string]string{"CMAKE_CURRENT_LIST_FILE": file, "CMAKE_CURRENT_LIST_DIR": filepath.Dir(file), "CMAKE_CURRENT_SOURCE_DIR": source} {
		old, present := scope[k]
		scope[k] = filepath.ToSlash(value)
		defer func() {
			if present {
				scope[k] = old
			} else {
				delete(scope, k)
			}
		}()
	}
	var stack []conditional
	for _, c := range commands {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		switch c.name {
		case "if", "elseif", "else", "endif":
			stack, err = p.condition(c, stack, scope)
		default:
			if active(stack) {
				err = p.execute(c, source, scope, depth)
			}
		}
		if err != nil {
			return err
		}
	}
	if len(stack) != 0 {
		return stack[len(stack)-1].start.invalid("缺少 endif()")
	}
	return nil
}

func (p *project) lookup(scope map[string]string, key string) (string, bool) {
	if value, ok := scope[key]; ok {
		return value, true
	}
	value, ok := p.cache[key]
	return value, ok
}

func (p *project) expand(c command, scope map[string]string) ([]argument, error) {
	const maxArguments = 10000
	var results []argument
	for _, arg := range c.args {
		if len(results) >= maxArguments {
			return nil, c.unsupported("参数过多")
		}
		if arg.kind == '[' {
			results = append(results, arg)
			continue
		}
		text := arg.text
		if strings.Contains(text, "$ENV{") || strings.Contains(text, "$CACHE{") {
			return nil, c.unsupported("环境变量和显式缓存引用")
		}
		var value strings.Builder
		for {
			before, rest, found := strings.Cut(text, "${")
			value.WriteString(before)
			if !found {
				break
			}
			key, after, ok := strings.Cut(rest, "}")
			if !ok || !variableName(key) {
				return nil, c.unsupported("无法展开变量引用 %q", rest)
			}
			v, found := p.lookup(scope, key)
			if !found && strings.HasPrefix(key, "CMAKE_") {
				return nil, c.unsupported("内置变量 %s", key)
			}
			value.WriteString(v)
			if value.Len() > 2<<20 {
				return nil, c.unsupported("变量展开结果过长")
			}
			text = after
		}
		v := value.String()
		if len(v) > 2<<20 {
			return nil, c.unsupported("变量展开结果过长")
		}
		if arg.kind == '"' {
			results = append(results, argument{unescape(v), '"'})
			continue
		}
		for part := range strings.SplitSeq(v, ";") {
			if part != "" {
				results = append(results, argument{unescape(part), 0})
			}
			if len(results) > maxArguments {
				return nil, c.unsupported("参数过多")
			}
		}
	}
	return results, nil
}

func unescape(s string) string {
	s = strings.ReplaceAll(s, string(escapedSemicolon), ";")
	return strings.ReplaceAll(s, string(escapedDollar), "$")
}

func variableName(key string) bool {
	if key == "" {
		return false
	}
	for i := range len(key) {
		if !identifierByte(key[i], i == 0) {
			return false
		}
	}
	return true
}

func writableVariable(key string) error {
	if !variableName(key) {
		return fmt.Errorf("变量名 %q 无效", key)
	}
	if strings.HasPrefix(key, "CMAKE_") {
		switch key {
		case "CMAKE_BUILD_TYPE", "CMAKE_C_STANDARD", "CMAKE_CXX_STANDARD", "CMAKE_C_STANDARD_REQUIRED", "CMAKE_CXX_STANDARD_REQUIRED":
		case "CMAKE_C_EXTENSIONS", "CMAKE_CXX_EXTENSIONS":
		default:
			return fmt.Errorf("内置变量 %s", key)
		}
	}
	return nil
}

func (p *project) execute(c command, source string, scope map[string]string, depth int) error {
	args, err := p.expand(c, scope)
	if err != nil {
		return err
	}
	values := make([]string, len(args))
	for i, a := range args {
		values[i] = a.text
	}
	switch c.name {
	case "cmake_minimum_required":
		if len(values) < 2 || len(values) > 3 || values[0] != "VERSION" || len(values) == 3 && values[2] != "FATAL_ERROR" {
			return c.invalid("预期 VERSION <版本>")
		}
		return nil
	case "project":
		return p.nameProject(c, source, values, scope)
	case "set", "option":
		return p.setVariable(c, values, scope)
	case "message":
		if len(values) != 0 && (values[0] == "FATAL_ERROR" || values[0] == "SEND_ERROR") {
			return c.invalid("%s", strings.Join(values[1:], ""))
		}
		return nil
	case "add_subdirectory", "include":
		if len(values) != 1 {
			return c.unsupported("仅支持一个项目内路径参数")
		}
		if c.name == "add_subdirectory" {
			dir, err := p.path(c, source, values[0], true)
			if err != nil {
				return err
			}
			file, err := p.path(c, dir, "CMakeLists.txt", false)
			if err != nil {
				return err
			}
			return p.read(file, dir, maps.Clone(scope), depth+1)
		}
		file, err := p.path(c, filepath.Dir(c.file), values[0], false)
		if err != nil {
			return err
		}
		return p.read(file, source, scope, depth+1)
	case "add_executable", "add_library":
		return p.addTarget(c, source, values, scope)
	case "target_sources", "target_include_directories", "target_compile_definitions", "target_compile_features", "target_link_libraries":
		return p.targetCommand(c, source, values)
	default:
		return c.unsupported("命令")
	}
}

func (p *project) nameProject(c command, source string, args []string, scope map[string]string) error {
	if len(args) == 0 || !model.ValidName(args[0]) {
		return c.invalid("需要可移植的项目名")
	}
	name := args[0]
	if source == p.root {
		p.name = name
		scope["CMAKE_PROJECT_NAME"] = name
	}
	scope["PROJECT_NAME"] = name
	scope["PROJECT_SOURCE_DIR"] = filepath.ToSlash(source)
	scope[name+"_SOURCE_DIR"] = filepath.ToSlash(source)
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "LANGUAGES":
		case "C", "CXX":
		case "VERSION", "DESCRIPTION", "HOMEPAGE_URL":
			if i+1 >= len(args) {
				return c.invalid("%s 缺少参数", args[i])
			}
			if args[i] == "VERSION" {
				scope["PROJECT_VERSION"] = args[i+1]
				scope[name+"_VERSION"] = args[i+1]
			}
			i++
		default:
			return c.unsupported("项目语言或关键字 %q", args[i])
		}
	}
	return nil
}

func (p *project) setVariable(c command, args []string, scope map[string]string) error {
	if len(args) == 0 {
		return c.invalid("需要变量名")
	}
	key := args[0]
	if err := writableVariable(key); err != nil {
		return c.unsupported("%s", err)
	}
	if c.name == "option" {
		if len(args) < 2 || len(args) > 3 {
			return c.invalid("预期变量名、说明和可选默认值")
		}
		if _, exists := p.lookup(scope, key); !exists {
			p.cache[key] = "OFF"
			if len(args) == 3 && truth(args[2]) {
				p.cache[key] = "ON"
			}
		}
		return nil
	}
	value := strings.Join(args[1:], ";")
	for _, arg := range args[1:] {
		if arg == "CACHE" || arg == "PARENT_SCOPE" {
			return c.unsupported("set(%s) 的 %s 参数", key, arg)
		}
	}
	if key == "CMAKE_BUILD_TYPE" && !strings.EqualFold(value, p.buildType) {
		return c.unsupported("用 --profile 选择 CMAKE_BUILD_TYPE")
	}
	if strings.HasSuffix(key, "_EXTENSIONS") && strings.HasPrefix(key, "CMAKE_") && truth(value) {
		return c.unsupported("GNU 扩展模式 %s", key)
	}
	if len(args) == 1 {
		delete(scope, key)
	} else {
		scope[key] = value
	}
	return nil
}

func (p *project) path(c command, dir, name string, directory bool) (string, error) {
	if name == "" || strings.ContainsAny(name, "*?[;\x00") || strings.Contains(name, "$<") {
		return "", c.unsupported("路径 %q", name)
	}
	file := filepath.FromSlash(name)
	if !filepath.IsAbs(file) {
		file = filepath.Join(dir, file)
	}
	file, err := filepath.EvalSymlinks(file)
	if err != nil {
		return "", c.invalid("%s", err)
	}
	rel, err := filepath.Rel(p.root, file)
	if err != nil || !filepath.IsLocal(rel) {
		return "", c.unsupported("项目外路径 %q", name)
	}
	info, err := os.Stat(file)
	if err != nil {
		return "", c.invalid("%s", err)
	}
	if directory && !info.IsDir() || !directory && !info.Mode().IsRegular() {
		return "", c.invalid("路径类型不符 %q", name)
	}
	return file, nil
}

func truth(value string) bool {
	switch strings.ToUpper(value) {
	case "", "0", "FALSE", "OFF", "NO", "N", "IGNORE", "NOTFOUND":
		return false
	}
	if n, err := strconv.ParseFloat(value, 64); err == nil {
		return n != 0
	}
	return !strings.HasSuffix(value, "-NOTFOUND")
}
