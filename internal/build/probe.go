package build

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/model"
	"kaede/internal/platform"
)

// 使用保留宏区分基线探测与依赖扫描，缺失头文件的探测另设依赖目标名，
// 便于读取扫描结果时识别。
const (
	probeBaseline      = "KAEDE_INTERNAL_PROBE_BASELINE"
	probeScan          = "KAEDE_INTERNAL_PROBE_SCAN"
	probeMissingTarget = "cpx-probe-missing"
)

// probeCompiler 按目标的编译环境构造探测命令，去掉尚未生成的本单元配置头和 C ABI 约束，
// 避免循环依赖。
func (b executor) probeCompiler(p *plan, u *unit, language string, forIDE bool) (string, []string) {
	probeUnit := *u
	probeUnit.generatedDir = ""
	probeUnit.cABI = nil
	source := "probe.c"
	if language == "c++" {
		source = "probe.cpp"
		if probeUnit.standard == "" {
			probeUnit.standard = newerStandard(p.profile.CXXStandard, newerStandard(u.publicStandard, "c++17"))
		}
	}
	var tool string
	var flags []string
	if forIDE {
		tool, flags = compileFlags(b.opt, p, &probeUnit, source, true)
	} else {
		tool, flags = b.nativeCompileFlags(p, &probeUnit, source)
	}
	// 探测源码在暂存区，显式补回包目录以保留原本针对引号包含的查找位置。
	if b.opt.Tools.CL() {
		return tool, append(flags, "/I", u.dir)
	}
	flags = append(flags, "-iquote", u.dir)
	if b.opt.Tools.HostGNU() {
		// 从普通原生对象读取常量，禁用可能令对象只含中间表示的链接时优化。
		return tool, append(flags, "-fno-lto", "-fdiagnostics-color=never")
	}
	flags = append(flags, "-fno-color-diagnostics", "-fno-caret-diagnostics", "-ferror-limit=0")
	if !zigToolchain(b.opt.Tools) {
		// Windows Clang 的私有资源目录已覆盖所需头文件，关闭默认搜索以排除宿主环境干扰。
		flags = append(flags, "-nostdinc")
		if !forIDE {
			flags = append(flags, ideFlags(b.opt.Tools, language)...)
		}
	}
	return tool, flags
}

// probeSource 根据探测类型生成源码。头文件标记用于识别条件包含，
// 链接探测还能切换为不引用待测符号的对照程序。
func probeSource(probe model.Probe, marker string) string {
	if staticProbe(probe.Kind) {
		return staticProbeSource(probe, marker)
	}
	if probe.Kind == "compile" {
		return probe.Code + "\n"
	}
	var source strings.Builder
	if probe.Header != "" {
		fmt.Fprintf(&source, "#if __has_include(<%s>)\n#ifdef %s\n%s\n#endif\n#undef %s\n#include <%s>\n", probe.Header, probeScan, marker, probeScan, probe.Header)
	}
	if probe.Kind == "link" {
		if probe.Header == "" {
			if probe.Language == "c++" {
				source.WriteString("extern \"C\" ")
			} else {
				source.WriteString("extern ")
			}
			fmt.Fprintf(&source, "void %s(void);\n", probe.Symbol)
		}
		fmt.Fprintf(&source, "#ifndef %s\nstatic __typeof__(&%s) volatile cpx_probe_address = &%s;\n#endif\n", probeBaseline, probe.Symbol, probe.Symbol)
	}
	if probe.Header != "" {
		source.WriteString("#endif\n")
	}
	if probe.Kind == "link" {
		fmt.Fprintf(&source, "int main(void) {\n#ifdef %s\nreturn 0;\n#else\nreturn cpx_probe_address == 0;\n#endif\n}\n", probeBaseline)
	}
	return source.String()
}

