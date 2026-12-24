package resolve

import (
	"bytes"
	"fmt"
	"maps"
	"path/filepath"
	"strconv"
	"strings"

	"kaede/internal/model"
	"kaede/internal/registry"
	"github.com/Masterminds/semver/v3"
	"github.com/pelletier/go-toml/v2/unstable"
)

// DependencyOptions 描述一次依赖编辑的成员、来源和启用方式。Dev 选择开发依赖表，
// Update 要求原声明已存在。
type DependencyOptions struct {
	Package, Path    string
	Public, Optional bool
	Features         []string
	When             map[string]string
	Dev, Update      bool
}

// addToManifest 按默认选项生成添加单个依赖后的清单字节，写盘交给工作区事务。
func addToManifest(data []byte, store *registry.Store, spec string) ([]byte, error) {
	return addManifestDependencies(data, store, []string{spec}, DependencyOptions{})
}

// dependencySpec 保留解析出的名称、注册表和约束。
// versioned 区分用户显式写出的范围与临时补入的通配符。
type dependencySpec struct {
	name, source, version string
	versioned             bool
}

// splitDependencySpec 优先按 @ 分隔名称和范围，也接受直接跟在包名后的比较符。
// 将双等号和兼容版本运算符转成版本解析器支持的形式。
func splitDependencySpec(spec string) (name, rangeText string, versioned bool) {
	if n, r, ok := strings.Cut(spec, "@"); ok {
		return n, r, true
	}
	for i := 0; i < len(spec); i++ {
		switch spec[i] {
		case '>', '<', '=', '^', '~', '!':
			r := spec[i:]
			if strings.HasPrefix(r, "==") {
				r = "=" + strings.TrimPrefix(r, "==")
			} else if strings.HasPrefix(r, "~=") {
				r = "~" + strings.TrimPrefix(r, "~=")
			}
			return spec[:i], r, true
		}
	}
	return spec, "", false
}

// parseDependencySpec 分离可选的注册表前缀并检查版本表达式。
// 没有写版本时，注册表请求先用通配符求解，路径请求保留空约束。
func parseDependencySpec(spec, path string) (dependencySpec, error) {
	name, rangeText, versioned := splitDependencySpec(spec)
	source, packageText, qualified := strings.Cut(name, "/")
	if qualified {
		name = packageText
	} else {
		source = ""
	}
	if !model.ValidName(name) || qualified && !model.ValidName(source) {
		return dependencySpec{}, fmt.Errorf("MANIFEST_INVALID: invalid package specification %q; expected [registry/]pkg[@constraint]", spec)
	}
	if !versioned && path == "" {
		rangeText = "*"
	}
	if versioned {
		if _, err := semver.NewConstraint(rangeText); err != nil || rangeText == "" {
			return dependencySpec{}, fmt.Errorf("MANIFEST_INVALID: invalid version constraint %q", rangeText)
		}
	}
	if path != "" && qualified {
		return dependencySpec{}, fmt.Errorf("USAGE: --path cannot be combined with a registry-qualified dependency")
	}
	return dependencySpec{name: name, source: source, version: rangeText, versioned: versioned}, nil
}

// addManifestDependencies 用指定选项生成批量编辑结果，供不需要进一步推断版本的调用方使用。
func addManifestDependencies(data []byte, store *registry.Store, specs []string, opt DependencyOptions) ([]byte, error) {
	result, _, err := prepareDependencyAdd(data, store, specs, opt, nil)
	return result, err
}

// DependencyEntry 保存补全注册表和推断版本前的声明。
// automatic 标记首次添加且需要推断约束的条目。
type DependencyEntry struct {
	Name      string
	Value     model.Dependency
	automatic bool
}

