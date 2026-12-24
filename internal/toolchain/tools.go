// Package toolchain 管理内置、外部和本机工具链的定位、安装与校验，
// 并用租约协调编译、修复和缓存回收。
package toolchain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"kaede/internal/platform"
)

// 安装完成标记与租约标记都绑定发行摘要。关键文件按固定大小分块校验，工具索引另设大小上限。
const (
	indexName    = "cpx-toolchain.json"
	readyName    = ".cpx-complete"
	leaseName    = ".cpx-lease-v1"
	chunkSize    = 4 << 20
	maxIndexSize = 1 << 20
)

// bundleSHA256 由发布流程在链接时单独注入，作为验证归档的依据，不从归档自身读取。
var bundleSHA256 string

// BundleDigest 返回当前程序所对应的宿主工具链归档摘要，未注入发布信息的构建可返回空串。
func BundleDigest() string { return bundleSHA256 }

// indexSHA256 用于在解析工具索引前验证其原始 JSON 字节。
var indexSHA256 string

// treeSHA256 固定完整目录树清单的压缩内容，还需与工具索引声明的摘要一致。
var treeSHA256 string

// ErrUntrusted 标识发行数据、归档或安装文件未通过可信性检查，
// 调用方可用 errors.Is 区分普通访问错误。
var ErrUntrusted = errors.New("ARTIFACT_UNTRUSTED")

// Tools 汇集编译、归档和链接工具的路径、默认参数及运行库位置。
// 调用方应在工具与运行文件都不再使用后调用 Close，释放持有的共享租约。
type Tools struct {
	// Local 记录用户显式选择的本机安装。Visual Studio 工具与 MSVC 目标使用同一份已验证快照。
	Local                    *Candidate
	CC, CXX, AR, Linker      string
	CCArgs, CXXArgs, ARArgs  []string
	Target, ID, Root, Flavor string
	Version                  string
	CompilerTarget           string
	ClangResourceDir         string
	RuntimeDirs              []string
	DebugRuntimeDirs         []string
	LicenseFiles             []string
	verifiedFiles            map[string]criticalFile
	release                  func() error
}

// HostGNU 标识依赖可变宿主头文件和库的本机 GNU 风格工具，
// 缓存策略不能假定整套安装内容不可变。
func (tools *Tools) HostGNU() bool {
	return tools.Local != nil && tools.Target != platform.MSVCTarget
}

// GCC 判断驱动是否为 GCC，供调用方选择与 Clang 不同的命令行选项。
func (tools *Tools) GCC() bool { return tools.Flavor == "gcc" }

// CL 识别使用 cl 命令行的 MSVC 工具，不能仅凭 Windows 目标三元组推断驱动类型。
func (tools *Tools) CL() bool { return tools.Flavor == "msvc-cl" }

// LeasedRelease 确认当前工具来自目标对应的已验证发行版，并且关联了安装目录的读租约。
func (tools *Tools) LeasedRelease() bool {
	return tools.Local == nil && tools.release != nil && tools.verifiedFiles != nil &&
		tools.ID != "" && tools.ID == DigestForTarget(tools.Target)
}

// VerifiedFile 只返回发行索引已列出、打开工具链时已核实的非空关键文件。
// 向缓存目录额外添加文件不会让它成为可信发行资源。
func (tools *Tools) VerifiedFile(relative string) (string, bool) {
	file, ok := tools.verifiedFiles[relative]
	if !ok || file.Size <= 0 {
		return "", false
	}
	return filepath.Join(tools.Root, filepath.FromSlash(relative)), true
}

// Close 释放安装租约。未持有租约的本机工具无需额外清理。
func (tools *Tools) Close() error {
	if tools.release == nil {
		return nil
	}
	return tools.release()
}

