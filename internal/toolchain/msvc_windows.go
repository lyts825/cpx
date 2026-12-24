//go:build windows

package toolchain

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"kaede/internal/platform"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// msvcInput 将宿主工具文件映射到快照内的统一相对路径，
// digest 保存复制和复核时共用的源文件摘要。
type msvcInput struct {
	source, destination string
	digest              string
}

// hashMSVCTree 并行处理独立文件，保持输入切片的排序不变。root 为空时填入宿主文件摘要，
// 非空时对照同一清单复核已安装内容，不依赖时间戳。
func hashMSVCTree(ctx context.Context, inputs []msvcInput, root string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	workers := min(8, runtime.GOMAXPROCS(0), len(inputs))
	var group sync.WaitGroup
	for worker := range workers {
		group.Go(func() {
			for i := worker; i < len(inputs); i += workers {
				if ctx.Err() != nil {
					return
				}
				item := &inputs[i]
				name := item.source
				if root != "" {
					name = filepath.Join(root, filepath.FromSlash(item.destination))
				}
				digest, err := msvcHash(name)
				if root != "" && (err != nil || digest != item.digest) {
					cancel(fmt.Errorf("%w: installed MSVC toolchain file %s", ErrUntrusted, item.destination))
					return
				}
				if err != nil {
					cancel(err)
					return
				}
				if root == "" {
					item.digest = digest
				}
			}
		})
	}
	group.Wait()
	return context.Cause(ctx)
}

// studioInstallation 将 Visual Studio 根、VC 工具集、LLVM 安装位置和实际驱动配成一组，
// 供后续选择一致的头文件与运行库。
type studioInstallation struct {
	studio, vc, llvm string
	compiler         Candidate
}

// localToolDirs 从本机已知安装根推导常见 MSYS2、MinGW 和 LLVM 的 bin 目录。
// 实际工具是否齐全由发现流程核实。
func localToolDirs() []string {
	var dirs []string
	for _, base := range []string{os.Getenv("SystemDrive") + "\\", os.Getenv("ProgramFiles"), os.Getenv("LOCALAPPDATA")} {
		if !filepath.IsAbs(base) {
			continue
		}
		for _, sub := range []string{"msys64/ucrt64", "msys64/clang64", "msys64/mingw64", "mingw64", "llvm-mingw", "w64devkit", "LLVM"} {
			dirs = append(dirs, filepath.Join(base, sub, "bin"))
		}
	}
	return dirs
}

// studioInstallations 通过 Visual Studio 安装器提供的 vswhere 查找含 x64 C++ 工具的安装，
// 再筛选具备标准库头文件的工具集，优先列出 Clang 组合。
func studioInstallations(ctx context.Context) ([]studioInstallation, error) {
	programFiles, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFilesX86, 0)
	if err != nil {
		return nil, err
	}
	vswhere := filepath.Join(programFiles, "Microsoft Visual Studio", "Installer", "vswhere.exe")
	cmd := exec.CommandContext(ctx, vswhere, "-products", "*", "-requires", "Microsoft.VisualStudio.Component.VC.Tools.x86.x64", "-utf8", "-property", "installationPath")
	cmd.Dir = filepath.Dir(vswhere)
	data, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("TARGET_RESOURCE_MISSING: Visual Studio C++ tools discovery: %w", err)
	}
	var clang, cl []studioInstallation
	for _, path := range strings.Split(string(data), "\n") {
		path = strings.TrimSpace(path)
		if !filepath.IsAbs(path) {
			continue
		}
		compiler := filepath.Join(path, "VC", "Tools", "Llvm", "x64")
		tools := newestMSVCVersion(filepath.Join(path, "VC", "Tools", "MSVC"), "include", "vector")
		if tools == "" {
			continue
		}
		vc := filepath.Join(path, "VC", "Tools", "MSVC", tools)
		add := func(out *[]studioInstallation, family, bin, cc, ar, ld string) {
			c := Candidate{Family: family, Target: platform.MSVCTarget, CC: filepath.Join(bin, cc), CXX: filepath.Join(bin, cc),
				AR: filepath.Join(bin, ar), Linker: filepath.Join(bin, ld)}
			if msvcFile(c.CC) && msvcFile(c.AR) && msvcFile(c.Linker) {
				*out = append(*out, studioInstallation{path, vc, compiler, c})
			}
		}
		add(&clang, "clang-msvc", filepath.Join(compiler, "bin"), "clang.exe", "llvm-ar.exe", "lld-link.exe")
		add(&cl, "msvc", filepath.Join(vc, "bin", "Hostx64", "x64"), "cl.exe", "lib.exe", "link.exe")
	}
	return append(clang, cl...), nil
}

