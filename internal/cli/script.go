package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/registry"
	"cpx/internal/resolve"
	"cpx/internal/toolchain"
	"github.com/pelletier/go-toml/v2"
)

func isScriptPath(arg string) bool {
	switch strings.ToLower(filepath.Ext(arg)) {
	case ".cpp", ".cc", ".cxx", ".c++", ".c":
		return true
	default:
		return false
	}
}

func scriptUsesC(path string) bool {
	return strings.EqualFold(filepath.Ext(path), ".c")
}

type scriptMetadata struct {
	Edition         string
	Dependencies    map[string]model.Dependency
	Defines         []string
	SystemLibraries []string
	Registries      map[string]model.Registry
	Mirrors         map[string]string
	Profiles        map[string]map[string]any
	ListStyleDeps   bool
}

func (meta scriptMetadata) configurationTOML() ([]byte, error) {
	return toml.Marshal(struct {
		Registries map[string]model.Registry `toml:"registries,omitempty"`
		Mirrors    map[string]string         `toml:"mirrors,omitempty"`
		Profiles   map[string]map[string]any `toml:"profiles,omitempty"`
	}{meta.Registries, meta.Mirrors, meta.Profiles})
}

type scriptBlockSpan struct {
	found      bool
	start, end int
}

func scriptDependencyList(specs []string) ([]resolve.DependencyEntry, error) {
	specs = slices.Clone(specs)
	for i, spec := range specs {
		specs[i] = strings.TrimSpace(spec)
	}
	return resolve.PrepareDependencyEdits(nil, specs, resolve.DependencyOptions{})
}

