package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"cpx/internal/env"
	"cpx/internal/envshim"
	"cpx/internal/platform"
	"cpx/internal/resolve"
)

// cmakeConfig 绑定 CMake 程序、生成器及其构建工具，用独立子目录隔离不同生成器的缓存。
type cmakeConfig struct {
	executable, buildTool, generator, dirName string
}

// findCMake 按平台选择外部 CMake 生成器。默认先查找 Ninja，再尝试本机 Make 工具，
// 显式指定时只接受对应组合。
func findCMake(preferred string) (cmakeConfig, error) {
	type generator struct{ name, tool, dir string }
	fallback := generator{"Unix Makefiles", "make", "unix-makefiles"}
	if runtime.GOOS == "windows" {
		fallback = generator{"MinGW Makefiles", "mingw32-make", "mingw-makefiles"}
	}
	choices := []generator{{"Ninja", "ninja", "ninja"}, fallback}
	if preferred != "" && !strings.EqualFold(preferred, choices[0].name) && !strings.EqualFold(preferred, fallback.name) {
		return cmakeConfig{}, usageError("此平台的 --generator 可选 %q 或 %q", choices[0].name, fallback.name)
	}
	cmake, err := exec.LookPath("cmake")
	if err != nil {
		return cmakeConfig{}, withHint(fmt.Errorf("CMAKE_TOOL_MISSING: %w", err), "安装 CMake 并将其加入 PATH")
	}
	for _, choice := range choices {
		if preferred != "" && !strings.EqualFold(preferred, choice.name) {
			continue
		}
		if tool, err := exec.LookPath(choice.tool); err == nil {
			return cmakeConfig{cmake, tool, choice.name, choice.dir}, nil
		}
	}
	return cmakeConfig{}, withHint(fmt.Errorf("CMAKE_TOOL_MISSING: PATH 中没有可用的 CMake 构建程序（%s、%s）", choices[0].tool, choices[1].tool),
		"安装与生成器匹配的构建程序，或用 --mode env 只配置编译器环境")
}

