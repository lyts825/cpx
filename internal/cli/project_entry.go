package cli

import (
	"errors"
	"os"
	"path/filepath"

	"cpx/internal/model"
)

type projectEntry struct {
	mode, source, root, member string
}

// selectProjectEntry shares the build-system choice between project builds and IDE setup.
// The workspace root owns the choice, even when invoked from a member directory.
func selectProjectEntry(start, mode string) (projectEntry, error) {
	projectStart := start
	if filepath.Base(start) == "CMakeLists.txt" {
		info, err := os.Stat(start)
		if err != nil {
			return projectEntry{}, err
		}
		if !info.Mode().IsRegular() {
			return projectEntry{}, usageError("%q 应为普通文件", start)
		}
		projectStart = filepath.Dir(start)
	}
	root, member, missing := projectContext(projectStart)
	if missing != nil && (!errors.Is(missing, errNoProject) || mode == model.BuildSystemCPX) {
		return projectEntry{}, missing
	}
	entry := projectEntry{mode: mode, source: root, root: root, member: member}
	if mode == "auto" && root != "" {
		manifest, err := model.LoadManifest(root)
		if err != nil {
			return projectEntry{}, phase("MANIFEST_INVALID", err)
		}
		entry.mode = model.BuildSystemCPX
		if manifest.Project != nil && manifest.Project.BuildSystem != nil {
			entry.mode = *manifest.Project.BuildSystem
		}
		start = root // Resolve a manifest's CMake entry at its own root.
	}
	switch entry.mode {
	case model.BuildSystemCPX, "env":
		return entry, nil
	case "auto":
		source, err := findCMakeSource(start, root)
		if errors.Is(err, errNoCMake) {
			return projectEntry{}, missing
		}
		entry.mode, entry.source = model.BuildSystemCMakeNative, source
		return entry, err
	default:
		source, err := findCMakeSource(start, root)
		entry.source = source
		return entry, phase("USAGE", err)
	}
}