// parseScriptMetadata extracts an optional PEP-723-style `// /// cpx` block from
// a standalone C or C++ source file.
func parseScriptMetadata(data []byte) (scriptMetadata, scriptBlockSpan, error) {
	meta := scriptMetadata{
		Dependencies: make(map[string]model.Dependency),
	}
	var span scriptBlockSpan
	var tomlLines []string
	inBlock := false
	offset := 0
	for offset < len(data) {
		lineEnd := bytes.IndexByte(data[offset:], '\n')
		nextOffset := len(data)
		var rawLine []byte
		if lineEnd >= 0 {
			rawLine = data[offset : offset+lineEnd]
			nextOffset = offset + lineEnd + 1
		} else {
			rawLine = data[offset:]
		}
		line := strings.TrimRight(string(rawLine), "\r")
		if offset == 0 && strings.HasPrefix(line, "\ufeff") {
			line = strings.TrimPrefix(line, "\ufeff")
		}
		trimmed := strings.TrimSpace(line)
		if !inBlock {
			if trimmed == "// /// cpx" {
				if span.found {
					return meta, span, fmt.Errorf("MANIFEST_INVALID: 脚本中存在多个 `// /// cpx` 元数据块")
				}
				inBlock = true
				span.found = true
				span.start = offset
				if offset == 0 && bytes.HasPrefix(data, []byte("\ufeff")) {
					span.start += len("\ufeff")
				}
			}
		} else {
			if trimmed == "// ///" {
				inBlock = false
				span.end = nextOffset
			} else {
				left := strings.TrimLeft(line, " \t")
				if !strings.HasPrefix(left, "//") {
					return meta, span, fmt.Errorf("MANIFEST_INVALID: `// /// cpx` 元数据块内的每一行都必须以 `//` 开头")
				}
				content := strings.TrimPrefix(left, "//")
				if strings.HasPrefix(content, " ") {
					content = content[1:]
				}
				tomlLines = append(tomlLines, content)
			}
		}
		offset = nextOffset
	}
	if inBlock {
		return meta, span, fmt.Errorf("MANIFEST_INVALID: `// /// cpx` 元数据块缺少结束行 `// ///`")
	}
	if !span.found {
		return meta, span, nil
	}
	body := strings.Join(tomlLines, "\n") + "\n"
	var raw map[string]any
	if err := toml.Unmarshal([]byte(body), &raw); err != nil {
		return meta, span, fmt.Errorf("MANIFEST_INVALID: 脚本内联元数据语法有误: %w", err)
	}
	allowedKeys := []string{"edition", "dependencies", "defines", "system-libraries", "registries", "mirrors", "profiles"}
	for key := range raw {
		if !slices.Contains(allowedKeys, key) {
			return meta, span, fmt.Errorf("MANIFEST_INVALID: 脚本内联元数据不支持字段 %q", key)
		}
	}
	if profiles, ok := raw["profiles"]; ok {
		data, err := toml.Marshal(map[string]any{"profiles": profiles})
		if err == nil {
			err = model.ValidateProfilesTOML(data)
		}
		if err != nil {
			return meta, span, fmt.Errorf("MANIFEST_INVALID: 脚本内联元数据: %w", err)
		}
	}
	if depsVal, ok := raw["dependencies"]; ok {
		if _, isList := depsVal.([]any); isList {
			meta.ListStyleDeps = true
			var listDoc struct {
				Edition         string                    `toml:"edition"`
				Dependencies    []string                  `toml:"dependencies"`
				Defines         []string                  `toml:"defines"`
				SystemLibraries []string                  `toml:"system-libraries"`
				Registries      map[string]model.Registry `toml:"registries"`
				Mirrors         map[string]string         `toml:"mirrors"`
				Profiles        map[string]map[string]any `toml:"profiles"`
			}
			if err := toml.NewDecoder(strings.NewReader(body)).DisallowUnknownFields().Decode(&listDoc); err != nil {
				return meta, span, fmt.Errorf("MANIFEST_INVALID: 脚本内联元数据: %w", err)
			}
			meta.Edition = listDoc.Edition
			meta.Defines = listDoc.Defines
			meta.SystemLibraries = listDoc.SystemLibraries
			meta.Registries = listDoc.Registries
			meta.Mirrors = listDoc.Mirrors
			meta.Profiles = listDoc.Profiles
			entries, err := scriptDependencyList(listDoc.Dependencies)
			if err != nil {
				return meta, span, fmt.Errorf("MANIFEST_INVALID: 脚本内联元数据: %w", err)
			}
			for _, entry := range entries {
				meta.Dependencies[entry.Name] = entry.Value
			}
			return meta, span, nil
		}
	}
	var tableDoc struct {
		Edition         string                    `toml:"edition"`
		Dependencies    map[string]any            `toml:"dependencies"`
		Defines         []string                  `toml:"defines"`
		SystemLibraries []string                  `toml:"system-libraries"`
		Registries      map[string]model.Registry `toml:"registries"`
		Mirrors         map[string]string         `toml:"mirrors"`
		Profiles        map[string]map[string]any `toml:"profiles"`
	}
	if err := toml.NewDecoder(strings.NewReader(body)).DisallowUnknownFields().Decode(&tableDoc); err != nil {
		return meta, span, fmt.Errorf("MANIFEST_INVALID: 脚本内联元数据: %w", err)
	}
	meta.Edition = tableDoc.Edition
	if tableDoc.Dependencies != nil {
		deps, err := model.DecodeDependencyTable(tableDoc.Dependencies)
		if err != nil {
			return meta, span, fmt.Errorf("MANIFEST_INVALID: 脚本内联元数据: %w", err)
		}
		if len(resolve.DependencyNames(deps)) != len(deps) {
			return meta, span, fmt.Errorf("MANIFEST_INVALID: 脚本存在仅大小写不同的同名依赖")
		}
		meta.Dependencies = deps
	}
	meta.Defines = tableDoc.Defines
	meta.SystemLibraries = tableDoc.SystemLibraries
	meta.Registries = tableDoc.Registries
	meta.Mirrors = tableDoc.Mirrors
	meta.Profiles = tableDoc.Profiles
	return meta, span, nil
}

