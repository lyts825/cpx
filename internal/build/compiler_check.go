package build

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"cpx/internal/actioncache"
	"cpx/internal/bininspect"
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
	if tools.Local != nil {
		return b.checkLocalCompiler(ctx, stage.path)
	}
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

// Probe the same command builders used for project sources, including the
// archiver. Linking both entry points against a C library exercises the pair
// without ever starting a program produced by a candidate.
func (b executor) checkLocalCompiler(ctx context.Context, dir string) error {
	profile, err := model.EffectiveProfile("debug", nil)
	if err != nil {
		return err
	}
	t := b.opt.Tools
	u := &unit{dir: dir, kind: "bin", standard: "c++17", cStandard: "c11"}
	p := &plan{root: u, units: []*unit{u}, profile: profile, useCXX: true}
	if err := selectRuntime(t, p); err != nil {
		return err
	}
	guard := "#if !defined(__x86_64__) && !defined(_M_X64)\n#error x86_64 required\n#endif\n"
	switch t.Local.Family {
	case "gcc":
		guard += "#if !defined(__GNUC__) || defined(__clang__)\n#error GCC required\n#endif\n"
	case "clang", "clang-msvc":
		guard += "#ifndef __clang__\n#error Clang required\n#endif\n"
	case "msvc":
		guard += "#if !defined(_MSC_VER) || defined(__clang__)\n#error MSVC required\n#endif\n"
	}
	if t.Target == model.WindowsTarget {
		guard += "#ifndef __MINGW64__\n#error MinGW x64 required\n#endif\n"
	}
	compile := func(name, text string) (string, error) {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte(guard+text), 0600); err != nil {
			return "", err
		}
		driver, flags := compileFlags(b.opt, p, u, file, false)
		obj := file + ".obj"
		return obj, b.command(ctx, dir, driver, compileArguments(flags, file, obj, ""))
	}
	obj, err := compile("lib.c", "int cpx_probe(void){return 0;}\n")
	if err != nil {
		return fmt.Errorf("C 编译失败: %w", err)
	}
	lib := filepath.Join(dir, "probe.a")
	if err := b.command(ctx, dir, t.AR, archiveArguments(b.opt, lib, []actioncache.Input{{Path: obj}}, false)); err != nil {
		return fmt.Errorf("归档失败: %w", err)
	}
	for _, probe := range []struct {
		name, text string
		cxx        bool
	}{
		{"main.c", "#include <stdio.h>\nextern int cpx_probe(void);\nint main(void){puts(\"cpx\");return cpx_probe();}\n", false},
		{"main.cpp", "#include <iostream>\nstatic_assert(__cplusplus >= 201703L, \"C++17 required\");\nextern \"C\" int cpx_probe(void);\nint main(){std::cout<<\"cpx\";return cpx_probe();}\n", true},
	} {
		p.useCXX = probe.cxx
		object, err := compile(probe.name, probe.text)
		if err != nil {
			return fmt.Errorf("%s 编译失败: %w", probe.name, err)
		}
		output := filepath.Join(dir, probe.name+".exe")
		inputs := []linkInput{{Input: actioncache.Input{Path: object}}, {Input: actioncache.Input{Path: lib}}}
		tool, args := linkArguments(b.opt, p, u, output, "", "", "", inputs, nil, false)
		if err := b.command(ctx, dir, tool, args); err != nil {
			return fmt.Errorf("%s 链接失败: %w", probe.name, err)
		}
		if _, err := bininspect.Inspect(t.Target, output, true); err != nil {
			return fmt.Errorf("%s 产物不匹配 %s: %w", probe.name, t.Target, err)
		}
	}
	return nil
}
