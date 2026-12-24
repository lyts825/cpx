package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"kaede/internal/build"
	"kaede/internal/env"
	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/toolchain"
)

// exportFromCMake 在独立环境中配置、构建并安装外部 CMake 工程，
// 从安装结果提取实际公开接口，再将其交给 SDK 导出流程。
func exportFromCMake(ctx context.Context, o options, executable string, out, errOut io.Writer) (resultErr error) {
	if runtime.GOOS == "windows" {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: 外部 CMake SDK 采集需要支持进程树断网的平台")
	}
	if o.values["sbom"] != "" || o.values["cmake"] != "" {
		return usageError("--from-cmake 已生成 CMake 导出文件，当前只支持 SDK 与构建收据")
	}
	root, member, err := projectContext(o.values["project"])
	if err != nil {
		return err
	}
	if member != "" {
		return usageError("--from-cmake 需要在独立库工程根目录运行")
	}
	manifest, err := model.LoadManifest(root)
	if err != nil {
		return err
	}
	target, err := cmakeCaptureTarget(manifest, o.positional)
	if err != nil {
		return err
	}
	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return err
	}
	profile, err := model.EffectiveProfile(opt.Profile, manifest.Profiles)
	if err != nil {
		return err
	}
	// 这里只支持能准确映射到采集流程的基础配置。无法复现的编译特性应在调用外部工具之前拒绝，
	// 避免收据描述与实际产物不一致。
	if len(profile.Sanitize) != 0 || profile.LTO != "" && profile.LTO != "off" ||
		profile.CPU != "baseline" || profile.Exceptions != nil || profile.RTTI != nil || len(profile.Defines) != 0 {
		return usageError("--from-cmake 需要基线 CPU 和默认异常/RTTI，当前支持无 LTO、无 sanitizer 的配置")
	}
	cmake, err := findCMake(o.values["generator"])
	if err != nil {
		return err
	}
	cmake.executable, err = filepath.Abs(cmake.executable)
	if err != nil {
		return err
	}
	cmake.buildTool, err = filepath.Abs(cmake.buildTool)
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "cpx-cmake-capture-")
	if err != nil {
		return err
	}
	defer func() { releaseAfter(&resultErr, func() error { return platform.RemoveAll(work) }) }()
	destination := filepath.Join(work, "env")
	if o.values == nil {
		o.values = make(map[string]string)
	}
	// 临时环境仅提供工程依赖和工具链，待导出的库由外部 CMake 自行构建，
	// 不能从环境预装副本中取得。
	o.values["isolation"], o.values["layout"] = "strict", "isolated"
	delete(o.values, "include-self")
	m, err := newEnvMetadata("project", root, destination, "", opt, o)
	if err != nil {
		return err
	}
	if err := createEnvironment(ctx, destination, root, m, opt, o, executable, errOut, nil); err != nil {
		return err
	}
	m, err = envshim.LoadMetadata(destination)
	if err != nil {
		return err
	}
	tools, err := toolchain.OpenContext(ctx, opt.CacheDir, m.Target, o.values["verify-toolchain"] != "")
	if err != nil {
		return err
	}
	defer releaseAfter(&resultErr, tools.Close)
	if tools.ID != m.Toolchain.Digest {
		return fmt.Errorf("ENV_MISMATCH: CMake SDK 工具链与 venv 记录不一致")
	}
	result := &compilerResult{Project: root, Environment: destination, BuildDir: filepath.Join(work, "build"),
		CC: envshim.Program(destination, "cc"), CXX: envshim.Program(destination, "c++"),
		ToolchainFile: filepath.Join(destination, "lib", "cmake", "cpx-toolchain.cmake")}
	// 移除会改变编译器选择、编译参数或安装目的地的宿主变量。
	// 外部工具在临时目录中通过受限的进程入口执行。
	childEnv := envshim.UpdateEnvironment(env.BuildChildEnv(destination, m, os.Environ(), true),
		map[string]string{"KAEDE_CACHE_DIR": opt.CacheDir},
		[]string{"KAEDE_SHIM_ENV", "KAEDE_SHIM_TOOL", "CFLAGS", "CXXFLAGS", "CPPFLAGS", "LDFLAGS",
			"CMAKE_GENERATOR_PLATFORM", "CMAKE_GENERATOR_TOOLSET", "CMAKE_GENERATOR_INSTANCE", "CMAKE_PROJECT_TOP_LEVEL_INCLUDES", "DESTDIR"})
	run := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, cmake.executable, args...)
		cmd.Dir, cmd.Env = work, childEnv
		var log bytes.Buffer
		cmd.Stdout, cmd.Stderr = &log, &log
		if err := platform.RunToolCommand(ctx, cmd); err != nil {
			return "", fmt.Errorf("%w\n%s", err, strings.TrimSpace(log.String()))
		}
		return log.String(), nil
	}
	version, err := run("--version")
	if err != nil {
		return err
	}
	toolID, _, _ := strings.Cut(version, "\n")
	configure := []string{"-G", cmake.generator, "-DCMAKE_MAKE_PROGRAM:FILEPATH=" + cmake.buildTool,
		"-DCMAKE_TOOLCHAIN_FILE:FILEPATH=" + result.ToolchainFile, "-DCMAKE_C_COMPILER:FILEPATH=" + result.CC,
		"-DCMAKE_CXX_COMPILER:FILEPATH=" + result.CXX, "-DCMAKE_FIND_USE_PACKAGE_REGISTRY=OFF",
		"-DCMAKE_FIND_USE_SYSTEM_PACKAGE_REGISTRY=OFF", "-DFETCHCONTENT_FULLY_DISCONNECTED=ON",
		"-DCMAKE_INSTALL_LIBDIR=lib", "-DCMAKE_INSTALL_BINDIR=bin", "-DCMAKE_INSTALL_INCLUDEDIR=include"}
	prefix := filepath.Join(work, "install")
	buildType := "Release"
	if profile.Assertions != nil && *profile.Assertions {
		buildType = "Debug"
	}
	definitions := []string{"-DCMAKE_BUILD_TYPE=" + buildType, "-DBUILD_SHARED_LIBS=" + cmakeBool(profile.Linkage == "shared")}
	cxx := model.CXXLevel(target.CXXStandard)
	if cxx == 0 {
		cxx = model.CXXLevel(manifest.Package.Edition)
	}
	if cxx != 0 {
		definitions = append(definitions, "-DCMAKE_CXX_STANDARD="+strconv.Itoa(cxx%100), "-DCMAKE_CXX_STANDARD_REQUIRED=ON")
	}
	// 按名称排序用户定义，保留工具链、依赖获取和链接类型相关的控制变量，
	// 避免覆盖采集过程的约束。
	for _, name := range slices.Sorted(maps.Keys(o.cmakeDefinitions)) {
		if strings.HasPrefix(strings.ToUpper(name), "CMAKE_") || strings.HasPrefix(strings.ToUpper(name), "FETCHCONTENT_") || name == "BUILD_SHARED_LIBS" {
			return usageError("--from-cmake 保留配置项 %q", name)
		}
		definitions = append(definitions, "-D"+name+"="+o.cmakeDefinitions[name])
	}
	args := append([]string{"-S", root, "-B", result.BuildDir, "-DCMAKE_INSTALL_PREFIX=" + prefix}, configure...)
	if _, err := run(append(args, definitions...)...); err != nil {
		return phase("CMAKE_CONFIGURE_FAILED", err)
	}
	if err := verifyCMakeCompilers(result); err != nil {
		return phase("CMAKE_CONFIGURE_FAILED", err)
	}
	args = []string{"--build", result.BuildDir}
	if o.jobs > 0 {
		args = append(args, "--parallel", strconv.Itoa(o.jobs))
	}
	if _, err := run(args...); err != nil {
		return phase("BUILD_FAILED", err)
	}
	if _, err := run("--install", result.BuildDir); err != nil {
		return phase("BUILD_FAILED", err)
	}
	// 使用独立探测工程读取安装前缀中的导出目标，观察下游 find_package 实际能取得的接口，
	// 避免引用构建树中的临时路径。
	probe, probeBuild := filepath.Join(work, "probe"), filepath.Join(work, "probe-build")
	if err := os.Mkdir(probe, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(probe, "CMakeLists.txt"), []byte(cmakeInstalledTargetProbe), 0o644); err != nil {
		return err
	}
	probeArgs := append([]string{"-S", probe, "-B", probeBuild, "-DCPX_CAPTURE_PREFIX=" + prefix,
		"-DCPX_CAPTURE_PACKAGE=" + target.Export.CMakePackage, "-DCPX_CAPTURE_TARGET=" + target.Export.CMakeTargets[0],
		"-DCMAKE_BUILD_TYPE=" + buildType}, configure...)
	if _, err := run(probeArgs...); err != nil {
		return phase("CMAKE_CONFIGURE_FAILED", err)
	}
	capture := build.CMakeCapture{Project: root, Prefix: prefix, Environment: destination, Cache: opt.CacheDir,
		Output: o.values["output"], Package: manifest.Package, Target: target, Profile: profile, Toolchain: tools,
		CMakeID: strings.TrimSpace(toolID), ConfigureArguments: definitions}
	if err := captureCMakeInterface(probeBuild, &capture); err != nil {
		return err
	}
	installed, err := build.ExportCapturedCMake(ctx, capture)
	if err != nil {
		return err
	}
	if o.values["json"] != "" {
		report := newCommandResult("export", "from-cmake", m.Target, m.Profile)
		report.Path = installed
		return writeJSON(out, report)
	}
	_, err = fmt.Fprintln(out, installed)
	return err
}

