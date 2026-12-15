package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"cpx/internal/cmakeproject"
	"cpx/internal/model"
	"cpx/internal/platform"
	"cpx/internal/resolve"
	"cpx/internal/timings"
	"cpx/internal/toolchain"
)

var errNoCMake = errors.New("未发现 CMakeLists.txt")

func findCMakeSource(start, boundary string) (string, error) {
	dir, err := filepath.Abs(cmp.Or(start, "."))
	if err != nil {
		return "", err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		if !info.Mode().IsRegular() || !(strings.EqualFold(filepath.Base(dir), "cpx.toml") || filepath.Base(dir) == "CMakeLists.txt") {
			return "", usageError("项目路径应指向目录或工程文件")
		}
		dir = filepath.Dir(dir)
	}
	for current := dir; ; current = filepath.Dir(current) {
		name := filepath.Join(current, "CMakeLists.txt")
		info, err := os.Stat(name)
		switch {
		case err == nil && info.Mode().IsRegular():
			return current, nil
		case err == nil:
			return "", usageError("%q 应为普通文件", name)
		case !errors.Is(err, os.ErrNotExist):
			return "", err
		}
		if start != "" || current == boundary || filepath.Dir(current) == current {
			return "", fmt.Errorf("%w（%s）", errNoCMake, dir)
		}
	}
}

func loadCMakeGraphs(ctx context.Context, root string, o options, opt resolve.Options) ([]model.Graph, error) {
	defer timings.Start(ctx, timings.Resolve)()
	for _, flag := range []string{"locked", "frozen", "fetch", "registry-dir", "features", "all-features", "no-default-features", "condition",
		"workspace-package", "allow-native-tools", "script", "with", "edition"} {
		if o.values[flag] != "" {
			return nil, usageError("CMake 原生构建不支持 --%s", flag)
		}
	}
	if !model.SupportedTarget(opt.Target) {
		return nil, fmt.Errorf("TARGET_UNSUPPORTED: %s", opt.Target)
	}
	if opt.Target != toolchain.HostTarget() && !opt.LocalMSVC && !toolchain.SupportsCross(opt.Target) {
		return nil, fmt.Errorf("TARGET_RESOURCE_MISSING: 当前发行文件只提供 %s 工具链", toolchain.HostTarget())
	}
	return cmakeproject.Load(ctx, root, opt.Target, opt.Profile, o.cmakeDefinitions)
}

func buildCMakeProject(ctx context.Context, name, root, executable string, o options, out, errOut io.Writer) (resultErr error) {
	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return err
	}
	ctx, release, err := platform.LeaseCacheContext(ctx, opt.CacheDir, platform.SharedLease)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	defer releaseAfter(&resultErr, release)
	if err := o.selectLocalCompiler(ctx, root, &opt, errOut); err != nil {
		return err
	}
	if o.checkedCompiler != nil {
		defer releaseAfter(&resultErr, o.checkedCompiler.Close)
	}
	o.cmakeGraphs, err = loadCMakeGraphs(ctx, root, o, opt)
	if err != nil {
		return err
	}
	opt.Context = ctx
	mode := ""
	if o.values["bundle"] != "" {
		mode = "bundle"
	}
	return buildCommand(ctx, name, mode, root, executable, o, opt, nil, out, errOut)
}