// PrepareDependencyEdits 为工程与内联脚本共用同一套编辑规则。只构造待写入的声明，
// 原依赖表保持不变，便于后续校验失败时放弃整批修改。
func PrepareDependencyEdits(group map[string]model.Dependency, specs []string, opt DependencyOptions) ([]DependencyEntry, error) {
	if err := model.ValidateWhen(opt.When); err != nil {
		return nil, fmt.Errorf("USAGE: --when: %w", err)
	}
	if opt.Dev && opt.Public {
		return nil, fmt.Errorf("USAGE: --dev dependencies are private")
	}
	for _, feature := range opt.Features {
		if !model.ValidName(feature) {
			return nil, fmt.Errorf("USAGE: invalid dependency feature %q", feature)
		}
	}
	declared := DependencyNames(group)
	entries := make([]DependencyEntry, 0, len(specs))
	requested := make(map[string]bool, len(specs))
	for _, spec := range specs {
		dependency, err := parseDependencySpec(spec, opt.Path)
		if err != nil {
			return nil, err
		}
		key := strings.ToLower(dependency.name)
		if requested[key] {
			return nil, fmt.Errorf("USAGE: dependency %q is requested more than once", dependency.name)
		}
		requested[key] = true
		name := dependency.name
		value := model.Dependency{Registry: dependency.source, Version: dependency.version, Path: opt.Path}
		existing := declared[key]
		if opt.Update && existing == "" {
			return nil, fmt.Errorf("MANIFEST_INVALID: dependency %q is not declared in [%s]", name, dependencyTable(opt.Dev))
		}
		if existing != "" {
			name = existing
			value, err = updateDependency(group[name], dependency, opt)
			if err != nil {
				return nil, err
			}
		}
		// 显式给出的特性列表整体替换，条件则按键合并。公开和可选开关未指定时保留已有值。
		if opt.Features != nil {
			value.Features = opt.Features
		}
		if len(opt.When) != 0 {
			merged := make(map[string]string)
			maps.Copy(merged, value.When)
			maps.Copy(merged, opt.When)
			value.When = merged
		}
		value.Public = value.Public || opt.Public
		value.Optional = value.Optional || opt.Optional
		entries = append(entries, DependencyEntry{
			Name: name, Value: value, automatic: existing == "" && value.Path == "" && !dependency.versioned,
		})
	}
	return entries, nil
}

// prepareDependencyAdd 在内存中准备新增与替换操作。
// 仅在新声明和根覆盖都未提供来源时读取默认注册表，
// 同时返回求解后仍需回填版本下限的依赖名。
func prepareDependencyAdd(data []byte, store *registry.Store, specs []string, opt DependencyOptions, overrides map[string]model.Dependency) ([]byte, map[string]bool, error) {
	m, err := model.ParseManifest(data)
	if err != nil {
		return nil, nil, err
	}
	if m.Package.Name == "" {
		return nil, nil, fmt.Errorf("MANIFEST_INVALID: kaede add requires a named package")
	}
	group := dependencyGroup(m, opt.Dev)
	field := dependencyTable(opt.Dev)
	entries, err := PrepareDependencyEdits(group, specs, opt)
	if err != nil {
		return nil, nil, err
	}
	replace := make(map[string]bool)
	automatic := make(map[string]bool)
	var fallbackSource string
	for i := range entries {
		name, value := entries[i].Name, &entries[i].Value
		if _, exists := group[name]; exists {
			replace[name] = true
			continue
		}
		override := overrides[name]
		if value.Registry == "" && value.Path == "" && override.Registry == "" && override.Path == "" {
			if fallbackSource == "" {
				fallbackSource, err = store.DefaultSource()
				if err != nil {
					return nil, nil, err
				}
			}
			value.Registry = fallbackSource
		}
		if entries[i].automatic {
			automatic[name] = true
		}
	}
	if len(replace) != 0 {
		data, err = removeDependencyDeclarations(data, field, replace)
		if err != nil {
			return nil, nil, err
		}
	}
	result, err := insertManifestDependencies(data, field, entries)
	return result, automatic, err
}

// updateDependency 从已有值开始更新。更换来源时清除旧位置和摘要，
// 继承项只能从工作区根修改来源及约束，SDK 前缀不能再指定版本。
func updateDependency(value model.Dependency, requested dependencySpec, opt DependencyOptions) (model.Dependency, error) {
	if value.Workspace && (requested.versioned || requested.source != "" || opt.Path != "") {
		return value, fmt.Errorf("USAGE: dependency %q inherits its source and constraint from [workspace.dependencies]", requested.name)
	}
	if requested.source != "" {
		value.Registry, value.Path = requested.source, ""
		value.Prefix = ""
		value.URL, value.SHA256, value.Port = "", "", ""
	}
	if opt.Path != "" {
		value.Registry, value.Path = "", opt.Path
		value.Prefix = ""
		value.URL, value.SHA256, value.Port = "", "", ""
	}
	if requested.versioned {
		if value.Prefix != "" {
			return value, fmt.Errorf("USAGE: dependency %q uses an SDK prefix and cannot specify a version", requested.name)
		}
		value.Version = requested.version
	}
	return value, nil
}