// DriverDefaults 为同时负责编译和链接的外部驱动配置选定的 CRT、链接器和库目录。
// cpx 自身分开的编译与链接步骤仍使用各自的参数。
func (tools *Tools) DriverDefaults(crt string) *Tools {
	if tools.Target != platform.MSVCTarget {
		return tools.WithCompilerDefaults()
	}
	clone := *tools
	runtime := "static"
	switch crt {
	case "MD":
		runtime = "dll"
	case "MDd":
		runtime = "dll_dbg"
	}
	flags := []string{"-fms-runtime-lib=" + runtime, "-fuse-ld=lld", "-Wno-unused-command-line-argument", "-Xlinker", "/Brepro", "-Xlinker", "/defaultlib:kernel32.lib"}
	for _, dir := range []string{"vc/lib", "sdk/lib/ucrt", "sdk/lib/um"} {
		flags = append(flags, "-Xlinker", "/libpath:"+filepath.Join(tools.Root, filepath.FromSlash(dir)))
	}
	clone.CCArgs = slices.Concat(tools.CCArgs, flags)
	clone.CXXArgs = slices.Concat([]string{"--driver-mode=g++"}, tools.CXXArgs, flags)
	switch crt {
	case "MDd":
		clone.RuntimeDirs = tools.DebugRuntimeDirs
	case "MD":
	default:
		clone.RuntimeDirs = nil
	}
	return &clone
}

// WithCompilerDefaults 为直接运行或在 Windows 暂存根中运行的 LLVM-MinGW 补齐驱动参数。
// 需要改动时复制工具描述与参数切片，其他工具链保持原样。
func (tools *Tools) WithCompilerDefaults() *Tools {
	if tools.Flavor != "llvm-mingw" || tools.Target != platform.WindowsTarget || tools.Root == "" {
		return tools
	}
	configured := *tools
	resource := configured.ClangResourceDir
	if resource == "" {
		version, versioned := strings.CutPrefix(strings.TrimSuffix(filepath.Base(tools.CC), ".exe"), "clang-")
		if !versioned || version == "" || strings.Trim(version, "0123456789") != "" {
			return tools
		}
		resource = filepath.Join(tools.Root, "lib", "clang", version)
	}
	// 用内建头文件确认推导出的资源目录可用，避免把不完整的路径写入编译参数。
	header := filepath.Join(resource, "include", "stddef.h")
	if info, err := os.Lstat(header); err != nil || !info.Mode().IsRegular() {
		return tools
	}
	configured.ClangResourceDir = resource
	defaults := []string{"-no-canonical-prefixes", "-fintegrated-cc1", "-gen-reproducer=off",
		"--sysroot=" + tools.Root, "-resource-dir=" + resource}
	add := func(args []string) []string {
		result := slices.Clone(args)
		for _, option := range defaults {
			if !slices.Contains(result, option) {
				result = append(result, option)
			}
		}
		return result
	}
	configured.CCArgs = add(tools.CCArgs)
	configured.CXXArgs = add(tools.CXXArgs)
	return &configured
}

// tool 记录工具在发行目录中的相对路径和应放在用户参数之前的驱动选项。
type tool struct {
	Path string   `json:"path"`
	Args []string `json:"args"`
}

// criticalFile 描述快速校验所需的文件大小和有序分块摘要。
// Resolved 在逻辑名称与最终文件路径不同时记录后者。
type criticalFile struct {
	Size     int64    `json:"size"`
	Chunks   []string `json:"chunks"`
	Resolved string   `json:"resolved,omitempty"`
}

// target 返回内容校验使用的最终路径，未配置解析目标时直接使用索引中的名称。
func (file criticalFile) target(name string) string {
	if file.Resolved != "" {
		return file.Resolved
	}
	return name
}