// probeSettings 将探测声明和头文件输出语义写入缓存设置。自定义代码用摘要标识，
// 类型与字节序按需登记。
func probeSettings(config model.Configure, probe model.Probe) []actioncache.Setting {
	settings := []actioncache.Setting{
		{Name: "configure.header", Value: config.Header},
		{Name: "configure.public", Value: strconv.FormatBool(config.Public)},
		{Name: "probe.macro", Value: probe.Macro},
		{Name: "probe.kind", Value: probe.Kind},
		{Name: "probe.language", Value: probe.Language},
		{Name: "probe.header", Value: probe.Header},
		{Name: "probe.symbol", Value: probe.Symbol},
		{Name: "probe.style", Value: probeOutputStyle(probe)},
		{Name: "probe.code-sha256", Value: digest(probe.Code)},
		{Name: "probe.system-libraries", Value: strings.Join(probe.SystemLibraries, ", ")},
	}
	if probe.Type != "" {
		settings = append(settings, actioncache.Setting{Name: "probe.type", Value: probe.Type})
	}
	if probe.ByteOrder != "" {
		settings = append(settings, actioncache.Setting{Name: "probe.byte-order", Value: probe.ByteOrder})
	}
	return settings
}

// probeOutputStyle 区分输出实际大小的 sizeof 探测与布尔探测，后者默认使用零或一。
func probeOutputStyle(probe model.Probe) string {
	if probe.Kind == "sizeof" {
		return ""
	}
	return cmp.Or(probe.Style, "01")
}

// probeLinkCommand 将链接工具和实际库文件与参数构造函数绑定，
// 便于动作键、实际链接和对照试验共用。
type probeLinkCommand struct {
	tool         string
	arguments    func(object, output string) []string
	libraryFiles []string
}

// probeLinkCommand 使用目标运行环境和探测声明的系统库构造独立控制台程序，
// 不继承原目标的库类型或 C ABI。
func (b executor) probeLinkCommand(p *plan, u *unit, probe model.Probe) (probeLinkCommand, error) {
	libraries, libraryFiles, err := systemLibraries(b.opt.Tools, probe.SystemLibraries)
	if err != nil {
		return probeLinkCommand{}, err
	}
	linkPlan := *p
	linkPlan.useCXX, linkPlan.runtimeLibrary = probe.Language == "c++", ""
	probeUnit := *u
	probeUnit.kind, probeUnit.cABI, probeUnit.subsystem = "bin", nil, "console"
	if b.opt.Target == model.MSVCTarget {
		return probeLinkCommand{tool: b.opt.Tools.Linker, libraryFiles: libraryFiles,
			arguments: func(object, output string) []string {
				inputs := []linkInput{{Input: actioncache.Input{Path: object}}}
				_, args := msvcLinkArguments(b.opt, &linkPlan, &probeUnit, output, "", inputs, libraries, false)
				return args
			}}, nil
	}
	tool, flags := linkFlags(b.opt, &linkPlan, &probeUnit, "probe.exe", "")
	linker, _ := b.opt.Tools.VerifiedFile("bin/ld.lld.exe")
	if linker != "" {
		flags = append(flags, "--ld-path="+linker)
	}
	return probeLinkCommand{tool: tool, libraryFiles: libraryFiles,
		arguments: func(object, output string) []string {
			args := append(slices.Clone(flags), "-o", output, object)
			return append(args, libraries...)
		}}, nil
}

// probeGuardFlags 在预处理扫描时启用头文件标记并要求时间宏诊断覆盖系统头。
func probeGuardFlags(flags []string, probe model.Probe, source string) []string {
	guard := scanFlags(flags)
	if probe.Header != "" && !staticProbe(probe.Kind) {
		guard = append(guard, "-D"+probeScan+"=1")
	}
	return append(guard, "-Wsystem-headers", "-Werror=date-time", source)
}

// probeCompileArguments 为编译能力和常量探测生成可读取的 LLVM 中间表示。
func probeCompileArguments(flags []string, source, output string) []string {
	// 停在 LLVM 输出阶段，避免把任意内联汇编交给可读取依赖清单以外文件的汇编器。
	return append(slices.Clone(flags), "-S", "-emit-llvm", "-o", output, source)
}

// probeKey 用配置头路径和宏名区分同一构建单元的不同探测。
func probeKey(config model.Configure, probe model.Probe) string {
	return digest(config.Header + "\x00" + probe.Macro)[:20]
}

// probeRoot 为每项探测划分独立目录，使源码、临时输出与最终结果可以分开放置。
func (b executor) probeRoot(u *unit, config model.Configure, probe model.Probe) string {
	return filepath.Join(b.stage, "probe", filepath.Base(u.generatedDir), probeKey(config, probe))
}