// cmakeBool 将清单中的开关转换成 CMake 配置参数使用的 ON 或 OFF。
func cmakeBool(value bool) string {
	if value {
		return "ON"
	}
	return "OFF"
}

// cmakeCaptureTarget 要求选中唯一的普通库目标，
// 并明确指定探测用的包名和首个 CMake 目标名。含链接类型占位符的名称无法直接用于查询。
func cmakeCaptureTarget(manifest *model.Manifest, selector []string) (model.Target, error) {
	var candidates []model.Target
	for _, target := range manifest.Targets {
		if !model.LibraryTarget(target.Kind) || len(selector) != 0 && selector[0] != target.Name {
			continue
		}
		candidates = append(candidates, target)
	}
	if len(candidates) != 1 {
		return model.Target{}, usageError("--from-cmake 需要在 kaede.toml 中选择一个库目标")
	}
	target := candidates[0]
	if target.Export == nil || target.Export.CMakePackage == "" || len(target.Export.CMakeTargets) == 0 ||
		strings.Contains(target.Export.CMakeTargets[0], "{linkage}") {
		return model.Target{}, usageError("--from-cmake 需要声明 cmake-package 和具体的首个 cmake-targets 名称")
	}
	if target.CABI != nil {
		return model.Target{}, usageError("--from-cmake 当前只采集普通库接口")
	}
	return target, nil
}

