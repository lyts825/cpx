package build

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"cpx/internal/actioncache"
	"cpx/internal/model"
	"cpx/internal/platform"
)

const maxConfigureTemplateSize = 1 << 20

var (
	templateVariable  = regexp.MustCompile(`@[A-Za-z_][A-Za-z0-9_]*@`)
	templateDirective = regexp.MustCompile(`^([ \t]*)#([ \t]*)(cmakedefine01|cmakedefine)\b[ \t]*(.*)$`)
	templateMacro     = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)([ \t].*)?$`)
)

func readConfigureTemplate(directory, name string) ([]byte, error) {
	if err := model.ValidateConfigureTemplate(name); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	local := filepath.FromSlash(name)
	for dir := filepath.Dir(local); dir != "."; dir = filepath.Dir(dir) {
		info, err := root.Lstat(dir)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("template parent %q must be an ordinary directory", dir)
		}
	}
	info, err := root.Lstat(local)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxConfigureTemplateSize {
		return nil, fmt.Errorf("template must be an ordinary file of at most %d bytes", maxConfigureTemplateSize)
	}
	file, err := root.Open(local)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("template changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxConfigureTemplateSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxConfigureTemplateSize {
		return nil, fmt.Errorf("template exceeds %d bytes", maxConfigureTemplateSize)
	}
	return data, nil
}

func renderConfigureTemplate(template string, values map[string]string) (string, error) {
	if strings.ContainsRune(template, 0) {
		return "", fmt.Errorf("template contains a NUL byte")
	}
	lines := strings.Split(strings.ReplaceAll(template, "\r\n", "\n"), "\n")
	for i, line := range lines {
		rendered, err := renderConfigureLine(line, values)
		if err != nil {
			return "", fmt.Errorf("line %d: %w", i+1, err)
		}
		lines[i] = rendered
	}
	return strings.Join(lines, "\n"), nil
}

func renderConfigureLine(line string, values map[string]string) (string, error) {
	var missing string
	line = templateVariable.ReplaceAllStringFunc(line, func(token string) string {
		name := token[1 : len(token)-1]
		value, ok := values[name]
		if !ok && missing == "" {
			missing = name
		}
		return value
	})
	if missing != "" {
		return "", fmt.Errorf("unknown template variable %q", missing)
	}
	directive := templateDirective.FindStringSubmatch(line)
	if directive == nil {
		return line, nil
	}
	macro := templateMacro.FindStringSubmatch(strings.TrimSpace(directive[4]))
	if macro == nil || (directive[3] == "cmakedefine01" && macro[2] != "") {
		return "", fmt.Errorf("invalid #%s directive", directive[3])
	}
	value, ok := values[macro[1]]
	if !ok {
		return "", fmt.Errorf("unknown template variable %q", macro[1])
	}
	if directive[3] == "cmakedefine01" {
		if value != "0" {
			value = "1"
		}
		return directive[1] + "#" + directive[2] + "define " + macro[1] + " " + value, nil
	}
	if value == "0" {
		return directive[1] + "/* #undef " + macro[1] + " */", nil
	}
	return directive[1] + "#" + directive[2] + "define " + macro[1] + macro[2], nil
}

func (b executor) configureFromTemplate(ctx context.Context, p *plan, u *unit, config model.Configure, probes []model.Probe, values map[string]string) (string, bool, error) {
	data, err := readConfigureTemplate(u.dir, config.Template)
	if err != nil {
		return "", false, fmt.Errorf("read template %q: %w", config.Template, err)
	}
	hash := digest(string(data))
	root := filepath.Join(b.stage, "render", filepath.Base(u.generatedDir), digest(config.Header)[:20])
	snapshot := filepath.Join(root, "template")
	if err := platform.WriteFile(snapshot, data, 0o644); err != nil {
		return "", false, err
	}
	input := filepath.Join(u.dir, filepath.FromSlash(config.Template))
	a := b.action("cpx-configure-render", "configure-render", u.name+"/"+config.Header, p, u, nil)
	a.Environment, a.DeferOutputs, a.RequireTracked = nil, false, true
	a.StagingRoot, a.ImmutableRoots = b.stage, b.compileRoots(u)
	a.Inputs = []actioncache.Input{{Path: snapshot, LogicalPath: input, Kind: "configure-template"}}
	a.Outputs = []string{u.generatedHeader(config)}
	a.Settings = append(a.Settings,
		actioncache.Setting{Name: "configure.renderer", Value: "v1"},
		actioncache.Setting{Name: "configure.template", Value: config.Template},
		actioncache.Setting{Name: "configure.template-sha256", Value: hash},
		actioncache.Setting{Name: "configure.header", Value: config.Header},
		actioncache.Setting{Name: "configure.public", Value: strconv.FormatBool(config.Public)},
	)
	for _, probe := range probes {
		path := filepath.Join(b.probeRoot(u, config, probe), "result", "value")
		a.Inputs = append(a.Inputs, actioncache.Input{Path: path, Kind: "configure-probe-result"})
		a.Settings = append(a.Settings, actioncache.Setting{Name: "configure.value." + probe.Macro, Value: values[probe.Macro]})
	}
	a.Execute = func(ctx context.Context, outputs []string, _ string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		current, err := os.ReadFile(snapshot)
		if err != nil {
			return err
		}
		if digest(string(current)) != hash {
			return fmt.Errorf("template snapshot changed before rendering")
		}
		for i, probe := range probes {
			result, err := os.ReadFile(a.Inputs[i+1].Path)
			if err != nil {
				return err
			}
			if string(result) != values[probe.Macro] {
				return fmt.Errorf("probe %q changed before rendering", probe.Macro)
			}
		}
		rendered, err := renderConfigureTemplate(string(data), values)
		if err != nil {
			return fmt.Errorf("render template %q: %w", config.Template, err)
		}
		return os.WriteFile(outputs[0], []byte(rendered), 0o644)
	}
	result, err := b.runAction(ctx, a)
	return hash, result.Hit, err
}