// studioCandidates 提取可用于本机发现的驱动组合。
// 可选的 Visual Studio 探测失败不妨碍列出其他编译器。
func studioCandidates(ctx context.Context) []Candidate {
	all, _ := studioInstallations(ctx)
	var result []Candidate
	for _, s := range all {
		result = append(result, s.compiler)
	}
	return result
}

// openMSVC 打开默认的 MSVC 目标，按默认规则选择带 LLVM 的安装并复用现有快照。
func openMSVC(ctx context.Context, cache string) (*Tools, error) {
	return openStudio(ctx, cache, Candidate{}, false)
}

// openStudio 组合编译器、VC 和 Windows SDK，生成由版本及文件内容决定的快照。
// 缺失或修复时独占发布，使用时重新取得读租约并核实文件集合，关闭责任随 Tools 移交调用方。
func openStudio(ctx context.Context, cache string, selected Candidate, repair bool) (_ *Tools, resultErr error) {
	all, err := studioInstallations(ctx)
	if err != nil {
		return nil, err
	}
	idx := slices.IndexFunc(all, func(s studioInstallation) bool {
		if selected.ID == "" {
			return s.compiler.Family == "clang-msvc"
		}
		s.compiler.ID = selected.ID
		return s.compiler == selected
	})
	var set studioInstallation
	if idx >= 0 {
		set = all[idx]
	} else if selected.Family == "clang-msvc" && len(all) != 0 {
		// 独立安装的 Clang 可借用已发现的 VC 工具集，但必须重新核对 LLVM 组合，
		// 不能将 MinGW 目录误作 MSVC 前缀。
		bin := filepath.Dir(selected.CC)
		c, ok := standaloneLLVM(bin)
		c.ID = selected.ID
		if !ok || c != selected || hasMinGWHeaders(filepath.Dir(bin)) {
			return nil, fmt.Errorf("TARGET_RESOURCE_MISSING: LLVM 安装已变化 %s", bin)
		}
		set = all[0]
		set.llvm, set.compiler = filepath.Dir(bin), c
	} else {
		return nil, fmt.Errorf("TARGET_RESOURCE_MISSING: 未找到匹配的 Visual Studio x64 工具集，默认 MSVC 目标需要 LLVM")
	}
	vc, llvm, studio := set.vc, set.llvm, set.studio
	nativeCL := set.compiler.Family == "msvc"
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows Kits\Installed Roots`, registry.QUERY_VALUE|registry.WOW64_32KEY)
	if err != nil {
		return nil, fmt.Errorf("TARGET_RESOURCE_MISSING: Windows SDK: %w", err)
	}
	kits, _, err := key.GetStringValue("KitsRoot10")
	key.Close()
	if err != nil || !filepath.IsAbs(kits) {
		return nil, fmt.Errorf("TARGET_RESOURCE_MISSING: Windows SDK KitsRoot10")
	}
	sdk := newestMSVCVersion(filepath.Join(kits, "Lib"), "um", "x64", "kernel32.lib")
	if sdk == "" || !msvcFile(filepath.Join(kits, "Lib", sdk, "ucrt", "x64", "libucrt.lib")) ||
		!msvcFile(filepath.Join(kits, "Include", sdk, "ucrt", "stdio.h")) ||
		!msvcFile(filepath.Join(kits, "Include", sdk, "um", "Windows.h")) {
		return nil, fmt.Errorf("TARGET_RESOURCE_MISSING: complete x64 Windows SDK required")
	}
	resource := newestMSVCVersion(filepath.Join(llvm, "lib", "clang"), "include", "stddef.h")
	if !nativeCL && resource == "" {
		return nil, fmt.Errorf("TARGET_RESOURCE_MISSING: Clang resource headers are missing")
	}
	var inputs []msvcInput
	// 将多个宿主目录映射到固定的快照布局。只收集常规文件，避免把宿主链接带入可复用的工具目录。
	add := func(source, destination string) error {
		return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if !entry.Type().IsRegular() {
				return fmt.Errorf("unsupported MSVC toolchain entry %q", path)
			}
			rel, err := filepath.Rel(source, path)
			if err != nil {
				return err
			}
			destination := filepath.Join(destination, rel)
			inputs = append(inputs, msvcInput{source: path, destination: filepath.ToSlash(destination)})
			return nil
		})
	}
	compilerBin := filepath.Dir(set.compiler.CC)
	for _, file := range []string{set.compiler.CC, set.compiler.AR, set.compiler.Linker} {
		if err := add(file, filepath.Join("bin", filepath.Base(file))); err != nil {
			return nil, err
		}
	}
	// 即便 C++ 驱动使用 GNU 风格命令行，Ninja 在 Windows 上仍会调用资源编译器和清单工具。
	for _, name := range []string{"rc.exe", "rcdll.dll", "mt.exe", "mt.exe.config", "midlrtmd.dll", "ServicingCommon.dll"} {
		file := filepath.Join(kits, "bin", sdk, "x64", name)
		if !msvcFile(file) {
			if name == "mt.exe.config" || name == "midlrtmd.dll" || name == "ServicingCommon.dll" {
				continue
			}
			return nil, fmt.Errorf("TARGET_RESOURCE_MISSING: Windows SDK %s is missing %s", sdk, name)
		}
		if err := add(file, filepath.Join("bin", name)); err != nil {
			return nil, err
		}
	}
	entries, err := os.ReadDir(compilerBin)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		localized := nativeCL && entry.IsDir() && len(name) == 4 && strings.Trim(name, "0123456789") == ""
		if localized || entry.Type().IsRegular() && (strings.HasSuffix(strings.ToLower(name), ".dll") || nativeCL && name == "cvtres.exe") {
			if err := add(filepath.Join(compilerBin, name), filepath.Join("bin", name)); err != nil {
				return nil, err
			}
		}
	}
	trees := [][2]string{
		{filepath.Join(vc, "include"), "vc/include"},
		{filepath.Join(vc, "lib", "x64"), "vc/lib"},
	}
	if !nativeCL {
		trees = append(trees, [2]string{filepath.Join(llvm, "lib", "clang", resource, "include"), "clang/include"})
	}
	for _, name := range []string{"ucrt", "shared", "um"} {
		trees = append(trees, [2]string{filepath.Join(kits, "Include", sdk, name), "sdk/include/" + name})
	}
	for _, name := range []string{"ucrt", "um"} {
		trees = append(trees, [2]string{filepath.Join(kits, "Lib", sdk, name, "x64"), "sdk/lib/" + name})
	}
	// 调试运行库与可再分发的运行库分别收集，后续按 CRT 选择对应搜索目录。
	redist := filepath.Join(studio, "VC", "Redist", "MSVC")
	redistVersion := newestMSVCVersion(redist, "x64")
	if redistVersion != "" {
		redistRoot := filepath.Join(redist, redistVersion)
		redist = filepath.Join(redistRoot, "x64")
		debug := filepath.Join(redistRoot, "debug_nonredist", "x64")
		if dirs, err := os.ReadDir(debug); err == nil {
			for _, dir := range dirs {
				if dir.IsDir() && strings.HasSuffix(dir.Name(), ".DebugCRT") {
					files, err := os.ReadDir(filepath.Join(debug, dir.Name()))
					if err != nil {
						return nil, err
					}
					for _, file := range files {
						if file.Type().IsRegular() && strings.HasSuffix(strings.ToLower(file.Name()), ".dll") {
							if err := add(filepath.Join(debug, dir.Name(), file.Name()), "debug-runtime/"+file.Name()); err != nil {
								return nil, err
							}
						}
					}
				}
			}
		}
		crtDirs, _ := os.ReadDir(redist)
		for _, dir := range crtDirs {
			if !dir.IsDir() || !strings.HasSuffix(dir.Name(), ".CRT") {
				continue
			}
			dlls, err := os.ReadDir(filepath.Join(redist, dir.Name()))
			if err != nil {
				return nil, err
			}
			for _, dll := range dlls {
				if dll.Type().IsRegular() && strings.HasSuffix(strings.ToLower(dll.Name()), ".dll") {
					if err := add(filepath.Join(redist, dir.Name(), dll.Name()), "redist/"+dll.Name()); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	if file := filepath.Join(kits, "bin", sdk, "x64", "ucrt", "ucrtbased.dll"); msvcFile(file) {
		if err := add(file, "debug-runtime/ucrtbased.dll"); err != nil {
			return nil, err
		}
	}
	var licenses []string
	for _, name := range []string{"sdk_license.rtf", "sdk_third_party_notices.rtf"} {
		if file := filepath.Join(kits, "Licenses", sdk, name); msvcFile(file) {
			dest := "licenses/" + name
			if err := add(file, dest); err != nil {
				return nil, err
			}
			licenses = append(licenses, dest)
		}
	}
	for _, tree := range trees {
		if err := add(tree[0], tree[1]); err != nil {
			return nil, err
		}
	}
	// 先按目标路径排序再并行计算摘要。快照身份按该固定顺序写入版本、相对路径和摘要，
	// 不受文件遍历或协程完成顺序影响。
	slices.SortFunc(inputs, func(a, b msvcInput) int { return strings.Compare(a.destination, b.destination) })
	if err := hashMSVCTree(ctx, inputs, ""); err != nil {
		return nil, err
	}
	identity := sha256.New()
	fmt.Fprintf(identity, "msvc-v1\x00%s\x00%s\x00", filepath.Base(vc), sdk)
	previous := ""
	for i := range inputs {
		input := &inputs[i]
		key := strings.ToLower(input.destination)
		if key == previous {
			return nil, fmt.Errorf("duplicate Windows toolchain path %q", input.destination)
		}
		previous = key
		fmt.Fprintf(identity, "%s\x00%s\x00", input.destination, input.digest)
	}
	id := fmt.Sprintf("%x", identity.Sum(nil))
	cacheRoot, err := filepath.Abs(filepath.Join(cache, "msvc-toolchains"))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cacheRoot, 0o700); err != nil {
		return nil, err
	}
	root := filepath.Join(cacheRoot, id)
	// 修复必须等待所有引用该快照的编译会话结束。切换锁模式前释放读锁，
	// 再在写锁内复查其他进程是否已完成安装。
	var release func() error
	for {
		release, err = platform.LeaseFile(ctx, root+".lock", platform.SharedLease)
		if err != nil {
			return nil, err
		}
		installed, statErr := platform.DirectoryExists(root)
		if statErr == nil && installed && !repair {
			break
		}
		if err := errors.Join(statErr, release()); err != nil {
			return nil, err
		}
		err := func() error {
			unlock, err := platform.LeaseFile(ctx, root+".lock", platform.ExclusiveLease)
			if err != nil {
				return err
			}
			defer unlock()
			installed, err := platform.RecoverDirectory(root, root+".previous")
			if err != nil || installed && !repair {
				return err
			}
			stage, err := os.MkdirTemp(cacheRoot, "stage-")
			if err != nil {
				return err
			}
			defer platform.RemoveAll(stage)
			for _, input := range inputs {
				if err := ctx.Err(); err != nil {
					return err
				}
				dest := filepath.Join(stage, filepath.FromSlash(input.destination))
				err := platform.AtomicWrite(dest, 0o644, func(out io.Writer) error {
					in, err := os.Open(input.source)
					if err != nil {
						return err
					}
					defer in.Close()
					// 复制过程中重新计算摘要，检测初次扫描后到实际写入前发生的源文件变化。
					hash := sha256.New()
					if _, err := io.Copy(io.MultiWriter(out, hash), in); err != nil {
						return err
					}
					if fmt.Sprintf("%x", hash.Sum(nil)) != input.digest {
						return fmt.Errorf("%w: MSVC toolchain source changed %s", ErrUntrusted, input.source)
					}
					return nil
				})
				if err != nil {
					return err
				}
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			return platform.PublishDirectory(stage, root, root+".previous", installed)
		}()
		if err != nil {
			return nil, err
		}
		repair = false
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, release())
		}
	}()
	// 头文件与库按目录搜索，额外文件也可能影响解析结果。先检查数量和类型，
	// 再逐一核对清单中所有文件的内容。
	files := 0
	err = filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("%w: invalid MSVC snapshot entry %s", ErrUntrusted, name)
		}
		files++
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	if files != len(inputs) {
		return nil, fmt.Errorf("%w: MSVC snapshot inventory has changed", ErrUntrusted)
	}
	if err := hashMSVCTree(ctx, inputs, root); err != nil {
		return nil, err
	}
	config := &Tools{ID: id, Root: root, Target: platform.MSVCTarget, Flavor: "msvc", Version: filepath.Base(vc),
		CompilerTarget: platform.MSVCTarget, RuntimeDirs: []string{filepath.Join(root, "redist")},
		CC: filepath.Join(root, "bin", "clang.exe"), CXX: filepath.Join(root, "bin", "clang.exe"),
		AR: filepath.Join(root, "bin", "llvm-ar.exe"), Linker: filepath.Join(root, "bin", "lld-link.exe")}
	if nativeCL {
		config.Flavor = "msvc-cl"
		config.CC = filepath.Join(root, "bin", "cl.exe")
		config.CXX = config.CC
		config.AR = filepath.Join(root, "bin", "lib.exe")
		config.Linker = filepath.Join(root, "bin", "link.exe")
	}
	config.verifiedFiles = make(map[string]criticalFile)
	for _, item := range inputs {
		if !strings.HasPrefix(item.destination, "redist/") && !strings.HasPrefix(item.destination, "debug-runtime/") {
			continue
		}
		info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(item.destination)))
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: MSVC runtime %s", ErrUntrusted, item.destination)
		}
		config.verifiedFiles[item.destination] = criticalFile{Size: info.Size()}
	}
	// 显式指定快照内的头文件目录。两类驱动的参数语法不同，均需停用默认的宿主头文件搜索。
	config.CCArgs = []string{"--target=" + platform.MSVCTarget, "-nostdinc", "-fms-compatibility-version=19." + strings.Split(filepath.Base(vc), ".")[1],
		"-no-canonical-prefixes", "-fintegrated-cc1", "-gen-reproducer=off"}
	includeFlag := "-isystem"
	if nativeCL {
		config.CCArgs = []string{"/nologo", "/utf-8", "/X", "/Zc:__cplusplus", "/permissive-"}
		includeFlag = "/I"
	}
	for _, include := range []string{"clang/include", "vc/include", "sdk/include/ucrt", "sdk/include/shared", "sdk/include/um"} {
		if nativeCL && include == "clang/include" {
			continue
		}
		config.CCArgs = append(config.CCArgs, includeFlag, filepath.Join(root, filepath.FromSlash(include)))
	}
	config.CXXArgs = slices.Clone(config.CCArgs)
	for _, file := range licenses {
		config.LicenseFiles = append(config.LicenseFiles, filepath.Join(root, filepath.FromSlash(file)))
	}
	if dir := filepath.Join(root, "debug-runtime"); msvcFile(filepath.Join(dir, "ucrtbased.dll")) {
		config.DebugRuntimeDirs = []string{dir}
	}
	if _, err := os.Stat(filepath.Join(root, "redist")); errors.Is(err, os.ErrNotExist) {
		config.RuntimeDirs = nil
	}
	config.release = release
	return config, nil
}

// msvcFile 用 Lstat 要求工具文件本身为非空常规文件，排除目录和末级符号链接。
func msvcFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() != 0
}

// msvcHash 流式计算单个 MSVC 输入文件的 SHA-256，供宿主扫描和安装快照复核共用。
func msvcHash(path string) (string, error) {
	if !msvcFile(path) {
		return "", fmt.Errorf("missing regular MSVC toolchain file %q", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	return fmt.Sprintf("%x", hash.Sum(nil)), err
}

// newestMSVCVersion 将目录名按最多四段数字比较，只考虑包含指定必要路径的版本，
// 避免字符串排序把 10 排在 9 之前。
func newestMSVCVersion(root string, required ...string) string {
	entries, _ := os.ReadDir(root)
	var newest string
	var version [4]int
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		var v [4]int
		count, _ := fmt.Sscanf(entry.Name(), "%d.%d.%d.%d", &v[0], &v[1], &v[2], &v[3])
		if count == 0 || slices.Compare(v[:], version[:]) <= 0 {
			continue
		}
		parts := append([]string{root, entry.Name()}, required...)
		if _, err := os.Stat(filepath.Join(parts...)); err == nil {
			newest, version = entry.Name(), v
		}
	}
	return newest
}
