package model

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/pelletier/go-toml/v2/unstable"
)

// Configure 描述一次配置头生成。探测结果按宏名写入头文件，可按模板排版或向依赖方公开。
type Configure struct {
	Header   string  `toml:"header"`
	Public   bool    `toml:"public"`
	Probes   []Probe `toml:"probes"`
	Template string  `toml:"template" json:",omitempty"`
}

// Probe 声明一项编译环境探测。Kind 决定允许提供的输入和结果形式，
// Macro 是写入配置头的名称。
type Probe struct {
	Macro           string   `toml:"macro"`
	Kind            string   `toml:"kind"`
	Language        string   `toml:"language"`
	Header          string   `toml:"header"`
	Code            string   `toml:"code"`
	Symbol          string   `toml:"symbol"`
	SystemLibraries []string `toml:"system-libraries"`
	Style           string   `toml:"style" json:",omitempty"`
	Type            string   `toml:"type" json:",omitempty"`
	ByteOrder       string   `toml:"byte-order" json:",omitempty"`
}

// includeSpelling 限定可写入探测代码的头文件名，按相对路径逐段匹配，
// 避免将引号、换行或上级目录带入 include 指令。
var includeSpelling = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]*(/[A-Za-z0-9_][A-Za-z0-9_.+-]*)*$`)

// sizeofType 只允许由标识符、作用域限定、空白和指针标记组成的类型拼写，
// 具体类型是否存在由编译探测确认。
var sizeofType = regexp.MustCompile(`^(?:::)?[A-Za-z_][A-Za-z0-9_]*(?:[ \t]*::[ \t]*[A-Za-z_][A-Za-z0-9_]*|[ \t]+[A-Za-z_][A-Za-z0-9_]*|[ \t]*\*)*$`)

// configureDocument 把可缺省的模板路径保留为指针，以区分沿用默认行为与显式指定空路径。
type configureDocument struct {
	Configure
	RawTemplate *string         `toml:"template"`
	RawProbes   []probeDocument `toml:"probes"`
}

// probeDocument 暂存显式给出的可选值，确保不属于当前探测种类的字段不会被零值掩盖。
type probeDocument struct {
	Probe
	RawStyle     *string `toml:"style"`
	RawType      *string `toml:"type"`
	RawByteOrder *string `toml:"byte-order"`
}

// configureArrayField 是解码器内部使用的数组表名，用户清单不能直接声明此键。
const configureArrayField = "cpx-internal-configure-array"

// normalizeConfigureTables 按 TOML 语法节点区分单表和数组表，
// 把数组形式的键改写到内部字段。
// 类型解码器需要两个独立字段才能处理嵌套表数组，直接替换文本还会误改注释和字符串。
func normalizeConfigureTables(data []byte) ([]byte, error) {
	var parser unstable.Parser
	parser.Reset(data)
	var normalized []byte
	var last uint32
	// 只拼接需要改写的键及相邻的原始字节。没有改写时可以直接复用输入。
	replace := func(key *unstable.Node) {
		raw := key.Raw
		normalized = append(normalized, data[last:raw.Offset]...)
		normalized = append(normalized, configureArrayField...)
		last = raw.Offset + raw.Length
	}
	var array, inTarget, inConfigure bool
	for parser.NextExpression() {
		expression := parser.Expression()
		keys := expression.Key()
		keys.Next()
		first := keys.Node()
		var rewrite *unstable.Node
		strict := inConfigure
		switch expression.Kind {
		case unstable.Table, unstable.ArrayTable:
			inTarget, inConfigure, strict = false, false, false
			if strings.EqualFold(string(first.Data), "targets") {
				if !keys.Next() {
					inTarget = expression.Kind == unstable.ArrayTable
					array = false
				} else {
					key := keys.Node()
					switch strings.ToLower(string(key.Data)) {
					case configureArrayField:
						return nil, fmt.Errorf("unsupported TOML field %q", key.Data)
					case "configure":
						inConfigure, strict = true, true
						// 进入新的 configure 表时才更新数组状态，其下的 probes 表沿用所属表的形式。
						if keys.IsLast() {
							array = expression.Kind == unstable.ArrayTable
						}
						if array {
							rewrite = key
						}
					}
				}
			}
		case unstable.KeyValue:
			if inTarget {
				switch strings.ToLower(string(first.Data)) {
				case configureArrayField:
					return nil, fmt.Errorf("unsupported TOML field %q", first.Data)
				case "configure":
					strict = true
					if keys.IsLast() && expression.Value().Kind == unstable.Array {
						array = true
						rewrite = first
					}
				}
			} else if strings.EqualFold(string(first.Data), "targets") && expression.Value().Kind == unstable.Array {
				// 内联 targets 数组没有独立的表头，需要到每个内联表内部寻找 configure 键。
				items := expression.Value().Children()
				for items.Next() {
					fields := items.Node().Children()
					for items.Node().Kind == unstable.InlineTable && fields.Next() {
						field := fields.Node()
						key := field.Key()
						key.Next()
						switch strings.ToLower(string(key.Node().Data)) {
						case configureArrayField:
							return nil, fmt.Errorf("unsupported TOML field %q", key.Node().Data)
						case "configure":
							if err := checkConfigureKeys(field); err != nil {
								return nil, err
							}
							if key.IsLast() && field.Value().Kind == unstable.Array {
								replace(key.Node())
							}
						}
					}
				}
			}
		}
		if strict {
			if err := checkConfigureKeys(expression); err != nil {
				return nil, err
			}
		}
		if rewrite != nil {
			replace(rewrite)
		}
	}
	if err := parser.Error(); err != nil {
		return nil, fmt.Errorf("invalid TOML: %w", err)
	}
	if normalized == nil {
		return data, nil
	}
	return append(normalized, data[last:]...), nil
}

// checkConfigureKeys 递归检查配置区域内的键名，
// 避免解码器把大小写不同的字段当成同一个选项。
func checkConfigureKeys(node *unstable.Node) error {
	if node.Kind == unstable.Key {
		key := string(node.Data)
		if key != strings.ToLower(key) {
			return fmt.Errorf("unsupported TOML field %q", key)
		}
	}
	children := node.Children()
	for children.Next() {
		if err := checkConfigureKeys(children.Node()); err != nil {
			return err
		}
	}
	return nil
}

// decodeConfigure 将旧单表包装为一个元素的列表，拒绝在同一目标混用两种形式。
// 在丢弃原始指针前检查显式空值和探测类型的限制。
func decodeConfigure(legacy *configureDocument, tables []configureDocument) ([]Configure, error) {
	if legacy != nil {
		if tables != nil {
			return nil, fmt.Errorf("configure must use either a table or an array of tables")
		}
		tables = []configureDocument{*legacy}
	}
	if tables == nil {
		return nil, nil
	}
	configs := make([]Configure, len(tables))
	for i, table := range tables {
		config := table.Configure
		if table.RawTemplate != nil {
			if err := ValidateConfigureTemplate(*table.RawTemplate); err != nil {
				return nil, fmt.Errorf("configure[%d]: %w", i, err)
			}
			config.Template = *table.RawTemplate
		}
		config.Probes = make([]Probe, len(table.RawProbes))
		for j, doc := range table.RawProbes {
			probe := doc.Probe
			if doc.RawStyle != nil {
				if *doc.RawStyle == "" {
					return nil, fmt.Errorf("configure[%d].probes[%d]: style must be 01 or undef", i, j)
				}
				probe.Style = *doc.RawStyle
			}
			if doc.RawType != nil {
				if *doc.RawType == "" || probe.Kind != "sizeof" {
					return nil, fmt.Errorf("configure[%d].probes[%d]: type requires a sizeof probe and a nonempty value", i, j)
				}
				probe.Type = *doc.RawType
			}
			if doc.RawByteOrder != nil {
				if probe.Kind != "endian" || (*doc.RawByteOrder != "little" && *doc.RawByteOrder != "big") {
					return nil, fmt.Errorf("configure[%d].probes[%d]: byte-order requires an endian probe and must be little or big", i, j)
				}
				probe.ByteOrder = *doc.RawByteOrder
			}
			config.Probes[j] = probe
		}
		configs[i] = config
	}
	return configs, nil
}

// validateConfigurations 先登记所有输出名，再检查父目录是否已被别的头文件占用。
// 分两遍检查可让冲突检测与声明顺序无关。
func validateConfigurations(configs []Configure) error {
	headers := make(map[string]string, len(configs))
	for i, config := range configs {
		if err := validateConfigure(config); err != nil {
			return fmt.Errorf("configure[%d]: %w", i, err)
		}
		key := strings.ToLower(config.Header)
		if previous, ok := headers[key]; ok {
			return fmt.Errorf("configure[%d]: header %q conflicts with %q", i, config.Header, previous)
		}
		headers[key] = config.Header
	}
	for i, config := range configs {
		for dir := path.Dir(strings.ToLower(config.Header)); dir != "."; dir = path.Dir(dir) {
			if previous, ok := headers[dir]; ok {
				return fmt.Errorf("configure[%d]: header %q needs a directory at generated header %q", i, config.Header, previous)
			}
		}
	}
	return nil
}

// validateConfigure 要求每个配置头使用可移植路径并包含 1 至 128 项探测，
// 同一头中的每个宏只能有一个来源。
func validateConfigure(config Configure) error {
	if !includeSpelling.MatchString(config.Header) || !strings.HasSuffix(config.Header, ".h") {
		return fmt.Errorf("header %q must be a portable relative .h path", config.Header)
	}
	if err := validatePath(config.Header, false, false); err != nil {
		return fmt.Errorf("header: %w", err)
	}
	if config.Template != "" {
		if err := ValidateConfigureTemplate(config.Template); err != nil {
			return err
		}
	}
	if len(config.Probes) == 0 || len(config.Probes) > 128 {
		return fmt.Errorf("probes must contain 1 to 128 entries")
	}
	macros := make(map[string]bool, len(config.Probes))
	for i, probe := range config.Probes {
		if err := validateProbe(probe); err != nil {
			return fmt.Errorf("probes[%d]: %w", i, err)
		}
		if macros[probe.Macro] {
			return fmt.Errorf("probes[%d]: duplicate macro %q", i, probe.Macro)
		}
		macros[probe.Macro] = true
	}
	return nil
}

// ValidateConfigureTemplate 在访问生效源码树之前检查模板名称，要求使用包内相对文件路径。
func ValidateConfigureTemplate(name string) error {
	if !includeSpelling.MatchString(name) || validatePath(name, false, false) != nil {
		return fmt.Errorf("template %q must be a portable relative file path", name)
	}
	return nil
}

// validateProbe 按探测种类限制输入。编译探测允许代码片段，链接探测接受符号和系统库，
// 类型大小等数值探测还要排除仅适用于布尔宏的输出样式。
func validateProbe(probe Probe) error {
	if !macroName.MatchString(probe.Macro) {
		return fmt.Errorf("invalid macro %q", probe.Macro)
	}
	if probe.Language != "" && probe.Language != "c" && probe.Language != "c++" {
		return fmt.Errorf("language %q must be c or c++", probe.Language)
	}
	switch probe.Style {
	case "", "01", "undef":
	default:
		return fmt.Errorf("style %q must be 01 or undef", probe.Style)
	}
	if probe.Header != "" && (!includeSpelling.MatchString(probe.Header) || validatePath(probe.Header, false, false) != nil) {
		return fmt.Errorf("invalid probe header %q", probe.Header)
	}
	if probe.Kind != "sizeof" && probe.Type != "" {
		return fmt.Errorf("type is only valid for a sizeof probe")
	}
	if probe.Kind != "endian" && probe.ByteOrder != "" {
		return fmt.Errorf("byte-order is only valid for an endian probe")
	}
	switch probe.Kind {
	case "header":
		if probe.Header == "" || probe.Code != "" || probe.Symbol != "" || len(probe.SystemLibraries) != 0 {
			return fmt.Errorf("a header probe requires header and accepts no code, symbol or system-libraries")
		}
	case "compile":
		if strings.TrimSpace(probe.Code) == "" || len(probe.Code) > 64<<10 || strings.ContainsRune(probe.Code, 0) || probe.Header != "" || probe.Symbol != "" || len(probe.SystemLibraries) != 0 {
			return fmt.Errorf("a compile probe requires code of at most 64 KiB and accepts no header, symbol or system-libraries")
		}
	case "link":
		if !macroName.MatchString(probe.Symbol) || probe.Code != "" {
			return fmt.Errorf("a link probe requires a C identifier for symbol and accepts no code")
		}
		return validateIncludesAndFlags(nil, nil, nil, probe.SystemLibraries)
	case "sizeof":
		if len(probe.Type) > 64<<10 || !sizeofType.MatchString(strings.TrimSpace(probe.Type)) ||
			probe.Code != "" || probe.Symbol != "" || len(probe.SystemLibraries) != 0 || probe.Style != "" {
			return fmt.Errorf("a sizeof probe requires a type name and accepts no code, symbol, system-libraries or style")
		}
	case "endian":
		if (probe.ByteOrder != "little" && probe.ByteOrder != "big") || probe.Header != "" ||
			probe.Code != "" || probe.Symbol != "" || len(probe.SystemLibraries) != 0 {
			return fmt.Errorf("an endian probe requires byte-order = little or big and accepts no header, code, symbol or system-libraries")
		}
	case "define":
		if !macroName.MatchString(probe.Symbol) || probe.Code != "" || len(probe.SystemLibraries) != 0 {
			return fmt.Errorf("a define probe requires a macro identifier for symbol and accepts no code or system-libraries")
		}
	default:
		return fmt.Errorf("unsupported kind %q", probe.Kind)
	}
	return nil
}
