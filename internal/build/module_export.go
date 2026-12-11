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

	"cpx/internal/model"
)

// An installed module needs its entire import closure, including partitions
// implemented by a different installed component.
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
	// Exercise the same compiler invocation used by an SDK consumer. Run it
	// from the staging directory without the producer's includes or defines.
	replay := append(sdkModuleFlags(flags), imports...)
	check := filepath.Join(filepath.Dir(output), filepath.Base(output)+".pcm")
	defer os.Remove(check)
	return b.executeModuleBMI(ctx, filepath.Dir(output), tool, replay, output, check, "")
}

func modulePreprocessArgs(opt Options, flags []string, source string) []string {
	language := "c++-module"
	if zigToolchain(opt.Tools) {
		language = "c++"
	}
	return append(scanFlags(flags), "-x", language, "-E", "-Wsystem-headers", "-Werror=date-time", source)
}

func sdkModuleFlags(flags []string) []string {
	var replay []string
	for i := 0; i < len(flags); i++ {
		flag := flags[i]
		switch flag {
		case "-D", "-I", "-isystem", "-include", "-iquote", "-imacros", "-F", "-iframework":
			i++
		default:
			if !strings.HasPrefix(flag, "-D") {
				replay = append(replay, flag)
			}
		}
	}
	return append(replay, "-undef", "-Werror=date-time")
}

// Keep include depth, source locations and system-header attributes while
// removing the supplier's filesystem paths from the compiler's line markers.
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