// index 汇集发行格式、目标、工具入口和关键文件元数据。
// 未导出的 release 与 source 由宿主选择，解析 JSON 时不能被覆盖。
type index struct {
	release       distribution
	source        Source
	ArchiveSize   int64                   `json:"archive_size"`
	Format        int                     `json:"format"`
	Target        string                  `json:"target"`
	Flavor        string                  `json:"flavor"`
	CC            tool                    `json:"cc"`
	CXX           tool                    `json:"cxx"`
	AR            tool                    `json:"ar"`
	RuntimeDirs   []string                `json:"runtime_dirs"`
	Licenses      []string                `json:"licenses"`
	TreeSHA256    string                  `json:"tree_sha256"`
	CriticalFiles map[string]criticalFile `json:"critical_files"`
	Source        struct {
		Version        string `json:"version"`
		CompilerTarget string `json:"compiler_target"`
	} `json:"source"`
}

// HostTarget 返回平台层选定的原生目标，当前宿主无受支持的原生目标时返回空串。
func HostTarget() string {
	return platform.HostTarget()
}

// Open 以默认校验策略打开工具链，空目标选择宿主原生工具。
// 使用结束后调用方负责关闭返回的 Tools。
func Open(cacheDir, target string) (*Tools, error) {
	return OpenContext(context.Background(), cacheDir, target, false)
}

// InstallEvent 报告内嵌或外部 SDK 的安装进度。External 标识外部来源，
// Done 为真时发布已完成，可读取总耗时。
type InstallEvent struct {
	Target   string
	Flavor   string
	External bool
	Done     bool
	Files    int
	Total    int
	Duration time.Duration
}

// OpenContext 在共享租约下验证已安装的工具链。普通发行版默认校验关键文件，
// verifyFull 还核对完整目录树，并在归档已内嵌时校验该归档。
func OpenContext(ctx context.Context, cacheDir, target string, verifyFull bool) (*Tools, error) {
	return OpenContextWithProgress(ctx, cacheDir, target, verifyFull, nil)
}

// OpenContextWithProgress 使用默认来源打开工具链，需要实际解包时通过 progress 报告进度。
// 可传 nil 省略回调。
func OpenContextWithProgress(ctx context.Context, cacheDir, target string, verifyFull bool, progress func(InstallEvent)) (*Tools, error) {
	return OpenFrom(ctx, cacheDir, target, verifyFull, Source{}, progress)
}

// OpenFrom 选择目标对应的安装路径。普通发行版按摘要定位缓存，缺失时争取独占安装，
// 之后重新取得读租约并核验文件，成功才把租约交给调用方。
func OpenFrom(ctx context.Context, cacheDir, target string, verifyFull bool, source Source, progress func(InstallEvent)) (*Tools, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	host := HostTarget()
	if host == "" {
		return nil, fmt.Errorf("toolchain is unavailable for host %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	if target == "" {
		target = host
	}
	if target == platform.MSVCTarget {
		return openMSVC(ctx, cacheDir)
	}
	if platform.IsWASI(target) {
		return OpenWASI(ctx, cacheDir, target, source.Fetch, progress)
	}
	if target != host && !SupportsCross(target) {
		return nil, fmt.Errorf("toolchain target %q is unavailable on %s", target, host)
	}
	if target == host && embeddedBundle == "" && embeddedIndex == "" && embeddedTree == "" {
		return nil, errors.New("this kaede build has no embedded C/C++ toolchain. Use the Kaede release executable for your platform")
	}
	metadata, err := readIndex(target)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUntrusted, err)
	}
	if err := checkHost(metadata); err != nil {
		return nil, err
	}
	if cacheDir == "" {
		return nil, errors.New("toolchain cache path is empty")
	}
	base, err := filepath.Abs(filepath.Join(cacheDir, "toolchains"))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, fmt.Errorf("create toolchain cache: %w", err)
	}
	metadata.source = source
	root := filepath.Join(base, metadata.release.digest)
	lockPath := root + ".lock"
	retryDelay := 10 * time.Millisecond
	for {
		release, err := platform.LeaseFile(ctx, lockPath, platform.SharedLease)
		if err != nil {
			return nil, fmt.Errorf("lock toolchain for reading: %w", err)
		}
		if !published(root, metadata.release.digest) {
			if err := release(); err != nil {
				return nil, err
			}
			// 不阻塞等待写锁。其他进程安装完成后可能立即长期持有读锁进行编译，
			// 回到读锁路径即可复用其成果。
			write, acquired, err := platform.TryLeaseFile(lockPath, platform.ExclusiveLease)
			if err != nil {
				return nil, fmt.Errorf("lock toolchain for installation: %w", err)
			}
			if acquired {
				err := ensureInstalled(ctx, root, metadata, progress)
				if err := errors.Join(err, write()); err != nil {
					return nil, err
				}
			} else {
				// 安装尚未完成时也可能有其他读者短暂占锁，逐步增加重试间隔，并允许取消等待。
				timer := time.NewTimer(retryDelay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				case <-timer.C:
				}
				retryDelay = min(2*retryDelay, 50*time.Millisecond)
			}
			continue
		}
		if err := verifyInstalled(ctx, root, metadata, verifyFull); err != nil {
			_ = release()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%w: %v. Run kaede compiler repair --target %s to reinstall %s", ErrUntrusted, err, target, root)
		}
		tools := metadata.tools(root)
		if metadata.Flavor == "llvm-mingw" && tools.ClangResourceDir == "" {
			_ = release()
			return nil, fmt.Errorf("%w: Clang resource directory is missing from toolchain %s", ErrUntrusted, root)
		}
		tools.release = release
		return tools, nil
	}
}