func renderScriptMetadataBlock(meta scriptMetadata, nl string) (string, error) {
	var body strings.Builder
	if meta.Edition != "" {
		fmt.Fprintf(&body, "edition = %q\n", meta.Edition)
	}
	if len(meta.Defines) != 0 {
		fmt.Fprintf(&body, "defines = [%s]\n", quotedList(meta.Defines))
	}
	if len(meta.SystemLibraries) != 0 {
		fmt.Fprintf(&body, "system-libraries = [%s]\n", quotedList(meta.SystemLibraries))
	}
	canUseList := meta.ListStyleDeps
	for _, dep := range meta.Dependencies {
		if dep.Path != "" || dep.Prefix != "" || dep.URL != "" || dep.Workspace || len(dep.Features) != 0 || len(dep.Components) != 0 || dep.Public || dep.Optional || dep.WholeArchive || len(dep.When) != 0 {
			canUseList = false
			break
		}
	}
	names := slices.Sorted(maps.Keys(meta.Dependencies))
	if canUseList {
		if len(names) == 0 {
			body.WriteString("dependencies = []\n")
		} else {
			body.WriteString("dependencies = [\n")
			for _, name := range names {
				dep := meta.Dependencies[name]
				spec := name
				if dep.Registry != "" {
					spec = dep.Registry + "/" + spec
				}
				if dep.Version != "" && dep.Version != "*" {
					spec += "@" + dep.Version
				}
				fmt.Fprintf(&body, "  %q,\n", spec)
			}
			body.WriteString("]\n")
		}
	} else if len(names) != 0 {
		body.WriteString("[dependencies]\n")
		for _, name := range names {
			fmt.Fprintln(&body, resolve.FormatDependency(name, meta.Dependencies[name]))
		}
	}
	config, err := meta.configurationTOML()
	if err != nil {
		return "", err
	}
	body.Write(config)
	var out strings.Builder
	out.WriteString("// /// cpx" + nl)
	for _, line := range strings.Split(strings.TrimSuffix(body.String(), "\n"), "\n") {
		if line == "" {
			continue
		}
		out.WriteString("// " + line + nl)
	}
	out.WriteString("// ///" + nl)
	return out.String(), nil
}

func quotedList(items []string) string {
	quoted := make([]string, len(items))
	for i, item := range items {
		quoted[i] = strconv.Quote(item)
	}
	return strings.Join(quoted, ", ")
}

