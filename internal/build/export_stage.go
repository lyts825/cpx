package build

import (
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

func (h ExportHandle) Interface() (direct []string, runtime string) {
	return slices.Clone(h.view.snapshot.directComponents), h.view.snapshot.cxxRuntime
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
