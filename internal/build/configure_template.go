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

	"kaede/internal/actioncache"
	"kaede/internal/model"
	"kaede/internal/platform"
)

// maxConfigureTemplateSize 限制配置模板的原始字节数，打开前后均检查文件大小或实际读取量。
const maxConfigureTemplateSize = 1 << 20

// 分别匹配模板变量、CMake 条件宏指令与宏名，保留指令前的缩进和宏名后的替换文本。
var (
	templateVariable  = regexp.MustCompile(`@[A-Za-z_][A-Za-z0-9_]*@`)
	templateDirective = regexp.MustCompile(`^([ \t]*)#([ \t]*)(cmakedefine01|cmakedefine)\b[ \t]*(.*)$`)
	templateMacro     = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)([ \t].*)?$`)
)

// readConfigureTemplate 限定在包根目录下读取模板，逐级拒绝非目录父项，
// 防止检查与打开之间文件被替换。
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

// renderConfigureTemplate 统一换行后按行渲染，错误带模板行号。按原有行边界拼回结果，
// 保留末尾换行状态。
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

// renderConfigureLine 先替换 @名称@ 形式的变量，再处理受支持的 CMake 宏定义指令，
// 未提供的探测变量会报错。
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
	// cmakedefine01 始终写出零或一。普通 cmakedefine 在假值时只写注释，真值时保留后缀。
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

// configureFromTemplate 将模板快照和每项探测结果作为渲染动作输入，
// 返回模板摘要与命中状态供导出和进度统计。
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
	// 以快照为实际输入，保留原模板的逻辑路径，让随机暂存目录不影响动作身份。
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
		// 渲染使用此前读取的内存值。先核对快照与探测结果文件，避免产物与动作记录的输入不一致。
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
