// compiler_cmake.go 负责查找外部 CMake 生成器、准备编译器虚拟环境，并运行和校验 cmake-external 配置。
// compiler_cmake.go locates external CMake generators, prepares compiler virtual environments, and runs and verifies cmake-external configuration.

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

	"kaede/internal/env"
	"kaede/internal/envshim"
	"kaede/internal/platform"
	"kaede/internal/resolve"
)

// cmakeConfig 绑定 CMake 程序、生成器及其构建工具，用独立子目录隔离不同生成器的缓存。
// cmakeConfig binds the CMake executable, generator, and build tool, isolating caches of different generators in separate subdirectories.
type cmakeConfig struct {
	executable string // PATH 中解析到的 cmake 可执行文件路径。Path to the cmake executable resolved from PATH.
	buildTool  string // 与生成器配套的底层构建工具（如 ninja、make、mingw32-make）。Underlying build tool paired with the generator (e.g., ninja, make, mingw32-make).
	generator  string // 传给 cmake -G 的生成器名称。Generator name passed to cmake -G.
	dirName    string // 工程工作目录下隔离不同生成器构建缓存的子目录名。Subdirectory name under the project work dir isolating build caches per generator.
}

// findCMake 按平台选择外部 CMake 生成器。默认先查找 Ninja，再尝试本机 Make 工具，
// 显式指定时只接受对应组合。
// findCMake selects an external CMake generator for the current platform, preferring Ninja before falling back to host Make.
// When explicitly specified, only the matching generator combination is accepted.
func findCMake(preferred string) (cmakeConfig, error) {
	// generator 描述一个受支持的外部 CMake 生成器及其构建工具和隔离目录名。
	// generator describes a supported external CMake generator, its build tool, and its isolated directory name.
	type generator struct{ name, tool, dir string }
	// Windows 缺省回退到 MinGW Makefiles，其余平台回退到 Unix Makefiles。
	// Fall back to MinGW Makefiles on Windows and Unix Makefiles on other platforms.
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
// configureExternalCompiler creates the compiler environment inside a dedicated work directory and exclusive configure lease,
// returning the environment's driver shims and toolchain file. It stops there when no external CMake binary is selected.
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
	// The configure directory holds rebuildable project-side state and must not overlap the shared cache, preventing cleanup of one from affecting the other.
	if inside(opt.CacheDir, work) || inside(work, opt.CacheDir) {
		return usageError("编译器配置目录 %q 与共享缓存重叠", work)
	}
	if err := makeCompilerDirectory(source, work); err != nil {
		return err
	}
	// 独占锁串行化同一目标/配置/成员的环境重建与 CMake 配置过程。
	// Exclusive lock serializes environment rebuilds and CMake configuration for the same target/profile/member tuple.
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
	// 仅准备工具链环境（env 模式、离线或冻结）时，不启动外部 cmake。
	// Do not invoke external cmake when only preparing the toolchain environment (env mode, offline, or frozen).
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
// runCMakeConfigure invokes CMake with explicit generator, build tool, compiler, and build type while requesting compile_commands.json.
// After a successful run it also verifies the compiler paths recorded in CMakeCache.txt.
func runCMakeConfigure(ctx context.Context, cmake cmakeConfig, result *compilerResult, cache string, progress bool, errOut io.Writer) error {
	m, err := envshim.LoadMetadata(result.Environment)
	if err != nil {
		return err
	}
	// CMake 约定标准配置名首字母大写；自定义配置名原样透传。
	// CMake expects capitalized standard build types; custom profile names are passed through verbatim.
	buildType := result.Profile
	switch buildType {
	case "debug":
		buildType = "Debug"
	case "release":
		buildType = "Release"
	}
	// FILEPATH 变量统一转为正斜杠，避免反斜杠在 Windows 下被 CMake 脚本误解析为转义字符。
	// Convert FILEPATH values to forward slashes so Windows backslashes are not misinterpreted as escape characters by CMake scripts.
	cmd := exec.CommandContext(ctx, cmake.executable, "-S", result.Project, "-B", result.BuildDir, "-G", cmake.generator,
		"-DCMAKE_MAKE_PROGRAM:FILEPATH="+filepath.ToSlash(cmake.buildTool),
		"-DCMAKE_TOOLCHAIN_FILE:FILEPATH="+filepath.ToSlash(result.ToolchainFile),
		"-DCMAKE_C_COMPILER:FILEPATH="+filepath.ToSlash(result.CC),
		"-DCMAKE_CXX_COMPILER:FILEPATH="+filepath.ToSlash(result.CXX),
		"-DCMAKE_BUILD_TYPE:STRING="+buildType, "-DCMAKE_EXPORT_COMPILE_COMMANDS:BOOL=ON")
	cmd.Dir = result.Project
	// 保留环境提供的程序搜索路径，移除宿主注入的编译、链接和生成器选项，避免覆盖本次选择。
	// Keep the environment's program search path while stripping host-injected compiler, linker, and generator flags so they cannot override this selection.
	cmd.Env = envshim.UpdateEnvironment(env.BuildChildEnv(result.Environment, m, os.Environ(), true),
		map[string]string{"KAEDE_CACHE_DIR": cache}, []string{"KAEDE_SHIM_ENV", "KAEDE_SHIM_TOOL", "CFLAGS", "CXXFLAGS", "CPPFLAGS", "LDFLAGS",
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
// verifyCMakeCompilers verifies both C and C++ compiler entries from CMakeCache.txt, ignoring cache key type suffixes
// and allowing case-insensitive path comparison on Windows.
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
		// 忽略 CMakeCache.txt 键名后的类型后缀（例如 CMAKE_C_COMPILER:FILEPATH）。
		// Strip the CMakeCache.txt key type suffix (for example, CMAKE_C_COMPILER:FILEPATH).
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
