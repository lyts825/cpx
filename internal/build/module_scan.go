package build

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"cpx/internal/model"
)

type moduleSource struct {
	unit *unit
	path string
}

func (src moduleSource) String() string {
	return src.unit.key + "/" + progressSource(src.unit.dir, src.path)
}

type moduleUnit struct {
	source   moduleSource
	provides string
	requires []string
	exported bool
}

type moduleGraph struct {
	sources   map[moduleSource]*moduleUnit
	providers map[string]*moduleUnit
	order     []*moduleUnit
}

func moduleExtension(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".cppm", ".ixx":
		return true
	}
	return false
}

func modulePlanCandidate(p *plan) bool {
	for _, u := range p.units {
		for _, src := range u.sources {
			if moduleExtension(src) || sourceLanguage(src) == "c++" && model.CXXLevel(u.standard) >= 2020 && moduleHint(src) {
				return true
			}
		}
	}
	return false
}

func moduleHint(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	for {
		part, err := reader.ReadSlice('\n')
		if bytes.Contains(part, []byte("module")) || bytes.Contains(part, []byte("import")) {
			return true
		}
		if err != nil && err != bufio.ErrBufferFull {
			return false
		}
	}
}

func (b executor) scanModules(ctx context.Context, p *plan) (*moduleGraph, error) {
	var units []*moduleUnit
	for _, u := range p.units {
		for _, path := range u.sources {
			if sourceLanguage(path) != "c++" {
				continue
			}
			src := moduleSource{u, path}
			if model.CXXLevel(u.standard) < 2020 {
				if moduleExtension(path) {
					return nil, fmt.Errorf("MODULE_UNSUPPORTED: %s requires C++20 or newer", src)
				}
				continue
			}
			tool, flags := b.nativeCompileFlags(p, u, path)
			flags = pchTextualFlags(u, path, flags)
			found, err := b.scanModuleSource(ctx, src, tool, scanFlags(flags))
			if err != nil {
				return nil, fmt.Errorf("MODULE_SCAN_FAILED: %s: %w", src, err)
			}
			if found.provides != "" || len(found.requires) != 0 {
				found.source = src
				units = append(units, &found)
			}
		}
	}
	return orderModuleGraph(units)
}

func (b executor) scanModuleSource(ctx context.Context, src moduleSource, compiler string, flags []string) (moduleUnit, error) {
	if module, _ := src.unit.sdkModule(src.path); module.Preprocessed {
		file, err := os.Open(src.path)
		if err != nil {
			return moduleUnit{}, err
		}
		defer file.Close()
		return scanPreprocessedModule(file)
	}
	if !zigToolchain(b.opt.Tools) && inlineModuleScan(compiler, src.path, flags) {
		for _, executable := range []string{"bin/clang-scan-deps", "bin/clang-scan-deps.exe"} {
			if scanner, ok := b.opt.Tools.VerifiedFile(executable); ok {
				return b.scanP1689(ctx, src, scanner, compiler, flags)
			}
		}
	}
	reader, writer := io.Pipe()
	type result struct {
		record moduleUnit
		err    error
	}
	parsed := make(chan result, 1)
	go func() {
		record, err := scanPreprocessedModule(reader)
		_ = reader.CloseWithError(err)
		parsed <- result{record, err}
	}()
	args := append(slices.Clone(flags), "-E", filepath.ToSlash(src.path))
	toolErr := b.commandOutput(ctx, src.unit.dir, compiler, args, writer)
	_ = writer.Close()
	scan := <-parsed
	if scan.err != nil {
		return moduleUnit{}, scan.err
	}
	return scan.record, toolErr
}

func inlineModuleScan(compiler, source string, flags []string) bool {
	if runtime.GOOS != "windows" {
		return true
	}
	// The scanner's -- compiler boundary does not use the driver's response
	// file format. The offline preprocessor supports large Windows argvs.
	size := len(compiler) + len(source)
	for _, flag := range flags {
		size += len(flag) + 1
	}
	return size <= responseThreshold
}

func moduleScannerExecutable(path string) bool {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(path)), ".exe") == "clang-scan-deps"
}

type p1689Unit struct {
	LogicalName    string `json:"logical-name"`
	IsInterface    bool   `json:"is-interface"`
	UniqueOnSource bool   `json:"unique-on-source-path"`
	LookupMethod   string `json:"lookup-method"`
}