// configureExternalCompiler 在专用工作目录和配置租约内创建编译环境，
// 返回环境中的驱动入口和工具链文件。未选择外部程序时到此为止。
func configureExternalCompiler(ctx context.Context, o options, opt resolve.Options, source, root, executable string,
	cmake cmakeConfig, result *compilerResult, errOut io.Writer) (resultErr error) {
	work := compilerWorkDir(source, opt.Target, opt.Profile, opt.WorkspacePackage)
	kind := "project"
	if root == "" {
		kind = "standalone"
		work = filepath.Join(work, "standalone")
	}
	dest := filepath.Join(work, "env")
	// 配置目录包含工程侧可重建状态，不能与共享缓存互相包含，避免清理任一方时影响另一方。
	if inside(opt.CacheDir, work) || inside(work, opt.CacheDir) {
		return usageError("编译器配置目录 %q 与共享缓存重叠", work)
	}
	if err := makeCompilerDirectory(source, work); err != nil {
		return err
	}
	release, err := platform.LeaseFile(ctx, filepath.Join(work, ".configure.lock"), platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer releaseAfter(&resultErr, release)
	m, err := newEnvMetadata(kind, root, dest, opt.WorkspacePackage, opt, o)
	if err != nil {
		return err
	}
	if err := makeCompilerDirectory(work, dest); err != nil {
		return err
	}
	if err := createEnvironment(ctx, dest, root, m, opt, o, executable, errOut, nil); err != nil {
		return err
	}
	result.Environment = dest
	result.CC = envshim.Program(dest, "cc")
	result.CXX = envshim.Program(dest, "c++")
	result.ToolchainFile = filepath.Join(dest, "lib", "cmake", "cpx-toolchain.cmake")
	if cmake.executable == "" {
		return nil
	}
	result.BuildDir = filepath.Join(work, cmake.dirName)
	result.Generator = cmake.generator
	if err := makeCompilerDirectory(work, result.BuildDir); err != nil {
		return err
	}
	return runCMakeConfigure(ctx, cmake, result, opt.CacheDir, o.showProgress(), errOut)
}

// runCMakeConfigure 显式指定生成器、构建工具、编译器与配置类型并请求编译数据库。
// 命令成功后还要核对 CMake 实际记录的编译器路径。
func runCMakeConfigure(ctx context.Context, cmake cmakeConfig, result *compilerResult, cache string, progress bool, errOut io.Writer) error {
	m, err := envshim.LoadMetadata(result.Environment)
	if err != nil {
		return err
	}
	buildType := result.Profile
	switch buildType {
	case "debug":
		buildType = "Debug"
	case "release":
		buildType = "Release"
	}
	cmd := exec.CommandContext(ctx, cmake.executable, "-S", result.Project, "-B", result.BuildDir, "-G", cmake.generator,
		"-DCMAKE_MAKE_PROGRAM:FILEPATH="+filepath.ToSlash(cmake.buildTool),
		"-DCMAKE_TOOLCHAIN_FILE:FILEPATH="+filepath.ToSlash(result.ToolchainFile),
		"-DCMAKE_C_COMPILER:FILEPATH="+filepath.ToSlash(result.CC),
		"-DCMAKE_CXX_COMPILER:FILEPATH="+filepath.ToSlash(result.CXX),
		"-DCMAKE_BUILD_TYPE:STRING="+buildType, "-DCMAKE_EXPORT_COMPILE_COMMANDS:BOOL=ON")
	cmd.Dir = result.Project
	// 保留环境提供的程序搜索路径，移除宿主注入的编译、链接和生成器选项，避免覆盖本次选择。
	cmd.Env = envshim.UpdateEnvironment(env.BuildChildEnv(result.Environment, m, os.Environ(), true),
		map[string]string{"CPX_CACHE_DIR": cache}, []string{"CPX_SHIM_ENV", "CPX_SHIM_TOOL", "CFLAGS", "CXXFLAGS", "CPPFLAGS", "LDFLAGS",
			"CMAKE_GENERATOR_PLATFORM", "CMAKE_GENERATOR_TOOLSET", "CMAKE_GENERATOR_INSTANCE", "CMAKE_PROJECT_TOP_LEVEL_INCLUDES"})
	var log bytes.Buffer
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := platform.RunCommand(ctx, cmd); err != nil {
		return phase("CMAKE_CONFIGURE_FAILED", fmt.Errorf("%w\n%s", err, strings.TrimSpace(log.String())))
	}
	if progress {
		_, _ = log.WriteTo(errOut)
	}
	if err := verifyCMakeCompilers(result); err != nil {
		return phase("CMAKE_CONFIGURE_FAILED", err)
	}
	database := filepath.Join(result.BuildDir, "compile_commands.json")
	if info, err := os.Stat(database); err == nil && info.Mode().IsRegular() {
		result.CompileCommands = database
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// verifyCMakeCompilers 从 CMakeCache.txt 同时核对 C 和 C++ 驱动。忽略缓存键的类型后缀，
// Windows 上还允许路径大小写不同。
func verifyCMakeCompilers(result *compilerResult) error {
	file, err := os.Open(filepath.Join(result.BuildDir, "CMakeCache.txt"))
	if err != nil {
		return err
	}
	defer file.Close()
	expected := map[string]string{"CMAKE_C_COMPILER": result.CC, "CMAKE_CXX_COMPILER": result.CXX}
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		key, value, ok := strings.Cut(lines.Text(), "=")
		key, _, _ = strings.Cut(key, ":")
		want, check := expected[key]
		if !ok || !check {
			continue
		}
		actual := filepath.Clean(filepath.FromSlash(value))
		if actual != want && !(runtime.GOOS == "windows" && strings.EqualFold(actual, want)) {
			return fmt.Errorf("工程将 %s 设为 %q，预期使用 %q", key, actual, want)
		}
		delete(expected, key)
	}
	if err := lines.Err(); err != nil {
		return err
	}
	if len(expected) != 0 {
		return fmt.Errorf("CMake 缓存未记录所选 C/C++ 编译器")
	}
	return nil
}