// runProbe 运行并验证单项配置探测，返回供宏定义使用的值和缓存命中状态。
// 将可识别的能力缺失与工具故障分开，后者必须中止配置。
func (b executor) runProbe(ctx context.Context, p *plan, u *unit, config model.Configure, probe model.Probe) (string, bool, error) {
	// 搜索目录只放本次探测源码，避免临时输出或并发探测影响头文件查找指纹。
	root := b.probeRoot(u, config, probe)
	source := filepath.Join(root, "source", "probe.c")
	if probe.Language == "c++" {
		source += "pp"
	}
	marker := "cpx_probe_header_" + probeKey(config, probe)
	if b.opt.Tools.CL() || b.opt.Tools.HostGNU() {
		return b.runLocalProbe(ctx, p, u, config, probe, root, source, marker)
	}
	static := staticProbe(probe.Kind)
	if err := platform.WriteFile(source, []byte(probeSource(probe, marker)), 0o644); err != nil {
		return "", false, err
	}
	probeUnit := *u
	probeUnit.generatedDir = ""
	tool, flags := b.probeCompiler(p, u, probe.Language, false)
	guardFlags := probeGuardFlags(flags, probe, source)
	scanArgs := func(dep string, missing bool) []string {
		mode, target := []string{"-E", "-MD"}, "cpx-probe"
		if missing {
			mode, target = []string{"-M", "-MG"}, probeMissingTarget
		}
		args := append(slices.Clone(guardFlags), mode...)
		return append(args, "-MF", dep, "-MT", target)
	}
	// 将可能执行的扫描、编译和链接参数一起纳入动作键，用固定占位名代表运行时路径。
	canonical := append(scanArgs("@cpx-probe-dependencies", false), "@cpx-probe-"+probe.Kind+"-v2")
	if !static {
		canonical = append(canonical, scanArgs("@cpx-probe-dependencies", true)...)
	}
	compileArgs := func(output string) []string {
		return probeCompileArguments(flags, source, output)
	}
	var link probeLinkCommand
	if probe.Kind == "compile" || static {
		canonical = append(canonical, compileArgs("@cpx-probe-llvm")...)
	}
	if probe.Kind == "link" {
		var err error
		link, err = b.probeLinkCommand(p, u, probe)
		if err != nil {
			return "", false, err
		}
		canonical = append(canonical, flags...)
		canonical = append(canonical, "-c", source, "-o", "@cpx-probe-object", link.tool)
		canonical = append(canonical, link.arguments("@cpx-probe-object", "@cpx-probe-program")...)
	}
	a := b.action(tool, "configure-"+probe.Kind, u.name+"/"+config.Header+"/"+probe.Macro, p, u, canonical)
	a.Settings = append(a.Settings, probeSettings(config, probe)...)
	a.StagingRoot = b.stage
	a.RequireTracked, a.DeferOutputs = true, false
	a.MissingDepfileTarget = probeMissingTarget
	a.Inputs = []actioncache.Input{{Path: source, Kind: "source"}}
	for _, header := range probeUnit.generatedHeaders() {
		a.Inputs = append(a.Inputs, actioncache.Input{Path: header, Kind: "generated-header"})
	}
	for _, library := range link.libraryFiles {
		a.Inputs = append(a.Inputs, actioncache.Input{Path: library, Kind: "system-library"})
	}
	includes, _ := probeUnit.compileInterface()
	a.SearchRoots = append([]string{u.dir}, includes...)
	a.ImmutableRoots = b.compileRoots(u)
	resultFile := filepath.Join(root, "result", "value")
	a.Outputs = []string{resultFile}
	scan := func(ctx context.Context, dep string, output io.Writer) (bool, error) {
		var audit datePragmaAudit
		err := b.commandOutput(ctx, u.dir, tool, scanArgs(dep, false), io.MultiWriter(output, &audit))
		audit.finishLine()
		if audit.suppressed {
			return false, fmt.Errorf("%w: compiler input disables the diagnostic", actioncache.ErrTimeMacro)
		}
		if err == nil {
			return true, nil
		}
		if static {
			return false, err
		}
		if probeMissingInclude(ctx, err) {
			// 遇到缺失头文件时 Clang 可能来不及写正常的依赖文件。用 -MG 记录缺失项和其余依赖。
			second := b.commandOutput(ctx, u.dir, tool, scanArgs(dep, true), io.Discard)
			if second != nil && !probeCompileRejected(ctx, second) {
				return false, second
			}
			return false, nil
		}
		if probeCompileRejected(ctx, err) {
			// 遇到 #error 时 Clang 即使以状态码 1 退出，仍可留下完整的依赖文件。
			return false, nil
		}
		return false, err
	}
	a.Scan = func(ctx context.Context, dep string) error {
		_, err := scan(ctx, dep, io.Discard)
		return err
	}
	a.Execute = func(ctx context.Context, outputs []string, dep string) error {
		// 静态探测从目标的中间表示取值，不在宿主运行交叉编译出来的代码。
		if static {
			if _, err := scan(ctx, dep, io.Discard); err != nil {
				return err
			}
			irPath := filepath.Join(filepath.Dir(outputs[0]), "probe.ll")
			if err := b.command(ctx, u.dir, tool, compileArgs(irPath)); err != nil {
				return err
			}
			ir, err := os.ReadFile(irPath)
			if err != nil {
				return err
			}
			value, err := readStaticProbeResult(probe, marker, string(ir))
			if err != nil {
				return err
			}
			return os.WriteFile(outputs[0], []byte(value), 0o644)
		}
		header := probe.Header == ""
		var accepted bool
		var err error
		if probe.Header == "" {
			accepted, err = scan(ctx, dep, io.Discard)
		} else {
			header, err = probeHeaderPresent(ctx, marker, func(out io.Writer) error {
				var err error
				accepted, err = scan(ctx, dep, out)
				return err
			})
		}
		if err != nil {
			return err
		}
		// 只有头文件可见且预处理通过，才有继续探测目标符号的意义。
		supported := header && accepted
		if probe.Kind == "compile" && accepted {
			ir := filepath.Join(filepath.Dir(outputs[0]), "probe.ll")
			err := b.command(ctx, u.dir, tool, compileArgs(ir))
			if err != nil && !probeCompileRejected(ctx, err) {
				return err
			}
			supported = err == nil
		}
		if probe.Kind == "link" && supported {
			supported, err = b.linkProbe(ctx, u.dir, source, tool, flags, link, filepath.Dir(outputs[0]), probe.Symbol)
			if err != nil {
				return err
			}
		}
		value := "0"
		if supported {
			value = "1"
		}
		return os.WriteFile(outputs[0], []byte(value), 0o644)
	}
	result, err := b.runAction(ctx, a)
	if err != nil {
		return "", false, err
	}
	value, err := os.ReadFile(resultFile)
	if err != nil {
		return "", false, err
	}
	if !validProbeResult(probe.Kind, string(value)) {
		return "", false, fmt.Errorf("invalid verified probe result %q", value)
	}
	return string(value), result.Hit, nil
}