func editScriptDependenciesCommand(cmdName string, o options, out, errOut io.Writer) (resultErr error) {
	scriptPath, err := filepath.Abs(o.values["script"])
	if err != nil {
		return err
	}
	if !isScriptPath(scriptPath) {
		return usageError("--script 需要 C/C++ 源文件，收到 %q", o.values["script"])
	}
	if o.values["package"] != "" || o.values["dev"] != "" {
		return usageError("--script 不能与 --package 或 --dev 一起使用")
	}
	scriptPath, err = scriptEditPath(scriptPath)
	if err != nil {
		return err
	}
	release, acquired, err := platform.TryDirectoryLease(filepath.Dir(scriptPath))
	if err != nil {
		return err
	}
	if !acquired {
		return fmt.Errorf("WORKSPACE_BUSY: 脚本目录正在被另一个 cpx 进程修改")
	}
	defer releaseAfter(&resultErr, release)
	info, err := os.Stat(scriptPath)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return usageError("脚本路径 %q 应指向普通源文件", scriptPath)
	}
	data, err := os.ReadFile(scriptPath)
	if err != nil {
		return err
	}
	meta, span, err := parseScriptMetadata(data)
	if err != nil {
		return err
	}
	if !span.found {
		meta.ListStyleDeps = true
		if scriptUsesC(scriptPath) {
			meta.Edition = "c17"
		} else {
			meta.Edition = "c++20"
		}
	}
	var added, removed []string
	switch cmdName {
	case "add":
		specs := o.positional
		if o.values["path"] != "" && len(specs) == 0 {
			depDir := o.values["path"]
			if !filepath.IsAbs(depDir) {
				depDir = filepath.Join(filepath.Dir(scriptPath), depDir)
			}
			depManifest, err := model.LoadManifest(depDir)
			if err != nil {
				return fmt.Errorf("MANIFEST_INVALID: 读取本地路径依赖 %s 失败: %w", o.values["path"], err)
			}
			specs = []string{depManifest.Package.Name}
		}
		entries, err := resolve.PrepareDependencyEdits(meta.Dependencies, specs, resolve.DependencyOptions{
			Path: filepath.ToSlash(o.values["path"]), Features: o.features, When: o.when,
			Public: o.values["public"] != "", Optional: o.values["optional"] != "",
		})
		if err != nil {
			return err
		}
		for _, entry := range entries {
			meta.Dependencies[entry.Name] = entry.Value
			added = append(added, entry.Name)
		}
	case "remove":
		byLower := resolve.DependencyNames(meta.Dependencies)
		for _, name := range o.positional {
			existing := byLower[strings.ToLower(name)]
			if existing == "" {
				return fmt.Errorf("MANIFEST_INVALID: 脚本 %s 未声明依赖 %q", filepath.Base(scriptPath), name)
			}
			if _, ok := meta.Dependencies[existing]; !ok {
				return usageError("依赖 %q 重复指定", name)
			}
			delete(meta.Dependencies, existing)
			removed = append(removed, existing)
		}
	}
	updated, err := updateScriptMetadata(data, span, meta)
	if err != nil {
		return err
	}
	if err := writeFileIfChanged(scriptPath, updated, info.Mode().Perm()); err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, dependencyResult{Command: cmdName, Path: scriptPath})
	}
	if o.showProgress() {
		ui := newTerminalUI(errOut, o.color)
		fmt.Fprintf(errOut, "已更新脚本元数据 %s\n", ui.bold(filepath.Base(scriptPath)))
		for _, name := range added {
			fmt.Fprintf(errOut, " %s %s\n", ui.green("+"), ui.bold(name))
		}
		for _, name := range removed {
			fmt.Fprintf(errOut, " %s %s\n", ui.red("-"), ui.bold(name))
		}
	}
	return nil
}

func scriptEditPath(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return filepath.EvalSymlinks(path)
	}
	return path, nil
}

func updateScriptMetadata(data []byte, span scriptBlockSpan, meta scriptMetadata) ([]byte, error) {
	nl := "\n"
	if bytes.Contains(data, []byte("\r\n")) {
		nl = "\r\n"
	}
	block, err := renderScriptMetadataBlock(meta, nl)
	if err != nil {
		return nil, err
	}
	var updated bytes.Buffer
	if !span.found {
		if bytes.HasPrefix(data, []byte("\ufeff")) {
			span.start = len("\ufeff")
		}
		span.end = span.start
		if span.end < len(data) && data[span.end] != '\n' && data[span.end] != '\r' {
			block += nl
		}
	}
	updated.Write(data[:span.start])
	updated.WriteString(block)
	updated.Write(data[span.end:])
	return updated.Bytes(), nil
}