func (b executor) scanP1689(ctx context.Context, src moduleSource, scanner, compiler string, flags []string) (moduleUnit, error) {
	// Add a logical primary output for P1689. Scanning does not write an
	// object, and the scheduler assigns real output paths after validation.
	args := append([]string{"-format=p1689", "--", compiler}, flags...)
	args = append(args, "-c", filepath.ToSlash(src.path), "-o", "cpx-module-scan.o")
	var stdout bytes.Buffer
	if err := b.commandOutput(ctx, src.unit.dir, scanner, args, &stdout); err != nil {
		return moduleUnit{}, err
	}
	return readP1689(&stdout)
}

func readP1689(input io.Reader) (moduleUnit, error) {
	var document struct {
		Version  int `json:"version"`
		Revision int `json:"revision"`
		Rules    []struct {
			Provides []p1689Unit `json:"provides"`
			Requires []p1689Unit `json:"requires"`
		} `json:"rules"`
	}
	dec := json.NewDecoder(input)
	if err := dec.Decode(&document); err != nil {
		return moduleUnit{}, err
	}
	if dec.Decode(new(any)) != io.EOF || document.Version != 1 || document.Revision != 0 || len(document.Rules) != 1 {
		return moduleUnit{}, fmt.Errorf("expected one P1689 version 1, revision 0 translation unit")
	}
	rule := document.Rules[0]
	var unit moduleUnit
	for _, provide := range rule.Provides {
		if unit.provides != "" || provide.UniqueOnSource || !validModuleName(provide.LogicalName) {
			return moduleUnit{}, fmt.Errorf("invalid or multiple named module providers in P1689 output")
		}
		unit.provides, unit.exported = provide.LogicalName, provide.IsInterface
	}
	for _, require := range rule.Requires {
		if !validModuleName(require.LogicalName) || require.UniqueOnSource || (require.LookupMethod != "" && require.LookupMethod != "by-name") {
			return moduleUnit{}, fmt.Errorf("MODULE_UNSUPPORTED: header-unit imports are unsupported")
		}
		unit.requires = append(unit.requires, require.LogicalName)
	}
	unit.requires = unique(unit.requires)
	return unit, nil
}

func orderModuleGraph(units []*moduleUnit) (*moduleGraph, error) {
	g := &moduleGraph{sources: make(map[moduleSource]*moduleUnit), providers: make(map[string]*moduleUnit)}
	for _, u := range units {
		g.sources[u.source] = u
		if u.provides == "" {
			continue
		}
		if previous := g.providers[u.provides]; previous != nil {
			return nil, fmt.Errorf("MODULE_DUPLICATE: %q provided by %s and %s", u.provides, previous.source, u.source)
		}
		g.providers[u.provides] = u
	}
	active := make(map[*moduleUnit]bool)
	done := make(map[*moduleUnit]bool)
	var stack []*moduleUnit
	var visit func(*moduleUnit) error
	visit = func(u *moduleUnit) error {
		if done[u] {
			return nil
		}
		if active[u] {
			start := slices.Index(stack, u)
			cycle := make([]string, 0, len(stack)-start+1)
			for _, at := range stack[start:] {
				cycle = append(cycle, at.provides)
			}
			return fmt.Errorf("MODULE_CYCLE: %s", strings.Join(append(cycle, u.provides), " -> "))
		}
		active[u] = true
		stack = append(stack, u)
		visible := map[*unit]bool{u.source.unit: true}
		u.source.unit.visitCompileDependencies(func(dep *unit) { visible[dep] = true })
		for _, name := range u.requires {
			provider := g.providers[name]
			if provider == nil {
				return fmt.Errorf("MODULE_MISSING: %s imports %q, which has no provider", u.source, name)
			}
			if !visible[provider.source.unit] {
				return fmt.Errorf("MODULE_MISSING: %s imports %q from %s without a visible dependency", u.source, name, provider.source)
			}
			if err := visit(provider); err != nil {
				return err
			}
		}
		stack = stack[:len(stack)-1]
		delete(active, u)
		done[u] = true
		g.order = append(g.order, u)
		return nil
	}
	for _, u := range units {
		if err := visit(u); err != nil {
			return nil, err
		}
	}
	return g, nil
}