// ensureInstalled 在独占租约下重新检查发布标记，优先恢复上次切换留下的备份。
// 恢复后仍未就绪才重新安装。
func ensureInstalled(ctx context.Context, root string, metadata *index, progress func(InstallEvent)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id := metadata.release.digest
	if published(root, id) {
		return nil
	}
	hasDest, err := platform.RecoverDirectory(root, root+".previous")
	if err != nil {
		return fmt.Errorf("recover toolchain %s: %w", id, err)
	}
	if hasDest && published(root, id) {
		return nil
	}
	if err := install(ctx, metadata, root, hasDest, progress); err != nil {
		return fmt.Errorf("install toolchain %s: %w", id, err)
	}
	return nil
}

// readIndex 先核对发行摘要和索引大小，再解析并验证目标、格式、工具路径与关键文件分块信息。
func readIndex(target string) (*index, error) {
	dist := distributionFor(target)
	if !validDigest(dist.digest) || !validDigest(dist.indexDigest) || !validDigest(dist.treeDigest) || len(dist.index) > maxIndexSize {
		return nil, errors.New("invalid embedded toolchain identifiers")
	}
	checksum := sha256.Sum256([]byte(dist.index))
	if hex.EncodeToString(checksum[:]) != dist.indexDigest {
		return nil, errors.New("embedded toolchain index SHA-256 does not match the release")
	}
	metadata := index{release: dist}
	if err := json.Unmarshal([]byte(dist.index), &metadata); err != nil {
		return nil, fmt.Errorf("parse embedded toolchain index: %w", err)
	}
	if metadata.Format != 2 || metadata.Target != target ||
		(metadata.Flavor != "llvm-mingw" && metadata.Flavor != "zig" && metadata.Flavor != "clang-linux") || len(metadata.Licenses) == 0 {
		return nil, errors.New("embedded toolchain index does not describe the requested platform")
	}
	if metadata.TreeSHA256 != dist.treeDigest {
		return nil, errors.New("toolchain tree SHA-256 does not match the release index")
	}
	names := []string{metadata.CC.Path, metadata.CXX.Path, metadata.AR.Path}
	if metadata.Flavor == "llvm-mingw" || metadata.Flavor == "clang-linux" {
		names = append(names, "bin/ld.lld.exe")
	}
	for _, name := range names {
		if indexed, ok := metadata.CriticalFiles[name]; !ok || indexed.Size <= 0 {
			return nil, fmt.Errorf("toolchain index has no SHA-256 for required tool %q", name)
		}
	}
	if len(metadata.CriticalFiles) > 256 {
		return nil, errors.New("too many critical toolchain files")
	}
	// 多个入口可能指向同一个文件。按最终路径归并并检查大小与分块摘要，
	// 避免不同别名给出矛盾的校验依据。
	byTarget := make(map[string]criticalFile)
	for name, file := range metadata.CriticalFiles {
		parts := file.Size / chunkSize
		if file.Size%chunkSize != 0 {
			parts++
		}
		target := file.target(name)
		if !validPath(name) || !validPath(target) || file.Size < 0 || file.Size > maxMemberSize || int64(len(file.Chunks)) != parts {
			return nil, fmt.Errorf("invalid critical file entry for %q", name)
		}
		if previous, ok := byTarget[target]; ok && (previous.Size != file.Size || !slices.Equal(previous.Chunks, file.Chunks)) {
			return nil, fmt.Errorf("inconsistent critical file metadata for %q", target)
		}
		byTarget[target] = file
		for _, digest := range file.Chunks {
			if !validDigest(digest) {
				return nil, fmt.Errorf("invalid critical file digest for %q", name)
			}
		}
	}
	names = append(names, metadata.RuntimeDirs...)
	names = append(names, metadata.Licenses...)
	for _, name := range names {
		if !validPath(name) {
			return nil, fmt.Errorf("invalid path %q in embedded toolchain index", name)
		}
	}
	return &metadata, nil
}

