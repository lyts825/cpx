package build

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"kaede/internal/model"
)

// sdkModuleProviders 从公开库模块出发递归收集安装时需要的全部导入，
// 包括其他组件提供的分区。
// 导入链若经过无法随 SDK 安装的非库目标则报错。
func sdkModuleProviders(p *plan) (map[string]bool, error) {
	wanted := make(map[string]bool)
	var require func(*moduleUnit) error
	require = func(record *moduleUnit) error {
		if wanted[record.provides] {
			return nil
		}
		if !library(record.source.unit.kind) {
			return fmt.Errorf("MODULE_SDK_UNAVAILABLE: module %s belongs to non-library target %s", record.provides, record.source.unit.key)
		}
		wanted[record.provides] = true
		for _, name := range record.requires {
			if err := require(p.modules.providers[name]); err != nil {
				return err
			}
		}
		return nil
	}
	for _, record := range p.modules.order {
		if library(record.source.unit.kind) && publicModule(record) {
			if err := require(record); err != nil {
				return nil, err
			}
		}
	}
	return wanted, nil
}

// exportModules 向导出快照加入该单元的模块接口。预编译包沿用已验证的文件，
// 本次生成的接口按模块名分配安装路径，并再次核对捕获时的摘要。
func (s *exportSnapshot) exportModules(p *plan, u *unit) ([]model.PrebuiltModule, error) {
	if p.modules == nil {
		return nil, nil
	}
	if u.prebuilt != nil {
		for _, module := range u.prebuilt.component.Modules {
			file, err := u.prebuilt.verifiedFile(module.Source)
			if err != nil {
				return nil, err
			}
			if err := s.addInput(file, module.Source, 0o644); err != nil {
				return nil, err
			}
		}
		return u.prebuilt.component.Modules, nil
	}
	var modules []model.PrebuiltModule
	for _, record := range p.modules.order {
		if record.source.unit != u || record.provides == "" {
			continue
		}
		product := p.moduleProducts[record.provides]
		if product.sdkSource == "" {
			continue
		}
		destination := path.Join("share/cpx/modules", u.pkg, u.name, digest(record.provides)[:20]+".cppm")
		if err := s.addInput(product.sdkSource, destination, 0o644); err != nil {
			return nil, fmt.Errorf("export module %s: %w", record.provides, err)
		}
		file := s.inputs[path.Join(exportViewFiles, destination)]
		if file.digest != product.sdkSHA256 {
			return nil, fmt.Errorf("WORKSPACE_CHANGED: captured SDK interface for %s changed during the build", record.provides)
		}
		modules = append(modules, model.PrebuiltModule{
			Name: record.provides, Source: destination, SHA256: file.digest, Public: publicModule(record), Preprocessed: true,
		})
	}
	return modules, nil
}

// captureSDKModule 捕获可供 SDK 使用的预处理接口，复核时间宏、提供者及导入集合，
// 再用消费方参数试编译。
func (b executor) captureSDKModule(ctx context.Context, provider *moduleUnit, tool string, flags, imports []string, output string) error {
	u, source := provider.source.unit, provider.source.path
	var stdout bytes.Buffer
	args := modulePreprocessArgs(b.opt, append(slices.Clone(flags), imports...), source)
	if err := b.commandOutput(ctx, u.dir, tool, args, &stdout); err != nil {
		return err
	}
	var dates datePragmaAudit
	_, _ = dates.Write(stdout.Bytes())
	dates.finishLine()
	if dates.suppressed {
		return fmt.Errorf("compiler input disables the date and time diagnostic")
	}
	payload, err := sdkModulePayload(&stdout, provider.provides)
	if err != nil {
		return err
	}
	found, err := scanPreprocessedModule(bytes.NewReader(payload))
	if err != nil {
		return err
	}
	if found.provides != provider.provides || publicModule(&found) != publicModule(provider) ||
		!slices.Equal(slices.Sorted(slices.Values(found.requires)), slices.Sorted(slices.Values(provider.requires))) {
		return fmt.Errorf("preprocessed source differs from the discovered module graph")
	}
	if err := os.WriteFile(output, payload, 0o600); err != nil {
		return err
	}
	// 在暂存目录中重放 SDK 消费方的编译过程，确认接口不再依赖生产方的包含目录和宏定义。
	replay := append(sdkModuleFlags(flags), imports...)
	check := filepath.Join(filepath.Dir(output), filepath.Base(output)+".pcm")
	defer os.Remove(check)
	return b.executeModuleBMI(ctx, filepath.Dir(output), tool, replay, output, check, "")
}

// modulePreprocessArgs 选择驱动能识别的语言模式，
// 预处理时也对系统头中展开的日期和时间宏报错。
func modulePreprocessArgs(opt Options, flags []string, source string) []string {
	language := "c++-module"
	if zigToolchain(opt.Tools) {
		language = "c++"
	}
	return append(scanFlags(flags), "-x", language, "-E", "-Wsystem-headers", "-Werror=date-time", source)
}

// sdkModuleFlags 移除生产方的强制包含、包含目录与宏定义，限制预定义宏，
// 避免再次解释已经展开的配置。
func sdkModuleFlags(flags []string) []string {
	var replay []string
	for i := 0; i < len(flags); i++ {
		flag := flags[i]
		switch flag {
		case "-D", "-I", "-isystem", "-include", "-iquote", "-imacros":
			i++
		default:
			if !strings.HasPrefix(flag, "-D") {
				replay = append(replay, flag)
			}
		}
	}
	return append(replay, "-undef", "-Werror=date-time")
}

// sdkModulePayload 将行标记里的生产方文件路径按首次出现的顺序改为模块内编号，
// 保留包含层级、行号和系统头属性。
func sdkModulePayload(input *bytes.Buffer, module string) ([]byte, error) {
	var payload bytes.Buffer
	var lexer moduleLexer
	names := make(map[string]string)
	scanner := bufio.NewReader(input)
	for {
		line, err := scanner.ReadString('\n')
		if err != nil && err != io.EOF {
			return nil, err
		}
		if err == io.EOF && line == "" {
			break
		}
		line = strings.TrimRight(line, "\r\n")
		// 原始字符串或块注释中也可能出现形似指令的文本，只有处于两者之外时才能改写行标记。
		if lexer.rawEnd == "" && !lexer.comment {
			if _, _, marker := moduleLineMarker(line); marker {
				start := strings.IndexByte(line, '"')
				quoted, err := strconv.QuotedPrefix(line[start:])
				if err != nil {
					return nil, fmt.Errorf("invalid compiler line marker: %w", err)
				}
				name, err := strconv.Unquote(quoted)
				if err != nil {
					return nil, err
				}
				if !strings.HasPrefix(name, "<") || !strings.HasSuffix(name, ">") {
					if names[name] == "" {
						names[name] = fmt.Sprintf("cpx-sdk-module/%s/%d", digest(module)[:20], len(names))
					}
					line = line[:start] + strconv.Quote(names[name]) + line[start+len(quoted):]
				}
			} else if fields := strings.Fields(strings.TrimSpace(line)); len(fields) != 0 && strings.HasPrefix(fields[0], "#") {
				directive := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "#"))
				if len(directive) == 0 || directive[0] != "pragma" {
					return nil, fmt.Errorf("preprocessed interface retains an unsupported directive: %s", line)
				}
			}
		}
		if err := lexer.line(line, func(string) error { return nil }); err != nil {
			return nil, err
		}
		payload.WriteString(line)
		payload.WriteByte('\n')
	}
	return payload.Bytes(), nil
}
