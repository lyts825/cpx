package cli

import (
	"bytes"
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
	"github.com/Masterminds/semver/v3"
	"github.com/pelletier/go-toml/v2"
)

func isScriptPath(arg string) bool {
	switch strings.ToLower(filepath.Ext(arg)) {
	case ".cpp", ".cc", ".cxx", ".c++", ".c", ".m", ".mm":
		return true
	default:
		return false
	}
}

func scriptUsesC(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".c", ".m":
		return true
	default:
		return false
	}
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

type parsedDepSpec struct {
	name, registry, version string
	versioned               bool
}

func parseScriptDepSpec(spec, path string) (parsedDepSpec, error) {
	name, rangeText, versioned := strings.Cut(spec, "@")
	if !versioned {
		for i := 0; i < len(spec); i++ {
			switch spec[i] {
			case '>', '<', '=', '^', '~', '!':
				name = spec[:i]
				rangeText = spec[i:]
				if strings.HasPrefix(rangeText, "==") {
					rangeText = "=" + strings.TrimPrefix(rangeText, "==")
				} else if strings.HasPrefix(rangeText, "~=") {
					rangeText = "~" + strings.TrimPrefix(rangeText, "~=")
				}
				versioned = true
			}
			if versioned {
				break
			}
		}
	}
	source, pkg, qualified := strings.Cut(name, "/")
	if qualified {
		name = pkg
	} else {
		source = ""
	}
	if !model.ValidName(name) || qualified && !model.ValidName(source) {
		return parsedDepSpec{}, fmt.Errorf("MANIFEST_INVALID: 无效的依赖声明 %q，应为 [注册表/]包名[@约束]", spec)
	}
	if !versioned && path == "" {
		rangeText = "*"
	}
	if versioned {
		if _, err := semver.NewConstraint(rangeText); err != nil || rangeText == "" {
			return parsedDepSpec{}, fmt.Errorf("MANIFEST_INVALID: 无效的版本约束 %q", rangeText)
		}
	}
	if path != "" && qualified {
		return parsedDepSpec{}, usageError("--path 不能与带注册表前缀的依赖同时使用")
	}
	return parsedDepSpec{name: name, registry: source, version: rangeText, versioned: versioned}, nil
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
			for _, spec := range listDoc.Dependencies {
				parsed, err := parseScriptDepSpec(strings.TrimSpace(spec), "")
				if err != nil {
					return meta, span, err
				}
				meta.Dependencies[parsed.name] = model.Dependency{
					Registry: parsed.registry,
					Version:  parsed.version,
				}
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
		if dep.Path != "" || dep.Prefix != "" || dep.URL != "" || len(dep.Features) != 0 || len(dep.Components) != 0 || dep.Public || dep.Optional || dep.WholeArchive || len(dep.When) != 0 {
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
			fmt.Fprintf(&body, "%s = { %s }\n", formatScriptTOMLKey(name), strings.Join(scriptDepFields(meta.Dependencies[name]), ", "))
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

func formatScriptTOMLKey(name string) string {
	if name == "" {
		return strconv.Quote(name)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return strconv.Quote(name)
		}
	}
	return name
}

func scriptDepFields(dep model.Dependency) []string {
	var fields []string
	if dep.Path != "" {
		fields = append(fields, "path = "+strconv.Quote(filepath.ToSlash(dep.Path)))
	}
	if dep.Prefix != "" {
		fields = append(fields, "prefix = "+strconv.Quote(filepath.ToSlash(dep.Prefix)))
	}
	if dep.URL != "" {
		fields = append(fields, "url = "+strconv.Quote(dep.URL), "sha256 = "+strconv.Quote(dep.SHA256))
		if dep.Port != "" {
			fields = append(fields, "port = "+strconv.Quote(dep.Port))
		}
	}
	if dep.Registry != "" {
		fields = append(fields, "registry = "+strconv.Quote(dep.Registry))
	}
	if dep.Version != "" {
		fields = append(fields, "version = "+strconv.Quote(dep.Version))
	}
	if dep.Public {
		fields = append(fields, "public = true")
	}
	if dep.Optional {
		fields = append(fields, "optional = true")
	}
	if dep.WholeArchive {
		fields = append(fields, "whole-archive = true")
	}
	if len(dep.Features) != 0 {
		fields = append(fields, "features = ["+quotedList(dep.Features)+"]")
	}
	if len(dep.Components) != 0 {
		fields = append(fields, "components = ["+quotedList(dep.Components)+"]")
	}
	if dep.Workspace {
		fields = append(fields, "workspace = true")
	}
	if len(dep.When) != 0 {
		var conditions []string
		for _, name := range slices.Sorted(maps.Keys(dep.When)) {
			conditions = append(conditions, formatScriptTOMLKey(name)+" = "+strconv.Quote(dep.When[name]))
		}
		fields = append(fields, "when = { "+strings.Join(conditions, ", ")+" }")
	}
	return fields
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
		for _, raw := range specs {
			parsed, err := parseScriptDepSpec(raw, o.values["path"])
			if err != nil {
				return err
			}
			dep := meta.Dependencies[parsed.name]
			if o.values["path"] != "" {
				dep.Path = filepath.ToSlash(o.values["path"])
				dep.Registry = ""
			} else if parsed.registry != "" {
				dep.Registry = parsed.registry
				dep.Path = ""
			}
			if o.values["path"] != "" || parsed.registry != "" {
				dep.Prefix, dep.URL, dep.SHA256, dep.Port, dep.Workspace = "", "", "", "", false
			}
			if parsed.versioned || dep.Version == "" && dep.Path == "" {
				dep.Version = parsed.version
			}
			if len(o.features) != 0 {
				dep.Features = slices.Clone(o.features)
			}
			dep.Public = dep.Public || o.values["public"] != ""
			dep.Optional = dep.Optional || o.values["optional"] != ""
			meta.Dependencies[parsed.name] = dep
			added = append(added, parsed.name)
		}
	case "remove":
		byLower := make(map[string]string, len(meta.Dependencies))
		for name := range meta.Dependencies {
			byLower[strings.ToLower(name)] = name
		}
		for _, name := range o.positional {
			existing := byLower[strings.ToLower(name)]
			if existing == "" {
				return fmt.Errorf("MANIFEST_INVALID: 脚本 %s 未声明依赖 %q", filepath.Base(scriptPath), name)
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
	for _, spec := range o.with {
		parsed, err := parseScriptDepSpec(strings.TrimSpace(spec), "")
		if err != nil {
			return err
		}
		deps[parsed.name] = model.Dependency{
			Registry: parsed.registry,
			Version:  parsed.version,
		}
	}

	cache, err := cacheDirectory(o.values["cache-dir"])
	if err != nil {
		return err
	}
	ctx, releaseCache, err := platform.LeaseCacheContext(ctx, cache, platform.SharedLease)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	defer releaseAfter(&resultErr, releaseCache)

	target := o.values["target"]
	if target == "" {
		target = toolchain.HostTarget()
	}
	if !model.SupportedTarget(target) {
		return fmt.Errorf("TARGET_UNSUPPORTED: %s", target)
	}
	if target != toolchain.HostTarget() {
		return fmt.Errorf("TARGET_RESOURCE_MISSING: 当前发行文件提供 %s 工具链，请在 %s 主机上运行", toolchain.HostTarget(), target)
	}

	registryDir := o.values["registry-dir"]
	if registryDir == "" {
		registryDir = os.Getenv("CPX_REGISTRY_DIR")
	}
	if registryDir != "" {
		registryDir, err = filepath.Abs(registryDir)
		if err != nil {
			return err
		}
	}

	// Fill default registry for unqualified dependencies when unambiguous.
	if err := fillScriptDefaultRegistry(ctx, cache, registryDir, meta, deps); err != nil {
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

	opt := resolve.Options{
		Context:           ctx,
		Target:            target,
		RegistryDir:       registryDir,
		CacheDir:          cache,
		Profile:           o.values["profile"],
		Locked:            o.values["locked"] != "",
		Frozen:            o.values["frozen"] != "",
		Offline:           o.values["offline"] != "",
		Fetch:             o.values["fetch"] != "",
		Progress:          o.downloadProgress(errOut),
		Features:          o.features,
		AllFeatures:       o.values["all-features"] != "",
		NoDefaultFeatures: o.values["no-default-features"] != "",
		Conditions:        o.conditions,
		WorkspacePackage:  o.values["workspace-package"],
	}
	o.positional, o.forward, o.releaseScript = nil, forwarded, releaseScript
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
	names, err := store.Names()
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return withHint(
			fmt.Errorf("OFFLINE_OBJECT_MISSING: 未找到可用注册表来解析脚本依赖"),
			"通过 `--registry-dir <路径>` 指定离线注册表，或在用户 `registries.toml` / 脚本 `// /// cpx` 块中配置 `[registries]`",
		)
	}
	if len(names) > 1 {
		return withHint(
			usageError("存在多个可用注册表（%s），请用 `注册表/包名` 明确指定来源", strings.Join(names, "、")),
			fmt.Sprintf("例如 `--with %s/<包名>`", names[0]),
		)
	}
	for name, dep := range deps {
		if dep.Registry == "" && dep.Path == "" && dep.Prefix == "" && dep.URL == "" {
			dep.Registry = names[0]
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
			fmt.Fprintf(&b, "%s = { %s }\n", formatScriptTOMLKey(name), strings.Join(scriptDepFields(deps[name]), ", "))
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
