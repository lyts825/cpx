package build

import (
	"path/filepath"
	"strings"

	"cpx/internal/actioncache"
	"cpx/internal/model"
)

const translationUnitPrefix = "cpx-tu-"

// Zig's implicit glibc and compiler runtime build ignores the caller's Clang
// prefix maps. Drop those inputs' debug sections while keeping DWARF from
// cpx translation units, including members of cpx archives. INSERT leaves
// lld's default executable and shared library layout in effect.
const reproducibleELFScript = `SECTIONS {
  /DISCARD/ : { *(EXCLUDE_FILE (*` + translationUnitPrefix + `*.o) .debug_*) }
} INSERT AFTER .text;
`

func reproducibleELF(opt Options) bool {
	return model.OSForTarget(opt.Target) == "linux" && zigToolchain(opt.Tools)
}

func (b executor) toolchainRoot() []actioncache.ImmutableRoot {
	tools := b.opt.Tools
	if tools.Root == "" || tools.HostGNU() {
		return nil
	}
	return []actioncache.ImmutableRoot{{Path: tools.Root, Digest: tools.ID, LogicalPath: actioncache.ToolchainPath}}
}

func (b executor) compileRoots(u *unit) []actioncache.ImmutableRoot {
	roots := b.toolchainRoot()
	add := func(used *unit, includePrivate bool) {
		if prebuilt := used.prebuilt; prebuilt != nil && prebuilt.sdk.Immutable {
			roots = append(roots, actioncache.ImmutableRoot{
				Path: prebuilt.sdk.Root, Digest: prebuilt.sdk.SHA256, LogicalPath: actioncache.DependencyPath + "sdk/" + prebuilt.sdk.SHA256,
			})
		}
		if used.sourceTreeSHA256 != "" {
			roots = append(roots, actioncache.ImmutableRoot{
				Path: used.dir, Digest: used.sourceTreeSHA256, LogicalPath: actioncache.DependencyPath + used.sourceTreeSHA256,
			})
		}
		if used.mappedHeaders.Path != "" {
			roots = append(roots, used.mappedHeaders)
		}
		for _, group := range used.generatedGroups {
			if includePrivate || group.public {
				roots = append(roots, group.root)
			}
		}
	}
	add(u, true)
	u.visitCompileDependencies(func(used *unit) { add(used, false) })
	return unique(roots)
}

func (b executor) nativeCompileFlags(p *plan, u *unit, source string) (string, []string) {
	tool, flags := compileFlags(b.opt, p, u, source, false)
	if b.opt.Tools.CL() {
		return tool, flags
	}
	maps := b.compilePathMaps(u)
	if generated, ok := u.syntheticSources[source]; ok {
		maps = append(maps, generated.root)
	}
	if len(u.configure) != 0 || len(u.generatedHeaders()) != 0 {
		maps = append(maps, actioncache.ImmutableRoot{Path: b.stage, LogicalPath: actioncache.StagingPath})
	}
	// Put the more specific toolchain and dependency paths after the workspace
	// prefix, including for caches that live inside the workspace.
	for _, mapping := range maps {
		if !strings.ContainsRune(mapping.Path, '=') {
			// Clang uses string prefixes. End the input with a separator so a
			// sibling directory sharing this prefix retains its own spelling.
			prefix := strings.TrimRight(mapping.Path, string(filepath.Separator)) + string(filepath.Separator)
			flags = append(flags, "-ffile-prefix-map="+prefix+"="+mapping.LogicalPath+"/")
			if slash := filepath.ToSlash(prefix); slash != prefix {
				flags = append(flags, "-ffile-prefix-map="+slash+"="+mapping.LogicalPath+"/")
			}
		}
	}
	// Directory prefixes above deliberately exclude the root itself. Give
	// Clang the working directory's logical spelling for DW_AT_comp_dir.
	for i := len(maps) - 1; i >= 0; i-- {
		mapping := maps[i]
		if rel, err := filepath.Rel(mapping.Path, u.dir); err == nil && filepath.IsLocal(rel) {
			compDir := mapping.LogicalPath
			if rel != "." {
				compDir += "/" + filepath.ToSlash(rel)
			}
			if b.opt.Tools.GCC() {
				flags = append(flags, "-fdebug-prefix-map="+u.dir+"="+compDir)
			} else {
				flags = append(flags, "-fdebug-compilation-dir="+compDir)
			}
			break
		}
	}
	return tool, flags
}

func (b executor) compilePathMaps(u *unit) []actioncache.ImmutableRoot {
	return append([]actioncache.ImmutableRoot{{Path: b.opt.Root, LogicalPath: actioncache.WorkspacePath}}, b.compileRoots(u)...)
}

func (u *unit) objectName(source string) string {
	// The full path of an object never reaches the archive's member table,
	// but its basename does. Use the source's package-relative spelling.
	if generated, ok := u.syntheticSources[source]; ok {
		return translationUnitPrefix + digest("\x00synthesize/" + generated.file)[:20] + ".o"
	}
	if generated, ok := u.generatedSources[source]; ok {
		return translationUnitPrefix + digest("\x00generate/" + generated.generator + "/" + generated.relative)[:20] + ".o"
	}
	relative, err := filepath.Rel(u.dir, source)
	if err != nil {
		relative = source
	}
	return translationUnitPrefix + digest(filepath.ToSlash(relative))[:20] + ".o"
}