// dependencyFields 按固定字段顺序序列化单个依赖。路径统一使用斜杠，条件键排序，
// 显式空的特性列表和条件表也要保留。
func dependencyFields(dep model.Dependency) []string {
	var fields []string
	if dep.Workspace {
		fields = append(fields, "workspace = true")
	}
	if dep.Path != "" {
		fields = append(fields, "path = "+strconv.Quote(filepath.ToSlash(dep.Path)))
	}
	if dep.Prefix != "" {
		fields = append(fields, "prefix = "+strconv.Quote(filepath.ToSlash(dep.Prefix)))
	}
	if dep.URL != "" {
		fields = append(fields, "url = "+strconv.Quote(dep.URL), "sha256 = "+strconv.Quote(dep.SHA256))
		if dep.Port != "" {
			fields = append(fields, "port = "+strconv.Quote(dep.Port))
		}
	}
	if dep.Registry != "" {
		fields = append(fields, "registry = "+strconv.Quote(dep.Registry))
	}
	if dep.Version != "" {
		fields = append(fields, "version = "+strconv.Quote(dep.Version))
	}
	if dep.Public {
		fields = append(fields, "public = true")
	}
	if dep.Optional {
		fields = append(fields, "optional = true")
	}
	if dep.WholeArchive {
		fields = append(fields, "whole-archive = true")
	}
	if dep.Features != nil {
		features := make([]string, len(dep.Features))
		for i, feature := range dep.Features {
			features[i] = strconv.Quote(feature)
		}
		fields = append(fields, "features = ["+strings.Join(features, ", ")+"]")
	}
	if len(dep.Components) != 0 {
		components := make([]string, len(dep.Components))
		for i, component := range dep.Components {
			components[i] = strconv.Quote(component)
		}
		fields = append(fields, "components = ["+strings.Join(components, ", ")+"]")
	}
	if dep.When != nil {
		conditions := make([]string, 0, len(dep.When))
		for _, key := range sortedKeys(dep.When) {
			conditions = append(conditions, strconv.Quote(key)+" = "+strconv.Quote(dep.When[key]))
		}
		fields = append(fields, "when = { "+strings.Join(conditions, ", ")+" }")
	}
	return fields
}

// formatTOMLKey 仅在符合 TOML 裸键语法时省略引号，防止带点号的包名被解释成嵌套键。
func formatTOMLKey(name string) string {
	if len(name) == 0 {
		return strconv.Quote(name)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return strconv.Quote(name)
		}
	}
	return name
}

// nodeEndOffset 递归取语法节点和子节点的最远字节位置，覆盖跨行值的实际内容。
func nodeEndOffset(node *unstable.Node) int {
	end := int(node.Raw.Offset) + int(node.Raw.Length)
	children := node.Children()
	for children.Next() {
		if childEnd := nodeEndOffset(children.Node()); childEnd > end {
			end = childEnd
		}
	}
	return end
}

// lineEndOffset 将字节位置推进到所在行末尾，保留行内注释，文件末尾没有换行时返回总长度。
func lineEndOffset(data []byte, offset int) int {
	if offset < 0 {
		offset = 0
	}
	if offset > len(data) {
		return len(data)
	}
	if idx := bytes.IndexByte(data[offset:], '\n'); idx >= 0 {
		return offset + idx + 1
	}
	return len(data)
}

// FormatDependency 以一行 TOML 内联表写出依赖，项目清单和内联脚本共用相同格式。
func FormatDependency(name string, value model.Dependency) string {
	return formatTOMLKey(name) + " = { " + strings.Join(dependencyFields(value), ", ") + " }"
}