func runScriptCommand(ctx context.Context, scriptArg string, forwarded []string, executable string, o options, out, errOut io.Writer) (resultErr error) {
	if !isScriptPath(scriptArg) {
		return usageError("--script 需要 C/C++ 源文件，收到 %q", scriptArg)
	}
	absScript, err := filepath.Abs(scriptArg)
	if err != nil {
		return err
	}
	info, err := os.Stat(absScript)
	if err != nil {
		return fmt.Errorf("USAGE: 无法读取脚本文件 %q: %w", scriptArg, err)
	}
	if !info.Mode().IsRegular() {
		return usageError("脚本路径 %q 应指向普通源文件", scriptArg)
	}
	srcBytes, err := os.ReadFile(absScript)
	if err != nil {
		return err
	}
	meta, _, err := parseScriptMetadata(srcBytes)
	if err != nil {
		return err
	}
	useC := scriptUsesC(absScript)
	edition := meta.Edition
	if o.values["edition"] != "" {
		edition = o.values["edition"]
	}
	if edition == "" {
		if useC {
			edition = "c17"
		} else {
			edition = "c++20"
		}
	}
	if useC {
		if !slices.Contains([]string{"c89", "c90", "c99", "c11", "c17", "c23"}, edition) {
			return usageError("C 脚本不支持标准 %q；可选 c89、c90、c99、c11、c17、c23", edition)
		}
	} else if model.CXXLevel(edition) == 0 {
		return usageError("C++ 脚本不支持标准 %q", edition)
	}

	// Merge --with ephemeral dependencies on top of inline metadata.
	deps := make(map[string]model.Dependency, len(meta.Dependencies)+len(o.with))
	maps.Copy(deps, meta.Dependencies)
	entries, err := scriptDependencyList(o.with)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		declared := resolve.DependencyNames(deps)
		for _, entry := range entries {
			name := cmp.Or(declared[strings.ToLower(entry.Name)], entry.Name)
			deps[name] = entry.Value
		}
	}

	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return err
	}
	cache, target := opt.CacheDir, opt.Target
	ctx, releaseCache, err := platform.LeaseCacheContext(ctx, cache, platform.SharedLease)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	defer releaseAfter(&resultErr, releaseCache)

	if !model.SupportedTarget(target) {
		return fmt.Errorf("TARGET_UNSUPPORTED: %s", target)
	}
	if target != toolchain.HostTarget() {
		return fmt.Errorf("TARGET_RESOURCE_MISSING: 当前发行文件提供 %s 工具链，请在 %s 主机上运行", toolchain.HostTarget(), target)
	}

	// Fill default registry for unqualified dependencies when unambiguous.
	if err := fillScriptDefaultRegistry(ctx, cache, opt.RegistryDir, meta, deps); err != nil {
		return err
	}

	// Prepare deterministic cached synthetic workspace for this script.
	sum := sha256.Sum256([]byte(absScript))
	scripts := filepath.Join(cache, "scripts")
	scriptKey := hex.EncodeToString(sum[:8])
	scriptWorkDir := filepath.Join(scripts, scriptKey)
	srcDir := filepath.Join(scriptWorkDir, "src")
	leases := filepath.Join(scripts, ".leases")
	if err := os.MkdirAll(leases, 0o755); err != nil {
		return err
	}
	// The Windows sandbox copies workspace inputs. Keep the locked file
	// outside that tree so staging never attempts to read its leased byte.
	releaseScript, err := platform.LeaseFile(ctx, filepath.Join(leases, scriptKey+".lock"), platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer releaseAfter(&resultErr, releaseScript)
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		return err
	}
	// Resolve any relative path/prefix dependencies relative to the script directory.
	scriptDir := filepath.Dir(absScript)
	for name, dep := range deps {
		if dep.Path != "" {
			absDep := dep.Path
			if !filepath.IsAbs(absDep) {
				absDep = filepath.Join(scriptDir, filepath.FromSlash(dep.Path))
			}
			rel, err := filepath.Rel(scriptWorkDir, absDep)
			if err != nil {
				return fmt.Errorf("USAGE: 脚本本地依赖 %q 位于不同磁盘卷，无法从缓存目录 %s 相对定位；请使用 --cache-dir 指定同卷缓存", dep.Path, cache)
			}
			dep.Path = filepath.ToSlash(rel)
			deps[name] = dep
		}
		if dep.Prefix != "" {
			absPrefix := dep.Prefix
			if !filepath.IsAbs(absPrefix) {
				absPrefix = filepath.Join(scriptDir, filepath.FromSlash(dep.Prefix))
			}
			rel, err := filepath.Rel(scriptWorkDir, absPrefix)
			if err != nil {
				return fmt.Errorf("USAGE: 脚本 SDK 依赖 %q 位于不同磁盘卷，无法从缓存目录 %s 相对定位；请使用 --cache-dir 指定同卷缓存", dep.Prefix, cache)
			}
			dep.Prefix = filepath.ToSlash(rel)
			deps[name] = dep
		}
	}

	pkgName := initPackageName(strings.TrimSuffix(filepath.Base(absScript), filepath.Ext(absScript)))
	srcFile := filepath.Join(srcDir, filepath.Base(absScript))
	if err := writeFileIfChanged(srcFile, srcBytes, 0o644); err != nil {
		return err
	}
	manifestBytes, err := buildScriptManifest(pkgName, filepath.Base(absScript), target, useC, edition, meta, deps)
	if err != nil {
		return err
	}
	manifestFile := filepath.Join(scriptWorkDir, "cpx.toml")
	if err := writeFileIfChanged(manifestFile, manifestBytes, 0o644); err != nil {
		return err
	}

	opt.Context, opt.Progress = ctx, o.downloadProgress(errOut)
	o.positional, o.forward, o.releaseScript = nil, forwarded, releaseScript
	o.compilerRoot = filepath.Dir(absScript)
	if project, _, e := projectContext(o.compilerRoot); e == nil {
		o.compilerRoot = project
	}
	return buildCommand(ctx, "run", "", scriptWorkDir, executable, o, opt, nil, out, errOut)
}

