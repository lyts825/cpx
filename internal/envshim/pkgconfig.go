package envshim

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

type pcFile struct {
	fields, variables map[string]string
}

var pcVariable = regexp.MustCompile(`\$\{([^}]+)\}`)
var pcRequirement = regexp.MustCompile(`^\s*([A-Za-z0-9_.+\-]+)\s*(?:(<=|>=|!=|=|<|>)\s*([^\s,]+))?`)
var versionPart = regexp.MustCompile(`[0-9]+|[a-zA-Z]+`)

type requirement struct{ name, operator, version string }

func requirements(text string) ([]requirement, error) {
	var result []requirement
	for text = strings.Trim(text, " ,\t\r\n"); text != ""; text = strings.Trim(text, " ,\t\r\n") {
		m := pcRequirement.FindStringSubmatch(text)
		if m == nil {
			return nil, fmt.Errorf("无效的 pkg-config 依赖 %q", text)
		}
		result = append(result, requirement{m[1], m[2], m[3]})
		text = text[len(m[0]):]
	}
	return result, nil
}

func compareVersion(a, b string) int {
	x, y := versionPart.FindAllString(a, -1), versionPart.FindAllString(b, -1)
	for i := range min(len(x), len(y)) {
		left, right := x[i], y[i]
		if left[0] >= '0' && left[0] <= '9' && right[0] >= '0' && right[0] <= '9' {
			left, right = strings.TrimLeft(left, "0"), strings.TrimLeft(right, "0")
			if order := cmp.Compare(len(left), len(right)); order != 0 {
				return order
			}
		}
		if order := cmp.Compare(left, right); order != 0 {
			return order
		}
	}
	return cmp.Compare(len(x), len(y))
}

func meets(version, operator, expected string) bool {
	n := compareVersion(version, expected)
	switch operator {
	case "":
		return true
	case "=":
		return n == 0
	case "!=":
		return n != 0
	case "<":
		return n < 0
	case "<=":
		return n <= 0
	case ">":
		return n > 0
	case ">=":
		return n >= 0
	}
	return false
}

func readPC(dirs []string, name string, overrides map[string]string) (pcFile, error) {
	for _, dir := range dirs {
		file := filepath.Join(dir, name+".pc")
		data, err := readLimit(file, 1<<20)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return pcFile{}, err
		}
		p := pcFile{fields: make(map[string]string), variables: map[string]string{"pcfiledir": filepath.ToSlash(filepath.Dir(file))}}
		text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\\\n", "")
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			colon, equal := strings.IndexByte(line, ':'), strings.IndexByte(line, '=')
			if equal >= 0 && (colon < 0 || equal < colon) {
				p.variables[strings.TrimSpace(line[:equal])] = strings.TrimSpace(line[equal+1:])
			} else if colon >= 0 {
				p.fields[strings.TrimSpace(line[:colon])] = strings.TrimSpace(line[colon+1:])
			}
		}
		maps.Copy(p.variables, overrides)
		return p, nil
	}
	return pcFile{}, fmt.Errorf("未找到 pkg-config 包 %q", name)
}

func (p pcFile) expand(text string) string {
	for i := 0; i < 32 && len(text) <= 1<<20; i++ {
		next := pcVariable.ReplaceAllStringFunc(text, func(s string) string { return p.variables[s[2:len(s)-1]] })
		if text == next {
			break
		}
		text = next
	}
	return text
}

func pcWords(s string) []string {
	var words []string
	var b strings.Builder
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && i+1 < len(s) && strings.ContainsRune(" \\\"'\t", rune(s[i+1])) {
			i++
			b.WriteByte(s[i])
		} else if quote != 0 {
			if c == quote {
				quote = 0
			} else {
				b.WriteByte(c)
			}
		} else if c == '\'' || c == '"' {
			quote = c
		} else if c == ' ' || c == '\t' {
			if b.Len() != 0 {
				words = append(words, b.String())
				b.Reset()
			}
		} else {
			b.WriteByte(c)
		}
	}
	if b.Len() != 0 {
		words = append(words, b.String())
	}
	return words
}

func pcFlags(files []pcFile, flag string, static bool, selection string) []string {
	var result []string
	seen := make(map[string]bool)
	for _, file := range files {
		words := pcWords(file.expand(file.fields[flag]))
		if static && flag == "Libs" {
			words = append(words, pcWords(file.expand(file.fields["Libs.private"]))...)
		}
		for i := 0; i < len(words); i++ {
			word := words[i]
			group := "other"
			switch {
			case flag == "Cflags" && (strings.HasPrefix(word, "-I") || word == "-isystem"):
				group = "I"
			case flag == "Libs" && strings.HasPrefix(word, "-L"):
				group = "L"
			case flag == "Libs" && strings.HasPrefix(word, "-l"):
				group = "l"
			}
			tokens := []string{word}
			if (word == "-I" || word == "-isystem" || word == "-L" || word == "-l") && i+1 < len(words) {
				i++
				tokens = append(tokens, words[i])
			}
			key := strings.Join(tokens, "\x00")
			if (selection == "" || selection == group) && !seen[key] {
				result = append(result, tokens...)
				if flag == "Cflags" || group == "L" {
					seen[key] = true
				}
			}
		}
	}
	return result
}

