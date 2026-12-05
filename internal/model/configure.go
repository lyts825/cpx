package model

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/pelletier/go-toml/v2/unstable"
)

// Configure describes one generated C/C++ header for a target.
type Configure struct {
	Header   string  `toml:"header"`
	Public   bool    `toml:"public"`
	Probes   []Probe `toml:"probes"`
	Template string  `toml:"template" json:",omitempty"`
}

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

var includeSpelling = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]*(/[A-Za-z0-9_][A-Za-z0-9_.+-]*)*$`)
var sizeofType = regexp.MustCompile(`^(?:::)?[A-Za-z_][A-Za-z0-9_]*(?:[ \t]*::[ \t]*[A-Za-z_][A-Za-z0-9_]*|[ \t]+[A-Za-z_][A-Za-z0-9_]*|[ \t]*\*)*$`)

type configureDocument struct {
	Configure
	RawTemplate *string         `toml:"template"`
	RawProbes   []probeDocument `toml:"probes"`
}

type probeDocument struct {
	Probe
	RawStyle     *string `toml:"style"`
	RawType      *string `toml:"type"`
	RawByteOrder *string `toml:"byte-order"`
}

const configureArrayField = "cpx-internal-configure-array"

// The typed TOML decoder needs the table and array forms to have distinct
// fields. An interface-typed field cannot decode nested arrays of tables.
func normalizeConfigureTables(data []byte) ([]byte, error) {
	var parser unstable.Parser
	parser.Reset(data)
	var normalized []byte
	var last uint32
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

// ValidateConfigureTemplate checks the portable spelling before reading the
// template from the effective package source tree.
func ValidateConfigureTemplate(name string) error {
	if !includeSpelling.MatchString(name) || validatePath(name, false, false) != nil {
		return fmt.Errorf("template %q must be a portable relative file path", name)
	}
	return nil
}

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
