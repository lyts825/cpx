package build

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"

	"cpx/internal/model"
)

// ExportHandle grants staging access while the verified build view is leased.
type ExportHandle struct{ view *exportView }

func BuildExportLeasedContext(ctx context.Context, graphs []model.Graph, opt Options) (ExportHandle, func() error, error) {
	opt.Export, opt.CMakeBridge, opt.ExportAllowEmpty = true, true, true
	if opt.ExportExcludeRoot {
		opt.DependenciesOnly, opt.AutoIDE = true, false
	}
	products, release, err := BuildLeasedContext(ctx, graphs, opt)
	if err != nil {
		return ExportHandle{}, nil, err
	}
	return ExportHandle{products[0].install}, release, nil
}

func (h ExportHandle) CRT() string { return h.view.snapshot.crt }

func (h ExportHandle) Interface() (direct []string, runtime string) {
	return slices.Clone(h.view.snapshot.directComponents), h.view.snapshot.cxxRuntime
}

// Evidence is frozen when the build view is returned. Do not serialize local
// action keys in the portable format-1 SDK.
func (h ExportHandle) Evidence() map[string]model.ComponentEvidence {
	result := map[string]model.ComponentEvidence{}
	for id, entry := range h.view.snapshot.trace.evidence {
		entry.Actions = slices.Clone(entry.Actions)
		slices.SortFunc(entry.Actions, func(a, b model.ActionEvidence) int {
			if a.Kind != b.Kind {
				return cmp.Compare(a.Kind, b.Kind)
			}
			return cmp.Compare(a.Key, b.Key)
		})
		result[id] = entry
	}
	return result
}

func (h ExportHandle) Stage(ctx context.Context, dest string) error {
	view := h.view
	view.mu.RLock()
	defer view.mu.RUnlock()
	if view.closed {
		return fmt.Errorf("the export build view lease has been released")
	}
	entries, err := os.ReadDir(dest)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("export staging directory must be empty")
	}
	if err := verifyProductTree(ctx, view.root, view.verified); err != nil {
		return err
	}
	if err := stageInstallation(ctx, dest, view); err != nil {
		return err
	}
	_, err = verifyInstallGeneration(ctx, dest)
	return err
}