// probeHeaderPresent 从预处理流中查找独占一行的标记。找到后仍读到流结束，
// 避免生产方阻塞并保留最终错误。
func probeHeaderPresent(ctx context.Context, marker string, run func(io.Writer) error) (bool, error) {
	reader, writer := io.Pipe()
	finished := make(chan error, 1)
	go func() {
		err := run(writer)
		writer.Close()
		finished <- err
	}()
	defer reader.Close()
	buffer := bufio.NewReader(reader)
	found := false
	for {
		line, partial, err := buffer.ReadLine()
		if err != nil {
			break
		}
		if !partial && strings.TrimSpace(string(line)) == marker {
			found = true
		}
	}
	return found, errors.Join(ctx.Err(), <-finished)
}

// probeSourceError 只匹配带源码位置的普通编译错误，
// 帮助区分探测代码不成立和工具本身无法正常工作。
var probeSourceError = regexp.MustCompile(`^.+:[0-9]+:[0-9]+: error: .+$`)

// probeAbsentInclude 单独识别头文件缺失诊断，
// 避免把其他致命错误解释成目标平台缺少待探测的头文件。
var probeAbsentInclude = regexp.MustCompile(`^.+:[0-9]+:[0-9]+: fatal error: '.+' file not found$`)

// normalProbeExit 仅将未取消且进程以状态码 1 退出的错误交给普通编译诊断解析。
func normalProbeExit(ctx context.Context, err error) bool {
	var exit *exec.ExitError
	return ctx.Err() == nil && errors.As(err, &exit) && exit.ExitCode() == 1
}