// captureCMakeInterface 将探测工程写出的目标属性还原为可迁移的库接口，核对实际链接类型，
// 并将安装前缀下的文件转成相对路径。
func captureCMakeInterface(probe string, capture *build.CMakeCapture) error {
	value := func(name string) (string, error) {
		data, err := os.ReadFile(filepath.Join(probe, name))
		if err != nil {
			return "", err
		}
		if len(data) > 1<<20 || strings.ContainsAny(string(data), "\x00\r\n") {
			return "", fmt.Errorf("CMAKE_UNSUPPORTED: CMake 导出属性 %s 超出支持范围", name)
		}
		return string(data), nil
	}
	list := func(name string) ([]string, error) {
		text, err := value(name)
		if text == "" || err != nil {
			return nil, err
		}
		return strings.Split(text, ";"), nil
	}
	// 安装前缀以外的绝对路径无法直接随 SDK 迁移。只接受能够表示为前缀内非根路径的文件或目录。
	rel := func(name string) (string, error) {
		if !filepath.IsAbs(name) {
			return "", fmt.Errorf("CMAKE_UNSUPPORTED: 安装属性包含非绝对路径 %q", name)
		}
		file, err := filepath.Rel(capture.Prefix, name)
		if err != nil || !filepath.IsLocal(file) || file == "." {
			return "", fmt.Errorf("CMAKE_UNSUPPORTED: 安装路径 %q 脱离采集前缀", name)
		}
		return filepath.ToSlash(file), nil
	}
	kind, err := value("kind")
	if err != nil {
		return err
	}
	switch kind {
	case "INTERFACE_LIBRARY":
		capture.Kind = "header-only"
	case "STATIC_LIBRARY":
		capture.Kind = "staticlib"
	case "SHARED_LIBRARY":
		capture.Kind = "sharedlib"
	default:
		return fmt.Errorf("CMAKE_UNSUPPORTED: 不支持的安装目标类型 %q", kind)
	}
	want := capture.Target.Kind
	if want == "lib" {
		want = capture.Profile.Linkage + "lib"
	}
	if capture.Kind != want {
		return fmt.Errorf("CMAKE_UNSUPPORTED: 安装目标类型 %s 与 cpx 配置 %s 不一致", capture.Kind, want)
	}
	if capture.Kind != "header-only" {
		file, err := value("binary")
		if err != nil {
			return err
		}
		capture.Library, err = rel(file)
		if err != nil {
			return err
		}
	}
	dirs, err := list("INTERFACE_INCLUDE_DIRECTORIES")
	if err != nil {
		return err
	}
	for _, dir := range dirs {
		name, err := rel(dir)
		if err != nil {
			return err
		}
		if !slices.Contains(capture.Includes, name) {
			capture.Includes = append(capture.Includes, name)
		}
	}
	// 这些公开编译或链接参数尚无通用映射规则，不能忽略后继续发布不完整的接口。
	for _, property := range []string{"INTERFACE_COMPILE_OPTIONS", "INTERFACE_LINK_OPTIONS", "INTERFACE_LINK_DIRECTORIES"} {
		v, err := value(property)
		if err != nil {
			return err
		}
		if v != "" {
			return fmt.Errorf("CMAKE_UNSUPPORTED: 目标属性 %s 需要配方映射", property)
		}
	}
	capture.Defines, err = list("INTERFACE_COMPILE_DEFINITIONS")
	if err != nil {
		return err
	}
	capture.LinkLibraries, err = list("INTERFACE_LINK_LIBRARIES")
	if err != nil {
		return err
	}
	return capturePkgConfig(capture)
}

