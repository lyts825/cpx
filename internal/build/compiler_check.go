package build

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"cpx/internal/actioncache"
	"cpx/internal/model"
	"cpx/internal/toolchain"
)

// CheckCompiler verifies the C and C++ headers, drivers, linker and runtimes
// with fixed sources in the same isolation used for native builds.
func CheckCompiler(ctx context.Context, cache string, tools *toolchain.Tools) (resultErr error) {
	stage := newNativeStage(filepath.Join(cache, "tool-tmp"))
	if err := stage.prepare(); err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, stage.close()) }()
	opt := Options{Root: stage.path, Target: tools.Target, CacheDir: cache, Tools: tools.WithCompilerDefaults()}
	environment, err := cleanEnvironment(opt)
	if err != nil {
		return err
	}
	b := executor{opt: opt, env: environment, scratch: stage}
	for _, probe := range []struct {
		language, file, source, tool string
		flags                        []string
	}{
		{"C", "probe.c", "#include <stdio.h>\nint main(void) { return puts(\"cpx\") < 0; }\n", opt.Tools.CC, opt.Tools.CCArgs},
		{"C++", "probe.cpp", "#include <iostream>\nint main() { std::cout << \"cpx\"; }\n", opt.Tools.CXX, opt.Tools.CXXArgs},
	} {
		source := filepath.Join(stage.path, probe.file)
		if err := os.WriteFile(source, []byte(probe.source), 0o600); err != nil {
			return err
		}
		flags := slices.Clone(probe.flags)
		if zigToolchain(tools) {
			flags = append(flags, "-O2")
		}
		if linker, ok := tools.VerifiedFile("bin/ld.lld.exe"); ok {
			flags = append(flags, "--ld-path="+linker)
		}
		output := source + ".exe"
		if tools.Target == model.MSVCTarget {
			obj := source + ".obj"
			if err := b.command(ctx, stage.path, probe.tool, append(flags, "-fms-runtime-lib=static", "-c", source, "-o", obj)); err != nil {
				return fmt.Errorf("%s 编译失败: %w", probe.language, err)
			}
			driver, args := msvcLinkArguments(opt, &plan{}, &unit{kind: "bin"}, output, "", []linkInput{{Input: actioncache.Input{Path: obj}}}, nil, false)
			if err := b.command(ctx, stage.path, driver, args); err != nil {
				return fmt.Errorf("%s 链接失败: %w", probe.language, err)
			}
		} else if err := b.command(ctx, stage.path, probe.tool, append(flags, source, "-o", output)); err != nil {
			return fmt.Errorf("%s 编译或链接失败: %w", probe.language, err)
		}
		info, err := os.Stat(output)
		if err != nil {
			return fmt.Errorf("读取 %s 自检产物: %w", probe.language, err)
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("%s 自检未生成可执行文件", probe.language)
		}
	}
	return nil
}
