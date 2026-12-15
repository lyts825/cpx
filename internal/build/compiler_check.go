package build

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"cpx/internal/actioncache"
	"cpx/internal/bininspect"
	"cpx/internal/model"
	"cpx/internal/toolchain"
)

// CheckCompiler verifies the C and C++ headers, drivers, linker and runtimes
// with fixed sources in the same isolation used for native builds.
func CheckCompiler(ctx context.Context, cache string, tools *toolchain.Tools, profile model.Profile) (resultErr error) {
	stage := newNativeStage(filepath.Join(cache, "tool-tmp"))
	if err := stage.prepare(); err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, stage.close()) }()
	opt := Options{Root: stage.path, Profile: profile.Name, Target: tools.Target, CacheDir: cache, Tools: tools.WithCompilerDefaults()}
	environment, err := cleanEnvironment(opt)
	if err != nil {
		return err
	}
	b := executor{opt: opt, env: environment, scratch: stage}
	if err := b.probeDrivers(ctx, stage.path, profile); err != nil {
		return err
	}
	if tools.HostGNU() {
		// Report the version obtained inside the existing sandbox. A listing
		// or info request must never start a compiler merely to identify it.
		var output bytes.Buffer
		if err := b.commandOutput(ctx, stage.path, tools.CC, []string{"--version"}, &output); err == nil {
			line, _, _ := strings.Cut(output.String(), "\n")
			tools.Version = strings.TrimSpace(line)
		}
	}
	return ctx.Err()
}

// Link two entry points against a C archive with the project's effective
// runtime flags, without running any program produced by the compiler.
func (b executor) probeDrivers(ctx context.Context, dir string, profile model.Profile) error {
	t := b.opt.Tools
	u := &unit{dir: dir, kind: "bin", standard: "c++17", cStandard: "c11"}
	p := &plan{root: u, units: []*unit{u}, profile: profile, useCXX: true}
	if err := selectRuntime(t, p); err != nil {
		return err
	}
	guard := "#if !defined(__x86_64__) && !defined(_M_X64)\n#error x86_64 required\n#endif\n"
	if model.IsWASI(t.Target) {
		guard = "#ifndef __wasm32__\n#error wasm32 required\n#endif\n"
	}
	if t.Local != nil {
		switch t.Local.Family {
		case "gcc":
			guard += "#if !defined(__GNUC__) || defined(__clang__)\n#error GCC required\n#endif\n"
		case "clang", "clang-msvc":
			guard += "#ifndef __clang__\n#error Clang required\n#endif\n"
		case "msvc":
			guard += "#if !defined(_MSC_VER) || defined(__clang__)\n#error MSVC required\n#endif\n"
		}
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
		if probe.cxx && p.runtimeLibrary != "" {
			inputs = append(inputs, linkInput{Input: actioncache.Input{Path: p.runtimeLibrary}})
		}
		linker, _ := t.VerifiedFile("bin/ld.lld.exe")
		tool, args := linkArguments(b.opt, p, u, output, "", linker, "", inputs, nil, false)
		if err := b.command(ctx, dir, tool, args); err != nil {
			return fmt.Errorf("%s 链接失败: %w", probe.name, err)
		}
		if model.IsWASI(t.Target) {
			data, err := os.ReadFile(output)
			if err != nil || !bytes.HasPrefix(data, []byte("\x00asm\x01\x00\x00\x00")) {
				return fmt.Errorf("%s 自检未生成有效的 WASM 模块", probe.name)
			}
		} else if _, err := bininspect.Inspect(t.Target, output, true); err != nil {
			return fmt.Errorf("%s 产物不匹配 %s: %w", probe.name, t.Target, err)
		}
	}
	return nil
}
