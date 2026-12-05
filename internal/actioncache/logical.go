package actioncache

import (
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
)

const (
	WorkspacePath    = "/cpx-src"
	ToolchainPath    = "/cpx-toolchain"
	DependencyPath   = "/cpx-dep/"
	StagingPath      = "/cpx-stage"
	cachePath        = "/cpx-cache"
	nativePathPrefix = "native:"
)

// LogicalArguments normalizes paths using the same mappings as an action key.
func LogicalArguments(a Action) []string {
	a.paths = pathMappings(a)
	return a.keyArguments()
}

// LogicalEnvironment normalizes environment paths as an action key does.
func LogicalEnvironment(a Action) []string {
	a.paths = pathMappings(a)
	return a.keyEnvironment()
}

type pathMapping struct {
	disk    string
	logical string
}

func pathMappings(a Action) []pathMapping {
	paths := make([]pathMapping, 0, len(a.ImmutableRoots)+2)
	for _, root := range a.ImmutableRoots {
		if root.LogicalPath != "" {
			paths = append(paths, pathMapping{root.Path, root.LogicalPath})
		}
	}
	paths = append(paths, pathMapping{a.Workspace, WorkspacePath})
	if a.StagingRoot != "" {
		paths = append(paths, pathMapping{a.StagingRoot, StagingPath})
	}
	if a.CacheDir != "" && pathID(a.CacheDir) != pathID(a.Workspace) {
		paths = append(paths, pathMapping{a.CacheDir, cachePath})
	}
	slices.SortStableFunc(paths, func(a, b pathMapping) int { return len(b.disk) - len(a.disk) })
	return paths
}

func (a Action) logicalPath(disk string) string {
	for _, mapping := range a.paths {
		relative, err := filepath.Rel(mapping.disk, disk)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			continue
		}
		if relative == "." {
			return mapping.logical
		}
		return mapping.logical + "/" + filepath.ToSlash(relative)
	}
	return nativePathPrefix + disk
}

// Rebind persisted discovery in the current action's roots and reject paths
// whose spelling could refer to a different namespace on this host.
func (a Action) physicalPath(logical string) (string, bool) {
	if disk, ok := strings.CutPrefix(logical, nativePathPrefix); ok {
		return disk, filepath.IsAbs(disk) && a.logicalPath(disk) == logical
	}
	for _, mapping := range a.paths {
		if logical == mapping.logical {
			return mapping.disk, a.logicalPath(mapping.disk) == logical
		}
		relative, ok := strings.CutPrefix(logical, mapping.logical+"/")
		if !ok || !fs.ValidPath(relative) {
			continue
		}
		tail, err := filepath.Localize(relative)
		if err != nil {
			return "", false
		}
		disk := filepath.Join(mapping.disk, tail)
		return disk, a.logicalPath(disk) == logical
	}
	return "", false
}

func (a Action) keyArguments() []string {
	args := slices.Clone(a.Args)
	for i, arg := range args {
		if filepath.IsAbs(arg) && cleanArgumentPath(arg) {
			args[i] = "\x00" + a.logicalPath(arg)
			continue
		}
		if rest, ok := strings.CutPrefix(arg, "-ffile-prefix-map="); ok {
			if from, to, ok := strings.Cut(rest, "="); ok && filepath.IsAbs(from) {
				native := filepath.FromSlash(from)
				clean := filepath.Clean(native)
				if native == clean || native == clean+string(filepath.Separator) {
					logical := a.logicalPath(clean)
					if strings.HasSuffix(native, string(filepath.Separator)) {
						logical += "/"
					}
					args[i] = "-ffile-prefix-map=\x00" + logical + "=" + to
				}
			}
			continue
		}
		for _, prefix := range []string{"--sysroot=", "--ld-path=", "-resource-dir=", "-isystem", "-iquote", "-idirafter", "-I", "-L"} {
			if disk, ok := strings.CutPrefix(arg, prefix); ok && filepath.IsAbs(disk) && cleanArgumentPath(disk) {
				args[i] = prefix + "\x00" + a.logicalPath(disk)
				break
			}
		}
	}
	return args
}

func cleanArgumentPath(disk string) bool {
	return filepath.Clean(disk) == filepath.FromSlash(disk)
}

func (a Action) keyEnvironment() []string {
	environment := slices.Clone(a.Environment)
	for i, entry := range environment {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch pathID(key) {
		case pathID("PATH"):
			parts := strings.Split(value, string(filepath.ListSeparator))
			for j, disk := range parts {
				if filepath.IsAbs(disk) && cleanArgumentPath(disk) {
					parts[j] = "\x00" + a.logicalPath(disk)
				}
			}
			environment[i] = key + "=" + strings.Join(parts, string(filepath.ListSeparator))
		case pathID("TMPDIR"), pathID("TMP"), pathID("TEMP"), pathID("ZIG_GLOBAL_CACHE_DIR"), pathID("ZIG_LOCAL_CACHE_DIR"):
			if filepath.IsAbs(value) && cleanArgumentPath(value) {
				environment[i] = key + "=\x00" + a.logicalPath(value)
			}
		}
	}
	return environment
}