// validDigest 只接受固定长度的小写十六进制 SHA-256 表示，保证摘要可直接比较并用作目录名。
func validDigest(value string) bool {
	return len(value) == sha256.Size*2 && strings.Trim(value, "0123456789abcdef") == ""
}

// tools 将已验证索引中的相对路径展开到当前安装根，并附加目标所需的驱动默认参数。
// 租约由打开流程在核验后设置。
func (metadata *index) tools(root string) *Tools {
	tools := &Tools{
		Root: root, ID: metadata.release.digest, Target: metadata.Target, Flavor: metadata.Flavor,
		Version:        metadata.Source.Version,
		CompilerTarget: metadata.Source.CompilerTarget,
		verifiedFiles:  metadata.CriticalFiles,
		CC:             filepath.Join(root, filepath.FromSlash(metadata.CC.Path)), CCArgs: metadata.CC.Args,
		CXX: filepath.Join(root, filepath.FromSlash(metadata.CXX.Path)), CXXArgs: metadata.CXX.Args,
		AR: filepath.Join(root, filepath.FromSlash(metadata.AR.Path)), ARArgs: metadata.AR.Args,
	}
	for _, dir := range metadata.RuntimeDirs {
		tools.RuntimeDirs = append(tools.RuntimeDirs, filepath.Join(root, filepath.FromSlash(dir)))
	}
	for _, license := range metadata.Licenses {
		tools.LicenseFiles = append(tools.LicenseFiles, filepath.Join(root, filepath.FromSlash(license)))
	}
	if tools.Flavor == "clang-linux" {
		tools.linuxDriverDefaults()
	}
	return tools.WithCompilerDefaults()
}

// marker 按类型、长度和完整内容检查安装标记。无法读取或条目类型不符时都视为标记无效。
func marker(root, name, content string) bool {
	file := filepath.Join(root, name)
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(content)) {
		return false
	}
	value, err := os.ReadFile(file)
	return err == nil && string(value) == content
}

// published 快速判断真实目录中的完成标记是否与目标摘要一致。该检查不能代替文件内容校验。
func published(root, identity string) bool {
	info, err := os.Lstat(root)
	return err == nil && info.IsDir() && marker(root, readyName, identity+"\n")
}
