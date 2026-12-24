package toolchain

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"kaede/internal/platform"
)

// Description 用于低成本列出工具链状态。查询不会安装或启动编译器，
// 状态也不能证明编译器可用。
type Description struct {
	Archive  string `json:"archive,omitempty"`
	Embedded bool   `json:"embedded"`
	Target   string `json:"target"`
	Flavor   string `json:"toolchain"`
	Version  string `json:"version,omitempty"`
	Digest   string `json:"toolchain_digest,omitempty"`
	Status   string `json:"status"`
	Root     string `json:"root,omitempty"`
	CC       string `json:"cc,omitempty"`
	CXX      string `json:"cxx,omitempty"`
	AR       string `json:"ar,omitempty"`
	Linker   string `json:"linker,omitempty"`
}

// Describe 结合发行索引和现有缓存推导工具位置与安装状态。MSVC 依赖宿主，
// 其他目标只检查标记和必要工具文件是否存在。
func Describe(cache, target string) (Description, error) {
	d := Description{Target: target, Status: "unavailable"}
	if target == platform.MSVCTarget {
		d.Flavor, d.Status = "msvc", "requires_host"
		return d, nil
	}
	d.Digest = DigestForTarget(target)
	if !validDigest(d.Digest) {
		return d, nil
	}
	d.Root = filepath.Join(cache, "toolchains", d.Digest)
	if platform.IsWASI(target) {
		spec, _ := wasiPackage(target)
		d.Version, d.Flavor = spec.Version, "wasi-sdk"
		_, pin := wasiPackage(target)
		d.Archive = pin.Filename
		suffix := ""
		if runtime.GOOS == "windows" {
			suffix = ".exe"
		}
		bin := func(s string) string { return filepath.Join(d.Root, "bin", s+suffix) }
		d.CC, d.CXX, d.AR, d.Linker = bin("clang"), bin("clang"), bin("llvm-ar"), bin("wasm-ld")
	} else {
		m, err := readIndex(target)
		if err != nil {
			return d, fmt.Errorf("%w: %v", ErrUntrusted, err)
		}
		d.Flavor, d.Version = m.Flavor, m.Source.Version
		d.Archive, d.Embedded = archiveName(target), m.release.archive != ""
		toolPath := func(t tool) string { return filepath.Join(d.Root, filepath.FromSlash(t.Path)) }
		d.CC, d.CXX, d.AR = toolPath(m.CC), toolPath(m.CXX), toolPath(m.AR)
		if m.Flavor == "llvm-mingw" || m.Flavor == "clang-linux" {
			d.Linker = filepath.Join(d.Root, "bin", "ld.lld.exe")
		}
	}
	d.Status = "not_installed"
	if _, err := os.Lstat(d.Root); !errors.Is(err, os.ErrNotExist) {
		d.Status = "damaged"
		if published(d.Root, d.Digest) && nativeFile(d.CC) && nativeFile(d.CXX) && nativeFile(d.AR) && (d.Linker == "" || nativeFile(d.Linker)) {
			d.Status = "installed"
		}
	}
	return d, nil
}

// RepairMSVC 从当前宿主 Visual Studio 安装重建受管理的 MSVC 快照，
// 调用方使用完返回的工具后应释放租约。
func RepairMSVC(ctx context.Context, cache string) (*Tools, error) {
	return openStudio(ctx, cache, Candidate{}, true)
}

// Repair 在安装锁内修复按摘要寻址的快照。先验证替换内容再切换目录，
// 不改写无法证明归属的非空目录。
func Repair(ctx context.Context, cache, target string, source Source, progress func(InstallEvent)) error {
	if cache == "" {
		return errors.New("toolchain cache path is empty")
	}
	id := DigestForTarget(target)
	if !validDigest(id) || target != HostTarget() && !platform.IsWASI(target) && !SupportsCross(target) {
		return fmt.Errorf("TOOLCHAIN_MISSING: no release for %s", target)
	}
	root, err := filepath.Abs(filepath.Join(cache, "toolchains", id))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
		return err
	}
	release, err := platform.LeaseFile(ctx, root+".lock", platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer release()
	hasDest, err := platform.RecoverDirectory(root, root+".previous")
	if err != nil {
		return err
	}
	// 完成标记损坏时仍可通过租约标记确认归属。两者都无法核实时只允许接管空目录。
	if hasDest && !marker(root, leaseName, id+"\n") && !marker(root, readyName, id+"\n") {
		entries, err := os.ReadDir(root)
		if err != nil {
			return err
		}
		if len(entries) != 0 {
			return fmt.Errorf("%w: cannot establish ownership of %s", ErrUntrusted, root)
		}
	}
	if platform.IsWASI(target) {
		spec, pin := wasiPackage(target)
		return replaceWASI(ctx, root, spec, pin, source.Fetch, hasDest, progress)
	}
	m, err := readIndex(target)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUntrusted, err)
	}
	if err := checkHost(m); err != nil {
		return err
	}
	m.source = source
	return install(ctx, m, root, hasDest, progress)
}