// capturePkgConfig 查找常用安装目录中的 pkg-config 文件，核对 Name 和 Version 字段后，
// 将已发现的别名补入导出设置。
func capturePkgConfig(capture *build.CMakeCapture) error {
	exports := *capture.Target.Export
	names := append(slices.Clone(exports.PkgConfig), capture.Target.Name, exports.CMakePackage)
	for _, dir := range []string{"lib/pkgconfig", "share/pkgconfig"} {
		for _, name := range names {
			data, err := os.ReadFile(filepath.Join(capture.Prefix, dir, name+".pc"))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			fields := make(map[string]string)
			for line := range strings.SplitSeq(string(data), "\n") {
				key, value, ok := strings.Cut(line, ":")
				if ok {
					fields[strings.TrimSpace(key)] = strings.TrimSpace(value)
				}
			}
			if len(data) > 1<<20 || fields["Name"] == "" || fields["Version"] == "" {
				return fmt.Errorf("CMAKE_INVALID: pkg-config 文件 %q 缺少包元数据", name)
			}
			if !slices.Contains(exports.PkgConfig, name) {
				exports.PkgConfig = append(exports.PkgConfig, name)
			}
		}
	}
	capture.Target.Export = &exports
	return nil
}

// cmakeInstalledTargetProbe 定义用于读取已安装目标的 CMake 工程。限定包搜索位置，
// 将目标类型、实际库文件与各接口属性分别写出，供采集端逐项核验。
const cmakeInstalledTargetProbe = `cmake_minimum_required(VERSION 3.20)
project(cpx_sdk_probe LANGUAGES C CXX)

find_package(${KAEDE_CAPTURE_PACKAGE} CONFIG REQUIRED NO_DEFAULT_PATH PATHS "${KAEDE_CAPTURE_PREFIX}")
if(NOT TARGET "${KAEDE_CAPTURE_TARGET}")
  message(FATAL_ERROR "Installed package did not export ${KAEDE_CAPTURE_TARGET}")
endif()

get_target_property(kind "${KAEDE_CAPTURE_TARGET}" TYPE)
file(WRITE "${CMAKE_BINARY_DIR}/kind" "${kind}")
if(NOT kind STREQUAL "INTERFACE_LIBRARY")
  file(GENERATE OUTPUT "${CMAKE_BINARY_DIR}/binary" CONTENT "$<TARGET_FILE:${KAEDE_CAPTURE_TARGET}>")
endif()
foreach(property IN ITEMS
    INTERFACE_INCLUDE_DIRECTORIES INTERFACE_COMPILE_DEFINITIONS
    INTERFACE_COMPILE_OPTIONS INTERFACE_LINK_OPTIONS INTERFACE_LINK_DIRECTORIES INTERFACE_LINK_LIBRARIES)
  get_target_property(value "${KAEDE_CAPTURE_TARGET}" "${property}")
  if(value STREQUAL "value-NOTFOUND")
    set(value "")
  endif()
  file(WRITE "${CMAKE_BINARY_DIR}/${property}" "${value}")
endforeach()
`