func PkgConfig(root, isolation string, args []string, out, errOut io.Writer) int {
	var requested []string
	var cflags, libs, static, versions, list, silent, errorsToStdout bool
	var csel, lsel, variable, operator, version string
	overrides := make(map[string]string)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		key, value, assigned := strings.Cut(arg, "=")
		switch key {
		case "--version":
			fmt.Fprintln(out, "0.29.2")
			return 0
		case "--cflags", "--cflags-only-I", "--cflags-only-other":
			cflags = true
			csel = strings.TrimPrefix(strings.TrimPrefix(key, "--cflags"), "-only-")
		case "--libs", "--libs-only-L", "--libs-only-l", "--libs-only-other":
			libs = true
			lsel = strings.TrimPrefix(strings.TrimPrefix(key, "--libs"), "-only-")
		case "--static":
			static = true
		case "--modversion":
			versions = true
		case "--list-all":
			list = true
		case "--silence-errors", "--exists":
			silent = true
		case "--print-errors", "--short-errors":
			silent = false
		case "--errors-to-stdout":
			errorsToStdout = true
		case "--variable", "--define-variable", "--atleast-version", "--exact-version", "--max-version", "--atleast-pkgconfig-version":
			if !assigned && i+1 < len(args) {
				i++
				value = args[i]
			}
			switch key {
			case "--variable":
				variable = value
			case "--define-variable":
				name, value, ok := strings.Cut(value, "=")
				if !ok || name == "" {
					return 1
				}
				overrides[name] = value
			case "--atleast-pkgconfig-version":
				if meets("0.29.2", ">=", value) {
					return 0
				}
				return 1
			default:
				operator = map[string]string{"--atleast-version": ">=", "--exact-version": "=", "--max-version": "<="}[key]
				version = value
			}
		case "--define-prefix", "--dont-define-prefix", "--msvc-syntax", "--uninstalled", "--validate", "--keep-system-cflags", "--keep-system-libs":
		default:
			if strings.HasPrefix(key, "-") {
				fmt.Fprintf(errOut, "pkg-config: 未知选项 %s\n", arg)
				return 1
			}
			requested = append(requested, arg)
		}
	}
	fail := func(err error) int {
		if !silent {
			if errorsToStdout {
				fmt.Fprintln(out, err)
			} else {
				fmt.Fprintln(errOut, err)
			}
		}
		return 1
	}
	dirs := []string{filepath.Join(root, "lib", "pkgconfig")}
	if value, present := os.LookupEnv("PKG_CONFIG_LIBDIR"); present {
		dirs = filepath.SplitList(value)
	} else if isolation == "inherit" {
		dirs = append(filepath.SplitList(os.Getenv("PKG_CONFIG_PATH")), dirs...)
	}
	if list {
		names := make(map[string]bool)
		for _, dir := range dirs {
			entries, _ := os.ReadDir(dir)
			for _, entry := range entries {
				if name, ok := strings.CutSuffix(entry.Name(), ".pc"); ok && !entry.IsDir() {
					names[name] = true
				}
			}
		}
		for _, name := range slices.Sorted(maps.Keys(names)) {
			if p, err := readPC(dirs, name, overrides); err == nil {
				fmt.Fprintf(out, "%s %s\n", name, p.expand(p.fields["Description"]))
			}
		}
		return 0
	}
	roots, err := requirements(strings.Join(requested, " "))
	if err != nil || len(roots) == 0 {
		if err == nil {
			err = fmt.Errorf("pkg-config: 未指定包")
		}
		return fail(err)
	}
	files := make(map[string]pcFile)
	active := make(map[string]bool)
	var ordered []pcFile
	var load func(requirement) error
	load = func(r requirement) error {
		p, seen := files[r.name]
		if !seen {
			var err error
			p, err = readPC(dirs, r.name, overrides)
			if err != nil {
				return err
			}
		}
		if !meets(p.expand(p.fields["Version"]), r.operator, r.version) {
			return fmt.Errorf("pkg-config: %s 不满足 %s %s", r.name, r.operator, r.version)
		}
		if active[r.name] {
			return fmt.Errorf("pkg-config: %s 存在循环依赖", r.name)
		}
		if seen {
			return nil
		}
		files[r.name], active[r.name] = p, true
		query := p.fields["Requires"]
		if static {
			query += " " + p.fields["Requires.private"]
		}
		deps, err := requirements(p.expand(query))
		if err != nil {
			return err
		}
		for i := len(deps) - 1; i >= 0; i-- {
			if err := load(deps[i]); err != nil {
				return err
			}
		}
		ordered = append(ordered, p)
		delete(active, r.name)
		return nil
	}
	for i := len(roots) - 1; i >= 0; i-- {
		r := roots[i]
		if err := load(r); err != nil {
			return fail(err)
		}
		p := files[r.name]
		if !meets(p.expand(p.fields["Version"]), operator, version) {
			return 1
		}
	}
	for _, r := range roots {
		p := files[r.name]
		if versions {
			fmt.Fprintln(out, p.expand(p.fields["Version"]))
		}
		if variable != "" {
			fmt.Fprintln(out, p.expand(p.variables[variable]))
		}
	}
	slices.Reverse(ordered)
	var flags []string
	if cflags {
		flags = pcFlags(ordered, "Cflags", static, csel)
	}
	if libs {
		flags = append(flags, pcFlags(ordered, "Libs", static, lsel)...)
	}
	if cflags || libs {
		for i := range flags {
			flags[i] = strings.ReplaceAll(flags[i], " ", "\\ ")
		}
		fmt.Fprintln(out, strings.Join(flags, " "))
	}
	return 0
}