// insertManifestDependencies 按原清单使用的表、内联表或点分键定位插入点。
// 只拼接新增内容和未改动的原始字节，找不到已有声明位置时才追加新表。
func insertManifestDependencies(data []byte, field string, dependencies []DependencyEntry) ([]byte, error) {
	nl := manifestNewline(data)
	var parser unstable.Parser
	parser.Reset(data)
	inRoot := true
	inTargetTable := false
	foundTargetTable := false
	tableInsertAt := -1
	dottedInsertAt := -1
	for parser.NextExpression() {
		node := parser.Expression()
		switch node.Kind {
		case unstable.Table, unstable.ArrayTable:
			inRoot = false
			if inTargetTable {
				inTargetTable = false
			}
			if node.Kind == unstable.Table {
				keys := tomlKeys(node)
				if len(keys) == 1 && keys[0] == field {
					inTargetTable = true
					foundTargetTable = true
					tableInsertAt = lineEndOffset(data, nodeEndOffset(node))
				}
			}
		case unstable.KeyValue:
			if inRoot {
				keys := tomlKeys(node)
				if len(keys) == 1 && keys[0] == field {
					table := node.Value()
					if table.Kind != unstable.InlineTable {
						return nil, fmt.Errorf("MANIFEST_INVALID: %s must be a TOML table", field)
					}
					// 内联表只能在已有花括号内扩充。根据是否已有字段决定是否需要逗号分隔。
					at := int(table.Raw.Offset) + 1
					entries := make([]string, 0, len(dependencies))
					for _, dependency := range dependencies {
						entries = append(entries, FormatDependency(dependency.Name, dependency.Value))
					}
					insert := " " + strings.Join(entries, ", ")
					if table.Child() != nil {
						insert += ","
					} else {
						insert += " "
					}
					out := make([]byte, 0, len(data)+len(insert))
					out = append(out, data[:at]...)
					out = append(out, insert...)
					out = append(out, data[at:]...)
					return out, nil
				}
				if len(keys) >= 2 && keys[0] == field {
					dottedInsertAt = lineEndOffset(data, nodeEndOffset(node.Value()))
				}
			}
			if inTargetTable {
				tableInsertAt = lineEndOffset(data, nodeEndOffset(node.Value()))
			}
		}
	}
	if err := parser.Error(); err != nil {
		return nil, err
	}
	if foundTargetTable && tableInsertAt >= 0 {
		var insertion bytes.Buffer
		if tableInsertAt > 0 && data[tableInsertAt-1] != '\n' {
			insertion.WriteString(nl)
		}
		for _, dependency := range dependencies {
			insertion.WriteString(FormatDependency(dependency.Name, dependency.Value) + nl)
		}
		out := make([]byte, 0, len(data)+insertion.Len())
		out = append(out, data[:tableInsertAt]...)
		out = append(out, insertion.Bytes()...)
		out = append(out, data[tableInsertAt:]...)
		return out, nil
	}
	if dottedInsertAt >= 0 {
		var insertion bytes.Buffer
		if dottedInsertAt > 0 && data[dottedInsertAt-1] != '\n' {
			insertion.WriteString(nl)
		}
		for _, dependency := range dependencies {
			insertion.WriteString(field + "." + FormatDependency(dependency.Name, dependency.Value) + nl)
		}
		out := make([]byte, 0, len(data)+insertion.Len())
		out = append(out, data[:dottedInsertAt]...)
		out = append(out, insertion.Bytes()...)
		out = append(out, data[dottedInsertAt:]...)
		return out, nil
	}
	var result bytes.Buffer
	result.Write(data)
	if len(data) != 0 && data[len(data)-1] != '\n' {
		result.WriteString(nl)
	}
	if len(data) != 0 {
		result.WriteString(nl)
	}
	result.WriteString("[" + field + "]" + nl)
	for _, dependency := range dependencies {
		result.WriteString(FormatDependency(dependency.Name, dependency.Value) + nl)
	}
	return result.Bytes(), nil
}

// manifestNewline 沿用清单中的 CRLF 换行，未发现 CRLF 时使用 LF。
func manifestNewline(data []byte) string {
	if bytes.Contains(data, []byte("\r\n")) {
		return "\r\n"
	}
	return "\n"
}