// probeCompileRejected 判断源码是否被编译器正常拒绝。
// 时间宏、路径访问或无法归类的工具错误不能解释为特性缺失。
func probeCompileRejected(ctx context.Context, err error) bool {
	if !normalProbeExit(ctx, err) {
		return false
	}
	found := false
	for _, line := range strings.Split(err.Error(), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if probeSourceError.MatchString(line) {
			_, detail, _ := strings.Cut(line, ": error: ")
			if strings.Contains(detail, "[-Wdate-time]") || strings.Contains(detail, "[-Werror,-Wdate-time]") || detail == "FileNotFound" || detail == "AccessDenied" || strings.HasPrefix(detail, "unable to ") {
				return false
			}
			found = true
		} else if strings.Contains(line, ": fatal error:") || strings.HasPrefix(line, "error:") || strings.Contains(line, ": error:") {
			return false
		}
	}
	return found
}

// probeMissingInclude 从带源位置的致命诊断中识别缺失头文件，供依赖扫描决定是否启用 -MG。
func probeMissingInclude(ctx context.Context, err error) bool {
	if !normalProbeExit(ctx, err) {
		return false
	}
	for _, line := range strings.Split(err.Error(), "\n") {
		if probeAbsentInclude.MatchString(strings.TrimSuffix(line, "\r")) {
			return true
		}
	}
	return false
}

// probeUndeclared 只在所有源码错误都指向待测符号未声明时，才接受该符号可能不存在的解释。
func probeUndeclared(ctx context.Context, err error, symbol string) bool {
	if !probeCompileRejected(ctx, err) {
		return false
	}
	for _, line := range strings.Split(err.Error(), "\n") {
		if probeSourceError.MatchString(strings.TrimSuffix(line, "\r")) && !strings.Contains(line, "use of undeclared identifier '"+symbol+"'") {
			return false
		}
	}
	return true
}

// probeUndefined 核实链接失败只涉及待测符号，同时识别平台添加的前导下划线和导入符号前缀。
func probeUndefined(ctx context.Context, err error, symbol string) bool {
	if !normalProbeExit(ctx, err) {
		return false
	}
	found := false
	for _, line := range strings.Split(err.Error(), "\n") {
		_, name, undefined := strings.Cut(line, "undefined symbol: ")
		if undefined {
			name = strings.Trim(strings.TrimSpace(name), "'\"")
			if name != symbol && name != "_"+symbol && name != "__imp_"+symbol {
				return false
			}
			found = true
		} else if strings.Contains(line, "error:") && !strings.Contains(line, "linker command failed with exit code 1") {
			return false
		}
	}
	return found
}

// linkProbe 先尝试真实符号，再对符合条件的失败做对照链接，区分符号不可用和工具链本身失效。
func (b executor) linkProbe(ctx context.Context, dir, source, tool string, flags []string, cmd probeLinkCommand, output, symbol string) (supported bool, resultErr error) {
	link := func(baseline bool) (bool, error) {
		args := slices.Clone(flags)
		if baseline {
			args = append(args, "-D"+probeBaseline+"=1")
		}
		object := filepath.Join(output, "probe.o")
		if err := b.command(ctx, dir, tool, compileArguments(args, source, object, "")); err != nil {
			return false, err
		}
		return true, b.command(ctx, dir, cmd.tool, cmd.arguments(object, filepath.Join(output, "probe.exe")))
	}
	linked, err := link(false)
	if err == nil {
		return true, nil
	}
	if linked && !probeUndefined(ctx, err, symbol) || !linked && !probeUndeclared(ctx, err, symbol) {
		return false, err
	}
	// 对照程序必须能用同一编译器、目标运行库和系统库链接成功，才能把缺失符号记为阴性结果。
	if _, err := link(true); err != nil {
		return false, fmt.Errorf("linker control program: %w", err)
	}
	return false, nil
}