func fillScriptDefaultRegistry(ctx context.Context, cache, registryDir string, meta scriptMetadata, deps map[string]model.Dependency) error {
	needsDefault := false
	for _, dep := range deps {
		if dep.Registry == "" && dep.Path == "" && dep.Prefix == "" && dep.URL == "" {
			needsDefault = true
			break
		}
	}
	if !needsDefault {
		return nil
	}
	synth := &model.Manifest{Registries: meta.Registries, Mirrors: meta.Mirrors}
	config, err := registry.LoadConfig(synth)
	if err != nil {
		return err
	}
	store, err := registry.OpenWithConfig(ctx, cache, registryDir, config,
		registry.FetchPolicy{}, nil)
	if err != nil {
		return err
	}
	source, err := store.DefaultSource()
	if err != nil {
		return withHint(err, "通过 `--registry-dir <路径>` 指定离线注册表，或用 `--with 注册表/包名` 明确指定来源")
	}
	for name, dep := range deps {
		if dep.Registry == "" && dep.Path == "" && dep.Prefix == "" && dep.URL == "" {
			dep.Registry = source
			deps[name] = dep
		}
	}
	return nil
}

func buildScriptManifest(pkgName, fileName, target string, useC bool, edition string, meta scriptMetadata, deps map[string]model.Dependency) ([]byte, error) {
	var b strings.Builder
	b.WriteString("format = 1\n\n")
	fmt.Fprintf(&b, "[workspace]\nresolve-targets = [{ target = %q }]\n\n", target)
	fmt.Fprintf(&b, "[package]\nname = %q\nversion = \"0.1.0\"\n", pkgName)
	if !useC {
		fmt.Fprintf(&b, "edition = %q\n", edition)
	}
	config, err := meta.configurationTOML()
	if err != nil {
		return nil, err
	}
	b.WriteString("\n")
	b.Write(config)
	if len(deps) != 0 {
		b.WriteString("\n[dependencies]\n")
		for _, name := range slices.Sorted(maps.Keys(deps)) {
			fmt.Fprintln(&b, resolve.FormatDependency(name, deps[name]))
		}
	}
	fmt.Fprintf(&b, "\n[[targets]]\nname = %q\nkind = \"bin\"\nsources = [%q]\n", pkgName, "src/"+fileName)
	if useC {
		fmt.Fprintf(&b, "c-standard = %q\n", edition)
	} else {
		fmt.Fprintf(&b, "cxx-standard = %q\n", edition)
	}
	if len(meta.Defines) != 0 {
		fmt.Fprintf(&b, "defines = [%s]\n", quotedList(meta.Defines))
	}
	if len(meta.SystemLibraries) != 0 {
		fmt.Fprintf(&b, "system-libraries = [%s]\n", quotedList(meta.SystemLibraries))
	}
	return []byte(b.String()), nil
}

func writeFileIfChanged(path string, content []byte, perm os.FileMode) error {
	existing, err := os.ReadFile(path)
	if err == nil && bytes.Equal(existing, content) {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return platform.AtomicWrite(path, perm, func(w io.Writer) error {
		_, err := w.Write(content)
		return err
	})
}
