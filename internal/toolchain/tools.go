// Package toolchain installs and locates the toolchain embedded in a cpx release.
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

	"cpx/internal/platform"
)

const (
	indexName    = "cpx-toolchain.json"
	readyName    = ".cpx-complete"
	leaseName    = ".cpx-lease-v1"
	chunkSize    = 4 << 20
	maxIndexSize = 1 << 20
)

// These hashes are linked into the release, independently of the embedded data.
var bundleSHA256 string

// BundleDigest identifies the toolchain carried by this executable.
func BundleDigest() string { return bundleSHA256 }

var indexSHA256 string
var treeSHA256 string

// ErrUntrusted reports a mismatch between the embedded release and its files.
var ErrUntrusted = errors.New("ARTIFACT_UNTRUSTED")

// Tools exposes paths and arguments for a private toolchain. Close releases the
// shared lease when the caller has finished using the tools and runtime files.
type Tools struct {
	// Local identifies the host installation selected explicitly by the user.
	// Visual Studio tools run from the same verified snapshot as the MSVC target.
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

// HostGNU drivers read mutable host headers and libraries outside the
// authenticated cpx distribution. Do not treat the installation as immutable.
func (tools *Tools) HostGNU() bool {
	return tools.Local != nil && tools.Target != platform.MSVCTarget
}

func (tools *Tools) GCC() bool { return tools.Flavor == "gcc" }
func (tools *Tools) CL() bool  { return tools.Flavor == "msvc-cl" }

// LeasedRelease identifies a verified distribution held under a read lease.
func (tools *Tools) LeasedRelease() bool {
	return tools.Local == nil && tools.release != nil && tools.verifiedFiles != nil &&
		tools.ID != "" && tools.ID == DigestForTarget(tools.Target)
}

// VerifiedFile returns an installed file certified by the embedded release
// index and already verified during Open. A file added to the cache locally
// cannot become a trusted release resource through this lookup.
func (tools *Tools) VerifiedFile(relative string) (string, bool) {
	file, ok := tools.verifiedFiles[relative]
	if !ok || file.Size <= 0 {
		return "", false
	}
	return filepath.Join(tools.Root, filepath.FromSlash(relative)), true
}

func (tools *Tools) Close() error {
	if tools.release == nil {
		return nil
	}
	return tools.release()
}

// DriverDefaults returns the options needed by external build systems which
// use a single clang driver to compile and link, including the selected CRT.
// Native cpx compilation and its explicit linker actions remain separate.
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

// WithCompilerDefaults supplies the driver options required to invoke the
// private LLVM-MinGW toolchain either directly or from a staged Windows root.
// It leaves caller-owned tool descriptions and other toolchains untouched.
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

type tool struct {
	Path string   `json:"path"`
	Args []string `json:"args"`
}

type criticalFile struct {
	Size     int64    `json:"size"`
	Chunks   []string `json:"chunks"`
	Resolved string   `json:"resolved,omitempty"`
}

func (file criticalFile) target(name string) string {
	if file.Resolved != "" {
		return file.Resolved
	}
	return name
}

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

// HostTarget returns the native target triple on a supported host.
func HostTarget() string {
	return platform.HostTarget()
}

// Open acquires a lease after verifying the critical files. An empty target
// selects the native target.
func Open(cacheDir, target string) (*Tools, error) {
	return OpenContext(context.Background(), cacheDir, target, false)
}

// InstallEvent reports extraction of an embedded or separately supplied SDK.
type InstallEvent struct {
	Target   string
	Flavor   string
	External bool
	Done     bool
	Files    int
	Total    int
	Duration time.Duration
}

// OpenContext acquires a shared lease on an installed and verified toolchain.
// verifyFull additionally authenticates the archive and checks the complete
// installed tree against the authenticated member index.
func OpenContext(ctx context.Context, cacheDir, target string, verifyFull bool) (*Tools, error) {
	return OpenContextWithProgress(ctx, cacheDir, target, verifyFull, nil)
}

// OpenContextWithProgress is like OpenContext and invokes progress when
// unpacking the embedded toolchain into the cache for the first time.
func OpenContextWithProgress(ctx context.Context, cacheDir, target string, verifyFull bool, progress func(InstallEvent)) (*Tools, error) {
	return OpenFrom(ctx, cacheDir, target, verifyFull, Source{}, progress)
}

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
		return nil, errors.New("this cpx build has no embedded C/C++ toolchain. Use the cpx release executable for your platform")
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
			// Recheck with a read lease after a concurrent install. Waiting on a
			// write lease could instead block on that installer's entire build.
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
				// Other readers can hold the lock even though installation is
				// still pending. Pause before trying to acquire another lease.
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
			return nil, fmt.Errorf("%w: %v. Run cpx compiler repair --target %s to reinstall %s", ErrUntrusted, err, target, root)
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

func validDigest(value string) bool {
	return len(value) == sha256.Size*2 && strings.Trim(value, "0123456789abcdef") == ""
}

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

func marker(root, name, content string) bool {
	file := filepath.Join(root, name)
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(content)) {
		return false
	}
	value, err := os.ReadFile(file)
	return err == nil && string(value) == content
}

func published(root, identity string) bool {
	info, err := os.Lstat(root)
	return err == nil && info.IsDir() && marker(root, readyName, identity+"\n")
}
